// Package authsession implements stateless HS256-signed session tokens that
// kombify backend services issue to their own browser frontends after a
// successful login (OIDC code-flow via [authflow], or break-glass via
// [authlocal]). The upstream provider's ID token is verified by
// [oidcclient.Verifier]; this package mints a short-lived backend session
// token whose only purpose is to carry user + tenant + provider claims
// through subsequent API calls.
//
// Why a separate token instead of forwarding the provider ID token?
//  1. Backends add tenant_id from their own provisioning step.
//  2. The signing secret can be rotated independently of any IdP.
//  3. The frontend-API contract stays stable across providers.
//
// Donor: kombify-Techstack/pkg/v2/auth/session (lifted 2026-05-03 as part of
// the auth standardization; kept verbatim apart from the package rename).
package authsession

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// Defaults.
const (
	DefaultIssuer   = "kombify"
	DefaultLifetime = 30 * time.Minute
)

// Errors returned by Manager.
var (
	ErrConfigInvalid = errors.New("authsession: invalid configuration")
	ErrInvalidToken  = errors.New("authsession: invalid token")
)

// Config configures the [Manager].
type Config struct {
	// Issuer is the `iss` claim. Defaults to [DefaultIssuer].
	Issuer string
	// Audience is the `aud` claim. Required: identifies the consuming
	// frontend audience (e.g. "homelab:frontend", "kombisim:frontend").
	Audience string
	// Secret is the HS256 signing secret. Must be at least 32 bytes.
	Secret []byte
	// Lifetime is how long issued tokens stay valid. Defaults to
	// [DefaultLifetime] (30 minutes).
	Lifetime time.Duration
	// ClockSkew is reserved for future use; currently the underlying JWT
	// library handles default skew.
	ClockSkew time.Duration
}

// Claims is the payload of a session token.
type Claims struct {
	Subject         string `json:"sub"`
	TenantID        string `json:"tid"`
	OrgID           string `json:"org,omitempty"`
	Email           string `json:"email,omitempty"`
	Provider        string `json:"prv,omitempty"`
	Role            string `json:"role,omitempty"`
	ReauthPurpose   string `json:"reauth_purpose,omitempty"`
	ReauthResource  string `json:"reauth_resource,omitempty"`
	AuthenticatedAt int64  `json:"auth_time,omitempty"`
	IssuedAt        int64  `json:"iat,omitempty"`
	Expires         int64  `json:"exp,omitempty"`
}

// Manager mints and verifies session tokens.
type Manager struct {
	cfg Config
}

// NewManager validates Config and returns a Manager.
func NewManager(cfg Config) (*Manager, error) {
	if strings.TrimSpace(cfg.Audience) == "" {
		return nil, fmt.Errorf("%w: audience is required", ErrConfigInvalid)
	}
	if len(cfg.Secret) < 32 {
		return nil, fmt.Errorf("%w: secret must be at least 32 bytes", ErrConfigInvalid)
	}
	if strings.TrimSpace(cfg.Issuer) == "" {
		cfg.Issuer = DefaultIssuer
	}
	if cfg.Lifetime <= 0 {
		cfg.Lifetime = DefaultLifetime
	}
	return &Manager{cfg: cfg}, nil
}

var hs256Parser = jwt.NewParser(jwt.WithValidMethods([]string{"HS256"}))

type issueWireClaims struct {
	Iss             string `json:"iss"`
	Aud             string `json:"aud"`
	Sub             string `json:"sub"`
	Tid             string `json:"tid"`
	Iat             int64  `json:"iat"`
	Exp             int64  `json:"exp"`
	Org             string `json:"org,omitempty"`
	Email           string `json:"email,omitempty"`
	Prv             string `json:"prv,omitempty"`
	Role            string `json:"role,omitempty"`
	ReauthPurpose   string `json:"reauth_purpose,omitempty"`
	ReauthResource  string `json:"reauth_resource,omitempty"`
	AuthenticatedAt int64  `json:"auth_time,omitempty"`
}

func (issueWireClaims) GetExpirationTime() (*jwt.NumericDate, error) { return nil, nil }
func (issueWireClaims) GetIssuedAt() (*jwt.NumericDate, error)       { return nil, nil }
func (issueWireClaims) GetNotBefore() (*jwt.NumericDate, error)      { return nil, nil }
func (issueWireClaims) GetIssuer() (string, error)                   { return "", nil }
func (issueWireClaims) GetSubject() (string, error)                  { return "", nil }
func (issueWireClaims) GetAudience() (jwt.ClaimStrings, error)       { return nil, nil }

type verifyWireClaims struct {
	jwt.RegisteredClaims
	TenantID        string  `json:"tid"`
	OrgID           string  `json:"org"`
	Email           string  `json:"email"`
	Provider        string  `json:"prv"`
	Role            string  `json:"role"`
	ReauthPurpose   string  `json:"reauth_purpose"`
	ReauthResource  string  `json:"reauth_resource"`
	AuthenticatedAt float64 `json:"auth_time"`
}

// Issue mints a signed session token from the given claim payload. Subject
// and TenantID are required.
func (m *Manager) Issue(c Claims) (string, error) {
	if strings.TrimSpace(c.Subject) == "" {
		return "", fmt.Errorf("%w: subject required", ErrInvalidToken)
	}
	if strings.TrimSpace(c.TenantID) == "" {
		return "", fmt.Errorf("%w: tenant_id required", ErrInvalidToken)
	}
	c.ReauthPurpose = strings.TrimSpace(c.ReauthPurpose)
	c.ReauthResource = strings.TrimSpace(c.ReauthResource)
	if !validReauthBinding(c.ReauthPurpose, c.ReauthResource, c.AuthenticatedAt) {
		return "", fmt.Errorf("%w: incomplete reauthentication binding", ErrInvalidToken)
	}
	now := time.Now()
	wc := issueWireClaims{
		Iss:   m.cfg.Issuer,
		Aud:   m.cfg.Audience,
		Sub:   c.Subject,
		Tid:   c.TenantID,
		Iat:   now.Unix(),
		Exp:   now.Add(m.cfg.Lifetime).Unix(),
		Org:   c.OrgID,
		Email: c.Email,
		Prv:   c.Provider,
		Role:  c.Role,
	}
	if c.ReauthPurpose != "" {
		wc.ReauthPurpose = c.ReauthPurpose
		wc.ReauthResource = c.ReauthResource
		wc.AuthenticatedAt = c.AuthenticatedAt
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, wc)
	return tok.SignedString(m.cfg.Secret)
}

// Verify parses and validates a session token previously issued by
// [Manager.Issue].
func (m *Manager) Verify(raw string) (*Claims, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, ErrInvalidToken
	}
	var wc verifyWireClaims
	parsed, err := hs256Parser.ParseWithClaims(raw, &wc, func(t *jwt.Token) (interface{}, error) {
		return m.cfg.Secret, nil
	})
	if err != nil || !parsed.Valid {
		return nil, fmt.Errorf("%w: %v", ErrInvalidToken, err)
	}
	if wc.Issuer != m.cfg.Issuer {
		return nil, fmt.Errorf("%w: issuer mismatch", ErrInvalidToken)
	}
	if !claimStringsMatch(wc.Audience, m.cfg.Audience) {
		return nil, fmt.Errorf("%w: audience mismatch", ErrInvalidToken)
	}
	out := &Claims{
		Subject:         wc.Subject,
		TenantID:        wc.TenantID,
		OrgID:           wc.OrgID,
		Email:           wc.Email,
		Provider:        wc.Provider,
		Role:            wc.Role,
		ReauthPurpose:   wc.ReauthPurpose,
		ReauthResource:  wc.ReauthResource,
		AuthenticatedAt: int64(wc.AuthenticatedAt),
	}
	if wc.IssuedAt != nil {
		out.IssuedAt = wc.IssuedAt.Unix()
	}
	if wc.ExpiresAt != nil {
		out.Expires = wc.ExpiresAt.Unix()
	}
	if out.Subject == "" || out.TenantID == "" {
		return nil, fmt.Errorf("%w: missing required claims", ErrInvalidToken)
	}
	if !validReauthBinding(out.ReauthPurpose, out.ReauthResource, out.AuthenticatedAt) {
		return nil, fmt.Errorf("%w: incomplete reauthentication binding", ErrInvalidToken)
	}
	return out, nil
}

func validReauthBinding(purpose, resource string, authenticatedAt int64) bool {
	bound := purpose != "" || resource != "" || authenticatedAt != 0
	return !bound || (purpose != "" && resource != "" && authenticatedAt > 0)
}

func claimStringsMatch(aud jwt.ClaimStrings, expected string) bool {
	for _, a := range aud {
		if a == expected {
			return true
		}
	}
	return false
}
