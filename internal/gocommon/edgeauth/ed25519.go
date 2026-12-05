package edgeauth

import (
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
)

type edgePublicKeyCacheEntry struct {
	raw  string
	keys map[string]ed25519.PublicKey
}

const maxEdgePublicKeyCacheEntries = 32

var (
	edgePublicKeyHot   atomic.Pointer[edgePublicKeyCacheEntry]
	edgePublicKeyMu    sync.RWMutex
	edgePublicKeyCache = map[string]map[string]ed25519.PublicKey{}
)

// parseEdgePublicKeysCached returns a read-only map of parsed Ed25519 public
// keys for raw. Results are keyed by the exact raw string so key rotation takes
// effect immediately; parse failures are never cached.
func parseEdgePublicKeysCached(raw string) (map[string]ed25519.PublicKey, error) {
	if raw == "" {
		return nil, nil
	}
	if entry := edgePublicKeyHot.Load(); entry != nil && entry.raw == raw {
		return entry.keys, nil
	}
	edgePublicKeyMu.RLock()
	cached, ok := edgePublicKeyCache[raw]
	edgePublicKeyMu.RUnlock()
	if ok {
		edgePublicKeyHot.Store(&edgePublicKeyCacheEntry{raw: raw, keys: cached})
		return cached, nil
	}
	keys, err := parseEdgePublicKeys(raw)
	if err != nil {
		return nil, err
	}
	edgePublicKeyMu.Lock()
	if len(edgePublicKeyCache) >= maxEdgePublicKeyCacheEntries {
		clear(edgePublicKeyCache)
	}
	edgePublicKeyCache[raw] = keys
	edgePublicKeyMu.Unlock()
	edgePublicKeyHot.Store(&edgePublicKeyCacheEntry{raw: raw, keys: keys})
	return keys, nil
}

// parseEdgePublicKeys parses "kid=base64url,kid2=base64url". A malformed
// entry fails the whole set so a typo never silently disables verification.
func parseEdgePublicKeys(raw string) (map[string]ed25519.PublicKey, error) {
	keys := map[string]ed25519.PublicKey{}
	for raw != "" {
		var entry string
		entry, raw, _ = strings.Cut(raw, ",")
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		kid, encoded, ok := strings.Cut(entry, "=")
		kid, encoded = strings.TrimSpace(kid), strings.TrimRight(strings.TrimSpace(encoded), "=")
		key, err := base64.RawURLEncoding.DecodeString(encoded)
		if !ok || kid == "" || err != nil || len(key) != ed25519.PublicKeySize {
			return nil, ErrEdgePublicKeyInvalid
		}
		keys[kid] = ed25519.PublicKey(key)
	}
	return keys, nil
}

// verifyEd25519Envelope checks a "<kid>.<base64url signature>" value.
// Returns nil when valid, ErrEdgeUnknownKeyID when the signed key id is absent
// from the origin's configured key set (key-split / rotation fault), and
// edge_signature_invalid when the key is known but the signature does not match.
func verifyEd25519Envelope(keys map[string]ed25519.PublicKey, presented, payload string) error {
	kid, encoded, ok := strings.Cut(presented, ".")
	if !ok {
		return fmt.Errorf("edge_signature_invalid")
	}
	key, known := keys[strings.TrimSpace(kid)]
	if !known {
		return ErrEdgeUnknownKeyID
	}
	encoded = strings.TrimSpace(encoded)
	if len(encoded) != base64.RawURLEncoding.EncodedLen(ed25519.SignatureSize) {
		return fmt.Errorf("edge_signature_invalid")
	}
	var sigBuf [ed25519.SignatureSize]byte
	var encBuf [86]byte
	copy(encBuf[:], encoded)
	n, err := base64.RawURLEncoding.Decode(sigBuf[:], encBuf[:])
	if err != nil || n != ed25519.SignatureSize {
		return fmt.Errorf("edge_signature_invalid")
	}
	if !ed25519.Verify(key, []byte(payload), sigBuf[:]) {
		return fmt.Errorf("edge_signature_invalid")
	}
	return nil
}
