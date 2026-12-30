package guardexec

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

const runtimeCandidateFile = "stackkit-runtime-candidate.tar.gz"
const runtimeCandidateRecord = "stackkit-runtime-candidate.json"

type runtimeBoundary struct {
	describe  func(context.Context) (RuntimeDescription, error)
	preflight func(context.Context, RuntimeInstallParams) (RuntimeAdmission, error)
	install   func(context.Context, RuntimeInstallParams) (RuntimeEvidence, error)
}

type runtimeRetry struct {
	After time.Time
	Cause error
}

func (e *runtimeRetry) Error() string {
	return fmt.Sprintf("runtime retry after %s: %v", e.After.UTC().Format(time.RFC3339), e.Cause)
}
func (e *runtimeRetry) Unwrap() error { return e.Cause }

// IsRuntimeRetry reports whether err came from the bounded runtime convergence
// backoff window (for example a candidate upgrade waiting for its next retry
// while an earlier verified StackKits runtime is already installed).
func IsRuntimeRetry(err error) bool {
	var retry *runtimeRetry
	return errors.As(err, &retry)
}

// MatchesRelease reports whether the described installed StackKits runtime is
// valid and matches every field of the pinned command release.
func (d RuntimeDescription) MatchesRelease(pin *agentpb.StackKitReleasePin) bool {
	if !d.Available || !d.Valid || pin == nil {
		return false
	}
	return strings.TrimSpace(pin.Version) != "" &&
		strings.TrimSpace(pin.Version) == d.Version &&
		strings.TrimSpace(pin.PlatformOs) == d.PlatformOS &&
		strings.TrimSpace(pin.PlatformArch) == d.PlatformArch &&
		strings.TrimSpace(pin.ArchiveSha256) == d.ArchiveSHA256 &&
		strings.TrimSpace(pin.ReleaseIndexSha256) == d.IndexSHA256
}

// One record/file per Guard. No credential, raw peer identity or admission token
// is persisted. Fresh signed policy and worker admission precede every attempt.
type runtimeCandidate struct {
	Schema      string    `json:"schema"`
	Scope       string    `json:"scope"`
	Identity    string    `json:"identity,omitempty"`
	SHA256      string    `json:"sha256,omitempty"`
	Failures    int       `json:"failures"`
	NextAttempt time.Time `json:"next_attempt"`
	Outcome     string    `json:"outcome"`
}

type runtimeConvergence struct{ mu sync.Mutex }

func runtimeBackoff(failures int) time.Duration {
	delay := time.Minute
	for i := 1; i < failures && delay < 15*time.Minute; i++ {
		delay *= 2
	}
	return min(delay, 15*time.Minute)
}

func (c *runtimeConvergence) converge(ctx context.Context, cfg agentpkg.StackKitRuntimeBootstrapConfig, b runtimeBoundary, clock func() time.Time) (agentpkg.StackKitRuntimeConvergenceResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if clock == nil {
		clock = time.Now
	}
	now := clock().UTC()
	attempt, err := openRuntimeAttempt(cfg, b, clock)
	if err != nil {
		return agentpkg.StackKitRuntimeConvergenceResult{}, err
	}
	result, err := attempt.run(ctx, now)
	if err != nil {
		return agentpkg.StackKitRuntimeConvergenceResult{}, err
	}
	return *result, nil
}

// installedRuntime is the installed StackKits identity a description read
// back, with the published release Homelab withholds until approval, if any.
func installedRuntime(description RuntimeDescription, update *agentpkg.StackKitRuntimeUpdate) agentpkg.StackKitRuntimeConvergenceResult {
	return agentpkg.StackKitRuntimeConvergenceResult{
		Version: description.Version, SHA256: description.ArchiveSHA256, IndexSHA256: description.IndexSHA256,
		OS: description.PlatformOS, Arch: description.PlatformArch, UpdateAvailable: update,
	}
}

// withheldRuntime is the signed published release Homelab has not served
// the node yet.
func withheldRuntime(admission RuntimeAdmission, description RuntimeDescription) *agentpkg.StackKitRuntimeUpdate {
	if !admission.Signed || admission.Version == "" || stackKitReleaseTag(admission.Version) == stackKitReleaseTag(description.Version) {
		return nil
	}
	return &agentpkg.StackKitRuntimeUpdate{Version: stackKitReleaseTag(admission.Version), SHA256: admission.Runtime.ArchiveSHA256}
}

func stackKitReleaseTag(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
}
