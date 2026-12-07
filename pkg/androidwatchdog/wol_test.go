package androidwatchdog

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestOfflineWoLApprovalVerificationAndReplayRejection(t *testing.T) {
	now := time.Date(2026, 12, 6, 21, 30, 0, 0, time.UTC)
	authPub, authPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ownerEdPub, ownerEdPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ownerECPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	allowlist, err := SignMACAllowlist("hl-home-1", []string{"02:BB:CC:DD:EE:FF"}, now.Add(-time.Hour), now.Add(30*24*time.Hour), authPriv)
	if err != nil {
		t.Fatal(err)
	}
	// Broadcast / multicast / zero MACs must be refused.
	if _, err := SignMACAllowlist("hl-home-1", []string{"ff:ff:ff:ff:ff:ff"}, now, now.Add(time.Hour), authPriv); !errors.Is(err, ErrWoLAllowlistInvalid) {
		t.Fatalf("expected broadcast MAC rejection, got: %v", err)
	}
	if _, err := SignMACAllowlist("hl-home-1", []string{"00:00:00:00:00:00"}, now, now.Add(time.Hour), authPriv); !errors.Is(err, ErrWoLAllowlistInvalid) {
		t.Fatalf("expected zero MAC rejection, got: %v", err)
	}

	signedOwnerEd, err := SignOwnerKey("hl-home-1", "owner-1", ownerEdPub, now.Add(-24*time.Hour), now.Add(89*24*time.Hour), authPriv)
	if err != nil {
		t.Fatal(err)
	}
	signedOwnerEC, err := SignOwnerKey("hl-home-1", "owner-1", &ownerECPriv.PublicKey, now.Add(-24*time.Hour), now.Add(89*24*time.Hour), authPriv)
	if err != nil {
		t.Fatal(err)
	}

	challenge := WoLChallenge{
		HomelabID:      "hl-home-1",
		SatelliteID:    "sat-wall-1",
		TargetMAC:      "02:bb:cc:dd:ee:ff",
		ChallengeNonce: "nonce-1234567890abcdef",
		IssuedAt:       now.Add(-10 * time.Second),
		ExpiresAt:      now.Add(2 * time.Minute),
	}
	sigEd, err := SignWoLChallenge(challenge, ownerEdPriv, rand.Read)
	if err != nil {
		t.Fatal(err)
	}

	guard := NewWoLReplayGuard()
	if err := VerifyOfflineWoLApproval("sat-wall-1", allowlist, authPub, signedOwnerEd, challenge, sigEd, guard, now); err != nil {
		t.Fatalf("expected valid Ed25519 offline WoL approval, got: %v", err)
	}

	// Replay with the same single-use nonce must fail closed.
	if err := VerifyOfflineWoLApproval("sat-wall-1", allowlist, authPub, signedOwnerEd, challenge, sigEd, guard, now); !errors.Is(err, ErrWoLChallengeInvalid) {
		t.Fatalf("expected replay rejection, got: %v", err)
	}

	// Cross-satellite replay must fail closed.
	if err := VerifyOfflineWoLApproval("sat-wall-2", allowlist, authPub, signedOwnerEd, challenge, sigEd, guard, now); !errors.Is(err, ErrWoLChallengeInvalid) {
		t.Fatalf("expected cross-satellite rejection, got: %v", err)
	}

	// Hardware-backed ECDSA P-256 Owner key must verify cleanly.
	challengeEC := challenge
	challengeEC.ChallengeNonce = "nonce-p256-1234567890"
	sigEC, err := SignWoLChallenge(challengeEC, ownerECPriv, rand.Read)
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyOfflineWoLApproval("sat-wall-1", allowlist, authPub, signedOwnerEC, challengeEC, sigEC, guard, now); err != nil {
		t.Fatalf("expected valid ECDSA P-256 offline WoL approval, got: %v", err)
	}

	// Tampered / swapped Owner key without valid Authority signature must fail closed (P1 fix).
	_, attackerPriv, _ := ed25519.GenerateKey(rand.Reader)
	swappedOwner := signedOwnerEd
	swappedOwner.ExpiresAt = swappedOwner.ExpiresAt.Add(time.Hour)
	challengeSwap := challenge
	challengeSwap.ChallengeNonce = "nonce-swapped-987654321"
	sigSwap, _ := SignWoLChallenge(challengeSwap, attackerPriv, rand.Read)
	if err := VerifyOfflineWoLApproval("sat-wall-1", allowlist, authPub, swappedOwner, challengeSwap, sigSwap, guard, now); !errors.Is(err, ErrWoLOwnerKeyInvalid) {
		t.Fatalf("expected tampered Authority-signed owner key rejection, got: %v", err)
	}

	// >90d cached Owner key must be refused at signing and verification.
	if _, err := SignOwnerKey("hl-home-1", "owner-1", ownerEdPub, now, now.Add(91*24*time.Hour), authPriv); !errors.Is(err, ErrWoLOwnerKeyInvalid) {
		t.Fatalf("expected >90d owner key rejection, got: %v", err)
	}

	// Unallowlisted MAC must fail closed even with a valid Owner signature.
	badMAC := challenge
	badMAC.TargetMAC = "02:22:33:44:55:66"
	badMAC.ChallengeNonce = "nonce-unallowlisted-9999"
	badMACSig, _ := SignWoLChallenge(badMAC, ownerEdPriv, rand.Read)
	if err := VerifyOfflineWoLApproval("sat-wall-1", allowlist, authPub, signedOwnerEd, badMAC, badMACSig, guard, now); !errors.Is(err, ErrWoLTargetNotAllowed) {
		t.Fatalf("expected unallowlisted MAC rejection, got: %v", err)
	}
}

func TestCompactES256ContinuityContracts(t *testing.T) {
	now := time.Now().UTC()
	authority, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwk, err := PublicJWK(&owner.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParsePublicJWK(jwk)
	if err != nil || !parsed.Equal(&owner.PublicKey) {
		t.Fatalf("JWK: %v", err)
	}
	allow := WakeAllowlistClaims{"sat", now.Add(time.Hour).Unix(), []WakeTarget{{"02:aa:bb:cc:dd:ee", "server"}}}
	token, err := SignWakeAllowlistJWS(allow, authority, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		t.Fatalf("JWS signature is not 64-byte r||s: %v", err)
	}
	// Independently verify the exact JWS signing input and fixed-width signature.
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(&authority.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("raw ES256 signature failed")
	}
	if _, err := VerifyWakeAllowlistJWS(token, "sat", &authority.PublicKey, now); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWakeAllowlistJWS(token, "foreign", &authority.PublicKey, now); err == nil {
		t.Fatal("foreign satellite accepted")
	}
	if _, err := VerifyWakeAllowlistJWS(token, "sat", &authority.PublicKey, now.Add(time.Hour)); err == nil {
		t.Fatal("expired allowlist accepted")
	}
	tooLongAllow := WakeAllowlistClaims{"sat", now.Add(91 * 24 * time.Hour).Unix(), []WakeTarget{{"02:aa:bb:cc:dd:ee", "server"}}}
	if _, err := SignWakeAllowlistJWS(tooLongAllow, authority, now); err == nil {
		t.Fatal(">90d allowlist TTL accepted")
	}
	for _, header := range []string{
		`{"alg":"ES384","typ":"kombify-wake-allowlist+jwt"}`,
		`{"alg":"none","typ":"kombify-wake-allowlist+jwt"}`,
		`{"alg":"ES256","typ":"kombify-owner-key+jwt"}`,
		`{"alg":"ES256","typ":"kombify-wake-allowlist+jwt","crit":["test"]}`,
		`{"alg":"ES256","typ":"kombify-wake-allowlist+jwt","b64":false}`,
		`{"alg":"ES256","alg":"ES256","typ":"kombify-wake-allowlist+jwt"}`,
	} {
		// Re-sign forbidden headers so the header checks, not a bad signature,
		// are what reject them.
		input := base64.RawURLEncoding.EncodeToString([]byte(header)) + "." + parts[1]
		hash := sha256.Sum256([]byte(input))
		r, s, err := ecdsa.Sign(rand.Reader, authority, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		raw := make([]byte, 64)
		r.FillBytes(raw[:32])
		s.FillBytes(raw[32:])
		if _, err := VerifyWakeAllowlistJWS(input+"."+base64.RawURLEncoding.EncodeToString(raw), "sat", &authority.PublicKey, now); err == nil {
			t.Fatalf("forbidden header accepted: %s", header)
		}
	}
	tampered := parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"satellite_id":"sat","exp":9999999999,"targets":[]}`)) + "." + parts[2]
	if _, err := VerifyWakeAllowlistJWS(tampered, "sat", &authority.PublicKey, now); err == nil {
		t.Fatal("tampered claims accepted")
	}
	sig[0] ^= 1
	if _, err := VerifyWakeAllowlistJWS(parts[0]+"."+parts[1]+"."+base64.RawURLEncoding.EncodeToString(sig), "sat", &authority.PublicKey, now); err == nil {
		t.Fatal("tampered signature accepted")
	}
	ownerClaims := OwnerKeyClaims{"sat", jwk, now.Add(-time.Hour).UnixMilli(), now.Add(89 * 24 * time.Hour).UnixMilli()}
	ownerToken, err := SignOwnerKeyJWS(ownerClaims, authority, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyOwnerKeyJWS(ownerToken, "sat", &authority.PublicKey, now); err != nil {
		t.Fatal(err)
	}
	ownerClaims.ValidUntilMS = now.Add(91 * 24 * time.Hour).UnixMilli()
	if _, err := SignOwnerKeyJWS(ownerClaims, authority, now); err == nil {
		t.Fatal("owner cache >90 days accepted")
	}
	approval := WakeApprovalClaims{"wake_on_lan", "sat", "02:aa:bb:cc:dd:ee", "single-use-nonce-123456", now.Add(time.Minute).Unix()}
	approvalToken, err := SignWakeApprovalJWS(approval, owner, now)
	if err != nil {
		t.Fatal(err)
	}
	guard := NewWoLReplayGuard()
	if _, err := VerifyWakeApprovalJWSWithGuard(approvalToken, "sat", approval.TargetMAC, approval.ChallengeNonce, &owner.PublicKey, guard, now); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyWakeApprovalJWSWithGuard(approvalToken, "sat", approval.TargetMAC, approval.ChallengeNonce, &owner.PublicKey, guard, now); !errors.Is(err, ErrWoLChallengeInvalid) {
		t.Fatalf("expected JWS replay rejection, got %v", err)
	}
	if _, err := VerifyWakeApprovalJWS(approvalToken, "sat", approval.TargetMAC, "other-nonce", &owner.PublicKey, now); err == nil {
		t.Fatal("wrong nonce accepted")
	}
	if _, err := VerifyWakeApprovalJWS(approvalToken, "sat", "02:00:00:00:00:01", approval.ChallengeNonce, &owner.PublicKey, now); err == nil {
		t.Fatal("wrong target accepted")
	}
	var claims map[string]any
	payload, _ := base64.RawURLEncoding.DecodeString(strings.Split(ownerToken, ".")[1])
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	if _, ok := claims["jwk"].(string); !ok {
		t.Fatal("owner jwk must be a JSON string")
	}
}
func TestSignWoLChallengeDefaultsEntropy(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c := WoLChallenge{HomelabID: "home", SatelliteID: "sat", TargetMAC: "02:aa:bb:cc:dd:ee", ChallengeNonce: "single-use-nonce-123456", IssuedAt: now, ExpiresAt: now.Add(time.Minute)}
	if _, err := SignWoLChallenge(c, key, nil); err != nil {
		t.Fatal(err)
	}
}
