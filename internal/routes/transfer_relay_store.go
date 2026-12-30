package routes

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type relaySlotState int

const (
	relaySlotPending relaySlotState = iota
	relaySlotUploading
	relaySlotReady
	relaySlotDownloading
	relaySlotFailed
)

type transferRelaySlotRecord struct {
	transferID        string
	archiveSHA256     string
	uploadTokenHash   [32]byte
	downloadTokenHash [32]byte
	state             relaySlotState
	filePath          string
	size              int64
	maxBytes          int64
	expiresAt         time.Time
}

// TransferRelayStore manages bounded, single-use, capability-scoped ciphertext
// relay slots for NAT-capable native application transfers. It has zero
// plaintext visibility and never logs tokens or payload bytes.
type TransferRelayStore struct {
	baseURL       string
	remote        bool
	serviceSecret string
	signEdDSA     func(payload []byte) (token string, ok bool, err error)
	httpClient    *http.Client
	objectHost    string
	objectBucket  string
	dir           string
	autoDir       bool
	maxBytes      int64
	maxTotalBytes int64
	now           func() time.Time

	mu               sync.Mutex
	slots            map[string]*transferRelaySlotRecord
	totalStagedBytes int64
	closed           bool
	stopCh           chan struct{}
}

// IsRemoteTransferRelayURL reports whether raw targets an external Gateway-style
// transfer relay endpoint (path ending in /v1/internal/transfer-relay).
func IsRemoteTransferRelayURL(raw string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return false
	}
	trimmedPath := strings.TrimRight(parsed.Path, "/")
	return trimmedPath == remoteTransferRelayPathSuffix || strings.HasSuffix(trimmedPath, remoteTransferRelayPathSuffix)
}

// NormalizeRemoteTransferRelayBaseURL validates and normalizes an external
// transfer relay base URL (for example https://api.kombify.io or
// https://api.kombify.io/v1/internal/transfer-relay).
func NormalizeRemoteTransferRelayBaseURL(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("remote transfer relay base URL is required")
	}
	if err := stackkitcommand.ValidateApplicationTransferRelayURL(trimmed, true); err != nil {
		return "", err
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" {
		return "", errors.New("remote transfer relay base URL is invalid")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("remote transfer relay base URL must not include query or fragment")
	}
	trimmedPath := strings.TrimRight(parsed.Path, "/")
	if trimmedPath == "" {
		parsed.Path = remoteTransferRelayPathSuffix
	} else {
		parsed.Path = trimmedPath
	}
	return strings.TrimRight(parsed.String(), "/"), nil
}

// TransferRelayPointsToRender reports whether raw points at this Render host
// (its public origin, Render external URL/hostname, or any *.onrender.com host)
// and therefore violates the Render Download Prohibition.
func TransferRelayPointsToRender(raw, publicOrigin string) bool {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return false
	}
	if strings.HasSuffix(host, ".onrender.com") {
		return true
	}
	if renderHost := strings.ToLower(strings.TrimSpace(os.Getenv("RENDER_EXTERNAL_HOSTNAME"))); renderHost != "" && host == renderHost {
		return true
	}
	for _, candidate := range []string{publicOrigin, os.Getenv("RENDER_EXTERNAL_URL")} {
		other, parseErr := url.Parse(strings.TrimSpace(candidate))
		if parseErr != nil || other.Host == "" {
			continue
		}
		// Hostname only: the same host on another port or scheme is still
		// this Render service.
		if strings.EqualFold(parsed.Hostname(), other.Hostname()) {
			return true
		}
	}
	return false
}

func transferRelayReusesSharedServiceSecret(secret string) bool {
	if secret == "" {
		return false
	}
	if secret == strings.TrimSpace(os.Getenv("SERVICE_AUTH_SECRET")) {
		return true
	}
	return secret == strings.TrimSpace(os.Getenv("SERVICE_AUTH_SECRET_NEXT"))
}

// IsRemote reports whether this store delegates ciphertext staging to an
// external non-Render transfer relay control plane.
func (s *TransferRelayStore) IsRemote() bool {
	return s != nil && s.remote
}

// Close stops background expiry sweeps and removes any staged ciphertext files
// and any auto-created temporary staging directory.
func (s *TransferRelayStore) Close() {
	if s == nil || s.remote {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.stopCh)
	var files []string
	for key, slot := range s.slots {
		if slot.filePath != "" {
			files = append(files, slot.filePath)
		}
		delete(s.slots, key)
	}
	s.totalStagedBytes = 0
	autoDir := s.autoDir
	dir := s.dir
	s.mu.Unlock()
	for _, f := range files {
		_ = os.Remove(f)
	}
	if autoDir && dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// BaseURL returns the configured relay origin.
func (s *TransferRelayStore) BaseURL() string {
	if s == nil {
		return ""
	}
	return s.baseURL
}

func relaySlotKey(transferID, shaHex string) string {
	return transferID + "\x00" + shaHex
}

func randomRelayToken() (string, [32]byte, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", [32]byte{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	return token, sha256.Sum256([]byte(token)), nil
}

func (s *TransferRelayStore) subStagedBytesLocked(n int64) {
	if n <= 0 {
		return
	}
	s.totalStagedBytes -= n
	if s.totalStagedBytes < 0 {
		s.totalStagedBytes = 0
	}
}

// Presigned reports a relay whose slots are presigned object URLs: minted
// before the export, used by the nodes without a bearer token.
func (s *TransferRelayStore) Presigned() bool {
	return s != nil && s.remote
}

// ReleaseSlot deletes any staged ciphertext and removes the relay slot.
func (s *TransferRelayStore) ReleaseSlot(slot jobs.TransferRelaySlot) {
	if s == nil {
		return
	}
	if s.remote {
		s.releaseRemoteSlot(slot.SlotID)
		return
	}
	transferID := strings.TrimSpace(slot.TransferID)
	shaHex := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(slot.ArchiveSHA256), "sha256:"))
	key := relaySlotKey(transferID, shaHex)
	s.mu.Lock()
	record, ok := s.slots[key]
	var filePath string
	if ok {
		s.subStagedBytesLocked(record.size)
		filePath = record.filePath
		delete(s.slots, key)
	}
	s.mu.Unlock()
	if filePath != "" {
		_ = os.Remove(filePath)
	}
}

// markSlotFailed transitions an active upload slot to relaySlotFailed so any
// waiting downloader receives 410 Gone immediately instead of retrying until timeout.
func (s *TransferRelayStore) markSlotFailed(key string, expected *transferRelaySlotRecord) {
	if s == nil {
		return
	}
	s.mu.Lock()
	var filePath string
	if current, ok := s.slots[key]; ok && current == expected {
		s.subStagedBytesLocked(current.size)
		filePath = current.filePath
		current.filePath = ""
		current.size = 0
		current.state = relaySlotFailed
	}
	s.mu.Unlock()
	if filePath != "" {
		_ = os.Remove(filePath)
	}
}

func (s *TransferRelayStore) evictExpiredLocked(now time.Time) []string {
	var files []string
	for key, slot := range s.slots {
		if !now.After(slot.expiresAt) {
			continue
		}
		if (slot.state == relaySlotUploading || slot.state == relaySlotDownloading) &&
			!now.After(slot.expiresAt.Add(transferRelayActiveGrace)) {
			continue
		}
		s.subStagedBytesLocked(slot.size)
		if slot.filePath != "" {
			files = append(files, slot.filePath)
		}
		delete(s.slots, key)
	}
	return files
}

func (s *TransferRelayStore) sweepLoop() {
	ticker := time.NewTicker(transferRelaySweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.mu.Lock()
			files := s.evictExpiredLocked(s.now())
			s.mu.Unlock()
			removeFilesBestEffort(files)
		}
	}
}

func removeFilesBestEffort(paths []string) {
	for _, p := range paths {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}
