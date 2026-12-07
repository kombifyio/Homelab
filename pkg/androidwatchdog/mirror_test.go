package androidwatchdog

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/guardpower"
)

func TestMirrorSignatureDigestAndCap(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	nowFn := func() time.Time { return now }
	p := &guardpower.PowerReport{
		SchemaVersion: guardpower.ReportSchema,
		SourceEpoch:   "epoch",
		ObservedAt:    now,
		State:         guardpower.StateLine,
		Phase:         guardpower.PhaseIdle,
		Source:        guardpower.Source{Driver: "nut"},
		Evidence:      guardpower.EvidenceRef,
	}
	data := []byte("ciphertext")
	m, err := BuildMirrorManifest("hl-1", "node-1", 1, "gen-1", bytes.NewReader(data), p, now, nowFn, priv)
	if err != nil {
		t.Fatal(err)
	}
	if err = VerifyMirrorManifest(m, "hl-1", "node-1", 0, bytes.NewReader(data), pub); err != nil {
		t.Fatal(err)
	}
	// Rollback / same-sequence replay must fail closed.
	if VerifyMirrorManifest(m, "hl-1", "node-1", 1, bytes.NewReader(data), pub) == nil {
		t.Fatal("replayed sequence accepted")
	}
	// Cross-homelab or cross-node binding mismatch must fail closed.
	if VerifyMirrorManifest(m, "hl-other", "node-1", 0, bytes.NewReader(data), pub) == nil {
		t.Fatal("wrong homelab accepted")
	}
	if VerifyMirrorManifest(m, "hl-1", "node-1", 0, bytes.NewReader([]byte("tampered")), pub) == nil {
		t.Fatal("tampered archive accepted")
	}
	m.Size = MaxMirrorBytes + 1
	m.Signature = ed25519.Sign(priv, m.canonicalBytes())
	if VerifyMirrorManifest(m, "hl-1", "node-1", 0, bytes.NewReader(data), pub) == nil {
		t.Fatal("oversize archive accepted")
	}
	if _, err = BuildMirrorManifest("hl-1", "node-1", 2, "gen-2", bytes.NewReader(data), p, now.Add(-4*time.Minute), nowFn, priv); err == nil {
		t.Fatal("stale power accepted")
	}
}

func TestMirrorManifestCompactJWS(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("age-encryption.org/v1\nciphertext"))
	claims := MirrorManifestClaims{"sat", "emergency-export", 1, hex.EncodeToString(hash[:]), 1024}
	token, err := SignMirrorManifestJWS(claims, key)
	if err != nil {
		t.Fatal(err)
	}
	actual, err := VerifyMirrorManifestJWS(token, "sat", &key.PublicKey)
	if err != nil || actual != claims {
		t.Fatalf("manifest: %+v %v", actual, err)
	}
	if _, err := VerifyMirrorManifestJWS(token, "foreign", &key.PublicKey); err == nil {
		t.Fatal("foreign manifest accepted")
	}
	claims.Generation = 0
	if _, err := SignMirrorManifestJWS(claims, key); err == nil {
		t.Fatal("non-positive generation signed")
	}
	claims.Generation = 1
	claims.SizeBytes = MaxMirrorBytes + 1
	if _, err := SignMirrorManifestJWS(claims, key); err == nil {
		t.Fatal("oversized manifest signed")
	}
	claims.SizeBytes = 1024
	claims.Kind = "plaintext"
	if _, err := SignMirrorManifestJWS(claims, key); err == nil {
		t.Fatal("wrong kind signed")
	}
	claims.Kind = "emergency-export"
	claims.ArchiveSHA256 = "bad"
	if _, err := SignMirrorManifestJWS(claims, key); err == nil {
		t.Fatal("bad digest signed")
	}
}
