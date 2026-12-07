package androidwatchdog

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"time"

	"github.com/kombifyio/homelab/pkg/guardpower"
)

const (
	MaxMirrorBytes       int64 = 2_000_000_000
	domainMirrorManifest       = "kombify.android-watchdog.mirror-manifest.v1\x00"
)

var ErrMirror = errors.New("androidwatchdog: mirror covers nothing")

type MirrorManifest struct {
	HomelabID     string `json:"homelab_id"`
	NodeID        string `json:"node_id"`
	Sequence      uint64 `json:"sequence"`
	Generation    string `json:"generation"`
	ArchiveSHA256 string `json:"archiveSHA256"`
	Size          int64  `json:"size"`
	Signature     []byte `json:"signature"`
}

func (m MirrorManifest) canonicalBytes() []byte {
	var buf bytes.Buffer
	buf.WriteString(domainMirrorManifest)
	appendLenPrefixed(&buf, []byte(m.HomelabID))
	appendLenPrefixed(&buf, []byte(m.NodeID))
	appendInt64(&buf, int64(m.Sequence))
	appendLenPrefixed(&buf, []byte(m.Generation))
	appendLenPrefixed(&buf, []byte(m.ArchiveSHA256))
	appendInt64(&buf, m.Size)
	return buf.Bytes()
}

func archiveDigest(r io.Reader) (int64, string, error) {
	if r == nil {
		return 0, "", ErrMirror
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, MaxMirrorBytes+1))
	if err != nil || n > MaxMirrorBytes || n == 0 {
		return 0, "", ErrMirror
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func powerSafeForMirror(report *guardpower.PowerReport, receivedAt, now time.Time) bool {
	if report == nil || receivedAt.IsZero() || receivedAt.After(now) || report.Validate(now) != nil {
		return false
	}
	view := guardpower.Project(report, receivedAt, now)
	return view.State == guardpower.StateLine && view.Phase == guardpower.PhaseIdle && !view.OnBattery && view.HostRequestedAt == nil
}

// BuildMirrorManifest only signs a completed ciphertext archive when Guard's
// own validated report is fresh and confirms normal line power and idle phase
// both before and after hashing the archive.
func BuildMirrorManifest(
	homelabID, nodeID string,
	sequence uint64,
	generation string,
	archive io.Reader,
	report *guardpower.PowerReport,
	receivedAt time.Time,
	nowFn func() time.Time,
	key ed25519.PrivateKey,
) (MirrorManifest, error) {
	if homelabID == "" || nodeID == "" || sequence == 0 || generation == "" || len(key) != ed25519.PrivateKeySize || nowFn == nil {
		return MirrorManifest{}, ErrMirror
	}
	if !powerSafeForMirror(report, receivedAt, nowFn()) {
		return MirrorManifest{}, ErrMirror
	}
	size, digest, err := archiveDigest(archive)
	if err != nil {
		return MirrorManifest{}, err
	}
	// Re-check guardpower freshness after hashing so a shutdown starting mid-hash fails closed.
	if !powerSafeForMirror(report, receivedAt, nowFn()) {
		return MirrorManifest{}, ErrMirror
	}
	m := MirrorManifest{
		HomelabID:     homelabID,
		NodeID:        nodeID,
		Sequence:      sequence,
		Generation:    generation,
		ArchiveSHA256: digest,
		Size:          size,
	}
	m.Signature = ed25519.Sign(key, m.canonicalBytes())
	return m, nil
}

// VerifyMirrorManifest checks signature, homelab/node binding, strict monotonic sequence
// (> heldSequence, preventing rollback replay), size cap, and SHA-256 digest.
func VerifyMirrorManifest(m MirrorManifest, expectedHomelabID, expectedNodeID string, heldSequence uint64, archive io.Reader, key ed25519.PublicKey) error {
	if len(key) != ed25519.PublicKeySize || expectedHomelabID == "" || expectedNodeID == "" {
		return ErrMirror
	}
	if m.HomelabID != expectedHomelabID || m.NodeID != expectedNodeID || m.Sequence == 0 || m.Sequence <= heldSequence || m.Generation == "" || m.Size <= 0 || m.Size > MaxMirrorBytes {
		return ErrMirror
	}
	if !ed25519.Verify(key, m.canonicalBytes(), m.Signature) {
		return ErrMirror
	}
	n, digest, err := archiveDigest(archive)
	if err != nil || n != m.Size || digest != m.ArchiveSHA256 {
		return ErrMirror
	}
	return nil
}
