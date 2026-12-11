// Command guard-release-tool is the build-time helper of the Guard release
// workflow. It is not shipped.
//
//	guard-release-tool tree-digest <dir>          digest of a StackKits runtime tree
//	guard-release-tool archive-digest <file.tgz>  the same digest of a bundle archive
//	guard-release-tool verify <dir>               verify the release in <dir> the way a Guard does
//	guard-release-tool r2-mirror <dir>            copy the indexed delivery files to private R2
//	guard-release-tool r2-mirror-installer <file> copy a release source's Linux install.sh to private R2
//	guard-release-tool r2-mirror-windows-installer <file> copy a release source's install.ps1 to private R2
//
// The digests are the lowercase hex values pkg/guardrelease.TreeDigest defines.
// verify reads release-manifest.json, release-manifest.sigstore.json and, for
// every artifact the manifest lists, homelab-<os>-<arch> with its
// .sigstore.json bundle, and applies the pinned signer identity, the pinned
// Sigstore trusted root and the manifest policy. A release that would be refused
// by a Guard is refused before it is published.
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/guardrelease"
	"github.com/kombifyio/homelab/pkg/servermaintenance"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Fprintln(os.Stderr, "usage: guard-release-tool tree-digest <dir> | archive-digest <file.tar.gz> | verify <dir> [--expected-source <40-character SHA>] [--require-runtime-bundles] [--require-current-policy | --refresh-published] | r2-mirror <dir> | r2-mirror-installer <install.sh> [--require-pinned] | r2-mirror-windows-installer <install.ps1> [--require-pinned]")
		os.Exit(64)
	}
	output, err := run(os.Args[1], os.Args[2], os.Args[3:]...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "guard-release-tool:", err)
		os.Exit(1)
	}
	if output != "" {
		fmt.Println(output)
	}
}

func run(command, arg string, extra ...string) (string, error) {
	if len(extra) != 0 && command != "verify" && command != "artifact-index" && command != "r2-mirror-installer" && command != "r2-mirror-windows-installer" {
		return "", fmt.Errorf("%s takes one path", command)
	}
	switch command {
	case "validate-host-window":
		return servermaintenance.ReleaseWindowMinimum(arg, time.Now().UTC())
	case "validate-window":
		return "", validateSupportedWindowFile(arg)
	case "verify-seed":
		return "", verifySeedManifest(arg)
	case "artifact-index":
		expectedSource := ""
		if len(extra) != 0 {
			if len(extra) != 2 || extra[0] != "--expected-source" || !sourceCommitPattern.MatchString(extra[1]) {
				return "", errInvalidExpectedSource
			}
			expectedSource = extra[1]
		}
		if err := verifyRelease(arg, expectedSource, true, false, false); err != nil {
			return "", err
		}
		return releaseArtifactIndex(arg)
	case "r2-mirror":
		return mirrorReleaseToR2(arg)
	case "r2-mirror-installer":
		if len(extra) > 1 || (len(extra) == 1 && extra[0] != "--require-pinned") {
			return "", errors.New("r2-mirror-installer takes one path and optionally --require-pinned")
		}
		return mirrorInstallerToR2(arg, len(extra) == 1)
	case "r2-mirror-windows-installer":
		if len(extra) > 1 || (len(extra) == 1 && extra[0] != "--require-pinned") {
			return "", errors.New("r2-mirror-windows-installer takes one path and optionally --require-pinned")
		}
		return mirrorWindowsInstallerToR2(arg, len(extra) == 1)
	case "tree-digest":
		return guardrelease.TreeDigest(arg)
	case "archive-digest":
		file, err := os.Open(arg) // #nosec G304 G703 -- arg is the CLI argument of the archive-digest command run by the release tool; no request input
		if err != nil {
			return "", err
		}
		defer func() { _ = file.Close() }()
		return guardrelease.BundleTreeDigest(file)
	case "verify":
		expectedSource := ""
		requireRuntime := false
		refreshPublished := false
		requireCurrentPolicy := false
		for len(extra) != 0 {
			switch extra[0] {
			case "--expected-source":
				if expectedSource != "" || len(extra) < 2 || !sourceCommitPattern.MatchString(extra[1]) {
					return "", errInvalidExpectedSource
				}
				expectedSource = extra[1]
				extra = extra[2:]
			case "--require-runtime-bundles":
				if requireRuntime {
					return "", errors.New("runtime bundle requirement is duplicated")
				}
				requireRuntime = true
				extra = extra[1:]
			case "--refresh-published":
				if refreshPublished {
					return "", errors.New("published refresh is duplicated")
				}
				refreshPublished = true
				extra = extra[1:]
			case "--require-current-policy":
				if requireCurrentPolicy {
					return "", errors.New("current policy requirement is duplicated")
				}
				requireCurrentPolicy = true
				extra = extra[1:]
			default:
				return "", errInvalidExpectedSource
			}
		}
		if refreshPublished && requireCurrentPolicy {
			return "", errors.New("current-time policy verification cannot use the publication-refresh clock")
		}
		return "", verifyRelease(arg, expectedSource, requireRuntime, refreshPublished, requireCurrentPolicy)
	}
	return "", fmt.Errorf("unknown command %q", command)
}

// verifySeedManifest authenticates the immutable publication seed at its
// signed issuance time. Current policy is separately checked by verifyRelease;
// this clock never grants an old/revoked artifact admission.
func verifySeedManifest(dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, "release-manifest-seed.json")) // #nosec G703 -- fixed file name below the operator-supplied release directory (CLI argument of the CI release tool)
	if err != nil {
		return err
	}
	seed, err := guardrelease.ParseManifest(raw)
	if err != nil {
		return err
	}
	bundle, err := os.ReadFile(filepath.Join(dir, "release-manifest-seed.sigstore.json")) // #nosec G703 -- fixed file name below the operator-supplied release directory (CLI argument of the CI release tool)
	if err != nil {
		return err
	}
	options := guardrelease.Options{Now: func() time.Time { return seed.IssuedAt }}
	if seed.BuildProvenance != nil {
		identity := guardrelease.DefaultIdentity
		identity.Extensions.SourceRepositoryDigest = seed.BuildProvenance.ExecutorSHA
		options.Identity = identity
	}
	verifier, err := guardrelease.NewVerifier(options)
	if err != nil {
		return err
	}
	_, err = verifier.VerifyManifest(raw, bundle)
	return err
}

// releaseArtifactIndex runs only after full signature and runtime-tree
// verification. Outer archive digests are transport identities absent from the
// signed manifest, so derive them from the exact verified files.
func releaseArtifactIndex(dir string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "release-manifest.json")) // #nosec G703 -- fixed file name below the operator-supplied release directory (CLI argument of the CI release tool)
	if err != nil {
		return "", err
	}
	manifest, err := guardrelease.ParseManifest(raw)
	if err != nil {
		return "", err
	}
	if manifest.StackKits == nil {
		return "", errors.New("signed runtime identity is missing")
	}
	type entry struct {
		Kind     string `json:"kind"`
		OS       string `json:"os"`
		Arch     string `json:"arch"`
		SHA256   string `json:"sha256"`
		Size     int64  `json:"size"`
		Filename string `json:"filename"`
	}
	index := struct {
		Schema         string  `json:"schema"`
		ReleaseVersion string  `json:"release_version"`
		ManifestSHA256 string  `json:"manifest_sha256"`
		Artifacts      []entry `json:"artifacts"`
	}{Schema: "homelab.artifact-index/v1", ReleaseVersion: manifest.Version,
		ManifestSHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	for _, arch := range []string{"amd64", "arm64"} {
		binary, ok := manifest.Artifact("linux", arch)
		if !ok {
			return "", fmt.Errorf("signed binary for linux/%s is missing", arch)
		}
		index.Artifacts = append(index.Artifacts, entry{Kind: "guard_binary", OS: "linux", Arch: arch,
			SHA256: binary.SHA256, Size: binary.Size, Filename: "homelab-linux-" + arch})
		name := "stackkit-runtime-linux-" + arch + ".tar.gz"
		file, err := os.Open(filepath.Join(dir, name)) // #nosec G703 -- fixed file name below the operator-supplied release directory (CLI argument of the CI release tool)
		if err != nil {
			return "", err
		}
		info, err := file.Stat()
		if err != nil {
			_ = file.Close()
			return "", err
		}
		hash := sha256.New()
		_, err = io.Copy(hash, file)
		_ = file.Close()
		if err != nil {
			return "", err
		}
		index.Artifacts = append(index.Artifacts, entry{Kind: "stackkit_runtime", OS: "linux", Arch: arch,
			SHA256: fmt.Sprintf("%x", hash.Sum(nil)), Size: info.Size(), Filename: name})
	}
	encoded, err := json.MarshalIndent(index, "", "  ")
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

var sourceCommitPattern = regexp.MustCompile(`^[a-f0-9]{40}$`)
var errInvalidExpectedSource = errors.New("verify accepts only --expected-source followed by a full lowercase 40-character source SHA")

func artifactVerificationOptions(expectedSource string) (guardrelease.Options, error) {
	if expectedSource == "" {
		return guardrelease.Options{}, nil
	}
	if !sourceCommitPattern.MatchString(expectedSource) {
		return guardrelease.Options{}, errInvalidExpectedSource
	}
	identity := guardrelease.DefaultIdentity
	identity.Extensions.SourceRepositoryDigest = expectedSource
	return guardrelease.Options{Identity: identity}, nil
}

// publishedRefreshOptions is only a build-time recovery of an immutable
// publication's identity. Its clock selects the signed issuance window, but
// does not authenticate this pre-parse: VerifyManifest and VerifyArtifact still
// verify every signature afterwards. The new manifest is verified normally.
func publishedRefreshOptions(raw, policyRaw []byte, now time.Time) (guardrelease.Options, error) {
	manifest, err := admitCurrentReleasePolicy(raw, policyRaw)
	if err != nil {
		return guardrelease.Options{}, err
	}
	if manifest.IssuedAt.After(now) {
		return guardrelease.Options{}, errors.New("a future-issued publication cannot be refreshed")
	}
	return guardrelease.Options{Now: func() time.Time { return manifest.IssuedAt }}, nil
}

// Reusing existing assets still applies today's policy and normal freshness.
// It never selects the issuance clock used only to publish a refreshed manifest.
func currentPolicyVerificationOptions(raw, policyRaw []byte, now time.Time) (guardrelease.Options, error) {
	manifest, err := admitCurrentReleasePolicy(raw, policyRaw)
	if err != nil {
		return guardrelease.Options{}, err
	}
	if err := manifest.Fresh(now); err != nil {
		return guardrelease.Options{}, err
	}
	return guardrelease.Options{}, nil
}

func admitCurrentReleasePolicy(raw, policyRaw []byte) (*guardrelease.Manifest, error) {
	manifest, err := guardrelease.ParseManifest(raw)
	if err != nil {
		return nil, err
	}
	var policy struct {
		MinimumAdmittedVersion string   `json:"minimumAdmittedVersion"`
		RevokedVersions        []string `json:"revokedVersions"`
		RevokedDigests         []string `json:"revokedDigests"`
	}
	decoder := json.NewDecoder(bytes.NewReader(policyRaw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("the current release policy has trailing data")
	}
	current := *manifest
	current.MinimumAdmittedVersion = policy.MinimumAdmittedVersion
	current.RevokedVersions = policy.RevokedVersions
	current.RevokedDigests = policy.RevokedDigests
	currentRaw, err := json.Marshal(current)
	if err != nil {
		return nil, err
	}
	if _, err := guardrelease.ParseManifest(currentRaw); err != nil {
		return nil, fmt.Errorf("current release policy: %w", err)
	}
	for _, artifact := range manifest.Artifacts {
		if denial := current.Admit(manifest.Version, artifact.SHA256); denial != nil {
			return nil, denial
		}
	}
	return manifest, nil
}

func verifyRelease(dir, expectedSource string, requireRuntime, refreshPublished, requireCurrentPolicy bool) error {
	artifactOptions, err := artifactVerificationOptions(expectedSource)
	if err != nil {
		return err
	}
	read := func(name string) ([]byte, error) { return os.ReadFile(filepath.Join(dir, name)) } // #nosec G304 G703 -- dir is the CLI release directory; names are fixed literals or homelab-<os>-<arch> from the release manifest, read only after the manifest signature was verified
	raw, err := read("release-manifest.json")
	if err != nil {
		return err
	}
	options := guardrelease.Options{}
	if refreshPublished || requireCurrentPolicy {
		support, err := readSupportedWindowPolicy(os.Getenv("GUARD_RELEASE_SUPPORT_POLICY"))
		if err != nil {
			return fmt.Errorf("publication support-window configuration: %w", err)
		}
		baseline, err := verifiedSupportWindowBaseline(support, time.Now().UTC())
		if err != nil {
			return err
		}
		if err := (&guardrelease.Manifest{MinimumAdmittedVersion: support.MinimumAdmittedVersion}).ValidateSupportedWindow(support.Releases, time.Now().UTC(), baseline); err != nil {
			return err
		}
		retained, err := guardrelease.ParseManifest(raw)
		if err != nil {
			return err
		}
		if err := retained.ValidateSupportedWindow(support.Releases, time.Now().UTC(), baseline); err != nil {
			return fmt.Errorf("retained release manifest: %w", err)
		}
		policyRaw, err := os.ReadFile("guard-release-policy.json")
		if err != nil {
			return err
		}
		if requireCurrentPolicy {
			options, err = currentPolicyVerificationOptions(raw, policyRaw, time.Now().UTC())
		} else {
			options, err = publishedRefreshOptions(raw, policyRaw, time.Now().UTC())
		}
		if err != nil {
			return err
		}
	}
	verifier, err := guardrelease.NewVerifier(options)
	if err != nil {
		return err
	}
	bundle, err := read("release-manifest.sigstore.json")
	if err != nil {
		return err
	}
	manifest, err := verifier.VerifyManifest(raw, bundle)
	if err != nil {
		return fmt.Errorf("release manifest: %w", err)
	}
	artifactSource := expectedSource
	if manifest.BuildProvenance != nil {
		artifactSource, err = verifyBuildProvenance(dir, manifest, raw, bundle, expectedSource)
		if err != nil {
			return err
		}
		artifactOptions, err = artifactVerificationOptions(artifactSource)
		if err != nil {
			return err
		}
	}
	// The immutable binary certificates name the actual authenticated executor;
	// a historical source additionally requires its signed source-to-bytes proof.
	artifactVerifier := verifier
	if artifactSource != "" {
		artifactOptions.Now = options.Now
		artifactVerifier, err = guardrelease.NewVerifier(artifactOptions)
		if err != nil {
			return err
		}
	}
	for _, artifact := range manifest.Artifacts {
		name := fmt.Sprintf("homelab-%s-%s", artifact.OS, artifact.Arch)
		artifactBundle, err := read(name + ".sigstore.json")
		if err != nil {
			return err
		}
		if _, err := artifactVerifier.VerifyArtifact(manifest, artifact.OS, artifact.Arch, filepath.Join(dir, name), artifactBundle, ""); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		fmt.Fprintf(os.Stderr, "verified %s %s\n", name, manifest.Version)
	}
	// Historical releases did not publish runtime archives. Keep their binary
	// verification compatible, but never accept a partial pair or ignore a
	// present archive. New publications require both paired payloads.
	present := 0
	for _, arch := range []string{"amd64", "arm64"} {
		name := fmt.Sprintf("stackkit-runtime-linux-%s.tar.gz", arch)
		file, err := os.Open(filepath.Join(dir, name)) // #nosec G304 G703 -- name is the fixed stackkit-runtime-linux-<amd64|arm64>.tar.gz below the CLI release directory
		if errors.Is(err, os.ErrNotExist) && !requireRuntime {
			continue
		}
		if err != nil {
			return err
		}
		present++
		if manifest.StackKits == nil {
			_ = file.Close()
			return errors.New("the release has no signed StackKits runtime")
		}
		runtime, ok := manifest.StackKits.ForArch(arch)
		if !ok {
			_ = file.Close()
			return fmt.Errorf("the release has no signed runtime for %s", arch)
		}
		err = guardrelease.VerifyRuntimeBundle(runtime, file)
		_ = file.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		fmt.Fprintf(os.Stderr, "verified %s %s\n", name, manifest.StackKits.Version)
	}
	if present == 1 {
		return errors.New("the release holds only part of its runtime archive pair")
	}
	return nil
}

// A refreshed manifest cannot rewrite the immutable build statement. Verify
// the publication seed at its signed issuance time and pin its certificate to
// the actual executor before trusting SourceSHA or any subject digest.
func verifyBuildProvenance(dir string, manifest *guardrelease.Manifest, raw, signature []byte, expectedSource string) (string, error) {
	build := manifest.BuildProvenance
	if err := build.Validate(); err != nil {
		return "", err
	}
	if expectedSource != "" && build.SourceSHA != expectedSource {
		return "", errors.New("signed build source differs from the expected release")
	}
	seedRaw, err := os.ReadFile(filepath.Join(dir, "release-manifest-seed.json")) // #nosec G703 -- fixed file name below the operator-supplied release directory (CLI argument of the CI release tool)
	if errors.Is(err, os.ErrNotExist) {
		seedRaw = raw
	} else if err != nil {
		return "", err
	} else {
		signature, err = os.ReadFile(filepath.Join(dir, "release-manifest-seed.sigstore.json")) // #nosec G703 -- fixed file name below the operator-supplied release directory (CLI argument of the CI release tool)
		if err != nil {
			return "", err
		}
	}
	seed, err := guardrelease.ParseManifest(seedRaw)
	if err != nil {
		return "", err
	}
	if !reflect.DeepEqual(seed.BuildProvenance, build) || seed.Version != manifest.Version || !reflect.DeepEqual(seed.Artifacts, manifest.Artifacts) || !reflect.DeepEqual(seed.StackKits, manifest.StackKits) {
		return "", errors.New("current manifest differs from immutable build subjects")
	}
	options, err := artifactVerificationOptions(build.ExecutorSHA)
	if err != nil {
		return "", err
	}
	options.Now = func() time.Time { return seed.IssuedAt }
	verifier, err := guardrelease.NewVerifier(options)
	if err != nil {
		return "", err
	}
	verified, err := verifier.VerifyManifest(seedRaw, signature)
	if err != nil {
		return "", fmt.Errorf("native build seed signature: %w", err)
	}
	if !reflect.DeepEqual(verified.BuildProvenance, build) {
		return "", errors.New("native build statement changed")
	}
	for name, subject := range build.Subjects {
		got, size, err := fileDigest(filepath.Join(dir, name))
		if err != nil {
			return "", err
		}
		if got != subject.SHA256 || size != subject.Size {
			return "", fmt.Errorf("native build subject %s differs", name)
		}
	}
	return build.ExecutorSHA, nil
}

// Build-time metadata stays off the signed wire contract parsed by older Guards.
type supportedWindowPolicy struct {
	MinimumAdmittedVersion   string                          `json:"minimumAdmittedVersion"`
	Releases                 []guardrelease.PublishedRelease `json:"releases"`
	RetainedReleaseTag       string                          `json:"retainedReleaseTag,omitempty"`
	RetainedReleaseDirectory string                          `json:"retainedReleaseDirectory,omitempty"`
}

func verifiedSupportWindowBaseline(policy *supportedWindowPolicy, now time.Time) (*guardrelease.Manifest, error) {
	if policy.RetainedReleaseTag == "" && policy.RetainedReleaseDirectory == "" {
		return nil, nil
	}
	if policy.RetainedReleaseTag == "" || policy.RetainedReleaseDirectory == "" {
		return nil, errors.New("retained support-window release requires its tag and directory")
	}
	var latest *guardrelease.PublishedRelease
	for _, release := range policy.Releases {
		if release.Draft || !release.HasManifestAssets || !strings.HasPrefix(release.Tag, "guard-v") {
			continue
		}
		if _, valid := guardrelease.CompareVersions(strings.TrimPrefix(release.Tag, "guard-v"), "0.0.0"); !valid || release.PublishedAt.IsZero() || release.PublishedAt.After(now) {
			continue
		}
		if latest == nil || release.PublishedAt.After(latest.PublishedAt) || (release.PublishedAt.Equal(latest.PublishedAt) && release.Tag > latest.Tag) {
			candidate := release
			latest = &candidate
		}
	}
	if latest == nil || latest.Tag != policy.RetainedReleaseTag {
		return nil, errors.New("retained support-window release is not the newest published release with manifest assets")
	}
	raw, err := os.ReadFile(filepath.Join(policy.RetainedReleaseDirectory, "release-manifest.json"))
	if err != nil {
		return nil, err
	}
	parsed, err := guardrelease.ParseManifest(raw)
	if err != nil {
		return nil, err
	}
	if parsed.IssuedAt.After(now) {
		return nil, errors.New("retained support-window manifest is future-issued")
	}
	bundle, err := os.ReadFile(filepath.Join(policy.RetainedReleaseDirectory, "release-manifest.sigstore.json"))
	if err != nil {
		return nil, err
	}
	// Historical policy evidence uses its signed issuance clock; new publications
	// and installed Guards still require their normal wall-clock freshness.
	verifier, err := guardrelease.NewVerifier(guardrelease.Options{Now: func() time.Time { return parsed.IssuedAt }})
	if err != nil {
		return nil, err
	}
	verified, err := verifier.VerifyManifest(raw, bundle)
	if err != nil {
		return nil, fmt.Errorf("retained support-window signature: %w", err)
	}
	if "guard-v"+verified.Version != policy.RetainedReleaseTag {
		return nil, errors.New("retained support-window manifest differs from its release tag")
	}
	return verified, nil
}

func readSupportedWindowPolicy(path string) (*supportedWindowPolicy, error) {
	if path == "" {
		return nil, errors.New("GUARD_RELEASE_SUPPORT_POLICY must name complete publication metadata")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var policy supportedWindowPolicy
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&policy); err != nil {
		return nil, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("support policy has trailing data")
	}
	return &policy, nil
}

func validateSupportedWindowFile(path string) error {
	policy, err := readSupportedWindowPolicy(path)
	if err != nil {
		return err
	}
	baseline, err := verifiedSupportWindowBaseline(policy, time.Now().UTC())
	if err != nil {
		return err
	}
	return (&guardrelease.Manifest{MinimumAdmittedVersion: policy.MinimumAdmittedVersion}).ValidateSupportedWindow(policy.Releases, time.Now().UTC(), baseline)
}
