package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"

	"github.com/kombifyio/homelab/internal/routes/trust"
	"github.com/kombifyio/homelab/pkg/auth/sessionpolicy"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/trustedproxy"
)

// Device enrollment through the Homelab Runtime (workspace
// platform/standards/desktop-device-sign-in.v2.md §4, "Server programs").
//
// A Windows computer that runs only the Homelab client has no other kombify
// program to create the §2 device key, and Homelab Runtime is a `server` program:
// the Gateway admits `homelab-desktop` only when the request carries this
// server's own servicecall identity (caller `homelab`, audience kombify-gateway),
// the person's fresh https://api.kombify.io bearer and the shell's RFC 9449
// proof with a Gateway nonce. So the shell creates the key and sends the §4
// body and its proof here, and this route forwards both to
// POST https://api.kombify.io/v1/devices — the same pair's other direction from
// the forwarded sign-in proof (device_sign_in.go), and the shape Paperwork's
// servers use for its shell.
//
// The bearer is the person's own `https://api.kombify.io` access token from the
// interactive sign-in that just completed, because only that one carries the
// interactive `auth_time` the Gateway requires (≤300 s, §4; an older token is
// the Gateway's definite `device_enrollment_stale`). Homelab Runtime keeps no
// Auth0 token per person — its product session is a stateless HS256 cookie minted
// from the ID token, and the refresh token of the exchange is revoked at once —
// so the token is the one the browser sign-in's own code exchange returned
// (interactiveGatewayTokens, filled by rotatingOIDCCodeExchanger). That needs the
// authorization request to name the Gateway's audience:
// HOMELAB_V2_AUTH_API_AUDIENCE=https://api.kombify.io. Unset, the sign-in asks
// for no API audience and this route forwards nothing.
const (
	deviceEnrollPath = "/api/v2/auth/device/enroll"
	// deviceEnrollBodyLimit bounds the §4 body (platform, custody_class,
	// display_name, device_ref, app_id), not the proof.
	deviceEnrollBodyLimit = 2048
	// deviceEnrollDevicesPath is the Gateway's enrollment route, and the URL every
	// enrollment proof is bound to (v2 §4: the shell sets it as `htu`).
	deviceEnrollDevicesPath = "/v1/devices"
	// deviceEnrollPlatform is the one platform this route serves.
	deviceEnrollPlatform = "windows"
	// deviceEnrollAuthAge is the freshness §4 requires of the forwarded bearer
	// (auth_time ≤300 s). It also bounds how long a captured token is kept: an
	// enrollment happens seconds after the sign-in that produced it.
	deviceEnrollAuthAge = 300 * time.Second
	deviceEnrollNameMax = 64
	deviceEnrollRefMax  = 128
	// deviceEnrollEntries bounds the captured interactive sessions.
	deviceEnrollEntries = 64
	// deviceEnrollEnvAudience enables the Gateway audience on the interactive
	// sign-in; the value must be the Gateway's audience (nothing else is forwarded).
	deviceEnrollEnvAudience = "HOMELAB_V2_AUTH_API_AUDIENCE"
)

// deviceEnrollCustodies are the §2 custody classes (the Gateway's own set).
var deviceEnrollCustodies = map[string]bool{"hardware": true, "os-protected": true, "software": true}

// deviceEnrollRefPattern is the Connect installation reference (§4 `device_ref`).
var deviceEnrollRefPattern = regexp.MustCompile(`^dev_[A-Za-z0-9_-]{43}$`)

// deviceEnroll is the route and what it needs besides the device sign-in.
type deviceEnroll struct {
	signIn *deviceSignIn
	// bearer returns the person's fresh https://api.kombify.io access token, or
	// false when this sign-in did not obtain one.
	bearer func(subject, session string) (string, bool)
	// session names the person of the product session the shell presents.
	session func(*http.Request) (subject, tenant, session string, err error)
}

// newDeviceEnrollHandler returns the enrollment route, or nil where the device
// sign-in cannot exist either (same preconditions: this process is the hosted
// Homelab, with the Auth0 registration the Gateway's table names).
func newDeviceEnrollHandler(boot *v2Boot, provider *oidcclient.Provider, origin string,
	bearer *interactiveGatewayTokens) http.Handler {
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
	h := &deviceEnroll{
		signIn: &deviceSignIn{
			origin:      origin,
			call:        call.WithHTTPClient(&http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect}),
			http:        &http.Client{Timeout: deviceExchangeTimeout, CheckRedirect: noRedirect},
			provider:    provider,
			memberships: boot.authStore,
		},
		bearer: bearer.take,
		session: func(r *http.Request) (string, string, string, error) {
			transfer, err := boot.browserSessions.VerifyTransfer(r)
			if err != nil {
				return "", "", "", err
			}
			return strings.TrimSpace(transfer.Claims.Subject), strings.TrimSpace(transfer.Claims.TenantID), enrollmentSession(r, boot.cookieName), nil
		},
	}
	// Each attempt spends one proof and one enrollment of the person's daily
	// bound (§4); one client address cannot exhaust either for everyone.
	limiter := middleware.NewRateLimiter(deviceSignInRateLimitRPS, deviceSignInRateLimitBurst)
	return limitDeviceSignInByIP(limiter, trustedproxy.FromEnv(), http.HandlerFunc(h.serve))
}

func (h *deviceEnroll) serve(w http.ResponseWriter, r *http.Request) {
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
	subject, tenant, session, err := h.session(r)
	if err != nil || subject == "" || tenant == "" {
		writeDeviceRefusal(w, http.StatusUnauthorized, deviceRefusal{Error: "session_required", Class: "definite", Ask: true})
		return
	}
	var input struct {
		Platform     string `json:"platform"`
		CustodyClass string `json:"custody_class"`
		DisplayName  string `json:"display_name"`
		DeviceRef    string `json:"device_ref"`
		AppID        string `json:"app_id"`
	}
	proofs := r.Header.Values("DPoP")
	if r.ContentLength > deviceEnrollBodyLimit ||
		json.NewDecoder(http.MaxBytesReader(w, r.Body, deviceEnrollBodyLimit)).Decode(&input) != nil ||
		len(proofs) != 1 {
		writeDeviceRefusal(w, http.StatusBadRequest, deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}
	proof := strings.TrimSpace(proofs[0])
	if proof == "" || len(proof) > deviceProofLimit {
		writeDeviceRefusal(w, http.StatusBadRequest, deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}
	// Closed by default (§4): this route serves the Homelab Windows client only,
	// and only this server's own entry of the Gateway's table.
	if strings.TrimSpace(input.AppID) != "" && strings.TrimSpace(input.AppID) != deviceSignInAppID {
		writeDeviceRefusal(w, http.StatusBadRequest, deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}
	if input.Platform != deviceEnrollPlatform || !deviceEnrollCustodies[input.CustodyClass] ||
		!deviceEnrollName(input.DisplayName) ||
		(input.DeviceRef != "" && (!deviceEnrollRefPattern.MatchString(input.DeviceRef) || len(input.DeviceRef) > deviceEnrollRefMax)) {
		writeDeviceRefusal(w, http.StatusBadRequest, deviceRefusal{Error: "device_request_invalid", Class: "configuration"})
		return
	}
	active, err := h.signIn.activeMembership(r.Context(), authClaimsFor(subject, tenant))
	if err != nil {
		deviceUnavailable(w)
		return
	}
	if !active {
		writeDeviceRefusal(w, http.StatusForbidden, deviceRefusal{Error: "membership_required", Class: "definite"})
		return
	}
	token, ok := h.bearer(subject, session)
	if !ok {
		// Not a fault of the caller: this sign-in carried no API audience (the
		// deployment's HOMELAB_V2_AUTH_API_AUDIENCE), so there is nothing to
		// forward. The client keeps its state and asks again at its next start.
		logger.Default().Warn("device_enroll_bearer_missing")
		w.Header().Set("Retry-After", "5")
		writeDeviceRefusal(w, http.StatusServiceUnavailable,
			deviceRefusal{Error: "device_enrollment_unavailable", Class: "transient", Retryable: true})
		return
	}
	// The §4 body this server's own entry enrolls with: the shell's values, its
	// own app_id, and nothing the shell sent that this route does not keep.
	body := map[string]string{
		"platform":      input.Platform,
		"custody_class": input.CustodyClass,
		"display_name":  strings.TrimSpace(input.DisplayName),
		"app_id":        deviceSignInAppID,
	}
	if input.DeviceRef != "" {
		body["device_ref"] = input.DeviceRef
	}
	payload, err := json.Marshal(body)
	if err != nil {
		deviceUnavailable(w)
		return
	}
	h.forward(r.Context(), w, token, proof, payload)
}

// forward sends the body and the proof to the Gateway's devices route with the
// person's bearer, over this program's servicecall identity: the entry's
// serverCaller (`homelab`), at most 60 s, audience kombify-gateway (§4, §6.2 step
// 5). The Gateway's answer is relayed as it came — status, `DPoP-Nonce`,
// `Retry-After` and body — so the shell runs the §6.2 nonce retry and reads the
// §11 classes itself; its 201 (created) and 200 (the record of a key that is
// already registered, §4) are the one 200 the shell accepts. Nothing of the
// proof, the bearer or the body is logged: a refusal logs its status only.
func (h *deviceEnroll) forward(ctx context.Context, w http.ResponseWriter, token, proof string, payload []byte) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost,
		deviceSignInGatewayOrigin+deviceEnrollDevicesPath, bytes.NewReader(payload))
	if err != nil {
		deviceUnavailable(w)
		return
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("DPoP", proof)
	response, err := h.signIn.call.Do(ctx, request, nil)
	if err != nil {
		deviceUnavailable(w)
		return
	}
	defer response.Body.Close() //nolint:errcheck // read side
	raw, err := io.ReadAll(io.LimitReader(response.Body, deviceAnswerLimit))
	if err != nil {
		deviceUnavailable(w)
		return
	}
	switch response.StatusCode {
	case http.StatusOK, http.StatusCreated:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	logger.Default().Warn("device_enroll_refused", "status", strconv.Itoa(response.StatusCode))
	(&trust.DeviceGatewayRefusal{
		Status:     response.StatusCode,
		DPoPNonce:  response.Header.Get("DPoP-Nonce"),
		RetryAfter: response.Header.Get("Retry-After"),
		Body:       raw,
	}).Write(w)
}

// deviceEnrollName reports whether a display name is one the Gateway keeps: at
// most 64 characters, no control characters, not empty (boundedName, §4).
func deviceEnrollName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len([]rune(trimmed)) > deviceEnrollNameMax {
		return false
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

func authClaimsFor(subject, tenant string) authsession.Claims {
	return authsession.Claims{Subject: subject, TenantID: tenant, OrgID: tenant}
}

// interactiveGatewayTokens keeps the one credential an enrollment is forwarded
// with (§4): the person's own https://api.kombify.io access token from the
// interactive sign-in that just completed. Only a token this process verified
// against the tenant's keys is kept, bound to its subject and issued session, only for
// deviceEnrollAuthAge, and never on disk, in a log or in an answer. A nil store
// (the sign-in asks for no API audience) keeps nothing.
type interactiveGatewayTokens struct {
	verifier *oidcclient.Verifier
	now      func() time.Time

	mu      sync.Mutex
	entries map[string]interactiveGatewayToken
}

type interactiveGatewayToken struct {
	subject string
	token   string
	expires time.Time
}

// newInteractiveGatewayTokens returns the store for a deployment whose sign-in
// asks for the Gateway's audience (HOMELAB_V2_AUTH_API_AUDIENCE), or nil.
func newInteractiveGatewayTokens(issuer string, client *http.Client) *interactiveGatewayTokens {
	if v2AuthGatewayAudience() == "" {
		return nil
	}
	verifier, err := oidcclient.NewVerifier(oidcclient.VerifierConfig{
		Issuer:     issuer,
		Audience:   deviceSignInAudience,
		JWKSURL:    strings.TrimRight(strings.TrimSpace(issuer), "/") + "/.well-known/jwks.json",
		HTTPClient: client,
		ClockSkew:  deviceAccessTokenClockSkew,
	})
	if err != nil {
		logger.Default().Warn("device_enroll_unavailable", "reason", "access token verifier invalid")
		return nil
	}
	return &interactiveGatewayTokens{verifier: verifier, now: time.Now, entries: map[string]interactiveGatewayToken{}}
}

// record captures the access token of one code exchange until its callback completes. A token that is not this
// tenant's JWT for the Gateway audience, or that names no subject, is not kept:
// either the deployment asks for no API audience (Auth0 answers an opaque
// /userinfo token) or the registration is not granted the API.
func (s *interactiveGatewayTokens) record(ctx context.Context, raw string) {
	if s == nil || strings.TrimSpace(raw) == "" {
		return
	}
	claims, err := s.verifier.Verify(ctx, strings.TrimSpace(raw))
	if err != nil || claims == nil || strings.TrimSpace(claims.Subject) == "" || claims.Expires <= 0 {
		return
	}
	now := s.now()
	expires := now.Add(deviceEnrollAuthAge)
	if tokenExpiry := time.Unix(claims.Expires, 0); tokenExpiry.Before(expires) {
		expires = tokenExpiry
	}
	if !expires.After(now) {
		return
	}
	// The callback must finish verifying the ID token and issue its product
	// session before this credential becomes available to any enrollment.
	if captured, ok := ctx.Value(enrollmentCaptureKey{}).(*interactiveGatewayToken); ok {
		*captured = interactiveGatewayToken{subject: strings.TrimSpace(claims.Subject), token: strings.TrimSpace(raw), expires: expires}
	}
}

func (s *interactiveGatewayTokens) store(session string, entry interactiveGatewayToken) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = map[string]interactiveGatewayToken{}
	}
	key := entry.subject + "." + session
	if _, known := s.entries[key]; !known && len(s.entries) >= deviceEnrollEntries {
		// Bounded: the entry that expires first makes room.
		var oldest string
		var oldestExpiry time.Time
		for key, entry := range s.entries {
			if oldest == "" || entry.expires.Before(oldestExpiry) {
				oldest, oldestExpiry = key, entry.expires
			}
		}
		delete(s.entries, oldest)
	}
	s.entries[key] = entry
}

// take returns the person's token while it is fresh enough to carry the
// interactive authentication §4 admits, and forgets every entry that is not.
func (s *interactiveGatewayTokens) take(subject, session string) (string, bool) {
	if s == nil || strings.TrimSpace(subject) == "" || session == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for key, entry := range s.entries {
		if !entry.expires.After(now) {
			delete(s.entries, key)
		}
	}
	entry, ok := s.entries[strings.TrimSpace(subject)+"."+session]
	if !ok {
		return "", false
	}
	return entry.token, true
}

type enrollmentCaptureKey struct{}

// captureLogin binds the code exchange to the cookie pair that this callback
// actually issued. Existing sessions of the same person cannot borrow it.
func (s *interactiveGatewayTokens) captureLogin(next http.Handler, browser *sessionpolicy.Browser, cookieName string) http.Handler {
	if s == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured := &interactiveGatewayToken{}
		writer := &enrollmentLoginWriter{ResponseWriter: w, bind: func() {
			if captured.token == "" {
				return
			}
			issued := enrollmentResponseRequest(w.Header())
			transfer, err := browser.VerifyTransfer(issued)
			if err != nil || transfer.Claims.Subject != captured.subject {
				return
			}
			s.store(enrollmentSession(issued, cookieName), *captured)
		}}
		next.ServeHTTP(writer, r.WithContext(context.WithValue(r.Context(), enrollmentCaptureKey{}, captured)))
		writer.capture()
	})
}

type enrollmentLoginWriter struct {
	http.ResponseWriter
	bind func()
}

func (w *enrollmentLoginWriter) capture() {
	if w.bind != nil {
		w.bind()
		w.bind = nil
	}
}

func (w *enrollmentLoginWriter) WriteHeader(status int) {
	w.capture()
	w.ResponseWriter.WriteHeader(status)
}

func (w *enrollmentLoginWriter) Write(body []byte) (int, error) {
	w.capture()
	return w.ResponseWriter.Write(body)
}

func (w *enrollmentLoginWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func enrollmentSession(r *http.Request, cookieName string) string {
	cookie, err := r.Cookie(cookieName)
	if err != nil || cookie.Value == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(cookie.Value))
	return hex.EncodeToString(digest[:])
}

func enrollmentResponseRequest(header http.Header) *http.Request {
	r := &http.Request{Header: make(http.Header)}
	for _, cookie := range (&http.Response{Header: header}).Cookies() {
		r.AddCookie(cookie)
	}
	return r
}

// transferSession runs only after the native ticket and its PKCE verifier were
// consumed. Rebinding to its freshly issued cookie never extends token freshness.
func (s *interactiveGatewayTokens) transferSession(subject, source string, header http.Header, cookieName string) {
	if s == nil || source == "" {
		return
	}
	destination := enrollmentSession(enrollmentResponseRequest(header), cookieName)
	if destination == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := subject + "." + source
	if entry, ok := s.entries[key]; ok && entry.expires.After(s.now()) {
		delete(s.entries, key)
		s.entries[subject+"."+destination] = entry
	}
}

// v2AuthGatewayAudience is the audience the interactive sign-in asks for, or ""
// when it asks for none: only the Gateway's own audience is ever requested,
// because it is the only one this server forwards an enrollment with (§4).
func v2AuthGatewayAudience() string {
	if value := strings.TrimSpace(os.Getenv(deviceEnrollEnvAudience)); value == deviceSignInAudience {
		return value
	}
	return ""
}
