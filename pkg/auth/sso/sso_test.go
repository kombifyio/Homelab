package sso

import (
	"errors"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const testSecret = "test-secret-key-for-sso-verification-32bytes"

// createTestToken generates a test JWT token with the given claims
func createTestToken(t *testing.T, secret string, claims *ssoCustomClaims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenString, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("failed to create test token: %v", err)
	}
	return tokenString
}

func TestVerifier_Verify(t *testing.T) {
	now := time.Now()

	validClaims := &ssoCustomClaims{
		RegisteredClaims: jwt.RegisteredClaims{
			ID:        "test-jti",
			Subject:   "user-123",
			Issuer:    CloudIssuer,
			Audience:  jwt.ClaimStrings{"kombify-tool:kombifystack"},
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
		},
		Email: "test@example.com",
		Name:  "Test User",
		Tool:  "kombifystack",
	}

	tests := []struct {
		name         string
		cfg          Config
		tokenFunc    func(t *testing.T) string
		wantErr      error
		wantSub      string
		wantEmail    string
		wantTool     string
		wantIdentity *StackIdentity
	}{
		{
			name: "valid token",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				return createTestToken(t, testSecret, validClaims)
			},
			wantErr:      nil,
			wantSub:      "user-123",
			wantEmail:    "test@example.com",
			wantTool:     "kombifystack",
			wantIdentity: nil,
		},
		{
			name: "valid token with access token",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				claims := &ssoCustomClaims{
					RegisteredClaims: jwt.RegisteredClaims{
						ID:        "test-jti",
						Subject:   "user-456",
						Issuer:    CloudIssuer,
						Audience:  jwt.ClaimStrings{"kombify-tool:kombifystack"},
						IssuedAt:  jwt.NewNumericDate(now),
						ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
					},
					Email:       "admin@example.com",
					Name:        "Admin User",
					Tool:        "kombifystack",
					AccessToken: "cloud-access-token-xyz",
				}
				return createTestToken(t, testSecret, claims)
			},
			wantErr:      nil,
			wantSub:      "user-456",
			wantEmail:    "admin@example.com",
			wantTool:     "kombifystack",
			wantIdentity: nil,
		},
		{
			name: "valid token with stack identity",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				claims := &ssoCustomClaims{
					RegisteredClaims: jwt.RegisteredClaims{
						ID:        "test-jti",
						Subject:   "user-789",
						Issuer:    CloudIssuer,
						Audience:  jwt.ClaimStrings{"kombify-tool:kombifystack"},
						IssuedAt:  jwt.NewNumericDate(now),
						ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
					},
					Email: "identity@example.com",
					Name:  "Identity User",
					Tool:  "kombifystack",
					StackIdentity: &StackIdentity{
						Name:           "Soulrack",
						CharacterID:    "robot",
						AnimationStyle: "identity-glitch",
					},
				}
				return createTestToken(t, testSecret, claims)
			},
			wantErr:   nil,
			wantSub:   "user-789",
			wantEmail: "identity@example.com",
			wantTool:  "kombifystack",
			wantIdentity: &StackIdentity{
				Name:           "Soulrack",
				CharacterID:    "robot",
				AnimationStyle: "identity-glitch",
			},
		},
		{
			name: "expired token",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				claims := &ssoCustomClaims{
					RegisteredClaims: jwt.RegisteredClaims{
						ID:        "test-jti",
						Subject:   "user-123",
						Issuer:    CloudIssuer,
						Audience:  jwt.ClaimStrings{"kombify-tool:kombifystack"},
						IssuedAt:  jwt.NewNumericDate(now.Add(-10 * time.Minute)),
						ExpiresAt: jwt.NewNumericDate(now.Add(-5 * time.Minute)),
					},
					Email: "test@example.com",
					Name:  "Test User",
					Tool:  "kombifystack",
				}
				return createTestToken(t, testSecret, claims)
			},
			wantErr: ErrTokenExpired,
		},
		{
			name: "invalid tool",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"othertool"},
			},
			tokenFunc: func(t *testing.T) string {
				return createTestToken(t, testSecret, validClaims)
			},
			wantErr: ErrInvalidTool,
		},
		{
			name: "no tool restriction",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{}, // no restriction
			},
			tokenFunc: func(t *testing.T) string {
				return createTestToken(t, testSecret, validClaims)
			},
			wantErr:  nil,
			wantSub:  "user-123",
			wantTool: "kombifystack",
		},
		{
			name: "wrong secret",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				return createTestToken(t, "wrong-secret-key-different", validClaims)
			},
			wantErr: ErrTokenInvalid,
		},
		{
			name: "empty token",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				return ""
			},
			wantErr: ErrTokenInvalid,
		},
		{
			name: "malformed token",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				return "not.a.valid.jwt.token"
			},
			wantErr: ErrTokenInvalid,
		},
		{
			name: "missing subject",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				claims := &ssoCustomClaims{
					RegisteredClaims: jwt.RegisteredClaims{
						ID:        "test-jti",
						Subject:   "", // missing
						Issuer:    CloudIssuer,
						Audience:  jwt.ClaimStrings{"kombify-tool:kombifystack"},
						IssuedAt:  jwt.NewNumericDate(now),
						ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
					},
					Email: "test@example.com",
					Name:  "Test User",
					Tool:  "kombifystack",
				}
				return createTestToken(t, testSecret, claims)
			},
			wantErr: ErrMissingClaims,
		},
		{
			name: "missing email",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				claims := &ssoCustomClaims{
					RegisteredClaims: jwt.RegisteredClaims{
						ID:        "test-jti",
						Subject:   "user-123",
						Issuer:    CloudIssuer,
						Audience:  jwt.ClaimStrings{"kombify-tool:kombifystack"},
						IssuedAt:  jwt.NewNumericDate(now),
						ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
					},
					Email: "", // missing
					Name:  "Test User",
					Tool:  "kombifystack",
				}
				return createTestToken(t, testSecret, claims)
			},
			wantErr: ErrMissingClaims,
		},
		{
			name: "missing tool",
			cfg: Config{
				Secret:       testSecret,
				AllowedTools: []string{"kombifystack"},
			},
			tokenFunc: func(t *testing.T) string {
				claims := &ssoCustomClaims{
					RegisteredClaims: jwt.RegisteredClaims{
						ID:        "test-jti",
						Subject:   "user-123",
						Issuer:    CloudIssuer,
						Audience:  jwt.ClaimStrings{"kombify-tool:kombifystack"},
						IssuedAt:  jwt.NewNumericDate(now),
						ExpiresAt: jwt.NewNumericDate(now.Add(5 * time.Minute)),
					},
					Email: "test@example.com",
					Name:  "Test User",
					Tool:  "", // missing
				}
				return createTestToken(t, testSecret, claims)
			},
			wantErr: ErrMissingClaims,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v, err := NewVerifier(tt.cfg)
			if err != nil {
				t.Fatalf("failed to create verifier: %v", err)
			}

			tokenString := tt.tokenFunc(t)
			payload, err := v.Verify(tokenString)

			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Errorf("Verify() error = %v, want %v", err, tt.wantErr)
				}
				if payload != nil {
					t.Error("Verify() should return nil payload on error")
				}
			} else {
				if err != nil {
					t.Fatalf("Verify() unexpected error: %v", err)
				}
				if payload == nil {
					t.Fatal("Verify() should return payload")
				}
				if payload.Sub != tt.wantSub {
					t.Errorf("payload.Sub = %q, want %q", payload.Sub, tt.wantSub)
				}
				if tt.wantEmail != "" && payload.Email != tt.wantEmail {
					t.Errorf("payload.Email = %q, want %q", payload.Email, tt.wantEmail)
				}
				if payload.Tool != tt.wantTool {
					t.Errorf("payload.Tool = %q, want %q", payload.Tool, tt.wantTool)
				}
				if tt.wantIdentity == nil {
					if payload.StackIdentity != nil {
						t.Errorf("payload.StackIdentity = %#v, want nil", payload.StackIdentity)
					}
				} else if payload.StackIdentity == nil || *payload.StackIdentity != *tt.wantIdentity {
					t.Errorf("payload.StackIdentity = %#v, want %#v", payload.StackIdentity, tt.wantIdentity)
				}
			}
		})
	}
}

func TestVerifier_VerifyRS256Rejected(t *testing.T) {
	// Ensure RS256 tokens are rejected (we only accept HS256)
	v, err := NewVerifier(Config{
		Secret:       testSecret,
		AllowedTools: []string{"kombifystack"},
	})
	if err != nil {
		t.Fatalf("failed to create verifier: %v", err)
	}

	// Create a token header that claims RS256 but is actually tampered
	// This tests that we reject non-HMAC algorithms
	maliciousToken := "eyJhbGciOiJSUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJ1c2VyLTEyMyIsImVtYWlsIjoidGVzdEBleGFtcGxlLmNvbSIsIm5hbWUiOiJUZXN0IiwidG9vbCI6ImtvbWJpZnlzdGFjayIsImlhdCI6MTcwMDAwMDAwMCwiZXhwIjoxOTAwMDAwMDAwfQ.invalid"

	_, err = v.Verify(maliciousToken)
	if err == nil {
		t.Error("expected error for RS256 token, got nil")
	}
	if !errors.Is(err, ErrTokenInvalid) {
		t.Errorf("expected ErrTokenInvalid, got %v", err)
	}
}

// Only a token in Cloud's portal SSO launch shape for this tool may become a
// login: bounded lifetime and a single-use token ID included.
func TestVerifierAcceptsOnlyCloudPortalSSOTokens(t *testing.T) {
	now := time.Now().Unix()
	cloudToken := func(mutate func(jwt.MapClaims)) jwt.MapClaims {
		// Exact payload of kombify-Cloud generateSSOToken.
		claims := jwt.MapClaims{
			"iss":                      "kombify-cloud",
			"aud":                      "kombify-tool:kombifystack",
			"jti":                      "8f14e45f-ceea-467a-9575-6f0a1c3e2b11",
			"contract_version":         1,
			"sub":                      "auth0|user-1",
			"tenant_id":                "usr:auth0|user-1",
			"email":                    "user@example.test",
			"name":                     "User",
			"tool":                     "kombifystack",
			"role":                     "admin",
			"roles":                    []string{"admin"},
			"https://kombify.io/roles": []string{"admin"},
			"iat":                      now,
			"exp":                      now + 300,
		}
		if mutate != nil {
			mutate(claims)
		}
		return claims
	}

	tests := []struct {
		name   string
		claims jwt.MapClaims
		accept bool
	}{
		{name: "cloud portal sso token", claims: cloudToken(nil), accept: true},
		{name: "foreign issuer", claims: cloudToken(func(c jwt.MapClaims) { c["iss"] = "kombify-gateway" })},
		{name: "missing issuer", claims: cloudToken(func(c jwt.MapClaims) { delete(c, "iss") })},
		{name: "cloud tool-api token", claims: cloudToken(func(c jwt.MapClaims) {
			c["aud"] = "kombify-tool-api"
			c["type"] = "tool_access"
		})},
		{name: "token for another tool", claims: cloudToken(func(c jwt.MapClaims) { c["aud"] = "kombify-tool:kombifysim" })},
		{name: "missing audience", claims: cloudToken(func(c jwt.MapClaims) { delete(c, "aud") })},
		{name: "missing exp", claims: cloudToken(func(c jwt.MapClaims) { delete(c, "exp") })},
		{name: "missing iat", claims: cloudToken(func(c jwt.MapClaims) { delete(c, "iat") })},
		{name: "iat in the future", claims: cloudToken(func(c jwt.MapClaims) { c["iat"] = now + 120 })},
		{name: "missing jti", claims: cloudToken(func(c jwt.MapClaims) { delete(c, "jti") })},
		{name: "lifetime over ten minutes", claims: cloudToken(func(c jwt.MapClaims) { c["exp"] = now + 601 })},
	}

	v, err := NewVerifier(Config{Secret: testSecret, AllowedTools: []string{"kombifystack"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, tt.claims).SignedString([]byte(testSecret))
			if err != nil {
				t.Fatal(err)
			}
			payload, err := v.Verify(token)
			if tt.accept {
				if err != nil || payload == nil || payload.Sub != "auth0|user-1" || payload.TenantID != "usr:auth0|user-1" {
					t.Fatalf("Verify() = %+v, %v; want accepted Cloud identity", payload, err)
				}
				return
			}
			if err == nil || payload != nil {
				t.Fatalf("Verify() accepted a token outside the Cloud portal SSO contract: %+v", payload)
			}
		})
	}
}
