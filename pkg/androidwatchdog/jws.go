package androidwatchdog

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"strings"
	"time"
)

const (
	WakeAllowlistJWSType  = "kombify-wake-allowlist+jwt"
	OwnerKeyJWSType       = "kombify-owner-key+jwt"
	WakeApprovalJWSType   = "kombify-wake-approval+jwt"
	MirrorManifestJWSType = "kombify-mirror-manifest+jwt"
)

var ErrJWS = errors.New("androidwatchdog: invalid continuity JWS")

type WakeTarget struct {
	MAC   string `json:"mac"`
	Label string `json:"label"`
}
type WakeAllowlistClaims struct {
	SatelliteID string       `json:"satellite_id"`
	ExpiresAt   int64        `json:"exp"`
	Targets     []WakeTarget `json:"targets"`
}
type OwnerKeyClaims struct {
	SatelliteID  string `json:"satellite_id"`
	JWK          string `json:"jwk"`
	EnrolledAtMS int64  `json:"enrolled_at_ms"`
	ValidUntilMS int64  `json:"valid_until_ms"`
}
type WakeApprovalClaims struct {
	Action         string `json:"action"`
	SatelliteID    string `json:"satellite_id"`
	TargetMAC      string `json:"target_mac"`
	ChallengeNonce string `json:"challenge_nonce"`
	ExpiresAt      int64  `json:"expires_at"`
}
type MirrorManifestClaims struct {
	SatelliteID   string `json:"satellite_id"`
	Kind          string `json:"kind"`
	Generation    int64  `json:"generation"`
	ArchiveSHA256 string `json:"archive_sha256"`
	SizeBytes     int64  `json:"size_bytes"`
}
type publicJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func p256Coords(key *ecdsa.PublicKey) ([]byte, []byte, bool) {
	//lint:ignore SA1019 (*ecdsa.PublicKey).Bytes panics on nil X/Y coordinates in Go 1.27
	if key == nil || key.Curve != elliptic.P256() || key.X == nil || key.Y == nil {
		return nil, nil, false
	}
	raw, err := key.Bytes()
	if err != nil || len(raw) != 65 || raw[0] != 0x04 {
		return nil, nil, false
	}
	return raw[1:33], raw[33:65], true
}
func validP256(key *ecdsa.PublicKey) bool {
	_, _, ok := p256Coords(key)
	return ok
}
func PublicJWK(key *ecdsa.PublicKey) (string, error) {
	x, y, ok := p256Coords(key)
	if !ok {
		return "", ErrJWS
	}
	b, err := json.Marshal(publicJWK{"EC", "P-256", base64.RawURLEncoding.EncodeToString(x), base64.RawURLEncoding.EncodeToString(y)})
	return string(b), err
}
func ParsePublicJWK(raw string) (*ecdsa.PublicKey, error) {
	var jwk publicJWK
	if strictJSON([]byte(raw), &jwk) != nil || jwk.Kty != "EC" || jwk.Crv != "P-256" {
		return nil, ErrJWS
	}
	x, ex := base64.RawURLEncoding.Strict().DecodeString(jwk.X)
	y, ey := base64.RawURLEncoding.Strict().DecodeString(jwk.Y)
	if ex != nil || ey != nil || len(x) != 32 || len(y) != 32 {
		return nil, ErrJWS
	}
	uncompressed := make([]byte, 65)
	uncompressed[0] = 0x04
	copy(uncompressed[1:33], x)
	copy(uncompressed[33:65], y)
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
	if err != nil {
		return nil, ErrJWS
	}
	return key, nil
}

// signES256 uses RFC 7515's fixed-width R || S signature, not ASN.1 DER.
func signES256(typ string, claims any, key *ecdsa.PrivateKey) (string, error) {
	if key == nil || !validP256(&key.PublicKey) {
		return "", ErrJWS
	}
	header, _ := json.Marshal(struct {
		Alg string `json:"alg"`
		Typ string `json:"typ"`
	}{"ES256", typ})
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
func verifyES256(token, typ string, claims any, key *ecdsa.PublicKey) error {
	if !validP256(key) || len(token) > 64<<10 {
		return ErrJWS
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return ErrJWS
	}
	header, eh := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	payload, ep := base64.RawURLEncoding.Strict().DecodeString(parts[1])
	sig, es := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if eh != nil || ep != nil || es != nil || len(sig) != 64 {
		return ErrJWS
	}
	var h struct {
		Alg  string   `json:"alg"`
		Typ  string   `json:"typ"`
		Crit []string `json:"crit,omitempty"`
	}
	if strictJSON(header, &h) != nil || h.Alg != "ES256" || h.Typ != typ || len(h.Crit) != 0 {
		return ErrJWS
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) || strictJSON(payload, claims) != nil {
		return ErrJWS
	}
	return nil
}

// strictJSON rejects duplicate fields and trailing values as well as unknown fields.
func strictJSON(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	var walk func() error
	walk = func() error {
		token, err := d.Token()
		if err != nil {
			return err
		}
		delim, ok := token.(json.Delim)
		if !ok {
			return nil
		}
		seen := map[string]bool{}
		for d.More() {
			if delim == '{' {
				k, err := d.Token()
				if err != nil {
					return err
				}
				name, ok := k.(string)
				if !ok || seen[name] {
					return ErrJWS
				}
				seen[name] = true
			}
			if err := walk(); err != nil {
				return err
			}
		}
		_, err = d.Token()
		return err
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrJWS
	}
	d = json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode(out)
}
func (c WakeAllowlistClaims) validate(now time.Time) error {
	if c.SatelliteID == "" || c.ExpiresAt <= now.Unix() || c.ExpiresAt > now.Add(MaxCachedOwnerKeyAge).Unix() || c.Targets == nil {
		return ErrJWS
	}
	for _, t := range c.Targets {
		if _, err := normalizeUnicastMAC(t.MAC); err != nil {
			return ErrJWS
		}
	}
	return nil
}
func (c OwnerKeyClaims) validate(now time.Time) error {
	if c.SatelliteID == "" || c.EnrolledAtMS <= 0 || c.EnrolledAtMS > now.UnixMilli() || c.ValidUntilMS <= now.UnixMilli() || c.ValidUntilMS <= c.EnrolledAtMS || c.ValidUntilMS-c.EnrolledAtMS > MaxCachedOwnerKeyAge.Milliseconds() {
		return ErrJWS
	}
	_, err := ParsePublicJWK(c.JWK)
	return err
}
func (c WakeApprovalClaims) validate(now time.Time) error {
	if c.Action != "wake_on_lan" || c.SatelliteID == "" || len(c.ChallengeNonce) < MinWoLNonceLen || len(c.ChallengeNonce) > MaxWoLNonceLen || c.ExpiresAt <= now.Unix() || c.ExpiresAt > now.Add(MaxWoLChallengeTTL).Unix() {
		return ErrJWS
	}
	_, err := normalizeUnicastMAC(c.TargetMAC)
	return err
}
func (c MirrorManifestClaims) validate() error {
	digest, err := hex.DecodeString(c.ArchiveSHA256)
	if c.SatelliteID == "" || c.Kind != "emergency-export" || c.Generation <= 0 || c.SizeBytes <= 0 || c.SizeBytes > MaxMirrorBytes || err != nil || len(digest) != 32 || strings.ToLower(c.ArchiveSHA256) != c.ArchiveSHA256 {
		return ErrJWS
	}
	return nil
}
func SignWakeAllowlistJWS(c WakeAllowlistClaims, key *ecdsa.PrivateKey, now time.Time) (string, error) {
	if err := c.validate(now); err != nil {
		return "", err
	}
	return signES256(WakeAllowlistJWSType, c, key)
}
func VerifyWakeAllowlistJWS(token, satelliteID string, key *ecdsa.PublicKey, now time.Time) (WakeAllowlistClaims, error) {
	var c WakeAllowlistClaims
	err := verifyES256(token, WakeAllowlistJWSType, &c, key)
	if err != nil || c.SatelliteID != satelliteID || c.validate(now) != nil {
		return WakeAllowlistClaims{}, ErrJWS
	}
	return c, nil
}
func SignOwnerKeyJWS(c OwnerKeyClaims, key *ecdsa.PrivateKey, now time.Time) (string, error) {
	if err := c.validate(now); err != nil {
		return "", err
	}
	return signES256(OwnerKeyJWSType, c, key)
}
func VerifyOwnerKeyJWS(token, satelliteID string, key *ecdsa.PublicKey, now time.Time) (OwnerKeyClaims, error) {
	var c OwnerKeyClaims
	err := verifyES256(token, OwnerKeyJWSType, &c, key)
	if err != nil || c.SatelliteID != satelliteID || c.validate(now) != nil {
		return OwnerKeyClaims{}, ErrJWS
	}
	return c, nil
}
func SignWakeApprovalJWS(c WakeApprovalClaims, key *ecdsa.PrivateKey, now time.Time) (string, error) {
	if err := c.validate(now); err != nil {
		return "", err
	}
	return signES256(WakeApprovalJWSType, c, key)
}
func VerifyWakeApprovalJWS(token, satelliteID, targetMAC, nonce string, key *ecdsa.PublicKey, now time.Time) (WakeApprovalClaims, error) {
	return VerifyWakeApprovalJWSWithGuard(token, satelliteID, targetMAC, nonce, key, nil, now)
}
func VerifyWakeApprovalJWSWithGuard(token, satelliteID, targetMAC, nonce string, key *ecdsa.PublicKey, guard *WoLReplayGuard, now time.Time) (WakeApprovalClaims, error) {
	var c WakeApprovalClaims
	err := verifyES256(token, WakeApprovalJWSType, &c, key)
	expected, em := normalizeUnicastMAC(targetMAC)
	actual, am := normalizeUnicastMAC(c.TargetMAC)
	if err != nil || c.SatelliteID != satelliteID || em != nil || am != nil || expected != actual || subtle.ConstantTimeCompare([]byte(c.ChallengeNonce), []byte(nonce)) != 1 || c.validate(now) != nil {
		return WakeApprovalClaims{}, ErrJWS
	}
	if guard != nil {
		if !guard.consume(c.SatelliteID, c.ChallengeNonce, time.Unix(c.ExpiresAt, 0), now) {
			return WakeApprovalClaims{}, ErrWoLChallengeInvalid
		}
	}
	return c, nil
}
func SignMirrorManifestJWS(c MirrorManifestClaims, key *ecdsa.PrivateKey) (string, error) {
	if err := c.validate(); err != nil {
		return "", err
	}
	return signES256(MirrorManifestJWSType, c, key)
}
func VerifyMirrorManifestJWS(token, satelliteID string, key *ecdsa.PublicKey) (MirrorManifestClaims, error) {
	var c MirrorManifestClaims
	err := verifyES256(token, MirrorManifestJWSType, &c, key)
	if err != nil || c.SatelliteID != satelliteID || c.validate() != nil {
		return MirrorManifestClaims{}, ErrJWS
	}
	return c, nil
}
