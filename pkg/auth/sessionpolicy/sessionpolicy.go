// Package sessionpolicy owns Homelab browser-session policy.
//
// Gateway LOGIN-STANDARD "One login per device": a browser session lives as
// long as it is used. The signed session token lasts one idle window (one
// year) and is re-issued (sliding) on authenticated use, at most once per
// renewal interval. There is no fixed end date: only a year without use ends
// the session (workspace AUTHENTICATION.md §6, "doubt admits"; the one
// production tenant's refresh-token idle lifetime is 31,557,599 s and it has
// no absolute lifetime, kombify-Gateway #3405).
package sessionpolicy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/golang-jwt/jwt/v5"
)

const (
	// BrowserSessionIdleLifetime is the lifetime of one session token and the
	// Max-Age of its cookie: a session unused for this long ends. It equals
	// the one production tenant's Auth0 refresh-token idle lifetime
	// (31,557,599 s, kombify-Gateway #3405); the tenant has no absolute
	// lifetime, and neither does this session.
	BrowserSessionIdleLifetime = 31_557_599 * time.Second
	// BrowserSessionRenewInterval keeps renewal to about one Set-Cookie per
	// day instead of one per request.
	BrowserSessionRenewInterval = 24 * time.Hour

	// originCookieSuffix names the companion cookie of the session pair: the
	// second signed half the wallet's local-device confirmation binds and the
	// native handoff carries. It is re-issued with the session and never caps
	// it (there is no absolute end date).
	originCookieSuffix = "_origin"
	originAudienceTag  = ":session-origin"
)

// BrowserSessionConfig returns the shared authsession config with Homelab's
// product lifetime applied.
func BrowserSessionConfig(audience string, secret []byte) authsession.Config {
	return authsession.Config{
		Audience: audience,
		Secret:   secret,
		Lifetime: BrowserSessionIdleLifetime,
	}
}

// Browser renews Homelab browser sessions and keeps their companion cookie
// in step with the session token.
type Browser struct {
	sessions     *authsession.Manager
	origins      *authsession.Manager
	sessionCfg   authsession.Config
	originCfg    authsession.Config
	cookieName   string
	secure       bool
	deviceStatus *DeviceStatus
	homeTenant   func(tenantID, subject string) string
	now          func() time.Time
}

// SetHomeTenant names the tenant of a person's own home for the tenant an
// older session still carries. Every transfer and every renewal then speaks of
// that home, so an older cookie moves there without a new sign-in.
func (b *Browser) SetHomeTenant(homeTenant func(tenantID, subject string) string) {
	b.homeTenant = homeTenant
}

func (b *Browser) atHome(claims authsession.Claims) authsession.Claims {
	if b.homeTenant != nil {
		claims.TenantID = b.homeTenant(claims.TenantID, claims.Subject)
		claims.OrgID = b.homeTenant(claims.OrgID, claims.Subject)
	}
	return claims
}

// NewBrowser binds the renewal policy to the session manager built from cfg
// (see [BrowserSessionConfig]). secure mirrors the login cookie's Secure flag.
func NewBrowser(cfg authsession.Config, sessions *authsession.Manager, cookieName string, secure bool) (*Browser, error) {
	sessionCfg := cfg
	if sessionCfg.Issuer == "" {
		// The V2 session compatibility constructor supplies this legacy issuer;
		// the origin manager below intentionally keeps the shared default.
		sessionCfg.Issuer = "homelab"
	}
	originCfg := cfg
	originCfg.Audience = cfg.Audience + originAudienceTag
	originCfg.Lifetime = BrowserSessionIdleLifetime
	origins, err := authsession.NewManager(originCfg)
	if err != nil {
		return nil, err
	}
	return &Browser{
		sessions:   sessions,
		origins:    origins,
		sessionCfg: sessionCfg,
		originCfg:  originCfg,
		cookieName: strings.TrimSpace(cookieName),
		secure:     secure,
		now:        time.Now,
	}, nil
}

// Transfer is the verified identity and expiry of a browser session and of its
// companion cookie. It contains no reusable cookie credential and may be held
// in a short-lived native-login ticket after the browser has completed the
// usual OIDC flow.
type Transfer struct {
	Claims        authsession.Claims
	SessionExpiry int64
	OriginExpiry  int64
	DeviceID      string
}

func (b *Browser) VerifyTransfer(r *http.Request) (Transfer, error) {
	if b == nil || r == nil {
		return Transfer{}, errors.New("browser session unavailable")
	}
	c, err := r.Cookie(b.cookieName)
	if err != nil {
		return Transfer{}, err
	}
	claims, err := b.sessions.Verify(c.Value)
	if err != nil {
		return Transfer{}, err
	}
	a, err := r.Cookie(b.originCookieName())
	if err != nil {
		return Transfer{}, err
	}
	anchor, err := b.origins.Verify(a.Value)
	if err != nil || anchor.Subject != claims.Subject || anchor.TenantID != claims.TenantID ||
		anchor.Expires <= b.now().Unix() || claims.Expires <= b.now().Unix() {
		return Transfer{}, errors.New("browser session anchor invalid")
	}
	return Transfer{Claims: b.atHome(*claims), SessionExpiry: claims.Expires, OriginExpiry: anchor.Expires, DeviceID: VerifiedDeviceID(c.Value)}, nil
}

type signInKey struct{}

// WithSignIn marks ctx when the request carries the cookie pair a sign-in set,
// both halves for the same person and still valid. A session token alone, moved
// from an Authorization header or a log into the cookie, lacks the second half
// and is not marked.
func (b *Browser) WithSignIn(ctx context.Context, r *http.Request) context.Context {
	if _, err := b.VerifyTransfer(r); err != nil {
		return ctx
	}
	return context.WithValue(ctx, signInKey{}, true)
}

// FromSignIn reports a request WithSignIn marked.
func FromSignIn(ctx context.Context) bool {
	marked, _ := ctx.Value(signInKey{}).(bool)
	return marked
}

// IssueTransfer signs a new cookie pair inside the transferred idle window;
// neither half outlives the transfer it comes from.
func (b *Browser) IssueTransfer(w http.ResponseWriter, t Transfer) error {
	if b == nil || w == nil {
		return errors.New("browser session unavailable")
	}
	remaining := min(t.SessionExpiry, t.OriginExpiry) - b.now().Unix()
	if remaining <= 0 || remaining > int64(BrowserSessionIdleLifetime/time.Second) {
		return errors.New("browser session expired")
	}
	token, err := issueBefore(b.sessionCfg, t.Claims, min(t.SessionExpiry, t.OriginExpiry))
	if err != nil {
		return err
	}
	token, err = b.bindDevice(token, t.DeviceID)
	if err != nil {
		return err
	}
	originRemaining := t.OriginExpiry - b.now().Unix()
	if originRemaining <= 0 || originRemaining > int64(BrowserSessionIdleLifetime/time.Second) {
		return errors.New("browser session companion expired")
	}
	anchor, err := issueBefore(b.originCfg,
		authsession.Claims{Subject: t.Claims.Subject, TenantID: t.Claims.TenantID}, t.OriginExpiry)
	if err != nil {
		return err
	}
	c := &http.Cookie{Name: b.cookieName, Value: token, Path: "/", HttpOnly: true,
		Secure: b.secure, SameSite: http.SameSiteLaxMode, MaxAge: int(remaining),
		Expires: time.Unix(min(t.SessionExpiry, t.OriginExpiry), 0)}
	http.SetCookie(w, c)
	http.SetCookie(w, companion(c, b.originCookieName(), anchor, int(originRemaining)))
	return nil
}

// The shared signer accepts a relative lifetime and samples its own clock.
// Verify the minted expiry before returning so scheduling delays cannot move
// either transferred credential past the original absolute deadline.
func issueBefore(cfg authsession.Config, claims authsession.Claims, deadline int64) (string, error) {
	for range 3 {
		cfg.Lifetime = time.Until(time.Unix(deadline, 0))
		if cfg.Lifetime <= 0 {
			return "", errors.New("browser session expired")
		}
		manager, err := authsession.NewManager(cfg)
		if err != nil {
			return "", err
		}
		token, err := manager.Issue(claims)
		if err != nil {
			return "", err
		}
		issued, err := manager.Verify(token)
		if err != nil {
			return "", err
		}
		if issued.Expires <= deadline {
			return token, nil
		}
	}
	return "", errors.New("could not preserve browser session expiry")
}

func (b *Browser) originCookieName() string { return b.cookieName + originCookieSuffix }

// Renew re-issues the request's cookie pair when the session is older than the
// renewal interval and still inside its idle window. Auth endpoints (they own
// the cookie), cross-site requests (the SameSite=None preview embed) and
// sessions without their companion cookie are never renewed.
func (b *Browser) Renew(w http.ResponseWriter, r *http.Request) {
	if b == nil || w == nil || r == nil || r.URL == nil || b.cookieName == "" {
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/v2/auth/") ||
		strings.HasPrefix(r.URL.Path, "/api/v1/auth/") ||
		strings.EqualFold(r.Header.Get("Sec-Fetch-Site"), "cross-site") {
		return
	}
	cookie, err := r.Cookie(b.cookieName)
	if err != nil || strings.TrimSpace(cookie.Value) == "" {
		return
	}
	claims, err := b.sessions.Verify(strings.TrimSpace(cookie.Value))
	if err != nil {
		return
	}
	now := b.now()
	if claims.Expires <= now.Unix() ||
		now.Sub(time.Unix(claims.IssuedAt, 0)) < BrowserSessionRenewInterval {
		return
	}
	origin, err := r.Cookie(b.originCookieName())
	if err != nil {
		return
	}
	anchor, err := b.origins.Verify(strings.TrimSpace(origin.Value))
	if err != nil || anchor.Subject != claims.Subject || anchor.TenantID != claims.TenantID {
		return
	}
	renewed := b.atHome(*claims)
	token, err := b.IssueDevice(renewed, VerifiedDeviceID(cookie.Value))
	if err != nil {
		return
	}
	// The companion half slides with the session: the pair always names the
	// same session and nothing counts from the login any more.
	companionToken, err := b.origins.Issue(authsession.Claims{Subject: renewed.Subject, TenantID: renewed.TenantID})
	if err != nil {
		return
	}
	// #nosec G124 -- Secure follows the deployment policy of the login cookie;
	// HttpOnly and SameSite=Lax stay mandatory.
	c := &http.Cookie{
		Name:     b.cookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		Secure:   b.secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(BrowserSessionIdleLifetime / time.Second),
	}
	http.SetCookie(w, c)
	http.SetCookie(w, companion(c, b.originCookieName(), companionToken, int(BrowserSessionIdleLifetime/time.Second)))
}

// StampLogin rewrites a login response's session Set-Cookie: it gets a
// Max-Age equal to the token's remaining idle window, and its companion cookie
// the same idle window. A cleared session cookie (logout) also clears the
// companion. Other cookies and attributes are kept.
func (b *Browser) StampLogin(h http.Header) {
	if b == nil || h == nil || b.cookieName == "" {
		return
	}
	lines := h.Values("Set-Cookie")
	if len(lines) == 0 {
		return
	}
	out := make([]string, 0, len(lines)+1)
	var extra *http.Cookie
	for _, line := range lines {
		c, err := http.ParseSetCookie(line)
		if err != nil || c.Name != b.cookieName {
			out = append(out, line)
			continue
		}
		if c.Value == "" || c.MaxAge < 0 {
			out = append(out, line)
			extra = companion(c, b.originCookieName(), "", -1)
			continue
		}
		claims, err := b.sessions.Verify(c.Value)
		if err != nil {
			out = append(out, line)
			continue
		}
		remaining := claims.Expires - b.now().Unix()
		if remaining <= 0 {
			out = append(out, line)
			continue
		}
		anchor, err := b.origins.Issue(authsession.Claims{Subject: claims.Subject, TenantID: claims.TenantID})
		if err != nil {
			out = append(out, line)
			continue
		}
		c.MaxAge = int(remaining)
		c.Expires = time.Time{}
		out = append(out, c.String())
		extra = companion(c, b.originCookieName(), anchor, int(BrowserSessionIdleLifetime/time.Second))
	}
	if extra != nil {
		out = append(out, extra.String())
	}
	h.Del("Set-Cookie")
	for _, line := range out {
		h.Add("Set-Cookie", line)
	}
}

func companion(session *http.Cookie, name, value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:        name,
		Value:       value,
		Path:        "/",
		HttpOnly:    true,
		Secure:      session.Secure,
		SameSite:    session.SameSite,
		Partitioned: session.Partitioned,
		MaxAge:      maxAge,
	}
}

// WrapLogin applies [Browser.StampLogin] to a login or logout handler's
// response before its headers are written.
func (b *Browser) WrapLogin(next http.Handler) http.Handler {
	if b == nil || next == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &stampWriter{ResponseWriter: w, browser: b}
		next.ServeHTTP(sw, r)
		sw.stamp()
	})
}

type stampWriter struct {
	http.ResponseWriter
	browser *Browser
	stamped bool
}

func (s *stampWriter) stamp() {
	if s.stamped {
		return
	}
	s.stamped = true
	s.browser.StampLogin(s.ResponseWriter.Header())
}

func (s *stampWriter) WriteHeader(code int) {
	s.stamp()
	s.ResponseWriter.WriteHeader(code)
}

func (s *stampWriter) Write(p []byte) (int, error) {
	s.stamp()
	return s.ResponseWriter.Write(p)
}

func (s *stampWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// IssueDevice keeps the device authority inside the signed product token.
// The shared manager still owns every standard session claim and its validation.
func (b *Browser) IssueDevice(claims authsession.Claims, deviceID string) (string, error) {
	token, err := b.sessions.Issue(claims)
	if err != nil {
		return "", err
	}
	return b.bindDevice(token, deviceID)
}

func (b *Browser) bindDevice(raw, deviceID string) (string, error) {
	if deviceID == "" {
		return raw, nil
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, claims); err != nil {
		return "", err
	}
	claims["device_id"] = deviceID
	bound, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(b.sessionCfg.Secret)
	if err != nil {
		return "", err
	}
	if _, err := b.sessions.Verify(bound); err != nil {
		return "", err
	}
	return bound, nil
}

// VerifiedDeviceID is the device record the signed product token names, or "" for a
// session that carries none (a browser session, a local Owner session, or one minted
// before the device binding existed). Call it only after the shared manager verified
// this exact token's signature: it reads the claim and is never itself the authority.
func VerifiedDeviceID(raw string) string {
	var claims struct {
		jwt.RegisteredClaims
		DeviceID string `json:"device_id"`
	}
	if _, _, err := jwt.NewParser().ParseUnverified(raw, &claims); err != nil {
		return ""
	}
	return claims.DeviceID
}

func (b *Browser) SetDeviceStatus(status *DeviceStatus) { b.deviceStatus = status }

// DeviceSessionMiddleware checks even saved cookies replayed while the native
// client is closed. It also covers native handoffs and the whoami front door.
func (b *Browser) DeviceSessionMiddleware(next http.Handler) http.Handler {
	if b == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/.well-known/") {
			next.ServeHTTP(w, r)
			return
		}
		switch r.URL.Path {
		case "/api/v2/auth/device/sign-in", "/api/v2/auth/callback", "/api/v2/auth/login", "/api/v2/auth/logout", "/login", "/healthz", "/readyz", "/livez":
			next.ServeHTTP(w, r)
			return
		}
		// Cookie-first auth/handoff routes must never skip their cookie's
		// authority merely because an unrelated or invalid bearer is present.
		var candidates []string
		if scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
			candidates = append(candidates, strings.TrimSpace(value))
		}
		if cookie, err := r.Cookie(b.cookieName); err == nil {
			candidates = append(candidates, cookie.Value)
		}
		for _, raw := range candidates {
			claims, err := b.sessions.Verify(raw)
			if err != nil {
				continue
			}
			if id := VerifiedDeviceID(raw); id != "" && b.deviceStatus.Removed(r.Context(), id, claims.Subject) {
				c := &http.Cookie{Name: b.cookieName, Path: "/", HttpOnly: true, Secure: b.secure, SameSite: http.SameSiteLaxMode, MaxAge: -1}
				http.SetCookie(w, c)
				http.SetCookie(w, companion(c, b.originCookieName(), "", -1))
				w.Header().Set("X-Kombify-Session-Renewal", "required")
				w.Header().Set("Reason-Code", "device_revoked")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error_code":"session_renewal_required","reason":"device_revoked","renew_url":"/api/v2/auth/login"}`))
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// CreationScope is a comparison value for a browser that can use a separate
// Gateway sign-in for data requests. It grants no access. Keep the actual
// account and tenant names out of request URLs.
func CreationScope(tenantID, ownerID string) string {
	tenantID, ownerID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID)
	if ownerID == "" {
		return ""
	}
	if tenantID == "" {
		tenantID = ownerID
	}
	input := fmt.Sprintf("homelab.creation/v1:%d:%s:%s", len(tenantID), tenantID, ownerID)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}
