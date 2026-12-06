package servicecall

import (
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/internal/hmacpool"
)

// Token-validation errors. Kept package-level so callers can type-switch.
var (
	ErrBadToken              = errors.New("servicecall: malformed token")
	ErrBadSignature          = errors.New("servicecall: invalid signature")
	ErrExpired               = errors.New("servicecall: token expired")
	ErrNotYetValid           = errors.New("servicecall: token not yet valid")
	ErrEmptySecret           = errors.New("servicecall: empty signing secret")
	ErrWrongAudience         = errors.New("servicecall: wrong audience")
	ErrCallerDenied          = errors.New("servicecall: caller not in allowlist")
	ErrMissingExpiry         = errors.New("servicecall: missing exp claim")
	ErrMissingIssuedAt       = errors.New("servicecall: missing iat claim")
	ErrLifetimeExceeded      = errors.New("servicecall: token lifetime exceeds maximum")
	ErrIssuerMismatch        = errors.New("servicecall: iss does not match svc")
	ErrInvalidRequestBinding = errors.New("servicecall: invalid request binding")
	// ErrRoleAssertion is returned by token verification when the raw
	// on_behalf_of.roles claim carries a non-blank role.
	ErrRoleAssertion = errors.New("servicecall: on_behalf_of role assertion")
)

// Fixed header bytes for HS256 JWT. Matches the standard `{"alg":"HS256","typ":"JWT"}`.
// We emit the same bytes every time so the encoded prefix is deterministic and
// we don't need to parse the header on verify.
var jwtHeader = []byte(`{"alg":"HS256","typ":"JWT"}`)

// jwtHeaderB64 is base64.RawURLEncoding.EncodeToString(jwtHeader).
const jwtHeaderB64 = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9"

// IssueToken builds a signed service-call token from cfg and the supplied
// target/obo/requestID. cfg.ServiceName and cfg.Secret must be set.
func IssueToken(cfg Config, target string, obo *OnBehalfOf, requestID string) (string, error) {
	return issueToken(cfg, target, obo, requestID, nil)
}

// NewRequestBinding constructs the canonical binding for exact raw body bytes.
// method and requestURI are preserved rather than normalized.
func NewRequestBinding(method, requestURI string, body []byte) (RequestBinding, error) {
	sum := sha256.Sum256(body)
	binding := RequestBinding{
		Method:     method,
		RequestURI: requestURI,
		BodySHA256: hex.EncodeToString(sum[:]),
	}
	if !validRequestBinding(binding) {
		return RequestBinding{}, ErrInvalidRequestBinding
	}
	return binding, nil
}

// IssueBoundToken issues a machine service token for one exact HTTP message.
// It deliberately has no OnBehalfOf parameter: request-bound routes retain
// machine provenance and must not manufacture an end-user identity.
func IssueBoundToken(cfg Config, target string, binding RequestBinding, requestID string) (string, error) {
	if !validRequestBinding(binding) {
		return "", ErrInvalidRequestBinding
	}
	return issueToken(cfg, target, nil, requestID, &binding)
}

func issueToken(cfg Config, target string, obo *OnBehalfOf, requestID string, binding *RequestBinding) (string, error) {
	if cfg.SigningKey == nil && cfg.Secret == "" {
		return "", ErrEmptySecret
	}
	ttl := cfg.TokenTTL
	if ttl <= 0 {
		ttl = DefaultTokenTTL
	}
	if ttl > MaxTokenTTL {
		ttl = MaxTokenTTL
	}
	now := time.Now()
	claims := Claims{
		Iss:            "kombify-" + cfg.ServiceName,
		Aud:            "kombify-" + target,
		Iat:            now.Unix(),
		Exp:            now.Add(ttl).Unix(),
		Svc:            cfg.ServiceName,
		Scope:          cfg.Scope,
		OnBehalfOf:     obo,
		RequestID:      requestID,
		RequestBinding: binding,
	}
	if cfg.SigningKey != nil {
		if len(cfg.SigningKey) != ed25519.PrivateKeySize || !validKeyID(cfg.SigningKeyID) {
			return "", ErrInvalidKeyMaterial
		}
		return signEd25519(claims, cfg.SigningKeyID, cfg.SigningKey)
	}
	return signClaims(claims, cfg.Secret)
}

// VerifyToken parses and validates token against primary (and optionally
// secretNext during rotation). Returns the decoded claims on success.
// Enforces the AUTHENTICATION.md §8 claim rules: exp and iat are
// required, the lifetime is capped at MaxTokenTTL, iat may not be in the
// future beyond the clock skew, and iss must be "kombify-" + svc.
// Does NOT enforce audience or caller policy — that is the middleware's job.
func VerifyToken(token, primary, next string) (*Claims, error) {
	c, roles, err := parseAndVerifySignature(token, primary, next)
	if err != nil {
		return nil, err
	}
	if err := validateClaims(c, time.Now()); err != nil {
		return nil, err
	}
	if verifiedRoleAssertion(roles) {
		return nil, ErrRoleAssertion
	}
	return c, nil
}

// ParseAndVerifySignature validates the JWT signature and decodes the claims
// without applying claim policy. Historical role lists are checked for shape
// but are not exposed in the decoded identity. It exists for cross-language
// wire-format checks; authentication paths must use VerifyToken.
func ParseAndVerifySignature(token, primary, next string) (*Claims, error) {
	c, _, err := parseAndVerifySignature(token, primary, next)
	return c, err
}

func splitJWT3(token string) (headerPart, payloadPart, sigPart, signingInput string, ok bool) {
	dot1 := strings.IndexByte(token, '.')
	if dot1 < 0 {
		return "", "", "", "", false
	}
	rest := token[dot1+1:]
	dot2Rel := strings.IndexByte(rest, '.')
	if dot2Rel < 0 {
		return "", "", "", "", false
	}
	dot2 := dot1 + 1 + dot2Rel
	sigPart = token[dot2+1:]
	if strings.IndexByte(sigPart, '.') >= 0 {
		return "", "", "", "", false
	}
	return token[:dot1], token[dot1+1 : dot2], sigPart, token[:dot2], true
}

func parseAndVerifySignature(token, primary, next string) (*Claims, []string, error) {
	_, payloadPart, sigPart, signingInput, ok := splitJWT3(token)
	if !ok {
		return nil, nil, ErrBadToken
	}
	return parseAndVerifySignatureParts(payloadPart, sigPart, signingInput, primary, next)
}

func parseAndVerifySignatureParts(payloadPart, sigPart, signingInput, primary, next string) (*Claims, []string, error) {
	var sig []byte
	if len(sigPart) == 43 { // base64.RawURLEncoding.EncodedLen(sha256.Size)
		var sigBuf [sha256.Size]byte
		var encBuf [43]byte
		copy(encBuf[:], sigPart)
		n, err := base64.RawURLEncoding.Decode(sigBuf[:], encBuf[:])
		if err != nil {
			return nil, nil, ErrBadToken
		}
		sig = sigBuf[:n]
	} else {
		var err error
		sig, err = base64.RawURLEncoding.DecodeString(sigPart)
		if err != nil {
			return nil, nil, ErrBadToken
		}
	}
	if !verifyHMAC(signingInput, sig, primary) && !verifyHMAC(signingInput, sig, next) {
		return nil, nil, ErrBadSignature
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadPart)
	if err != nil {
		return nil, nil, ErrBadToken
	}
	return decodeClaims(payload)
}

type oboWire struct {
	OnBehalfOf
	Roles []string `json:"roles"`
}

type claimsWire struct {
	Claims
	OnBehalfOf *oboWire `json:"on_behalf_of"`
}

// decodeClaims retains the rejected wire claim outside the public identity
// type. Both signature algorithms must decode it before applying claim policy.
//
// The returned claims point into the freshly decoded wire value, which no
// other reference retains, so no copy of Claims or OnBehalfOf is needed.
func decodeClaims(payload []byte) (*Claims, []string, error) {
	wire := new(claimsWire)
	if err := json.Unmarshal(payload, wire); err != nil {
		return nil, nil, ErrBadToken
	}
	c := &wire.Claims
	if wire.OnBehalfOf == nil {
		return c, nil, nil
	}
	c.OnBehalfOf = &wire.OnBehalfOf.OnBehalfOf
	return c, wire.OnBehalfOf.Roles, nil
}

func validateClaims(c *Claims, now time.Time) error {
	if c.Exp <= 0 {
		return ErrMissingExpiry
	}
	if c.Iat <= 0 {
		return ErrMissingIssuedAt
	}
	if c.Exp <= c.Iat || time.Duration(c.Exp-c.Iat)*time.Second > MaxTokenTTL {
		return ErrLifetimeExceeded
	}
	if now.Unix() > c.Exp {
		return ErrExpired
	}
	if now.Add(clockSkewTolerance).Unix() < c.Iat {
		return ErrNotYetValid
	}
	if c.Svc == "" || c.Iss != "kombify-"+c.Svc {
		return ErrIssuerMismatch
	}
	return nil
}

// verifiedRoleAssertion reports a non-blank role on the verifier side. Blank
// entries do not count; an omitted or empty list carries no role assertion.
func verifiedRoleAssertion(roles []string) bool {
	for _, role := range roles {
		if strings.TrimSpace(role) != "" {
			return true
		}
	}
	return false
}

func signClaims(claims Claims, secret string) (string, error) {
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64Len := base64.RawURLEncoding.EncodedLen(len(payload))
	const sigB64Len = 43 // base64.RawURLEncoding.EncodedLen(sha256.Size)
	signingInputLen := len(jwtHeaderB64) + 1 + payloadB64Len
	buf := make([]byte, signingInputLen+1+sigB64Len)
	copy(buf, jwtHeaderB64)
	buf[len(jwtHeaderB64)] = '.'
	base64.RawURLEncoding.Encode(buf[len(jwtHeaderB64)+1:signingInputLen], payload)

	sig := hmacpool.For(secret).SumBytes(buf[:signingInputLen])

	buf[signingInputLen] = '.'
	base64.RawURLEncoding.Encode(buf[signingInputLen+1:], sig[:])
	return string(buf), nil
}

func verifyHMAC(signingInput string, sig []byte, secret string) bool {
	if secret == "" {
		return false
	}
	sum := hmacpool.For(secret).Sum(signingInput)
	return hmac.Equal(sum[:], sig)
}
