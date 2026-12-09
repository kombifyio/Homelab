package routes

import (
	"encoding/base64"
	"encoding/json"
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

// guardReleaseDir returns the configured signed release directory, or "" when
// none is configured or it holds no manifest. The runtime image always sets the
// variable; an image built without a signed release has an empty directory and
// publishes none.
func guardReleaseDir() string {
	dir := strings.TrimSpace(os.Getenv(guardReleaseDirEnv))
	if dir == "" {
		return ""
	}
	info, err := os.Stat(filepath.Join(dir, guardReleaseManifestFile)) // #nosec G703 -- dir is the operator-set HOMELAB_GUARD_RELEASE_DIR and the file name is the constant release-manifest.json
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return dir
}

func signedGuardBinaryName(goos, goarch string) string {
	return fmt.Sprintf("homelab-%s-%s", goos, goarch)
}

// signedGuardReleaseVersion reads the version of the release directory's manifest.
func signedGuardReleaseVersion(dir string) string {
	raw, err := readBoundedFile(filepath.Join(dir, guardReleaseManifestFile), guardrelease.MaxManifestBytes)
	if err != nil {
		return ""
	}
	manifest, err := guardrelease.ParseManifest(raw)
	if err != nil {
		return ""
	}
	return manifest.Version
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
	authorization, authorized, err := h.authorizeAgentBinary(e, rawToken, time.Now().UTC())
	if err != nil || !authorized {
		return err
	}
	dir := guardReleaseDir()
	if dir == "" {
		return httpx.NotFound(e, "This control plane publishes no signed Guard release")
	}
	unavailable := func(reason string, err error) error {
		logger.Get().Error("guard_release_evidence_unavailable", "reason", reason, "error", fmt.Sprint(err))
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The signed Guard release is temporarily unavailable", nil)
	}
	served, reason, err := currentGuardManifest(dir)
	if err != nil {
		return unavailable(reason, err)
	}
	manifestRaw, manifestSig, manifest := served.raw, served.sig, served.manifest
	if err := manifest.Fresh(time.Now().UTC()); err != nil {
		return unavailable("manifest_stale", err)
	}
	entry, found := manifest.Artifact(requestedOS, requestedArch)
	if !found {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The deployed control plane does not publish a signed binary for the requested architecture", nil)
	}
	artifactSig, err := readBoundedFile(filepath.Join(dir, signedGuardBinaryName(requestedOS, requestedArch)+".sigstore.json"), guardrelease.MaxBundleBytes)
	if err != nil {
		return unavailable("artifact_bundle", err)
	}
	// The bytes this control plane hands out: the R2 index names them, or a
	// self-hosted installation serves its release file itself.
	var servedSHA256 string
	var servedSize int64
	if servesOwnGuardBinary() {
		artifact, err := selfHostedAgentBinaryArtifact(requestedOS, requestedArch)
		if err != nil {
			return unavailable("artifact", err)
		}
		servedSHA256, servedSize = artifact.sha256, artifact.size
	} else {
		index, _, err := loadArtifactDeliveryIndex()
		if err != nil {
			return unavailable("artifact_index", err)
		}
		artifact, indexed := index.artifact("guard_binary", requestedOS, requestedArch)
		if !indexed {
			return unavailable("manifest_artifact_mismatch", fmt.Errorf("the artifact index has no %s/%s Guard binary", requestedOS, requestedArch))
		}
		servedSHA256, servedSize = artifact.SHA256, artifact.Size
	}
	if servedSHA256 != entry.SHA256 || servedSize != entry.Size {
		// The manifest names other bytes than the ones this control plane serves.
		// The Guard would refuse them; do not send evidence that cannot match.
		return unavailable("manifest_artifact_mismatch", fmt.Errorf("manifest %s, file %s", entry.SHA256, servedSHA256))
	}
	if !json.Valid(manifestSig) || !json.Valid(artifactSig) {
		return unavailable("bundle_invalid", fmt.Errorf("a signature bundle is not JSON"))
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
	if dir := guardReleaseDir(); dir != "" {
		return signedGuardReleaseVersion(dir)
	}
	return announcedVersion()
}
