package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	commonauthflow "github.com/kombifyio/homelab/internal/gocommon/authflow"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/internal/gocommon/servicecall"

	"github.com/kombifyio/homelab/internal/oidcretry"
	"github.com/kombifyio/homelab/internal/routes/trust"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/serviceauth"
	"github.com/kombifyio/homelab/pkg/trustedproxy"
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
	deviceSignInPath           = "/api/v2/auth/device/sign-in"
	deviceSignInCaller         = "homelab"
	deviceSignInAppID          = "homelab-desktop"
	deviceSignInGatewayTarget  = "gateway" // servicecall audiences are "kombify-" + target
	deviceSignInGatewayOrigin  = "https://api.kombify.io"
	deviceSignInAudience       = "https://api.kombify.io"
	deviceSignInIssuer         = "https://login.kombify.io"
	deviceTokenExchangeGrant   = "urn:ietf:params:oauth:grant-type:token-exchange"
	deviceSignInTokenTTL       = 45 * time.Second
	deviceProofLimit           = 4096
	deviceAnswerLimit          = 64 << 10
	deviceExchangeTimeout      = 20 * time.Second
	deviceSignInRateLimitRPS   = 0.1
	deviceSignInRateLimitBurst = 6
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
		strings.TrimRight(strings.TrimSpace(provider.Issuer()), "/") != deviceSignInIssuer ||
		provider.ClientSecret() == "" || resolve == nil {
		return nil
	}
	call := newDeviceGatewayCall()
	if call == nil {
		return nil
	}
	boot.browserSessions.SetDeviceStatus(sessionpolicy.NewDeviceStatus(call, deviceSignInGatewayOrigin))
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	h := &deviceSignIn{
		origin:        origin,
		call:          call.WithHTTPClient(&http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect}),
		http:          &http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect},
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
	// The Gateway's per-address nonce budget (30/min, v2 §6.3) sees this server's
	// address for every forwarded proof; bound each client IP (derived only from
	// trusted proxy hops, never client-prepended X-Forwarded-For / X-Real-IP) so
	// one caller cannot exhaust it for everyone.
	limiter := middleware.NewRateLimiter(deviceSignInRateLimitRPS, deviceSignInRateLimitBurst)
	return boot.browserSessions.WrapLogin(limitDeviceSignInByIP(limiter, trustedproxy.FromEnv(), http.HandlerFunc(h.serve)))
}

func deviceSignInRateLimitKey(proxies trustedproxy.Set, r *http.Request) string {
	ip := strings.TrimSpace(proxies.ClientIP(r))
	if addr, err := netip.ParseAddr(ip); err == nil {
		addr = addr.Unmap()
		if addr.Is6() {
			return netip.PrefixFrom(addr, 64).Masked().String()
		}
		return addr.String()
	}
	return ip
}

func limitDeviceSignInByIP(limiter *middleware.RateLimiter, proxies trustedproxy.Set, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow(deviceSignInRateLimitKey(proxies, r)) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Retry-After", "5")
			writeDeviceRefusal(w, http.StatusTooManyRequests,
				deviceRefusal{Error: "device_rate_limited", Class: "transient", Retryable: true})
			return
		}
		next.ServeHTTP(w, r)
	})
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
	proofs := r.Header.Values("DPoP")
	if r.ContentLength > 1024 || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&input) != nil ||
		!deviceIDPattern.MatchString(input.DeviceID) || len(proofs) != 1 {
		writeDeviceRefusal(w, http.StatusBadRequest,
			deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}
	proof := strings.TrimSpace(proofs[0])
	if proof == "" || len(proof) > deviceProofLimit {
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
		// Every non-transient server refusal uses 4xx: the Windows client treats
		// every 5xx as transient and retries up to 60 s (v2 §11).
		writeDeviceRefusal(w, http.StatusForbidden,
			deviceRefusal{Error: "device_client_mismatch", Class: "definite"})
		return
	}
	tokens, usedSecret, refusal := h.exchange(r.Context(), assertion)
	if refusal != nil {
		if refusal.body.Class == "transient" {
			w.Header().Set("Retry-After", "5")
		}
		writeDeviceRefusal(w, refusal.status, refusal.body)
		return
	}
	// The product session is stateless; the family the exchange opened is closed
	// at once with the credential that opened it, whatever happens next.
	defer h.revoke(tokens.RefreshToken, usedSecret)

	claims, err := h.provider.Verify(r.Context(), tokens.IDToken)
	if err != nil || strings.TrimSpace(claims.Subject) == "" || assertion.subject() != claims.Subject {
		logger.Default().Warn("device_sign_in_id_token_invalid")
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "device_exchange_refused", Class: "configuration"})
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
		// v2SessionTenantID prefers OrgID: it carries the resolved tenant, never
		// a raw claim the resolver did not choose (platform-5oo7ft).
		OrgID:    tenantID,
		Email:    claims.Email,
		Provider: h.provider.ID(),
		Role:     deviceFirstClaim(claims.Raw, "role", "local_role"),
	}
	active, err := h.activeMembership(r.Context(), sessionClaims)
	if err != nil {
		deviceUnavailable(w)
		return
	}
	if !active {
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "membership_required", Class: "definite"})
		return
	}
	token, err := h.browser.IssueDevice(sessionClaims, assertion.DeviceID)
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

// subject reads the assertion's unverified `sub` claim as a consistency check
// against the verified ID token's subject.
func (a deviceAssertion) subject() string {
	parts := strings.Split(a.Assertion, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return ""
	}
	return strings.TrimSpace(claims.Sub)
}

// newDeviceGatewayCall is this program's servicecall client for the Gateway's
// device routes (its own Ed25519 identity, audience kombify-gateway), or nil
// when the process has no service identity.
func newDeviceGatewayCall() *servicecall.Client {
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
	return call
}

// forwardDeviceProof sends the client's proof to the Gateway as this program's
// server (v2 §6.2 steps 1 to 4). A Gateway refusal, nonce challenge included,
// is returned for relaying unchanged (status, DPoP-Nonce, Retry-After and
// body), so the client runs the nonce, clock and class rules itself; an error
// is a transport or answer fault.
func forwardDeviceProof(ctx context.Context, call *servicecall.Client, deviceID, proof string) (deviceAssertion, *trust.DeviceGatewayRefusal, error) {
	var answer deviceAssertion
	refusal, err := postDeviceProof(ctx, call, deviceID, proof, map[string]string{"client": deviceSignInAppID}, &answer)
	if err != nil || refusal != nil {
		return deviceAssertion{}, refusal, err
	}
	if answer.Assertion == "" || answer.SubjectTokenType == "" {
		return deviceAssertion{}, nil, errors.New("device sign-in answer invalid")
	}
	return answer, nil, nil
}

// deviceProofCheck is the Gateway's answer to a proof check: whose device
// signed. It carries no assertion.
type deviceProofCheck struct {
	DeviceID string `json:"device_id"`
	ClientID string `json:"client_id"`
	Subject  string `json:"sub"`
}

// checkDeviceProof has the Gateway verify the proof without issuing anything
// (v2 §6.2, proof check), so it holds no sign-in lease and the person's next
// sign-in starts at once. Refusals and faults are those of forwardDeviceProof.
func checkDeviceProof(ctx context.Context, call *servicecall.Client, deviceID, proof string) (deviceProofCheck, *trust.DeviceGatewayRefusal, error) {
	var answer deviceProofCheck
	refusal, err := postDeviceProof(ctx, call, deviceID, proof, map[string]string{"client": deviceSignInAppID, "purpose": "proof"}, &answer)
	if err != nil || refusal != nil {
		return deviceProofCheck{}, refusal, err
	}
	if answer.DeviceID == "" || answer.ClientID == "" || answer.Subject == "" {
		return deviceProofCheck{}, nil, errors.New("device proof check answer invalid")
	}
	return answer, nil, nil
}

// postDeviceProof posts one proof to the device's Gateway sign-in route and
// reads a 200 answer into answer.
func postDeviceProof(ctx context.Context, call *servicecall.Client, deviceID, proof string, fields map[string]string, answer any) (*trust.DeviceGatewayRefusal, error) {
	body, _ := json.Marshal(fields)
	target := deviceSignInGatewayOrigin + "/v1/devices/" + url.PathEscape(deviceID) + "/sign-in"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("DPoP", proof)
	response, err := call.Do(ctx, request, nil)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close() //nolint:errcheck // read side
	raw, err := io.ReadAll(io.LimitReader(response.Body, deviceAnswerLimit))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		return &trust.DeviceGatewayRefusal{
			Status:     response.StatusCode,
			DPoPNonce:  response.Header.Get("DPoP-Nonce"),
			RetryAfter: response.Header.Get("Retry-After"),
			Body:       raw,
		}, nil
	}
	if json.Unmarshal(raw, answer) != nil {
		return nil, errors.New("device sign-in answer invalid")
	}
	return nil, nil
}

// forward relays forwardDeviceProof's refusal or fault to the client; relayed
// is then true.
func (h *deviceSignIn) forward(ctx context.Context, w http.ResponseWriter, deviceID, proof string) (deviceAssertion, bool) {
	answer, refusal, err := forwardDeviceProof(ctx, h.call, deviceID, proof)
	if err != nil {
		deviceUnavailable(w)
		return deviceAssertion{}, true
	}
	if refusal != nil {
		refusal.Write(w)
		return deviceAssertion{}, true
	}
	return answer, false
}

type deviceTokens struct {
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token"`
	// AccessToken and ExpiresIn are read only by the Gateway API token route
	// (device_gateway_token.go); the sign-in drops them with the exchange.
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
}

type deviceExchangeRefusal struct {
	status int
	body   deviceRefusal
}

// exchange trades the assertion for tokens at Auth0 (v2 §6.2 step 5): the
// `server` client authenticates with its secret, and a rotated-out secret is
// retried once with the next one, as the code exchange of the browser login.
func (h *deviceSignIn) exchange(ctx context.Context, assertion deviceAssertion) (deviceTokens, string, *deviceExchangeRefusal) {
	secret := h.provider.ClientSecret()
	tokens, code, detail, status := h.exchangeWithSecret(ctx, assertion, secret)
	if status != 0 && code == "invalid_client" && h.nextSecret != "" &&
		subtle.ConstantTimeCompare([]byte(secret), []byte(h.nextSecret)) != 1 {
		secret = h.nextSecret
		tokens, code, detail, status = h.exchangeWithSecret(ctx, assertion, secret)
	}
	if status == 0 {
		return tokens, secret, nil
	}
	switch {
	case code == "too_many_attempts" || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError || status < 0:
		// Checked first: a busy or failing provider decides nothing, whatever error code it names (v2 §11).
		return deviceTokens{}, "", &deviceExchangeRefusal{http.StatusServiceUnavailable,
			deviceRefusal{Error: "device_sign_in_unavailable", Class: "transient", Retryable: true}}
	case deviceMissingClientGrant(status, code, detail, deviceSignInAudience):
		// Auth0 answers a missing client grant with 403 access_denied too: a server
		// configuration defect, never a blocked account.
		logger.Default().Error("device_sign_in_missing_client_grant", "status", status)
		return deviceTokens{}, "", &deviceExchangeRefusal{http.StatusForbidden,
			deviceRefusal{Error: "device_exchange_refused", Class: "configuration"}}
	case code == "access_denied":
		// The account is blocked (v2 §11 class D).
		return deviceTokens{}, "", &deviceExchangeRefusal{http.StatusForbidden,
			deviceRefusal{Error: "access_denied", Class: "definite", Ask: true}}
	}
	// invalid_client, unauthorized_client, mfa_required and everything else a
	// retry cannot change: a configuration defect (v2 §11, 4xx so the client never
	// overrides configuration -> transient).
	logger.Default().Error("device_sign_in_exchange_refused", "oauth_error", code, "status", status)
	return deviceTokens{}, "", &deviceExchangeRefusal{http.StatusForbidden,
		deviceRefusal{Error: "device_exchange_refused", Class: "configuration"}}
}

func deviceMissingClientGrant(status int, code, detail, audience string) bool {
	if status != http.StatusForbidden || code != "access_denied" || audience == "" {
		return false
	}
	lower := strings.ToLower(detail)
	namesGrant := strings.Contains(lower, "client-grant") || strings.Contains(lower, "client grant")
	return namesGrant && strings.Contains(lower, strings.ToLower(audience))
}

// exchangeWithSecret returns status 0 on success; a negative status is a
// transport fault, otherwise the HTTP status, Auth0's error code and error_description.
func (h *deviceSignIn) exchangeWithSecret(ctx context.Context, assertion deviceAssertion, secret string) (deviceTokens, string, string, int) {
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
	encoded := form.Encode()
	response, err := oidcretry.Do(ctx, h.http, 20*time.Second, func(attemptCtx context.Context) (*http.Request, error) {
		request, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, h.provider.TokenURL(), strings.NewReader(encoded))
		if err != nil {
			return nil, err
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Accept", "application/json")
		request.SetBasicAuth(h.provider.ClientID(), secret)
		return request, nil
	})
	if err != nil {
		return deviceTokens{}, "", "", -1
	}
	defer response.Body.Close() //nolint:errcheck // read side
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxRotatingOIDCTokenBodyBytes))
	if err != nil {
		return deviceTokens{}, "", "", -1
	}
	if response.StatusCode != http.StatusOK {
		var failure struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(raw, &failure)
		return deviceTokens{}, strings.TrimSpace(failure.Error), strings.TrimSpace(failure.ErrorDescription), response.StatusCode
	}
	var tokens deviceTokens
	if json.Unmarshal(raw, &tokens) != nil || strings.TrimSpace(tokens.IDToken) == "" {
		return deviceTokens{}, "no_id_token", "", http.StatusBadGateway
	}
	return tokens, "", "", 0
}

// revoke closes the token family of one exchange at Auth0 (POST /oauth/revoke
// with the credential that opened it). It is best effort: a failure is logged,
// and the family then ends with its idle lifetime.
func (h *deviceSignIn) revoke(refreshToken, clientSecret string) {
	if strings.TrimSpace(refreshToken) == "" {
		return
	}
	if clientSecret == "" {
		clientSecret = h.provider.ClientSecret()
	}
	endpoint, ok := strings.CutSuffix(h.provider.TokenURL(), "/oauth/token")
	if !ok {
		logger.Default().Warn("device_sign_in_revoke_skipped", "reason", "token endpoint is not an Auth0 path")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), deviceExchangeTimeout)
	defer cancel()
	form := url.Values{"client_id": {h.provider.ClientID()}, "client_secret": {clientSecret}, "token": {refreshToken}}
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
// is an active member of its tenant. Absence is a definite refusal; a store
// fault returns an error so the caller answers 503 transient instead of 403.
func (h *deviceSignIn) activeMembership(ctx context.Context, claims authsession.Claims) (bool, error) {
	if h.memberships == nil {
		return false, nil
	}
	return trust.ActiveCloudMembership(ctx, h.memberships, claims.TenantID, claims.Subject)
}

func deviceFirstClaim(raw map[string]interface{}, keys ...string) string {
	for _, key := range keys {
		if value, ok := raw[key].(string); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
