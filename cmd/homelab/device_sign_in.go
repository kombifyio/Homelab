package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	commonauthflow "github.com/kombifyio/homelab/internal/gocommon/authflow"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/internal/gocommon/servicecall"

	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/serviceauth"
)

// Device sign-in v2 for the Homelab Runtime (workspace
// platform/standards/desktop-device-sign-in.v2.md §6.2, D-2026-11-18-16).
//
// Homelab Runtime is a `server` program of the Gateway client table
// (`homelab-desktop`, serverCaller `homelab`): the Windows client holds the
// device key and never sees the assertion. It sends its DPoP proof here; this
// server forwards it to the Gateway over servicecall (its own Ed25519 identity,
// at most 60 s, audience kombify-gateway), exchanges the 60 s assertion at Auth0
// with the client secret of "kombify Homelab Web" and mints the product session
// (the same HS256 cookie pair the browser login mints) for the client to import.
// The product session is stateless, so the Auth0 refresh token of the exchange is
// revoked at once: no token family outlives the exchange.
const (
	deviceSignInPath          = "/api/v2/auth/device/sign-in"
	deviceSignInCaller        = "homelab"
	deviceSignInAppID         = "homelab-desktop"
	deviceSignInGatewayTarget = "kombify-gateway"
	deviceSignInGatewayOrigin = "https://api.kombify.io"
	deviceSignInAudience      = "https://api.kombify.io"
	deviceTokenExchangeGrant  = "urn:ietf:params:oauth:grant-type:token-exchange"
	deviceSignInTokenTTL      = 45 * time.Second
	deviceProofLimit          = 4096
	deviceAnswerLimit         = 64 << 10
	deviceExchangeTimeout     = 20 * time.Second
)

var deviceIDPattern = regexp.MustCompile(`^dvr_[0-9A-HJKMNP-TV-Z]{26}$`)

type deviceSignIn struct {
	origin        string
	call          *servicecall.Client
	http          *http.Client
	provider      *oidcclient.Provider
	nextSecret    string
	resolveTenant commonauthflow.TenantResolver
	upsert        commonauthflow.UserUpsert
	memberships   controlplane.AuthStore
	sessions      *authsession.Manager
	browser       *sessionpolicy.Browser
	cookieName    string
	secure        bool
	defaultTenant string
}

// newDeviceSignInHandler returns the device sign-in route, or nil when this
// process cannot serve it: no hosted Homelab origin, no browser-session policy,
// no Auth0 client secret, no Ed25519 service identity.
func newDeviceSignInHandler(boot *v2Boot, provider *oidcclient.Provider, resolve commonauthflow.TenantResolver,
	upsert commonauthflow.UserUpsert, origin string, secure bool) http.Handler {
	if boot == nil || !boot.saasMode || boot.session == nil || boot.browserSessions == nil || boot.authStore == nil ||
		origin != "https://homelab.kombify.io" || provider == nil || provider.Kind() != oidcclient.KindAuth0 ||
		provider.ClientSecret() == "" || resolve == nil {
		return nil
	}
	cfg, err := serviceauth.Apply(servicecall.Config{
		ServiceName: deviceSignInCaller,
		Target:      deviceSignInGatewayTarget,
		TokenTTL:    deviceSignInTokenTTL,
	})
	if err != nil || len(cfg.SigningKey) == 0 {
		logger.Default().Warn("device_sign_in_unavailable", "reason", "no Ed25519 service identity")
		return nil
	}
	call, err := servicecall.NewClient(cfg)
	if err != nil {
		logger.Default().Warn("device_sign_in_unavailable", "reason", "service client invalid")
		return nil
	}
	h := &deviceSignIn{
		origin:        origin,
		call:          call.WithHTTPClient(&http.Client{Timeout: deviceExchangeTimeout}),
		http:          &http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		provider:      provider,
		nextSecret:    v2FirstEnv(homelabAuthCloudClientSecretNext),
		resolveTenant: resolve,
		upsert:        upsert,
		memberships:   boot.authStore,
		sessions:      boot.session,
		browser:       boot.browserSessions,
		cookieName:    boot.cookieName,
		secure:        secure,
		defaultTenant: boot.defaultTenant,
	}
	return boot.browserSessions.WrapLogin(http.HandlerFunc(h.serve))
}

// deviceRefusal is the answer shape of the Gateway's refusals (v2 §11), so the
// client reads one shape from either source.
type deviceRefusal struct {
	Error     string `json:"error"`
	Class     string `json:"class"`
	Retryable bool   `json:"retryable"`
	Ask       bool   `json:"ask"`
}

func writeDeviceRefusal(w http.ResponseWriter, status int, refusal deviceRefusal) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(refusal)
}

func deviceUnavailable(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	writeDeviceRefusal(w, http.StatusServiceUnavailable,
		deviceRefusal{Error: "device_sign_in_unavailable", Class: "transient", Retryable: true})
}

func (h *deviceSignIn) serve(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if origin := r.Header.Get("Origin"); origin != "" && origin != h.origin {
		http.Error(w, "foreign origin", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		http.Error(w, "JSON required", http.StatusUnsupportedMediaType)
		return
	}
	var input struct {
		DeviceID string `json:"device_id"`
	}
	proof := strings.TrimSpace(r.Header.Get("DPoP"))
	if r.ContentLength > 1024 || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&input) != nil ||
		!deviceIDPattern.MatchString(input.DeviceID) || proof == "" || len(proof) > deviceProofLimit {
		writeDeviceRefusal(w, http.StatusBadRequest,
			deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}

	assertion, relayed := h.forward(r.Context(), w, input.DeviceID, proof)
	if relayed {
		return
	}
	if assertion.ClientID != h.provider.ClientID() || assertion.DeviceID != input.DeviceID {
		logger.Default().Error("device_sign_in_client_mismatch")
		writeDeviceRefusal(w, http.StatusBadGateway,
			deviceRefusal{Error: "device_client_mismatch", Class: "configuration"})
		return
	}
	tokens, refusal := h.exchange(r.Context(), assertion)
	if refusal != nil {
		writeDeviceRefusal(w, refusal.status, refusal.body)
		return
	}
	// The product session is stateless; the family the exchange opened is closed
	// at once, whatever happens next.
	defer h.revoke(tokens.RefreshToken)

	claims, err := h.provider.Verify(r.Context(), tokens.IDToken)
	if err != nil {
		logger.Default().Warn("device_sign_in_id_token_invalid")
		writeDeviceRefusal(w, http.StatusBadGateway, deviceRefusal{Error: "device_exchange_refused", Class: "configuration"})
		return
	}
	tenantID, err := h.resolveTenant(r.Context(), claims, h.provider.ID(), h.defaultTenant)
	if err != nil || strings.TrimSpace(tenantID) == "" {
		deviceUnavailable(w)
		return
	}
	tenantID = strings.TrimSpace(tenantID)
	if h.upsert != nil {
		if err := h.upsert(r.Context(), claims, tenantID, h.provider.ID()); err != nil {
			deviceUnavailable(w)
			return
		}
	}
	sessionClaims := authsession.Claims{
		Subject:  claims.Subject,
		TenantID: tenantID,
		OrgID:    deviceFirstClaim(claims.Raw, "org_id", "org", "project_id"),
		Email:    claims.Email,
		Provider: h.provider.ID(),
		Role:     deviceFirstClaim(claims.Raw, "role", "local_role"),
	}
	if !h.activeMembership(r.Context(), sessionClaims) {
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "membership_required", Class: "definite"})
		return
	}
	token, err := h.sessions.Issue(sessionClaims)
	if err != nil {
		deviceUnavailable(w)
		return
	}
	authsession.SetSessionCookie(w, h.cookieName, token, h.secure)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"subject": sessionClaims.Subject, "tenantId": sessionClaims.TenantID, "device_id": assertion.DeviceID,
	})
}

type deviceAssertion struct {
	Assertion        string `json:"assertion"`
	SubjectTokenType string `json:"subject_token_type"`
	DeviceID         string `json:"device_id"`
	ClientID         string `json:"client_id"`
	Scope            string `json:"scope"`
}

// forward sends the client's proof to the Gateway as this program's server
// (v2 §6.2 steps 1 to 4). A Gateway refusal, nonce challenge included, is
// relayed unchanged (status, DPoP-Nonce, Retry-After and body), so the client
// runs the nonce, clock and class rules itself; relayed is then true.
func (h *deviceSignIn) forward(ctx context.Context, w http.ResponseWriter, deviceID, proof string) (deviceAssertion, bool) {
	body, _ := json.Marshal(map[string]string{"client": deviceSignInAppID})
	target := deviceSignInGatewayOrigin + "/v1/devices/" + url.PathEscape(deviceID) + "/sign-in"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		deviceUnavailable(w)
		return deviceAssertion{}, true
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("DPoP", proof)
	response, err := h.call.Do(ctx, request, nil)
	if err != nil {
		deviceUnavailable(w)
		return deviceAssertion{}, true
	}
	defer response.Body.Close() //nolint:errcheck // read side
	raw, err := io.ReadAll(io.LimitReader(response.Body, deviceAnswerLimit))
	if err != nil {
		deviceUnavailable(w)
		return deviceAssertion{}, true
	}
	if response.StatusCode != http.StatusOK {
		for _, name := range []string{"DPoP-Nonce", "Retry-After"} {
			if value := response.Header.Get(name); value != "" {
				w.Header().Set(name, value)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(response.StatusCode)
		_, _ = w.Write(raw)
		return deviceAssertion{}, true
	}
	var answer deviceAssertion
	if json.Unmarshal(raw, &answer) != nil || answer.Assertion == "" || answer.SubjectTokenType == "" {
		deviceUnavailable(w)
		return deviceAssertion{}, true
	}
	return answer, false
}

type deviceTokens struct {
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
}

type deviceExchangeRefusal struct {
	status int
	body   deviceRefusal
}

// exchange trades the assertion for tokens at Auth0 (v2 §6.2 step 5): the
// `server` client authenticates with its secret, and a rotated-out secret is
// retried once with the next one, as the code exchange of the browser login.
func (h *deviceSignIn) exchange(ctx context.Context, assertion deviceAssertion) (deviceTokens, *deviceExchangeRefusal) {
	tokens, code, status := h.exchangeWithSecret(ctx, assertion, h.provider.ClientSecret())
	if status != 0 && code == "invalid_client" && h.nextSecret != "" &&
		subtle.ConstantTimeCompare([]byte(h.provider.ClientSecret()), []byte(h.nextSecret)) != 1 {
		tokens, code, status = h.exchangeWithSecret(ctx, assertion, h.nextSecret)
	}
	if status == 0 {
		return tokens, nil
	}
	switch {
	case code == "access_denied":
		// The account is blocked (v2 §11 class D).
		return deviceTokens{}, &deviceExchangeRefusal{http.StatusForbidden,
			deviceRefusal{Error: "access_denied", Class: "definite", Ask: true}}
	case code == "too_many_attempts" || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError || status < 0:
		return deviceTokens{}, &deviceExchangeRefusal{http.StatusServiceUnavailable,
			deviceRefusal{Error: "device_sign_in_unavailable", Class: "transient", Retryable: true}}
	}
	// invalid_client, unauthorized_client, mfa_required and everything else a
	// retry cannot change: a configuration defect (v2 §11).
	logger.Default().Error("device_sign_in_exchange_refused", "oauth_error", code, "status", status)
	return deviceTokens{}, &deviceExchangeRefusal{http.StatusBadGateway,
		deviceRefusal{Error: "device_exchange_refused", Class: "configuration"}}
}

// exchangeWithSecret returns status 0 on success; a negative status is a
// transport fault, otherwise the HTTP status and Auth0's error code.
func (h *deviceSignIn) exchangeWithSecret(ctx context.Context, assertion deviceAssertion, secret string) (deviceTokens, string, int) {
	scope := strings.TrimSpace(assertion.Scope)
	form := url.Values{
		"grant_type":         {deviceTokenExchangeGrant},
		"subject_token":      {assertion.Assertion},
		"subject_token_type": {assertion.SubjectTokenType},
		"audience":           {deviceSignInAudience},
	}
	if scope != "" {
		form.Set("scope", scope)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, h.provider.TokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return deviceTokens{}, "", -1
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("Accept", "application/json")
	request.SetBasicAuth(h.provider.ClientID(), secret)
	response, err := h.http.Do(request)
	if err != nil {
		return deviceTokens{}, "", -1
	}
	defer response.Body.Close() //nolint:errcheck // read side
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxRotatingOIDCTokenBodyBytes))
	if err != nil {
		return deviceTokens{}, "", -1
	}
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &failure)
		return deviceTokens{}, strings.TrimSpace(failure.Error), response.StatusCode
	}
	var tokens deviceTokens
	if json.Unmarshal(raw, &tokens) != nil || strings.TrimSpace(tokens.IDToken) == "" {
		return deviceTokens{}, "no_id_token", http.StatusBadGateway
	}
	return tokens, "", 0
}

// revoke closes the token family of one exchange at Auth0 (POST /oauth/revoke
// with the client's own credentials). It is best effort: a failure is logged,
// and the family then ends with its idle lifetime.
func (h *deviceSignIn) revoke(refreshToken string) {
	if strings.TrimSpace(refreshToken) == "" {
		return
	}
	endpoint, ok := strings.CutSuffix(h.provider.TokenURL(), "/oauth/token")
	if !ok {
		logger.Default().Warn("device_sign_in_revoke_skipped", "reason", "token endpoint is not an Auth0 path")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deviceExchangeTimeout)
	defer cancel()
	form := url.Values{"client_id": {h.provider.ClientID()}, "client_secret": {h.provider.ClientSecret()}, "token": {refreshToken}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/oauth/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := h.http.Do(request)
	if err != nil {
		logger.Default().Warn("device_sign_in_revoke_failed", "error", err)
		return
	}
	defer response.Body.Close() //nolint:errcheck // body is drained and not read
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	if response.StatusCode != http.StatusOK {
		logger.Default().Warn("device_sign_in_revoke_failed", "status", strconv.Itoa(response.StatusCode))
	}
}

// activeMembership is the admission of the native browser login: the identity
// is an active member of its tenant.
func (h *deviceSignIn) activeMembership(ctx context.Context, claims authsession.Claims) bool {
	if claims.Subject == "" || claims.TenantID == "" || h.memberships == nil {
		return false
	}
	m, err := h.memberships.GetMembership(ctx, claims.TenantID, claims.Subject)
	return err == nil && m != nil && m.Status == "active" && m.TenantID == claims.TenantID &&
		m.UserID == claims.Subject && m.ProviderKey == "cloud" && m.SubjectID == claims.Subject
}

func deviceFirstClaim(raw map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value, ok := raw[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
