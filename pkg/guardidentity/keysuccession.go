package guardidentity

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	// KeySuccessionType is the JOSE typ of a key succession (Gateway
	// docs/connect/guard-host-profile.md section 3): the Guard's old key states
	// that the server goes on with its new key. Connect then keeps what is bound
	// to the server; a new key without it is a new state of the server.
	KeySuccessionType = "kombify-guard-key-succession+jwt"
	// MaxKeySuccessions is how many renewals a Guard keeps and Connect accepts.
	MaxKeySuccessions = 4

	keySuccessionPurpose  = "routine"
	maxKeySuccessionBytes = 2048
)

// KeyContinuity is what the control plane tells a Guard about its next routine
// key renewal. A control plane that sends none cannot keep the server's pairing
// over a renewal, so the Guard keeps its key.
type KeyContinuity struct {
	State string `json:"state"`
	SuccessionScope
}

const (
	// ContinuityNone: Connect holds no binding of this enrollment, so a renewal
	// needs no statement.
	ContinuityNone = "none"
	// ContinuityWait: Connect has not confirmed this enrollment yet. A renewal
	// now would end the pairing; the Guard asks again later.
	ContinuityWait = "wait"
	// ContinuityRequired: the old key states the renewal for SuccessionScope.
	ContinuityRequired = "required"
)

// SuccessionScope is the one enrollment a succession speaks for.
type SuccessionScope struct {
	// TenantID is the Connect tenant.
	TenantID string `json:"tid"`
	ServerID string `json:"sub"`
	WorkerID string `json:"iss"`
	// Pairing rises with every new pairing of the worker, Reset with every
	// emergency replacement of its key. A statement of another value is void.
	Pairing int64 `json:"pairing"`
	Reset   int64 `json:"reset"`
	// Generation is the binding generation known when the old key signed. Two
	// renewals between two registrations may name the same one.
	Generation int64 `json:"gen"`
}

type keySuccessionClaims struct {
	Aud string `json:"aud"`
	SuccessionScope
	Next    string `json:"next"`
	Purpose string `json:"purpose"`
	Iat     int64  `json:"iat"`
}

// SignKeySuccession lets the old key hand over to the key with the thumbprint
// next, inside one enrollment. It carries no expiry: it stays true, and Connect
// takes it only while the old key and that enrollment are the ones on record.
func SignKeySuccession(old ed25519.PrivateKey, next string, scope SuccessionScope, now time.Time) (string, error) {
	if len(old) != ed25519.PrivateKeySize || next == "" || scope.TenantID == "" || scope.ServerID == "" || scope.WorkerID == "" {
		return "", errors.New("key succession needs the old key, the new key's thumbprint and the enrollment")
	}
	header, err := json.Marshal(hostProofHeader{Alg: ProofAlgorithm, Typ: KeySuccessionType, JWK: PublicJWK(old)})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(keySuccessionClaims{Aud: AudienceConnect, SuccessionScope: scope, Next: next, Purpose: keySuccessionPurpose, Iat: now.UTC().Unix()})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(old, []byte(signingInput))), nil
}

// VerifyKeySuccession reports whether raw is the statement of the key with the
// thumbprint old that the server goes on with the key next in exactly scope.
func VerifyKeySuccession(raw, old, next string, scope SuccessionScope) bool {
	parts := strings.Split(raw, ".")
	if len(raw) > maxKeySuccessionBytes || len(parts) != 3 {
		return false
	}
	var header hostProofHeader
	var claims keySuccessionClaims
	if !decodeSegment(parts[0], &header) || !decodeSegment(parts[1], &claims) || header.Alg != ProofAlgorithm || header.Typ != KeySuccessionType {
		return false
	}
	key, err := header.JWK.PublicKey()
	if err != nil {
		return false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !ed25519.Verify(key, []byte(parts[0]+"."+parts[1]), signature) {
		return false
	}
	signer, err := header.JWK.Thumbprint()
	return err == nil && signer == old && claims.Next == next && claims.Aud == AudienceConnect &&
		claims.Purpose == keySuccessionPurpose && claims.SuccessionScope == scope
}

func decodeSegment(segment string, out any) bool {
	raw, err := base64.RawURLEncoding.DecodeString(segment)
	if err != nil {
		return false
	}
	decoder := json.NewDecoder(bytesReader(raw))
	decoder.DisallowUnknownFields()
	return decoder.Decode(out) == nil
}
