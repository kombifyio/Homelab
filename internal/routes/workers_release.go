package routes

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardrelease"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
)

const (
	// guardReleaseDirEnv names the directory holding the signed Guard release the
	// control plane publishes: release-manifest.json, its Sigstore bundle, one
	// homelab-<os>-<arch> binary per platform and each binary's bundle. The
	// files come from the Guard release workflow; the control plane serves them
	// unchanged and never signs anything itself.
	guardReleaseDirEnv       = "HOMELAB_GUARD_RELEASE_DIR"
	guardReleaseManifestFile = "release-manifest.json"
	guardReleaseManifestSig  = "release-manifest.sigstore.json"
	agentBinaryVersionHeader = "X-Kombify-Artifact-Version"
)

var (
	announcedAgentBinaryVersion atomic.Value
	signedGuardReleaseObserved  atomic.Bool
)

// SetAgentBinaryVersion records the version of the executable this control plane
// serves when no signed release is configured. Guards on unsigned local builds
// use it; a signed release carries its version in the signed manifest instead.
func SetAgentBinaryVersion(version string) {
	announcedAgentBinaryVersion.Store(strings.TrimSpace(version))
}

func announcedVersion() string {
	value, _ := announcedAgentBinaryVersion.Load().(string)
	return value
}

func guardReleaseTrustEnvConfigured() bool {
	return strings.TrimSpace(os.Getenv("HOMELAB_GUARD_RELEASE_TRUSTED_ROOT")) != "" ||
		strings.TrimSpace(os.Getenv("HOMELAB_GUARD_RELEASE_SIGNER_ISSUER")) != "" ||
		strings.TrimSpace(os.Getenv("HOMELAB_GUARD_RELEASE_SIGNER_SAN_REGEXP")) != ""
}

// configuredGuardReleaseDir returns the configured signed Guard release
// directory and whether signed verification is required.
//
// Signed verification is always required in hosted delivery, whenever Sigstore
// trust overrides are set, whenever this process has already observed a signed
// release (so deleting or replacing the manifest at runtime still fails
// closed), or whenever HOMELAB_GUARD_RELEASE_DIR names a missing, unreadable,
// or non-empty directory. Only a self-hosted process without trust overrides or
// a prior signed release, and with an unset HOMELAB_GUARD_RELEASE_DIR or an
// existing empty placeholder directory (an unsigned local image build), runs
// unsigned.
func configuredGuardReleaseDir() (string, bool) {
	dir := strings.TrimSpace(os.Getenv(guardReleaseDirEnv))
	if !servesOwnGuardBinary() {
		if dir != "" {
			signedGuardReleaseObserved.Store(true)
		}
		return dir, true
	}
	if dir == "" {
		if signedGuardReleaseObserved.Load() || guardReleaseTrustEnvConfigured() || guardrelease.LatestObservedPolicy() != nil {
			return "", true
		}
		return "", false
	}
	entries, err := os.ReadDir(dir) // #nosec G703 -- dir is the operator-set HOMELAB_GUARD_RELEASE_DIR
	if err != nil {
		return dir, true
	}
	if len(entries) > 0 {
		signedGuardReleaseObserved.Store(true)
		return dir, true
	}
	if signedGuardReleaseObserved.Load() || guardReleaseTrustEnvConfigured() || guardrelease.LatestObservedPolicy() != nil {
		return dir, true
	}
	return "", false
}

func signedGuardBinaryName(goos, goarch string) string {
	return fmt.Sprintf("homelab-%s-%s", goos, goarch)
}

// signedGuardReleaseVersion returns the version of the verified release manifest.
func signedGuardReleaseVersion(dir string) string {
	served, _, err := currentGuardManifest(dir)
	if err != nil {
		return ""
	}
	return served.manifest.Version
}

func readBoundedFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 G703 -- every caller passes either a fixed file name below an operator-set environment directory (HOMELAB_GUARD_RELEASE_DIR, the release refresh directory) or a file path taken directly from an operator-set environment variable (the artifact-index path and digest-file variables in workers_artifact_admission.go); the only request-derived element is the platform in <guard>-<os>-<arch>.sigstore.json, and agentReleaseEvidence admits only os==linux and an arch normalizeAgentBinaryArch maps to amd64, arm64 or arm
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s is not a bounded regular file", filepath.Base(path))
	}
	return io.ReadAll(io.LimitReader(file, limit+1))
}

// agentReleaseEvidence serves the signed release manifest and the Sigstore
// bundles of the binary next to it, so the Guard's privileged executor can
// authenticate the artifact instead of trusting a checksum served beside it. A
// control plane without a signed release answers 404; a Guard then refuses to
// update unless its host was explicitly configured to admit unsigned builds.
func (h workerRouteHandlers) agentReleaseEvidence(e *httpx.Event) error {
	requestedOS := strings.ToLower(strings.TrimSpace(e.Request.PathValue("os")))
	requestedArch := normalizeAgentBinaryArch(e.Request.PathValue("arch"))
	if requestedOS != managedRuntimeOSLinux || requestedArch == "" {
		return httpx.BadRequest(e, "Unsupported agent platform", nil)
	}
	rawToken := workerRequestCredential(e.Request)
	if rawToken == "" {
		return httpx.Unauthorized(e, "A valid agent download capability is required")
	}
	now := time.Now().UTC()
	authorization, authorized, err := h.authorizeAgentBinary(e, rawToken, now)
	if err != nil || !authorized {
		return err
	}
	dir, signedRequired := configuredGuardReleaseDir()
	if !signedRequired {
		return httpx.NotFound(e, "This control plane publishes no signed Guard release")
	}
	unavailable := func(reason string, err error) error {
		logger.Get().Error("guard_release_evidence_unavailable", "reason", reason, "error", fmt.Sprint(err))
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The signed Guard release is temporarily unavailable", nil)
	}
	if dir == "" {
		return unavailable("release_dir", errors.New("signed Guard release directory is unavailable"))
	}
	served, reason, err := currentGuardManifest(dir)
	if err != nil {
		return unavailable(reason, err)
	}
	verifier, manifest, err := verifyServedGuardManifest(served, now)
	if err != nil {
		return unavailable("manifest_unverified", err)
	}
	manifestRaw, manifestSig := served.raw, served.sig
	entry, found := manifest.Artifact(requestedOS, requestedArch)
	if !found {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The deployed control plane does not publish a signed binary for the requested architecture", nil)
	}
	if denial := manifest.Admit(manifest.Version, entry.SHA256); denial != nil {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The signed artifact policy refuses this release", nil)
	}
	artifactSig, err := readBoundedFile(filepath.Join(dir, signedGuardBinaryName(requestedOS, requestedArch)+".sigstore.json"), guardrelease.MaxBundleBytes)
	if err != nil {
		return unavailable("artifact_bundle", err)
	}
	// Verify the exact served artifact offline against the locked trusted root:
	// self-hosted reads its local release file; hosted checks the immutable R2
	// delivery index digest/size without keeping or fetching binaries on Render.
	if servesOwnGuardBinary() {
		artifact, err := selfHostedAgentBinaryArtifact(requestedOS, requestedArch)
		if err != nil {
			return unavailable("artifact", err)
		}
		evidence, verifyErr := verifySignedGuardArtifactFile(verifier, manifest, dir, requestedOS, requestedArch, artifact.path, artifactSig)
		if verifyErr != nil {
			forgetSelfHostedAgentBinaryArtifact(artifact.path)
			if isGuardReleasePolicyDenial(verifyErr) {
				return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The signed artifact policy refuses this release", nil)
			}
			return unavailable("artifact_signature", verifyErr)
		}
		if evidence.SHA256 != artifact.sha256 || evidence.Size != artifact.size {
			forgetSelfHostedAgentBinaryArtifact(artifact.path)
			return unavailable("manifest_artifact_mismatch", fmt.Errorf("manifest %s, file %s", entry.SHA256, artifact.sha256))
		}
	} else {
		index, _, err := loadArtifactDeliveryIndex()
		if err != nil {
			return unavailable("artifact_index", err)
		}
		artifact, indexed := index.artifact("guard_binary", requestedOS, requestedArch)
		if !indexed {
			return unavailable("manifest_artifact_mismatch", fmt.Errorf("the artifact index has no %s/%s Guard binary", requestedOS, requestedArch))
		}
		if _, verifyErr := verifySignedGuardArtifactDigest(verifier, manifest, dir, requestedOS, requestedArch, artifact.SHA256, artifact.Size, artifactSig); verifyErr != nil {
			if isGuardReleasePolicyDenial(verifyErr) {
				return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The signed artifact policy refuses this release", nil)
			}
			return unavailable("artifact_signature", verifyErr)
		}
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	payload := map[string]any{
		"version":         manifest.Version,
		"sha256":          entry.SHA256,
		"manifest":        base64.StdEncoding.EncodeToString(manifestRaw),
		"manifest_bundle": json.RawMessage(manifestSig),
		"artifact_bundle": json.RawMessage(artifactSig),
	}
	if manifest.StackKits != nil && manifest.StackKits.Candidate != nil {
		auth := authorization.runtime
		// The request proved the host key, so generation 0 (a key-bound Guard
		// that was never rotated) is admitted; unreadable credential state is not
		// (kombify-StackKits-4czp).
		generation := int64(-1)
		if auth != nil {
			generation = knownCredentialGeneration(*auth)
		}
		if auth == nil || auth.Worker == nil || auth.IdentityBinding != controlplane.IdentityBindingHostKey || generation < 0 {
			return unavailable("candidate_worker_authority", fmt.Errorf("candidate requires an enrolled host-key worker"))
		}
		resolver, configured, err := jobs.StageCandidateForStack(e.Request.Context(), auth.TenantID, auth.StackID)
		if err != nil || !configured {
			return unavailable("candidate_stage_assignment", err)
		}
		intent, err := resolver.InstallIntent()
		if err != nil || intent.Arch != requestedArch {
			return unavailable("candidate_runtime_identity", err)
		}
		servedIntent, err := manifest.CandidateIntent(requestedArch, intent.BundleSHA256)
		if err != nil || servedIntent != intent {
			return unavailable("candidate_manifest_identity", err)
		}
		digest, err := guardbinding.DigestOf(intent)
		if err != nil {
			return unavailable("candidate_intent", err)
		}
		now := time.Now().UTC()
		expiry := now.Add(5 * time.Minute)
		if authorization.resetAt.Before(expiry) {
			expiry = authorization.resetAt
		}
		binding := &guardbinding.Binding{CommandID: "runtime-install-" + uuid.NewString(), TenantID: auth.TenantID, WorkerID: auth.RuntimeAgentID, ServerID: auth.ServerID, Operation: guardbinding.RuntimeInstallOperation, PayloadDigest: digest, WorkerGeneration: generation, CurrentGeneration: generation, AuthorityExpiresAt: expiry, ContractVersion: guardbinding.ContractVersion}
		signer, err := h.bindingSignerFor(e.Request.Context(), auth.TenantID, auth.RuntimeAgentID)
		if err != nil || signer == nil {
			return unavailable("candidate_signer", err)
		}
		if err = signer.Sign(binding); err != nil {
			return unavailable("candidate_binding", err)
		}
		payload["candidate_intent"], payload["candidate_admission"] = intent, binding
	}
	return httpx.Success(e, http.StatusOK, payload)
}

// guardArtifactVersion is the release version of the binary being served.
func guardArtifactVersion() string {
	dir, signedRequired := configuredGuardReleaseDir()
	if signedRequired {
		if dir == "" {
			return ""
		}
		return signedGuardReleaseVersion(dir)
	}
	return announcedVersion()
}

// verifyServedGuardManifest cryptographically verifies the served manifest and
// its Sigstore bundle against the locked trusted root and pinned signer
// identity at now, enforcing freshness in the same guardrelease call.
func verifyServedGuardManifest(served *guardManifestVersion, now time.Time) (guardManifestVerifier, *guardrelease.Manifest, error) {
	if served == nil {
		return nil, nil, errors.New("signed Guard release manifest is unavailable")
	}
	verifier, err := guardManifestVerifierFactory(func() time.Time { return now })
	if err != nil {
		return nil, nil, err
	}
	manifest, err := verifier.VerifyManifest(served.raw, served.sig)
	if err != nil {
		return nil, nil, err
	}
	return verifier, manifest, nil
}

// verifySignedGuardArtifactDigest verifies one platform artifact's Sigstore
// bundle against an exact digest/size and verified manifest without reading or
// fetching binary bytes locally.
func verifySignedGuardArtifactDigest(verifier guardManifestVerifier, manifest *guardrelease.Manifest, dir, goos, goarch, sha256Hex string, size int64, artifactSig []byte) (guardrelease.Evidence, error) {
	if artifactSig == nil {
		var err error
		artifactSig, err = readBoundedFile(filepath.Join(dir, signedGuardBinaryName(goos, goarch)+".sigstore.json"), guardrelease.MaxBundleBytes)
		if err != nil {
			return guardrelease.Evidence{}, err
		}
	}
	return verifier.VerifyArtifactDigest(manifest, goos, goarch, sha256Hex, size, artifactSig, "")
}

// verifySignedGuardArtifactFile verifies one local self-hosted Guard binary
// file and its Sigstore bundle against a verified manifest and the locked
// trusted root.
func verifySignedGuardArtifactFile(verifier guardManifestVerifier, manifest *guardrelease.Manifest, dir, goos, goarch, artifactPath string, artifactSig []byte) (guardrelease.Evidence, error) {
	if artifactSig == nil {
		var err error
		artifactSig, err = readBoundedFile(filepath.Join(dir, signedGuardBinaryName(goos, goarch)+".sigstore.json"), guardrelease.MaxBundleBytes)
		if err != nil {
			return guardrelease.Evidence{}, err
		}
	}
	return verifier.VerifyArtifact(manifest, goos, goarch, artifactPath, artifactSig, "")
}

func isGuardReleasePolicyDenial(err error) bool {
	var denial *guardrelease.Denial
	if !errors.As(err, &denial) {
		return false
	}
	return denial.Code == guardrelease.CodeRevoked || denial.Code == guardrelease.CodeBelowMinimum
}
