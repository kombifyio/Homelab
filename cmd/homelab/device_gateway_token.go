package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"

	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/trustedproxy"
)

// The Gateway API token of the Connected Windows client (platform-1fttu5).
//
// The hosted dashboard reaches its data through the Gateway
// (api.kombify.io/v1/homelab) with the person's kombify API access token; the
// product session cookie is not that token, and Homelab's database grants no
// hosted rows without the Gateway's per-request context. In a browser the SPA
// gets the token from Auth0 itself. Inside the desktop client that Auth0
// navigation leaves the window for the system browser, so the token never
// reaches the window and every launch ended on "continue in your browser".
//
// This route gives the client the token by the same proof the device sign-in
// uses, without changing that route's custody: the product session cookie pair
// names the person, the device key's DPoP proof is forwarded to the Gateway
// exactly as the device sign-in forwards it, and only a Gateway assertion for
// the same subject, this program's client and the addressed device record is
// exchanged at Auth0. The refresh token of that exchange is revoked at once (no
// token family outlives the exchange); the answer is the access token alone
// (audience https://api.kombify.io, at most 900 s), with Cache-Control
// no-store and no cookie. The client holds it in memory for the open product
// page and asks again when it expires; each answer spends one exchange of the
// device record's Gateway budget (v2 §6.3).
const (
	deviceGatewayTokenPath = "/api/v2/auth/device/gateway-token"
	// deviceAccessTokenMaxLifetime is the bound the device sign-in sets on every
	// API access token (desktop-device-sign-in.v2.md §10.5, Gateway
	// auth0/scripts/provision-device-sign-in.mjs); a longer one is refused.
	deviceAccessTokenMaxLifetime = 900 * time.Second
	deviceAccessTokenClockSkew   = 30 * time.Second
)

type deviceGatewayToken struct {
	signIn  *deviceSignIn
	session func(*http.Request) (subject, tenant string, err error)
	// access verifies the access token of the exchange against the issuer's
	// keys: issuer, audience https://api.kombify.io, RS256, exp and iat.
	access *oidcclient.Verifier
	now    func() time.Time
}

// newDeviceGatewayTokenHandler returns the route, or nil where the device
// sign-in cannot exist either (same preconditions).
func newDeviceGatewayTokenHandler(boot *v2Boot, provider *oidcclient.Provider, origin string) http.Handler {
	if boot == nil || !boot.saasMode || boot.browserSessions == nil || boot.authStore == nil ||
		origin != "https://homelab.kombify.io" || provider == nil || provider.Kind() != oidcclient.KindAuth0 ||
		strings.TrimRight(strings.TrimSpace(provider.Issuer()), "/") != deviceSignInIssuer ||
		provider.ClientSecret() == "" {
		return nil
	}
	call := newDeviceGatewayCall()
	if call == nil {
		return nil
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	access, err := oidcclient.NewVerifier(oidcclient.VerifierConfig{
		Issuer:     provider.Issuer(),
		Audience:   deviceSignInAudience,
		JWKSURL:    strings.TrimRight(strings.TrimSpace(provider.Issuer()), "/") + "/.well-known/jwks.json",
		HTTPClient: &http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect},
		ClockSkew:  deviceAccessTokenClockSkew,
	})
	if err != nil {
		logger.Default().Warn("device_gateway_token_unavailable", "reason", "access token verifier invalid")
		return nil
	}
	h := &deviceGatewayToken{
		access: access,
		now:    time.Now,
		signIn: &deviceSignIn{
			origin:      origin,
			call:        call.WithHTTPClient(&http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect}),
			http:        &http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect},
			provider:    provider,
			nextSecret:  v2FirstEnv(homelabAuthCloudClientSecretNext),
			memberships: boot.authStore,
		},
		session: func(r *http.Request) (string, string, error) {
			transfer, err := boot.browserSessions.VerifyTransfer(r)
			if err != nil {
				return "", "", err
			}
			return strings.TrimSpace(transfer.Claims.Subject), strings.TrimSpace(transfer.Claims.TenantID), nil
		},
	}
	limiter := middleware.NewRateLimiter(deviceSignInRateLimitRPS, deviceSignInRateLimitBurst)
	return limitDeviceSignInByIP(limiter, trustedproxy.FromEnv(), http.HandlerFunc(h.serve))
}

func (h *deviceGatewayToken) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if origin := r.Header.Get("Origin"); origin != "" && origin != h.signIn.origin {
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "origin_refused", Class: "definite"})
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		writeDeviceRefusal(w, http.StatusUnsupportedMediaType, deviceRefusal{Error: "json_required", Class: "configuration"})
		return
	}
	// The person first: an anonymous caller never reaches the Gateway's nonce budget.
	subject, tenant, err := h.session(r)
	if err != nil || subject == "" || tenant == "" {
		writeDeviceRefusal(w, http.StatusUnauthorized, deviceRefusal{Error: "session_required", Class: "definite", Ask: true})
		return
	}
	var input struct {
		DeviceID string `json:"device_id"`
	}
	proofs := r.Header.Values("DPoP")
	if r.ContentLength > 1024 || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&input) != nil ||
		!deviceIDPattern.MatchString(input.DeviceID) || len(proofs) != 1 {
		writeDeviceRefusal(w, http.StatusBadRequest, deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}
	proof := strings.TrimSpace(proofs[0])
	if proof == "" || len(proof) > deviceProofLimit {
		writeDeviceRefusal(w, http.StatusBadRequest, deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}
	active, err := h.signIn.activeMembership(r.Context(), authsession.Claims{Subject: subject, TenantID: tenant})
	if err != nil {
		deviceUnavailable(w)
		return
	}
	if !active {
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "membership_required", Class: "definite"})
		return
	}

	assertion, relayed := h.signIn.forward(r.Context(), w, input.DeviceID, proof)
	if relayed {
		return
	}
	if assertion.ClientID != h.signIn.provider.ClientID() || assertion.DeviceID != input.DeviceID {
		logger.Default().Error("device_gateway_token_client_mismatch")
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "device_client_mismatch", Class: "definite"})
		return
	}
	if assertion.subject() != subject {
		// The device record names another account than the session: nothing is exchanged.
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "device_account_mismatch", Class: "definite"})
		return
	}
	tokens, usedSecret, refusal := h.signIn.exchange(r.Context(), assertion)
	if refusal != nil {
		if refusal.body.Class == "transient" {
			w.Header().Set("Retry-After", "5")
		}
		writeDeviceRefusal(w, refusal.status, refusal.body)
		return
	}
	// The same custody as the device sign-in: the family the exchange opened is
	// closed at once; only the short-lived access token leaves this process.
	defer h.signIn.revoke(tokens.RefreshToken, usedSecret)

	claims, err := h.signIn.provider.Verify(r.Context(), tokens.IDToken)
	if err != nil || strings.TrimSpace(claims.Subject) != subject {
		logger.Default().Warn("device_gateway_token_id_token_invalid")
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "device_exchange_refused", Class: "configuration"})
		return
	}
	accessToken := strings.TrimSpace(tokens.AccessToken)
	expiresIn, ok := h.verifiedLifetime(r, accessToken, tokens.ExpiresIn, subject)
	if !ok {
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "device_exchange_refused", Class: "configuration"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   expiresIn,
		"subject":      subject,
	})
}

// verifiedLifetime checks the access token before it leaves this process: a
// signature of the issuer's keys, issuer, audience https://api.kombify.io, the
// session's subject, and a lifetime within the device sign-in bound (Auth0's
// expires_in and the token's own exp both at most 900 s). Returns the seconds
// the client may use it, the smaller of expires_in and exp.
func (h *deviceGatewayToken) verifiedLifetime(r *http.Request, accessToken string, expiresIn int, subject string) (int, bool) {
	if accessToken == "" || expiresIn <= 0 || time.Duration(expiresIn)*time.Second > deviceAccessTokenMaxLifetime {
		logger.Default().Error("device_gateway_token_lifetime_invalid", "expires_in", expiresIn)
		return 0, false
	}
	claims, err := h.access.Verify(r.Context(), accessToken)
	if err != nil || strings.TrimSpace(claims.Subject) != subject || claims.Expires <= 0 {
		logger.Default().Warn("device_gateway_token_access_token_invalid")
		return 0, false
	}
	now := h.now()
	remaining := time.Unix(claims.Expires, 0).Sub(now)
	if remaining <= 0 || remaining > deviceAccessTokenMaxLifetime+deviceAccessTokenClockSkew {
		logger.Default().Error("device_gateway_token_lifetime_invalid", "exp_in_seconds", int(remaining.Seconds()))
		return 0, false
	}
	if seconds := int(remaining.Seconds()); seconds < expiresIn {
		expiresIn = seconds
	}
	return expiresIn, expiresIn > 0
}
