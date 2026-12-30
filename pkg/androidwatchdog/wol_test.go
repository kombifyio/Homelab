package androidwatchdog

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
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
