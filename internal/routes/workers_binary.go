package routes

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/artifactdelivery"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardidentity"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
	"github.com/kombifyio/homelab/pkg/workerauth"
)

const agentBinaryChecksumHeader = "X-Kombify-Artifact-SHA256"
const agentBinaryRuntimeAgentIDHeader = "X-Kombify-Runtime-Agent-ID"

const (
	agentBinaryMaxAttemptsPerToken = 2
	agentBinaryDefaultTokenWindow  = 15 * time.Minute
	agentBinaryMaxConcurrent       = 2
	agentBinaryMaxTrackedTokens    = 2048
	agentBinaryWriteTimeout        = 5 * time.Minute
	// stackKitBundleWriteTimeout is what the Guard allows for the StackKits
	// bundle of about 220 MB on a slow line.
	stackKitBundleWriteTimeout = 30 * time.Minute
	// agentBinaryBusyRetryAfter is the pause a caller is asked for while every
	// transfer slot is taken.
	agentBinaryBusyRetryAfter = 30 * time.Second
)

type agentBinaryArtifact struct {
	path    string
	os      string
	arch    string
	size    int64
	sha256  string
	modTime time.Time
}

type agentBinaryAuthorization struct {
	tokenHash string
	resetAt   time.Time
	runtime   *runtimeAgentAuthContext
}

var (
	runningAgentBinaryOnce     sync.Once
	runningAgentBinaryArtifact agentBinaryArtifact
	runningAgentBinaryErr      error
)

// agentBinaryDownloadAttempt meters a token window in BYTES, not requests.
//
// Counting requests made the artifact undownloadable the moment it had to be
// fetched in slices: Render's proxy resets the origin connection a few MB into
// a ~78 MB response (proven 2026-08-12: "write: connection reset by peer" after
// 2.2 MB), so a converging Agent must issue many Range requests, and a
// two-request ceiling denied it on the third slice. A byte budget expresses the
// same intent — roughly two full artifacts per token window — without caring
// how many responses it took.
type agentBinaryDownloadAttempt struct {
	bytesServed int64
	resetAt     time.Time
}

// An agent fetches one release as a few dozen slices as fast as its line
// allows; the burst holds the largest artifact.
const (
	agentArtifactRateRPS   = 40
	agentArtifactRateBurst = 300
)

type agentBinaryDownloadGuard struct {
	// requests bounds the requests of each signed-in server. Servers behind one
	// address never share it, and nobody reaches it without a valid sign-in.
	requests *middleware.RateLimiter
	mu       sync.Mutex
	attempts map[string]agentBinaryDownloadAttempt
	slots    chan struct{}
}

func newAgentBinaryDownloadGuard() *agentBinaryDownloadGuard {
	return &agentBinaryDownloadGuard{
		requests: middleware.NewRateLimiter(agentArtifactRateRPS, agentArtifactRateBurst),
		attempts: make(map[string]agentBinaryDownloadAttempt),
		slots:    make(chan struct{}, agentBinaryMaxConcurrent),
	}
}

// agentBinaryRefusal says why a transfer was not admitted and when the caller
// may ask again. busy means every transfer slot of this process is taken: that
// is load, not the caller's budget, and is answered 503 rather than 429.
type agentBinaryRefusal struct {
	busy       bool
	retryAfter time.Duration
}

// acquire admits one streamed transfer when a slot is free and the token still
// has budget left. budgetBytes is the artifact size; the window allows
// agentBinaryMaxAttemptsPerToken times that many bytes, so a single-response
// download and a sliced one cost the same. Served bytes are booked afterwards
// through record, because how much a response actually carries is only known
// once it has been written.
func (g *agentBinaryDownloadGuard) acquire(tokenHash string, tokenExpiresAt, now time.Time, budgetBytes int64) (func(), *agentBinaryRefusal) {
	if g == nil || tokenHash == "" || budgetBytes <= 0 {
		return nil, &agentBinaryRefusal{busy: true, retryAfter: agentBinaryBusyRetryAfter}
	}

	select {
	case g.slots <- struct{}{}:
	default:
		return nil, &agentBinaryRefusal{busy: true, retryAfter: agentBinaryBusyRetryAfter}
	}
	if refusal := g.charge(tokenHash, tokenExpiresAt, now, budgetBytes, 0); refusal != nil {
		<-g.slots
		return nil, refusal
	}

	var once sync.Once
	return func() {
		once.Do(func() { <-g.slots })
	}, nil
}

// charge checks the token's byte budget and books bytes against it in one
// step. A metadata admission (the bytes come from R2, not from this process)
// charges its full range here and takes no transfer slot: a slot only bounds
// concurrent streams this process writes itself. The refusal's retryAfter is
// the end of the token's window, not a fixed guess.
func (g *agentBinaryDownloadGuard) charge(tokenHash string, tokenExpiresAt, now time.Time, budgetBytes, bytes int64) *agentBinaryRefusal {
	if g == nil || tokenHash == "" || budgetBytes <= 0 {
		return &agentBinaryRefusal{busy: true, retryAfter: agentBinaryBusyRetryAfter}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, candidate := range g.attempts {
		if !now.Before(candidate.resetAt) {
			delete(g.attempts, key)
		}
	}
	attempt := g.attempts[tokenHash]
	if attempt.resetAt.IsZero() || !now.Before(attempt.resetAt) {
		if !tokenExpiresAt.After(now) {
			tokenExpiresAt = now.Add(agentBinaryDefaultTokenWindow)
		}
		if len(g.attempts) >= agentBinaryMaxTrackedTokens {
			evictNextExpiringAgentBinaryDownloadAttempt(g.attempts)
		}
		attempt = agentBinaryDownloadAttempt{resetAt: tokenExpiresAt}
	}
	if attempt.bytesServed >= budgetBytes*agentBinaryMaxAttemptsPerToken {
		return &agentBinaryRefusal{retryAfter: attempt.resetAt.Sub(now)}
	}
	attempt.bytesServed += max(bytes, 0)
	g.attempts[tokenHash] = attempt
	return nil
}

// writeAgentBinaryRefusal answers a refused transfer with the time the caller
// may ask again: 429 only for an exhausted per-token budget, 503 for a busy
// control plane.
func writeAgentBinaryRefusal(e *httpx.Event, refusal *agentBinaryRefusal, message string) error {
	seconds := int64(math.Ceil(refusal.retryAfter.Seconds()))
	e.Response.Header().Set("Retry-After", strconv.FormatInt(max(seconds, 1), 10))
	if refusal.busy {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, message+" is busy", nil)
	}
	return httpx.Error(e, http.StatusTooManyRequests, ksapi.ErrCodeRateLimited, message+" is rate limited", nil)
}

// record books the bytes a completed transfer actually served. A truncated
// transfer books only what reached the wire, so a connection the platform reset
// does not spend the budget an Agent needs to converge.
func (g *agentBinaryDownloadGuard) record(tokenHash string, served int64) {
	if g == nil || tokenHash == "" || served <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	attempt, tracked := g.attempts[tokenHash]
	if !tracked {
		return
	}
	attempt.bytesServed += served
	g.attempts[tokenHash] = attempt
}

func evictNextExpiringAgentBinaryDownloadAttempt(attempts map[string]agentBinaryDownloadAttempt) {
	candidateKey := ""
	var candidateResetAt time.Time
	for key, attempt := range attempts {
		if candidateKey == "" || attempt.resetAt.Before(candidateResetAt) ||
			(attempt.resetAt.Equal(candidateResetAt) && key < candidateKey) {
			candidateKey = key
			candidateResetAt = attempt.resetAt
		}
	}
	if candidateKey != "" {
		delete(attempts, candidateKey)
	}
}

// currentAgentBinaryArtifact describes the exact executable backing this
// control-plane process. Metadata is calculated once because a deployed
// executable is immutable for the lifetime of the process; the client still
// verifies every downloaded byte against the returned SHA-256.
func currentAgentBinaryArtifact() (agentBinaryArtifact, error) {
	runningAgentBinaryOnce.Do(func() {
		if servesOwnGuardBinary() {
			runningAgentBinaryArtifact, runningAgentBinaryErr = selfHostedAgentBinaryArtifact(managedRuntimeOSLinux, "amd64")
			return
		}
		if dir := guardReleaseDir(); dir != "" {
			runningAgentBinaryArtifact, runningAgentBinaryErr = indexedGuardBinaryArtifact(managedRuntimeOSLinux, "amd64")
			return
		}
		if path := strings.TrimSpace(os.Getenv("HOMELAB_AGENT_BINARY_LINUX_AMD64")); path != "" {
			runningAgentBinaryArtifact, runningAgentBinaryErr = agentBinaryArtifactForPath(path, managedRuntimeOSLinux, "amd64")
			return
		}
		if runtime.GOOS != managedRuntimeOSLinux {
			runningAgentBinaryErr = fmt.Errorf("running binary is not a Linux artifact")
			return
		}
		path, err := os.Executable()
		if err != nil {
			runningAgentBinaryErr = err
			return
		}
		runningAgentBinaryArtifact, runningAgentBinaryErr = agentBinaryArtifactForPath(path, runtime.GOOS, runtime.GOARCH)
	})
	return runningAgentBinaryArtifact, runningAgentBinaryErr
}

// CurrentAgentBinarySHA256 returns the digest of the immutable executable
// served to managed Agents. The Operations installer copies these exact bytes,
// so rollout Inventory must use this value instead of a second release claim.
func CurrentAgentBinarySHA256() (string, error) {
	artifact, err := currentAgentBinaryArtifact()
	if err != nil {
		return "", err
	}
	if artifact.sha256 == "" {
		return "", errors.New("current agent binary has no SHA-256")
	}
	return "sha256:" + artifact.sha256, nil
}

func agentBinaryArtifactForPath(path, artifactOS, artifactArch string) (agentBinaryArtifact, error) {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return agentBinaryArtifact{}, err
	}
	canonicalPath, err := filepath.EvalSymlinks(absolutePath)
	if err != nil {
		return agentBinaryArtifact{}, err
	}
	// #nosec G703 -- the operator-selected artifact path is canonicalized once at process startup.
	file, err := os.Open(canonicalPath)
	if err != nil {
		return agentBinaryArtifact{}, err
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return agentBinaryArtifact{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return agentBinaryArtifact{}, fmt.Errorf("agent artifact must be a non-empty regular file")
	}

	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return agentBinaryArtifact{}, err
	}

	return agentBinaryArtifact{
		path:    canonicalPath,
		os:      strings.ToLower(strings.TrimSpace(artifactOS)),
		arch:    normalizeAgentBinaryArch(artifactArch),
		size:    info.Size(),
		sha256:  hex.EncodeToString(digest.Sum(nil)),
		modTime: info.ModTime().UTC(),
	}, nil
}

// agentInstallPins returns, per Linux architecture, the SHA-256 of the exact
// Guard binary agentBinary serves, so the enrollment command the dashboard
// shows carries HOMELAB_BINARY_SHA256 and install.sh refuses any other bytes
// (threat model F4). With a signed release an architecture is pinned only when
// its file matches the signed manifest entry; an empty set means no trusted
// digest is known and the dashboard must not offer a command.
func (h workerRouteHandlers) agentInstallPins(e *httpx.Event) error {
	if ownerID, err := requireWorkerOwner(e); err != nil || ownerID == "" {
		return err
	}
	if servesOwnGuardBinary() {
		return h.selfHostedInstallPins(e)
	}
	index, _, err := loadArtifactDeliveryIndex()
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Artifact delivery admission is unavailable", nil)
	}
	current, _, err := currentGuardManifest(guardReleaseDir())
	if err != nil || current.manifest.Fresh(time.Now().UTC()) != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The signed artifact policy is unavailable", nil)
	}
	pins := map[string]string{}
	version := index.ReleaseVersion
	for _, entry := range index.Artifacts {
		if entry.Kind == "guard_binary" {
			pins[entry.Arch] = entry.SHA256
		}
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, map[string]any{
		"os":      managedRuntimeOSLinux,
		"version": version,
		"pins":    pins,
	})
}

// agentBinary admits delivery at the Cloudflare/R2 edge. Only a self-hosted
// installation without that delivery serves the file itself, outside Render.
func (h workerRouteHandlers) agentBinary(e *httpx.Event) error {
	if servesOwnGuardBinary() {
		return h.serveSelfHostedAgentBinary(e)
	}
	return h.admitArtifact(e, "guard_binary")
}

// servesOwnGuardBinary reports whether this control plane sends the Guard
// binary itself. A control plane with an artifact delivery index (every hosted
// image) only admits the R2 transfer that delivery serves. A self-hosted
// installation without one has nothing in front of it, so it serves the
// binary, outside Render (workspace standard "Render download prohibition":
// account-free local and self-hosted modes keep their own download behavior).
func servesOwnGuardBinary() bool {
	mode, err := config.BootDeploymentModeFromEnv()
	return err == nil && mode.IsSelfHosted() && strings.TrimSpace(os.Getenv(artifactIndexPathEnv)) == ""
}

// serveSelfHostedAgentBinary sends the Guard binary this self-hosted control
// plane publishes: the signed release's file when a release directory is
// configured, otherwise the binary it runs. Render is refused before any file
// is opened.
func (h workerRouteHandlers) serveSelfHostedAgentBinary(e *httpx.Event) error {
	if err := artifactdelivery.RequireAllowed(e); err != nil {
		return err
	}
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
	artifactProvider := h.binaryArtifact
	if artifactProvider == nil {
		artifactProvider = func() (agentBinaryArtifact, error) {
			return selfHostedAgentBinaryArtifact(requestedOS, requestedArch)
		}
	}
	artifact, err := artifactProvider()
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Agent binary is temporarily unavailable", nil)
	}
	if artifact.os != requestedOS || artifact.arch != requestedArch {
		e.Response.Header().Set("X-Kombify-Artifact-OS", artifact.os)
		e.Response.Header().Set("X-Kombify-Artifact-Arch", artifact.arch)
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The deployed control plane does not publish a binary for the requested architecture", nil)
	}
	if artifact.size <= 0 || len(artifact.sha256) != sha256.Size*2 {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Agent binary is temporarily unavailable", nil)
	}
	etag := `"` + artifact.sha256 + `"`
	e.Response.Header().Set("ETag", etag)
	e.Response.Header().Set(agentBinaryChecksumHeader, artifact.sha256)
	if version := guardArtifactVersion(); version != "" {
		e.Response.Header().Set(agentBinaryVersionHeader, version)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	e.Response.Header().Set("Vary", "Authorization")
	if strings.TrimSpace(e.Request.Header.Get("If-None-Match")) == etag {
		e.Response.WriteHeader(http.StatusNotModified)
		return nil
	}
	if h.guardBinaryUpdateRefusal(e, authorization, artifact.sha256, guardReleaseDir() != "", now) {
		return nil
	}
	if h.binaryDownloadGuard == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Agent binary download guard is unavailable", nil)
	}
	budgetKey := "guard_binary:" + authorization.tokenHash
	release, refusal := h.binaryDownloadGuard.acquire(budgetKey, authorization.resetAt, now, artifact.size)
	if refusal != nil {
		return writeAgentBinaryRefusal(e, refusal, "Agent binary download")
	}
	defer release()
	file, err := os.Open(artifact.path)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Agent binary is temporarily unavailable", nil)
	}
	defer func() { _ = file.Close() }()
	// A file replaced since its digest was taken would be sent under the old
	// digest; refuse it and digest it afresh on the next request.
	if info, statErr := file.Stat(); statErr != nil || info.Size() != artifact.size || !info.ModTime().UTC().Equal(artifact.modTime) {
		forgetSelfHostedAgentBinaryArtifact(artifact.path)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Agent binary is temporarily unavailable", nil)
	}
	filename := fmt.Sprintf("homelab-%s-%s", artifact.os, artifact.arch)
	e.Response.Header().Set("X-Content-Type-Options", "nosniff")
	e.Response.Header().Set("Content-Type", "application/octet-stream")
	e.Response.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	// The API write timeout is one minute; a bounded extension keeps the large
	// binary viable on slow links while the transfer guard caps concurrency.
	deadlineErr := http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(agentBinaryWriteTimeout))
	// The handler owns the status line from here on, so a transfer cut short
	// is logged as truncated instead of producing a second response.
	e.MarkResponseStreamed()
	counter := &agentBinaryTransferCounter{ResponseWriter: e.Response}
	started := time.Now()
	// ServeContent honours Range, so an interrupted transfer can resume.
	http.ServeContent(counter, e.Request, filename, artifact.modTime, file)
	h.binaryDownloadGuard.record(budgetKey, counter.written)
	if counter.written > 0 {
		h.recordGuardTransfer(e.Request, authorization, artifact.sha256, artifact.size, time.Now().UTC())
	}
	logAgentBinaryTransfer(e, artifact, counter, started, deadlineErr)
	return nil
}

// selfHostedInstallPins pins the binary serveSelfHostedAgentBinary sends. With
// a signed release an architecture is pinned only when its file matches the
// signed manifest entry; an empty set means no trusted digest is known.
func (h workerRouteHandlers) selfHostedInstallPins(e *httpx.Event) error {
	pins := map[string]string{}
	version := guardArtifactVersion()
	if h.binaryArtifact != nil {
		if artifact, err := h.binaryArtifact(); err == nil && artifact.os == managedRuntimeOSLinux && len(artifact.sha256) == sha256.Size*2 {
			pins[artifact.arch] = artifact.sha256
		}
	} else if dir := guardReleaseDir(); dir != "" {
		if served, _, err := currentGuardManifest(dir); err == nil {
			version = served.manifest.Version
			for _, arch := range []string{managedRuntimeArchAMD64, "arm64"} {
				entry, found := served.manifest.Artifact(managedRuntimeOSLinux, arch)
				if !found {
					continue
				}
				if artifact, err := selfHostedAgentBinaryArtifact(managedRuntimeOSLinux, arch); err == nil && artifact.sha256 == entry.SHA256 {
					pins[arch] = artifact.sha256
				}
			}
		}
	} else if artifact, err := selfHostedAgentBinaryArtifact(managedRuntimeOSLinux, runtime.GOARCH); err == nil && len(artifact.sha256) == sha256.Size*2 {
		pins[artifact.arch] = artifact.sha256
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, map[string]any{
		"os":      managedRuntimeOSLinux,
		"version": version,
		"pins":    pins,
	})
}

var (
	selfHostedArtifactMu    sync.Mutex
	selfHostedArtifactCache = map[string]agentBinaryArtifact{}
)

func forgetSelfHostedAgentBinaryArtifact(path string) {
	selfHostedArtifactMu.Lock()
	defer selfHostedArtifactMu.Unlock()
	for key, cached := range selfHostedArtifactCache {
		if cached.path == path {
			delete(selfHostedArtifactCache, key)
		}
	}
}

// selfHostedAgentBinaryArtifact describes the Guard binary a self-hosted
// control plane serves. With a configured signed release it is only that
// release's file, never a rebuild; without one it is the executable this
// process runs (or HOMELAB_AGENT_BINARY_LINUX_AMD64). A file's digest is
// computed once per path: release files and the executable are immutable for
// the life of the process.
func selfHostedAgentBinaryArtifact(goos, arch string) (agentBinaryArtifact, error) {
	path, artifactOS, artifactArch := "", goos, arch
	if dir := guardReleaseDir(); dir != "" {
		path = filepath.Join(dir, signedGuardBinaryName(goos, arch))
	} else if configured := strings.TrimSpace(os.Getenv("HOMELAB_AGENT_BINARY_LINUX_AMD64")); configured != "" {
		path, artifactOS, artifactArch = configured, managedRuntimeOSLinux, "amd64"
	} else {
		if runtime.GOOS != managedRuntimeOSLinux {
			return agentBinaryArtifact{}, errors.New("running binary is not a Linux artifact")
		}
		executable, err := os.Executable()
		if err != nil {
			return agentBinaryArtifact{}, err
		}
		path, artifactOS, artifactArch = executable, runtime.GOOS, runtime.GOARCH
	}
	selfHostedArtifactMu.Lock()
	defer selfHostedArtifactMu.Unlock()
	if cached, ok := selfHostedArtifactCache[path]; ok {
		return cached, nil
	}
	artifact, err := agentBinaryArtifactForPath(path, artifactOS, artifactArch)
	if err != nil {
		return agentBinaryArtifact{}, err
	}
	selfHostedArtifactCache[path] = artifact
	return artifact, nil
}

// agentBinaryTransferCounter records how much of the artifact actually reached
// the wire. Unwrap keeps http.NewResponseController and http.Flusher working
// through the wrapper.
type agentBinaryTransferCounter struct {
	http.ResponseWriter
	status  int
	written int64
	// writeErr keeps the first write failure. http.ServeContent discards the
	// copy error, and without it a truncated transfer reports how far it got
	// but never why it stopped.
	writeErr error
}

func (w *agentBinaryTransferCounter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *agentBinaryTransferCounter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

func (w *agentBinaryTransferCounter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logAgentBinaryTransfer makes fleet self-update failures visible. A truncated
// transfer is otherwise indistinguishable from a healthy one in the request
// log: the status line is already 200 by the time the copy dies, so only the
// byte count proves the Agent never received a verifiable artifact.
func logAgentBinaryTransfer(
	e *httpx.Event,
	artifact agentBinaryArtifact,
	counter *agentBinaryTransferCounter,
	started time.Time,
	deadlineErr error,
) {
	expected := artifact.size
	if rangeHeader := strings.TrimSpace(e.Request.Header.Get("Range")); rangeHeader != "" {
		// A partial request is complete on its own terms; the byte count is
		// only comparable to the full artifact for an unranged transfer.
		expected = counter.written
	}
	complete := counter.written >= expected
	fields := []any{
		"runtime_agent_id", strings.TrimSpace(e.Request.Header.Get(agentBinaryRuntimeAgentIDHeader)),
		"artifact_sha256", artifact.sha256,
		"artifact_bytes", artifact.size,
		"written_bytes", counter.written,
		"status", counter.status,
		"range", strings.TrimSpace(e.Request.Header.Get("Range")),
		"duration_ms", time.Since(started).Milliseconds(),
		"write_deadline_supported", deadlineErr == nil,
		"proto", e.Request.Proto,
	}
	if counter.writeErr != nil {
		fields = append(fields, "write_error", counter.writeErr.Error())
	}
	if complete {
		logger.Get().Info("agent_binary_download_completed", fields...)
		return
	}
	logger.Get().Warn("agent_binary_download_truncated", fields...)
}

// authorizeAgentBinary accepts either the one-time pairing capability used by
// a new enrollment or the exact persistent credential of an already enrolled
// runtime agent. Runtime credentials are never searched globally: the caller
// must supply the non-secret tenant and runtime-agent identity, and the normal
// worker authentication path proves the stored token hash and placement. The
// signed-in caller's request rate is bounded here, for every artifact route.
func (h workerRouteHandlers) authorizeAgentBinary(
	e *httpx.Event,
	rawToken string,
	now time.Time,
) (agentBinaryAuthorization, bool, error) {
	authorization, authorized, err := h.authenticateAgentBinary(e, rawToken, now)
	if err != nil || !authorized {
		return authorization, authorized, err
	}
	if guard := h.binaryDownloadGuard; guard != nil && guard.requests != nil && !guard.requests.Allow(authorization.tokenHash) {
		e.Response.Header().Set("Retry-After", "1")
		return agentBinaryAuthorization{}, false, httpx.Error(e, http.StatusTooManyRequests, ksapi.ErrCodeRateLimited, "Too many requests. Please slow down and try again.", nil)
	}
	return authorization, true, nil
}

func (h workerRouteHandlers) authenticateAgentBinary(
	e *httpx.Event,
	rawToken string,
	now time.Time,
) (agentBinaryAuthorization, bool, error) {
	runtimeAgentID := strings.TrimSpace(e.Request.Header.Get(agentBinaryRuntimeAgentIDHeader))
	tenantID := runtimeAgentTenantIDFromRequest(e)
	if runtimeAgentID != "" || tenantID != "" {
		if runtimeAgentID == "" || tenantID == "" {
			return agentBinaryAuthorization{}, false, httpx.Unauthorized(e, "A valid agent download capability is required")
		}
		authCtx, authenticated := h.authenticateRuntimeAgent(e, runtimeAgentID, workerInventoryRequest{
			TenantID:       tenantID,
			RuntimeAgentID: runtimeAgentID,
		})
		if !authenticated {
			return agentBinaryAuthorization{}, false, nil
		}
		tokenHash := workerauth.SHA256Hex(rawToken)
		if authCtx.IdentityBinding == controlplane.IdentityBindingHostKey {
			// Access tokens rotate every few minutes; the download budget
			// belongs to the worker, not to one short-lived token.
			tokenHash = workerauth.SHA256Hex("guard-worker\x00" + tenantID + "\x00" + runtimeAgentID)
		}
		return agentBinaryAuthorization{
			tokenHash: tokenHash,
			resetAt:   now.Add(agentBinaryDefaultTokenWindow),
			runtime:   &authCtx,
		}, true, nil
	}

	if _, parseErr := pairingtoken.Parse(rawToken); parseErr == nil {
		pairingToken, tokenHash, err := h.resolveStorePairingToken(e, rawToken)
		if err != nil || pairingToken == nil {
			return agentBinaryAuthorization{}, false, err
		}
		resetAt := now.Add(agentBinaryDefaultTokenWindow)
		if pairingToken.ExpiresAt != nil {
			resetAt = pairingToken.ExpiresAt.UTC()
		}
		return agentBinaryAuthorization{tokenHash: tokenHash, resetAt: resetAt}, true, nil
	}
	// A malformed locator must be indistinguishable from an invalid one:
	// naming the download-capability scheme here would hand probing clients a
	// token-format oracle (contract: TestPairingConsumersStopAfterMalformedLocatorRejection).
	return agentBinaryAuthorization{}, false, httpx.Unauthorized(e, "Invalid or expired token")
}

func normalizeAgentBinaryArch(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case managedRuntimeArchAMD64, "x86_64":
		return managedRuntimeArchAMD64
	case "arm64", "aarch64":
		return "arm64"
	case "arm", "armv7", "armv7l":
		return "arm"
	default:
		return ""
	}
}

// workerRequestCredential returns the credential of an artifact download: the
// bearer capability of an installer or legacy agent, or the key-bound access
// token of a Guard whose proof authenticateRuntimeAgent verifies.
func workerRequestCredential(r *http.Request) string {
	if token := bearerToken(r); token != "" {
		return token
	}
	if scheme, credentials := authorizationScheme(r); scheme == strings.ToLower(guardidentity.TokenType) {
		return credentials
	}
	return ""
}
