package agent

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// abandonedRuntimeFileAge is longer than an install or download usually takes.
const abandonedRuntimeFileAge = 6 * time.Hour

const (
	maxStackKitRuntimeBundleBytes   int64 = 4 << 30
	stackKitRuntimeBundleDigestFile       = ".homelab-bundle-sha256"
	legacyTarRegularFileType              = byte(0) // NUL is the legacy regular-file type flag.
)

type StackKitRuntimeBootstrapConfig struct {
	URL, AgentToken, RuntimeAgentID, TenantID string
	HTTPClient                                *http.Client
	// StageDir is where a downloaded bundle is written before installation;
	// empty selects the system temp directory.
	StageDir string
	// Damaged says that a runtime is installed but broken, so an empty digest
	// is not taken for a server without one: the release its pin still names,
	// or StackKitRuntimeDamagedUnknown.
	Damaged string
}

// StackKitRuntimeDamagedHeader carries StackKitRuntimeBootstrapConfig.Damaged.
const StackKitRuntimeDamagedHeader = "X-Kombify-Damaged-Runtime"

// StackKitRuntimeDamagedUnknown is a damaged runtime whose release cannot be read.
const StackKitRuntimeDamagedUnknown = "unknown"

type StackKitRuntimeConvergenceResult struct {
	Version string
	SHA256  string
	// IndexSHA256, OS and Arch complete the installed release pin, which a
	// command must name while an update waits for approval.
	IndexSHA256 string
	OS          string
	Arch        string
	// UpdateAvailable is the published runtime Homelab withholds until the
	// owner approved the governed upgrade.
	UpdateAvailable *StackKitRuntimeUpdate
}

// EnsureRuntime converges an enrolled Agent to the bundle its authenticated
// Homelab control plane serves it: the node's approved StackKits release,
// which is the published one only once the owner approved it.
func (executor *StackKitExecutor) EnsureRuntime(ctx context.Context, cfg StackKitRuntimeBootstrapConfig) error {
	_, err := executor.EnsureRuntimeEvidence(ctx, cfg)
	return err
}

// InstalledRuntimeMatches reports whether the locally verified StackKits
// runtime matches every field of pin without contacting the control plane.
func (executor *StackKitExecutor) InstalledRuntimeMatches(_ context.Context, pin *agentpb.StackKitReleasePin) bool {
	if executor == nil || pin == nil {
		return false
	}
	installed, err := executor.ConfirmInstalledRuntime()
	if err != nil {
		return false
	}
	return strings.TrimSpace(pin.Version) != "" &&
		strings.TrimSpace(pin.Version) == installed.Version &&
		strings.TrimSpace(pin.PlatformOs) == installed.OS &&
		strings.TrimSpace(pin.PlatformArch) == installed.Arch &&
		strings.TrimSpace(pin.ArchiveSha256) == installed.SHA256 &&
		strings.TrimSpace(pin.ReleaseIndexSha256) == installed.IndexSHA256
}

// EnsureRuntimeEvidence returns the exact StackKits artifact identity that is
// installed after convergence, and the published release still withheld.
func (executor *StackKitExecutor) EnsureRuntimeEvidence(ctx context.Context, cfg StackKitRuntimeBootstrapConfig) (StackKitRuntimeConvergenceResult, error) {
	if executor == nil {
		return StackKitRuntimeConvergenceResult{}, fmt.Errorf("StackKits executor is required")
	}
	installed, _ := executor.InstalledRuntimeBundleDigest()
	if _, confirmErr := executor.ConfirmInstalledRuntime(); executor.RuntimePresent() && (confirmErr != nil || installed == "") {
		cfg.Damaged = executor.DamagedRuntimeRelease()
	}
	bundle, err := FetchStackKitRuntimeBundle(ctx, cfg, installed)
	if err != nil {
		return StackKitRuntimeConvergenceResult{}, err
	}
	if bundle.NotModified {
		return executor.ConfirmInstalledRuntime()
	}
	defer func() { _ = os.Remove(bundle.Path) }()
	return executor.InstallRuntimeBundle(bundle.Path, bundle.SHA256)
}

// StackKitRuntimeBundle is a downloaded, digest-checked StackKits runtime
// bundle waiting to be installed.
type StackKitRuntimeBundle struct {
	// NotModified is true when the control plane reports the installed bundle
	// as current; Path and SHA256 are empty then.
	NotModified bool
	Path        string
	SHA256      string
}

// stackKitReleaseDownloadAttempts bounds how often a gateway answer (502, 503,
// 504) to the release download is retried before the command fails.
const stackKitReleaseDownloadAttempts = 3

// stackKitReleaseDownloadRetryDelay is the base pause between those attempts;
// the n-th retry waits n times as long.
var stackKitReleaseDownloadRetryDelay = 2 * time.Second

func stackKitReleaseGatewayStatus(status int) bool {
	return status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
}

// FetchStackKitRuntimeBundle downloads the bundle the authenticated control
// plane currently publishes into cfg.StageDir (the system temp directory when
// empty). It needs the Guard's credential and never installs anything, so an
// unprivileged Guard can run it and hand the file to the privileged executor.
func FetchStackKitRuntimeBundle(ctx context.Context, cfg StackKitRuntimeBootstrapConfig, installedDigest string) (StackKitRuntimeBundle, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return StackKitRuntimeBundle{}, fmt.Errorf("StackKits release URL is required")
	}
	parsedURL, err := url.Parse(cfg.URL)
	if err != nil || parsedURL.Hostname() == "" || (parsedURL.Scheme != "https" && !(parsedURL.Scheme == "http" && isLoopbackHost(parsedURL.Hostname()))) {
		return StackKitRuntimeBundle{}, fmt.Errorf("StackKits release URL must use HTTPS or loopback HTTP")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	var response *http.Response
	for attempt := 1; ; attempt++ {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, nil)
		if err != nil {
			return StackKitRuntimeBundle{}, err
		}
		request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.AgentToken))
		request.Header.Set("X-Kombify-Runtime-Agent-ID", strings.TrimSpace(cfg.RuntimeAgentID))
		request.Header.Set("X-Kombify-Tenant-ID", strings.TrimSpace(cfg.TenantID))
		// A damaged runtime is replaced, never confirmed as current.
		if cfg.Damaged == "" && len(installedDigest) == sha256.Size*2 {
			request.Header.Set("If-None-Match", `"`+installedDigest+`"`)
		}
		if cfg.Damaged != "" {
			request.Header.Set(StackKitRuntimeDamagedHeader, cfg.Damaged)
		}
		response, err = client.Do(request)
		if err != nil {
			return StackKitRuntimeBundle{}, err
		}
		// A server-directed refusal belongs to the durable outer convergence
		// schedule. Retrying here can consume a full body before Retry-After.
		if retryAfter := ArtifactRetryAfter(response.Header.Get("Retry-After"), time.Now()); stackKitReleaseGatewayStatus(response.StatusCode) && retryAfter > 0 {
			_ = response.Body.Close()
			return StackKitRuntimeBundle{}, &ArtifactHTTPError{
				Operation: "StackKits release download", StatusCode: response.StatusCode, RetryAfter: retryAfter,
			}
		}
		if !stackKitReleaseGatewayStatus(response.StatusCode) || attempt >= stackKitReleaseDownloadAttempts {
			break
		}
		// A gateway answer (the control plane restarting behind its proxy) is
		// transient: close it unread (a stalled error body must not hold the
		// retry for the client timeout) and ask again after a short pause.
		_ = response.Body.Close()
		timer := time.NewTimer(stackKitReleaseDownloadRetryDelay * time.Duration(attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return StackKitRuntimeBundle{}, ctx.Err()
		case <-timer.C:
		}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified {
		return StackKitRuntimeBundle{NotModified: true}, nil
	}
	if response.StatusCode != http.StatusOK {
		return StackKitRuntimeBundle{}, &ArtifactHTTPError{Operation: "StackKits release download", StatusCode: response.StatusCode, RetryAfter: ArtifactRetryAfter(response.Header.Get("Retry-After"), time.Now())}
	}
	expected := strings.ToLower(strings.TrimSpace(response.Header.Get("X-Kombify-Artifact-SHA256")))
	if len(expected) != sha256.Size*2 {
		return StackKitRuntimeBundle{}, fmt.Errorf("StackKits release checksum is missing")
	}
	stageDir := cfg.StageDir
	if stageDir == "" {
		stageDir = os.TempDir()
	}
	RemoveAbandonedRuntimeFiles(stageDir, "homelab-stackkit-release-*.tar.gz")
	tmp, err := os.CreateTemp(stageDir, "homelab-stackkit-release-*.tar.gz")
	if err != nil {
		return StackKitRuntimeBundle{}, err
	}
	tmpPath := tmp.Name()
	written, err := io.Copy(tmp, io.LimitReader(response.Body, maxStackKitRuntimeBundleBytes+1))
	closeErr := tmp.Close()
	fail := func(cause error) (StackKitRuntimeBundle, error) {
		_ = os.Remove(tmpPath)
		return StackKitRuntimeBundle{}, cause
	}
	if err != nil {
		return fail(err)
	}
	if closeErr != nil {
		return fail(closeErr)
	}
	if written > maxStackKitRuntimeBundleBytes {
		return fail(fmt.Errorf("StackKits release bundle exceeds size limit"))
	}
	// What gets installed is the file, not the bytes that passed through here.
	if stored, err := digestRuntimeFile(tmpPath, maxStackKitRuntimeBundleBytes); err != nil {
		return fail(err)
	} else if stored != expected {
		return fail(fmt.Errorf("StackKits release bundle checksum mismatch"))
	}
	return StackKitRuntimeBundle{Path: tmpPath, SHA256: expected}, nil
}

// stackKitRetentionProductKits are the product kits whose archive a runtime
// bundle can carry.
var stackKitRetentionProductKits = []string{"basement-kit", "cloud-kit", "modern-homelab"}

var stackKitSHA256HexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func isLoopbackHost(host string) bool {
	host = strings.TrimSpace(strings.ToLower(host))
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}
