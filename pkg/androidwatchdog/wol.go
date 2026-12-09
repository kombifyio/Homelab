package androidwatchdog

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/safeconv"
)

const (
	MaxCachedOwnerKeyAge = 90 * 24 * time.Hour
	MaxWoLChallengeTTL   = 5 * time.Minute
	MinWoLNonceLen       = 16
	MaxWoLNonceLen       = 128

	domainWoLAllowlist = "kombify.android-watchdog.wol-allowlist.v1\x00"
	domainWoLOwnerKey  = "kombify.android-watchdog.owner-key.v1\x00"
	domainWoLChallenge = "kombify.android-watchdog.wol-challenge.v1\x00"
)

var (
	ErrWoLAllowlistInvalid = errors.New("androidwatchdog: wol mac allowlist invalid")
	ErrWoLTargetNotAllowed = errors.New("androidwatchdog: wol target mac not in authority allowlist")
	ErrWoLOwnerKeyInvalid  = errors.New("androidwatchdog: authority-signed owner key invalid or expired")
	ErrWoLChallengeInvalid = errors.New("androidwatchdog: wol challenge invalid, expired or replayed")
)

func appendLenPrefixed(buf *bytes.Buffer, b []byte) {
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], safeconv.LenUint32(len(b)))
	buf.Write(lenBuf[:])
	buf.Write(b)
}

func appendInt64(buf *bytes.Buffer, v int64) {
	// #nosec G115 -- the manifest signing format is the two's-complement big-endian encoding of v; reinterpreting the bits is the specified behavior.
	appendUint64(buf, uint64(v))
}

func appendUint64(buf *bytes.Buffer, v uint64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], v)
	buf.Write(b[:])
}

// normalizeUnicastMAC parses and normalizes a 6-byte unicast MAC, rejecting
// broadcast, multicast, and all-zero addresses.
func normalizeUnicastMAC(raw string) (string, error) {
	hw, err := net.ParseMAC(strings.TrimSpace(raw))
	if err != nil || len(hw) != 6 {
		return "", ErrWoLAllowlistInvalid
	}
	if hw[0]&1 != 0 {
		return "", ErrWoLAllowlistInvalid // multicast or broadcast (ff:ff:ff:ff:ff:ff)
	}
	allZero := true
	for _, b := range hw {
		if b != 0 {
			allZero = false
			break
		}
	}
	if allZero {
		return "", ErrWoLAllowlistInvalid
	}
	return strings.ToLower(hw.String()), nil
}

// SignedMACAllowlist is issued and signed by the Homelab Authority and cached
// on the satellite so offline WoL can only target explicitly enrolled servers.
type SignedMACAllowlist struct {
	HomelabID string    `json:"homelab_id"`
	MACs      []string  `json:"macs"`
	IssuedAt  time.Time `json:"issued_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Signature []byte    `json:"signature"`
}

func (a SignedMACAllowlist) canonicalBytes() ([]byte, error) {
	norm := make([]string, 0, len(a.MACs))
	for _, m := range a.MACs {
		nm, err := normalizeUnicastMAC(m)
		if err != nil {
			return nil, err
		}
		norm = append(norm, nm)
	}
	slices.Sort(norm)
	norm = slices.Compact(norm)
	if len(norm) == 0 {
		return nil, ErrWoLAllowlistInvalid
	}
	var buf bytes.Buffer
	buf.WriteString(domainWoLAllowlist)
	appendLenPrefixed(&buf, []byte(a.HomelabID))
	appendInt64(&buf, int64(len(norm)))
	for _, m := range norm {
		appendLenPrefixed(&buf, []byte(m))
	}
	appendInt64(&buf, a.IssuedAt.UTC().Unix())
	appendInt64(&buf, a.ExpiresAt.UTC().Unix())
	return buf.Bytes(), nil
}

// SignMACAllowlist creates an Authority-signed WoL target MAC allowlist.
func SignMACAllowlist(homelabID string, macs []string, issuedAt, expiresAt time.Time, authorityKey ed25519.PrivateKey) (SignedMACAllowlist, error) {
	if homelabID == "" || len(macs) == 0 || len(authorityKey) != ed25519.PrivateKeySize || issuedAt.IsZero() || !expiresAt.After(issuedAt) {
		return SignedMACAllowlist{}, ErrWoLAllowlistInvalid
	}
	a := SignedMACAllowlist{
		HomelabID: homelabID,
		MACs:      append([]string(nil), macs...),
		IssuedAt:  issuedAt.UTC().Truncate(time.Second),
		ExpiresAt: expiresAt.UTC().Truncate(time.Second),
	}
	p, err := a.canonicalBytes()
	if err != nil {
		return SignedMACAllowlist{}, err
	}
	a.Signature = ed25519.Sign(authorityKey, p)
	return a, nil
}

// VerifyMACAllowlist validates the Authority signature, expiry, and target MAC membership.
func VerifyMACAllowlist(a SignedMACAllowlist, targetMAC string, authorityPub ed25519.PublicKey, now time.Time) error {
	if len(authorityPub) != ed25519.PublicKeySize || a.HomelabID == "" || a.IssuedAt.IsZero() || !a.ExpiresAt.After(a.IssuedAt) {
		return ErrWoLAllowlistInvalid
	}
	if now.Before(a.IssuedAt) || !now.Before(a.ExpiresAt) {
		return ErrWoLAllowlistInvalid
	}
	p, err := a.canonicalBytes()
	if err != nil || !ed25519.Verify(authorityPub, p, a.Signature) {
		return ErrWoLAllowlistInvalid
	}
	normTarget, err := normalizeUnicastMAC(targetMAC)
	if err != nil {
		return ErrWoLTargetNotAllowed
	}
	for _, m := range a.MACs {
		nm, _ := normalizeUnicastMAC(m)
		if nm == normTarget {
			return nil
		}
	}
	return ErrWoLTargetNotAllowed
}

// SignedOwnerKey binds an Authority-enrolled hardware-backed Owner public key
// (PKIX DER: Ed25519 or ECDSA P-256) cached on the satellite with a hard <= 90-day expiry.
// Every field is authenticated by AuthoritySignature so local cache tampering fails closed.
type SignedOwnerKey struct {
	HomelabID          string    `json:"homelab_id"`
	OwnerSub           string    `json:"owner_sub"`
	PublicKeyPKIX      []byte    `json:"public_key_pkix"`
	EnrolledAt         time.Time `json:"enrolled_at"`
	ExpiresAt          time.Time `json:"expires_at"`
	AuthoritySignature []byte    `json:"authority_signature"`
}

func (k SignedOwnerKey) canonicalBytes() []byte {
	var buf bytes.Buffer
	buf.WriteString(domainWoLOwnerKey)
	appendLenPrefixed(&buf, []byte(k.HomelabID))
	appendLenPrefixed(&buf, []byte(k.OwnerSub))
	appendLenPrefixed(&buf, k.PublicKeyPKIX)
	appendInt64(&buf, k.EnrolledAt.UTC().Unix())
	appendInt64(&buf, k.ExpiresAt.UTC().Unix())
	return buf.Bytes()
}

func parseSupportedOwnerPublicKey(pkixDER []byte) (crypto.PublicKey, error) {
	pub, err := x509.ParsePKIXPublicKey(pkixDER)
	if err != nil {
		return nil, ErrWoLOwnerKeyInvalid
	}
	switch k := pub.(type) {
	case ed25519.PublicKey:
		if len(k) != ed25519.PublicKeySize {
			return nil, ErrWoLOwnerKeyInvalid
		}
		return k, nil
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() {
			return nil, ErrWoLOwnerKeyInvalid
		}
		return k, nil
	default:
		return nil, ErrWoLOwnerKeyInvalid
	}
}

// SignOwnerKey creates an Authority-signed cached Owner key record (<= 90-day TTL).
func SignOwnerKey(homelabID, ownerSub string, ownerPub crypto.PublicKey, enrolledAt, expiresAt time.Time, authorityKey ed25519.PrivateKey) (SignedOwnerKey, error) {
	if homelabID == "" || ownerSub == "" || len(authorityKey) != ed25519.PrivateKeySize || enrolledAt.IsZero() || !expiresAt.After(enrolledAt) || expiresAt.Sub(enrolledAt) > MaxCachedOwnerKeyAge {
		return SignedOwnerKey{}, ErrWoLOwnerKeyInvalid
	}
	pkixDER, err := x509.MarshalPKIXPublicKey(ownerPub)
	if err != nil {
		return SignedOwnerKey{}, ErrWoLOwnerKeyInvalid
	}
	if _, err := parseSupportedOwnerPublicKey(pkixDER); err != nil {
		return SignedOwnerKey{}, err
	}
	k := SignedOwnerKey{
		HomelabID:     homelabID,
		OwnerSub:      ownerSub,
		PublicKeyPKIX: pkixDER,
		EnrolledAt:    enrolledAt.UTC().Truncate(time.Second),
		ExpiresAt:     expiresAt.UTC().Truncate(time.Second),
	}
	k.AuthoritySignature = ed25519.Sign(authorityKey, k.canonicalBytes())
	return k, nil
}

// VerifySignedOwnerKey verifies the Authority signature, key algorithm, homelab binding, and <= 90 d window.
func VerifySignedOwnerKey(k SignedOwnerKey, expectedHomelabID string, authorityPub ed25519.PublicKey, now time.Time) (crypto.PublicKey, error) {
	if len(authorityPub) != ed25519.PublicKeySize || expectedHomelabID == "" || k.HomelabID != expectedHomelabID || k.OwnerSub == "" || len(k.PublicKeyPKIX) == 0 {
		return nil, ErrWoLOwnerKeyInvalid
	}
	if k.EnrolledAt.IsZero() || !k.ExpiresAt.After(k.EnrolledAt) || k.ExpiresAt.Sub(k.EnrolledAt) > MaxCachedOwnerKeyAge {
		return nil, ErrWoLOwnerKeyInvalid
	}
	if !ed25519.Verify(authorityPub, k.canonicalBytes(), k.AuthoritySignature) {
		return nil, ErrWoLOwnerKeyInvalid
	}
	if now.Before(k.EnrolledAt) || !now.Before(k.ExpiresAt) {
		return nil, ErrWoLOwnerKeyInvalid
	}
	return parseSupportedOwnerPublicKey(k.PublicKeyPKIX)
}

// WoLChallenge is a satellite-generated single-use offline challenge bound to
// a specific SatelliteID and signed by the Owner's enrolled personal Companion key.
type WoLChallenge struct {
	HomelabID      string    `json:"homelab_id"`
	SatelliteID    string    `json:"satellite_id"`
	TargetMAC      string    `json:"target_mac"`
	ChallengeNonce string    `json:"challenge_nonce"`
	IssuedAt       time.Time `json:"issued_at"`
	ExpiresAt      time.Time `json:"expires_at"`
}

func (c WoLChallenge) canonicalBytes() ([]byte, error) {
	nm, err := normalizeUnicastMAC(c.TargetMAC)
	if err != nil {
		return nil, ErrWoLChallengeInvalid
	}
	var buf bytes.Buffer
	buf.WriteString(domainWoLChallenge)
	appendLenPrefixed(&buf, []byte(c.HomelabID))
	appendLenPrefixed(&buf, []byte(c.SatelliteID))
	appendLenPrefixed(&buf, []byte(nm))
	appendLenPrefixed(&buf, []byte(c.ChallengeNonce))
	appendInt64(&buf, c.IssuedAt.UTC().Unix())
	appendInt64(&buf, c.ExpiresAt.UTC().Unix())
	return buf.Bytes(), nil
}

// SignWoLChallenge signs a single-use WoL challenge with an Owner Ed25519 or ECDSA P-256 key.
func SignWoLChallenge(c WoLChallenge, ownerSigner crypto.Signer, randReader func([]byte) (int, error)) ([]byte, error) {
	if randReader == nil {
		randReader = rand.Reader.Read
	}
	if ownerSigner == nil || c.HomelabID == "" || c.SatelliteID == "" || len(c.ChallengeNonce) < MinWoLNonceLen || len(c.ChallengeNonce) > MaxWoLNonceLen || c.IssuedAt.IsZero() || !c.ExpiresAt.After(c.IssuedAt) {
		return nil, ErrWoLChallengeInvalid
	}
	c.IssuedAt = c.IssuedAt.UTC().Truncate(time.Second)
	c.ExpiresAt = c.ExpiresAt.UTC().Truncate(time.Second)
	p, err := c.canonicalBytes()
	if err != nil {
		return nil, err
	}
	switch k := ownerSigner.(type) {
	case ed25519.PrivateKey:
		return ed25519.Sign(k, p), nil
	case *ecdsa.PrivateKey:
		if k.Curve != elliptic.P256() {
			return nil, ErrWoLChallengeInvalid
		}
		h := sha256.Sum256(p)
		return ecdsa.SignASN1(readerFunc(randReader), k, h[:])
	default:
		return nil, ErrWoLChallengeInvalid
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func verifyOwnerChallengeSig(pub crypto.PublicKey, payload, sig []byte) bool {
	switch k := pub.(type) {
	case ed25519.PublicKey:
		return ed25519.Verify(k, payload, sig)
	case *ecdsa.PublicKey:
		h := sha256.Sum256(payload)
		return ecdsa.VerifyASN1(k, h[:], sig)
	default:
		return false
	}
}

// WoLReplayGuard prevents replay of single-use offline WoL challenges scoped by satellite ID.
type WoLReplayGuard struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func NewWoLReplayGuard() *WoLReplayGuard {
	return &WoLReplayGuard{seen: make(map[string]time.Time)}
}

func (g *WoLReplayGuard) consume(satelliteID, nonce string, expiresAt, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	for k, exp := range g.seen {
		if !now.Before(exp) {
			delete(g.seen, k)
		}
	}
	key := satelliteID + "\x00" + nonce
	if _, exists := g.seen[key]; exists {
		return false
	}
	g.seen[key] = expiresAt
	return true
}

// VerifyOfflineWoLApproval enforces all offline WoL invariants (Authority + WAN down):
// 1. Authority-signed MAC allowlist is valid and contains TargetMAC.
// 2. Authority-signed Owner key is valid, authentic, unexpired, and bounded to <= 90 days.
// 3. Challenge is bound to expectedSatelliteID, single-use, <= 5 min TTL, unexpired, signed by the Owner key (Ed25519 or P-256), and not replayed.
func VerifyOfflineWoLApproval(
	expectedSatelliteID string,
	allowlist SignedMACAllowlist,
	authorityPub ed25519.PublicKey,
	ownerKey SignedOwnerKey,
	challenge WoLChallenge,
	ownerSig []byte,
	guard *WoLReplayGuard,
	now time.Time,
) error {
	if guard == nil || expectedSatelliteID == "" {
		return ErrWoLChallengeInvalid
	}
	if err := VerifyMACAllowlist(allowlist, challenge.TargetMAC, authorityPub, now); err != nil {
		return err
	}
	pub, err := VerifySignedOwnerKey(ownerKey, allowlist.HomelabID, authorityPub, now)
	if err != nil {
		return err
	}
	if challenge.HomelabID != allowlist.HomelabID || challenge.SatelliteID != expectedSatelliteID || len(challenge.ChallengeNonce) < MinWoLNonceLen || len(challenge.ChallengeNonce) > MaxWoLNonceLen {
		return ErrWoLChallengeInvalid
	}
	if challenge.IssuedAt.IsZero() || !challenge.ExpiresAt.After(challenge.IssuedAt) || challenge.ExpiresAt.Sub(challenge.IssuedAt) > MaxWoLChallengeTTL {
		return ErrWoLChallengeInvalid
	}
	if now.Before(challenge.IssuedAt) || !now.Before(challenge.ExpiresAt) {
		return ErrWoLChallengeInvalid
	}
	p, err := challenge.canonicalBytes()
	if err != nil || !verifyOwnerChallengeSig(pub, p, ownerSig) {
		return ErrWoLChallengeInvalid
	}
	if !guard.consume(expectedSatelliteID, challenge.ChallengeNonce, challenge.ExpiresAt, now) {
		return ErrWoLChallengeInvalid
	}
	return nil
}
