package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxHomelabRuntimeBinaryBytes int64 = 512 << 20

const (
	// runtimeBinarySliceBytes must stay well below the point at which the
	// control plane's platform proxy resets a streamed response (observed:
	// 2.2-5.2 MB of a 77.7 MB artifact).
	runtimeBinarySliceBytes int64 = 2 << 20
	// runtimeBinarySliceAttempts bounds the retries for one slice. The offset
	// never advances on failure, so a link that cannot carry a slice at all
	// surfaces as an error instead of spinning.
	runtimeBinarySliceAttempts = 3
	// runtimeBinaryPauseLimit is the longest pause the control plane may ask
	// for (429 or 503 with Retry-After) that a running download waits out. A
	// longer one, such as an exhausted byte budget, goes to the caller's
	// schedule; the next download continues where this one stopped.
	runtimeBinaryPauseLimit = time.Minute
	// runtimeBinaryPauseTotal bounds all such pauses of one download.
	runtimeBinaryPauseTotal = 10 * time.Minute
	// runtimeBinaryPartPrefix starts the name of a partial download; the digest
	// of the artifact follows.
	runtimeBinaryPartPrefix = ".homelab-runtime-part-"
)

// runtimeBinaryPause waits between two requests of one download; tests shorten it.
var runtimeBinaryPause = func(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type HomelabRuntimeConvergenceConfig struct {
	URL, AgentToken, RuntimeAgentID, TenantID string
	AgentPath, OperationsPath                 string
	Version                                   string
	HTTPClient                                *http.Client
	// StageDir is where an unprivileged Guard writes a downloaded artifact; empty
	// stages next to AgentPath, which only a privileged process can write.
	StageDir string
	// HoldJobs waits until no StackKits job runs on this host and admits no
	// further one until release is called. Switching the executable restarts the
	// Guard, which ends whatever its executor runs. Nil switches at once.
	HoldJobs func(ctx context.Context) (release func(), err error)
}

// Hold calls HoldJobs, or holds nothing without one.
func (cfg HomelabRuntimeConvergenceConfig) Hold(ctx context.Context) (release func(), err error) {
	if cfg.HoldJobs == nil {
		return func() {}, nil
	}
	return cfg.HoldJobs(ctx)
}

type HomelabRuntimeConvergenceResult struct {
	AgentUpdated      bool
	OperationsUpdated bool
	Version           string
	SHA256            string
}

// EnsureHomelabRuntime converges both privileged node-side Homelab
// executables to the exact binary served by the authenticated control plane.
// The caller must restart the Agent when AgentUpdated is true.
func (executor *StackKitExecutor) EnsureHomelabRuntime(ctx context.Context, cfg HomelabRuntimeConvergenceConfig) (HomelabRuntimeConvergenceResult, error) {
	result := HomelabRuntimeConvergenceResult{Version: strings.TrimSpace(cfg.Version)}
	if executor == nil {
		return result, fmt.Errorf("StackKits executor is required")
	}
	executor.mu.Lock()
	defer executor.mu.Unlock()
	for label, path := range map[string]string{"agent": cfg.AgentPath, "operations": cfg.OperationsPath} {
		if !filepath.IsAbs(filepath.Clean(path)) {
			return result, fmt.Errorf("homelab %s executable path must be absolute", label)
		}
	}
	parsedURL, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || parsedURL.Hostname() == "" || (parsedURL.Scheme != "https" && !(parsedURL.Scheme == "http" && isLoopbackHost(parsedURL.Hostname()))) {
		return result, fmt.Errorf("homelab runtime URL must use HTTPS or loopback HTTP")
	}
	localDigest, localErr := digestRuntimeExecutable(cfg.AgentPath)
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	}
	stage, expected, _, notModified, err := fetchRuntimeArtifact(ctx, client, cfg, localDigest)
	if err != nil {
		return result, err
	}
	if notModified {
		if localErr != nil {
			return result, fmt.Errorf("control plane reports current Homelab Runtime binary but local executable is invalid: %w", localErr)
		}
		result.SHA256 = localDigest
		updated, err := convergeRuntimeExecutable(cfg.AgentPath, cfg.OperationsPath, localDigest)
		result.OperationsUpdated = updated
		return result, err
	}
	defer os.Remove(stage)
	if err := os.Rename(stage, cfg.AgentPath); err != nil {
		return result, fmt.Errorf("activate Homelab Runtime Agent executable: %w", err)
	}
	result.AgentUpdated = localDigest != expected
	result.SHA256 = expected
	updated, err := convergeRuntimeExecutable(cfg.AgentPath, cfg.OperationsPath, expected)
	result.OperationsUpdated = updated
	return result, err
}

// FetchHomelabRuntimeArtifact downloads the executable the authenticated
// control plane serves into cfg.StageDir. It installs nothing: an unprivileged
// Guard hands the file to the privileged executor, which authenticates it.
// localDigest lets the control plane answer that nothing changed.
func FetchHomelabRuntimeArtifact(ctx context.Context, cfg HomelabRuntimeConvergenceConfig, localDigest string) (path, sha256Hex, version string, notModified bool, err error) {
	parsedURL, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || parsedURL.Hostname() == "" || (parsedURL.Scheme != "https" && !(parsedURL.Scheme == "http" && isLoopbackHost(parsedURL.Hostname()))) {
		return "", "", "", false, fmt.Errorf("homelab runtime URL must use HTTPS or loopback HTTP")
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return fetchRuntimeArtifact(ctx, client, cfg, localDigest)
}

// DigestInstalledExecutable returns the sha256 of an installed executable.
func DigestInstalledExecutable(path string) (string, error) { return digestRuntimeExecutable(path) }

// fetchRuntimeArtifact pulls the exact control-plane executable into a staging
// file next to the target and returns its verified digest.
//
// The artifact is requested in slices rather than as one response. The control
// plane's platform proxy resets the origin connection a few megabytes into a
// large response — observed on 2026-08-12 as "write: connection reset by peer"
// after 2.2 MB of a 77.7 MB body — so a single-response download could never
// finish, and every Agent that needed an update retried forever without ever
// converging. Each slice is buffered whole before it is committed to the
// staging file, so a slice the proxy cuts short is retried without corrupting
// it.
//
// A control plane that ignores Range answers 200 with the full body; that path
// still works and is simply the single-slice case.
//
// A download that stops halfway leaves its verified-length part in the staging
// directory under the artifact's digest. The next one continues there when the
// control plane still serves the same artifact, so a slow or interrupted line
// converges instead of starting at byte 0 each time.
func fetchRuntimeArtifact(
	ctx context.Context,
	client *http.Client,
	cfg HomelabRuntimeConvergenceConfig,
	localDigest string,
) (string, string, string, bool, error) {
	stageDir := cfg.StageDir
	if stageDir == "" {
		stageDir = filepath.Dir(cfg.AgentPath)
	}
	if err := os.MkdirAll(stageDir, 0755); err != nil {
		return "", "", "", false, err
	}
	fail := func(cause error) (string, string, string, bool, error) { return "", "", "", false, cause }

	stage, expected, offset := resumeRuntimeArtifactPart(stageDir)
	discard := func() {
		if stage != nil {
			_ = stage.Close()
			_ = os.Remove(stage.Name())
			stage = nil
		}
	}
	reader := runtimeArtifactReader{client: client, cfg: cfg, localDigest: localDigest}
	artifactVersion := ""
	var total int64
	for {
		slice, sliceErr := reader.read(ctx, offset)
		if stage != nil && artifactVersion == "" && total == 0 && resumeRefused(slice, sliceErr, expected) {
			// The control plane serves another artifact by now, or cannot
			// continue at this offset: the part is worth nothing.
			discard()
			expected, offset = "", 0
			continue
		}
		if sliceErr != nil {
			if stage != nil {
				_ = stage.Close()
			}
			return fail(sliceErr)
		}
		if slice.notModified {
			discard()
			return "", "", "", true, nil
		}
		if expected == "" {
			expected = slice.digest
		} else if slice.digest != expected {
			// The control plane was redeployed mid-download. Restarting is the
			// only correct answer: the slices no longer describe one artifact.
			discard()
			return fail(fmt.Errorf("homelab runtime changed while downloading"))
		}
		if stage == nil {
			opened, err := os.OpenFile(filepath.Join(stageDir, runtimeBinaryPartPrefix+expected), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600) // #nosec G304 -- the part of a verified digest in the private stage directory.
			if err != nil {
				return fail(err)
			}
			stage = opened
		}
		artifactVersion = slice.version
		if _, writeErr := stage.Write(slice.body); writeErr != nil {
			// Usually a full disk: the part must not keep it full.
			discard()
			return fail(writeErr)
		}
		offset += int64(len(slice.body))
		if offset > maxHomelabRuntimeBinaryBytes {
			discard()
			return fail(fmt.Errorf("homelab runtime exceeds size limit"))
		}
		total = slice.total
		if total <= 0 || offset >= total {
			break
		}
	}
	if total > 0 && offset != total {
		discard()
		return fail(fmt.Errorf("homelab runtime is incomplete: %d of %d bytes", offset, total))
	}
	if err := stage.Chmod(0755); err != nil {
		discard()
		return fail(err)
	}
	if err := stage.Sync(); err != nil {
		discard()
		return fail(err)
	}
	path := stage.Name()
	if err := stage.Close(); err != nil {
		_ = os.Remove(path)
		return fail(err)
	}
	// The digest is that of the closed file, which is what gets installed. What
	// was sent or read on the way there proves nothing about it.
	if stored, err := digestRuntimeExecutable(path); err != nil {
		_ = os.Remove(path)
		return fail(err)
	} else if stored != expected {
		_ = os.Remove(path)
		return fail(fmt.Errorf("homelab runtime checksum mismatch"))
	}
	return path, expected, artifactVersion, false, nil
}

// resumeRuntimeArtifactPart opens the part an earlier download left in
// stageDir, positioned at its end, with the digest it belongs to. Without a
// usable one it returns no file. At most one part is ever kept. Whether its
// content is right shows once the whole file is there.
func resumeRuntimeArtifactPart(stageDir string) (*os.File, string, int64) {
	parts, _ := filepath.Glob(filepath.Join(stageDir, runtimeBinaryPartPrefix+"*"))
	var kept *os.File
	digest, size := "", int64(0)
	for _, path := range parts {
		name := strings.TrimPrefix(filepath.Base(path), runtimeBinaryPartPrefix)
		info, err := os.Lstat(path)
		if kept != nil || err != nil || !info.Mode().IsRegular() || len(name) != sha256.Size*2 ||
			info.Size() == 0 || info.Size() > maxHomelabRuntimeBinaryBytes {
			_ = os.Remove(path)
			continue
		}
		file, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- a part file in the private stage directory.
		if err != nil {
			_ = os.Remove(path)
			continue
		}
		end, err := file.Seek(0, io.SeekEnd)
		if err != nil {
			_ = file.Close()
			_ = os.Remove(path)
			continue
		}
		kept, digest, size = file, name, end
	}
	return kept, digest, size
}

// resumeRefused reports that the first answer to a continued download does not
// continue it: another artifact, or a control plane that refuses the offset.
func resumeRefused(slice runtimeArtifactSlice, err error, expected string) bool {
	if err == nil {
		return !slice.notModified && slice.digest != expected
	}
	var status *ArtifactHTTPError
	return errors.Is(err, errRuntimeArtifactRestarts) ||
		errors.As(err, &status) && status.StatusCode == http.StatusRequestedRangeNotSatisfiable
}

// errRuntimeArtifactRestarts is a control plane that answers a later slice with
// the whole artifact.
var errRuntimeArtifactRestarts = errors.New("homelab runtime does not support resuming")

type runtimeArtifactSlice struct {
	body        []byte
	digest      string
	version     string
	total       int64
	notModified bool
}

// runtimeArtifactReader reads the slices of one download.
type runtimeArtifactReader struct {
	client      *http.Client
	cfg         HomelabRuntimeConvergenceConfig
	localDigest string
	// paused is what the control plane's Retry-After pauses took so far.
	paused time.Duration
}

// read fetches one bounded slice, retrying a transfer the platform cut short
// and waiting out a short pause the control plane asks for. Retries are bounded
// and never advance the offset, so a permanently failing link surfaces as an
// error instead of an endless loop.
func (r *runtimeArtifactReader) read(ctx context.Context, offset int64) (runtimeArtifactSlice, error) {
	for attempt := 1; ; {
		slice, err := requestRuntimeArtifactSlice(ctx, r.client, r.cfg, r.localDigest, offset)
		if err == nil {
			return slice, nil
		}
		var status *ArtifactHTTPError
		if errors.As(err, &status) && (status.StatusCode < 500 || status.RetryAfter > 0) {
			// One refused slice does not cost the slices before it.
			pausable := status.StatusCode == http.StatusTooManyRequests || status.StatusCode == http.StatusServiceUnavailable
			if !pausable || status.RetryAfter <= 0 || status.RetryAfter > runtimeBinaryPauseLimit ||
				r.paused+status.RetryAfter > runtimeBinaryPauseTotal {
				return runtimeArtifactSlice{}, err
			}
			r.paused += status.RetryAfter
			if waitErr := runtimeBinaryPause(ctx, status.RetryAfter); waitErr != nil {
				return runtimeArtifactSlice{}, waitErr
			}
			continue
		}
		if attempt == runtimeBinarySliceAttempts {
			return runtimeArtifactSlice{}, err
		}
		if waitErr := runtimeBinaryPause(ctx, time.Duration(attempt)*time.Second); waitErr != nil {
			return runtimeArtifactSlice{}, waitErr
		}
		attempt++
	}
}

func requestRuntimeArtifactSlice(
	ctx context.Context,
	client *http.Client,
	cfg HomelabRuntimeConvergenceConfig,
	localDigest string,
	offset int64,
) (runtimeArtifactSlice, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.URL, nil)
	if err != nil {
		return runtimeArtifactSlice{}, err
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(cfg.AgentToken))
	request.Header.Set("X-Kombify-Runtime-Agent-ID", strings.TrimSpace(cfg.RuntimeAgentID))
	request.Header.Set("X-Kombify-Tenant-ID", strings.TrimSpace(cfg.TenantID))
	if len(localDigest) == sha256.Size*2 {
		request.Header.Set("If-None-Match", `"`+localDigest+`"`)
	}
	request.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, offset+runtimeBinarySliceBytes-1))

	response, err := client.Do(request)
	if err != nil {
		return runtimeArtifactSlice{}, err
	}
	defer func() { _, _ = io.Copy(io.Discard, response.Body); _ = response.Body.Close() }()

	if response.StatusCode == http.StatusNotModified {
		return runtimeArtifactSlice{notModified: true}, nil
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		return runtimeArtifactSlice{}, &ArtifactHTTPError{Operation: "homelab runtime download", StatusCode: response.StatusCode, RetryAfter: ArtifactRetryAfter(response.Header.Get("Retry-After"), time.Now())}
	}
	digest := strings.ToLower(strings.TrimSpace(response.Header.Get("X-Kombify-Artifact-SHA256")))
	if len(digest) != sha256.Size*2 {
		return runtimeArtifactSlice{}, fmt.Errorf("homelab runtime checksum is missing")
	}
	// A control plane that ignores Range restarts at byte 0; accepting its body
	// at a non-zero offset would splice the artifact together wrongly.
	if response.StatusCode == http.StatusOK && offset != 0 {
		return runtimeArtifactSlice{}, fmt.Errorf("%w at %d bytes", errRuntimeArtifactRestarts, offset)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, maxHomelabRuntimeBinaryBytes+1))
	if err != nil {
		return runtimeArtifactSlice{}, err
	}
	if len(body) == 0 {
		return runtimeArtifactSlice{}, fmt.Errorf("homelab runtime slice at %d bytes is empty", offset)
	}
	slice := runtimeArtifactSlice{body: body, digest: digest, version: strings.TrimSpace(response.Header.Get("X-Kombify-Artifact-Version"))}
	if response.StatusCode == http.StatusPartialContent {
		total, parseErr := totalFromContentRange(response.Header.Get("Content-Range"))
		if parseErr != nil {
			return runtimeArtifactSlice{}, parseErr
		}
		slice.total = total
	}
	return slice, nil
}

// totalFromContentRange reads the artifact length out of a `bytes a-b/total`
// header. The length is what tells the caller when the artifact is complete, so
// an unparseable header is an error rather than an assumed single slice.
func totalFromContentRange(header string) (int64, error) {
	_, sizePart, found := strings.Cut(strings.TrimSpace(header), "/")
	if !found {
		return 0, fmt.Errorf("homelab runtime range header %q has no artifact size", header)
	}
	total, err := strconv.ParseInt(strings.TrimSpace(sizePart), 10, 64)
	if err != nil || total <= 0 {
		return 0, fmt.Errorf("homelab runtime range header %q has no usable artifact size", header)
	}
	return total, nil
}

func downloadRuntimeExecutable(source io.Reader, targetPath, expected string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
		return "", err
	}
	stage, err := os.CreateTemp(filepath.Dir(targetPath), ".homelab-runtime-*")
	if err != nil {
		return "", err
	}
	stagePath := stage.Name()
	written, copyErr := io.Copy(stage, io.LimitReader(source, maxHomelabRuntimeBinaryBytes+1))
	if copyErr == nil && written > maxHomelabRuntimeBinaryBytes {
		copyErr = fmt.Errorf("homelab runtime exceeds size limit")
	}
	if copyErr == nil {
		copyErr = stage.Chmod(0755)
	}
	if copyErr == nil {
		copyErr = stage.Sync()
	}
	closeErr := stage.Close()
	if copyErr != nil {
		_ = os.Remove(stagePath)
		return "", copyErr
	}
	if closeErr != nil {
		_ = os.Remove(stagePath)
		return "", closeErr
	}
	if stored, err := digestRuntimeExecutable(stagePath); err != nil {
		_ = os.Remove(stagePath)
		return "", err
	} else if stored != expected {
		_ = os.Remove(stagePath)
		return "", fmt.Errorf("homelab runtime checksum mismatch")
	}
	return stagePath, nil
}

func convergeRuntimeExecutable(sourcePath, targetPath, expected string) (bool, error) {
	if digest, err := digestRuntimeExecutable(targetPath); err == nil && digest == expected {
		return false, nil
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return false, err
	}
	defer source.Close()
	stage, err := downloadRuntimeExecutable(source, targetPath, expected)
	if err != nil {
		return false, err
	}
	defer os.Remove(stage)
	if err := os.Rename(stage, targetPath); err != nil {
		return false, fmt.Errorf("activate Homelab Runtime operations executable: %w", err)
	}
	return true, nil
}

func digestRuntimeExecutable(path string) (string, error) {
	return digestRuntimeFile(path, maxHomelabRuntimeBinaryBytes)
}

func digestRuntimeFile(path string, limit int64) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > limit {
		return "", fmt.Errorf("homelab runtime file is not a bounded regular file")
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
