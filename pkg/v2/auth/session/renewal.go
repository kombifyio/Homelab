package session

import (
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"

	"github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// RenewalHandler authenticates a request from the Homelab browser session (an
// Authorization bearer first, then the session cookie) and calls next with the
// verified claims. A presented cookie session that no longer verifies answers
// the platform session renewal signal instead of a bare sign-in challenge
// (workspace platform/standards/AUTHENTICATION.md §6, "Session renewal, never a
// sign-in error").
//
// It keeps the distinction of the production session chain
// (cmd/homelab v2SessionIdentityMiddleware): a rejected Authorization bearer
// keeps its ordinary 401, and a request without any credential is not a
// session to renew. Only a cookie that was presented and did not verify is the
// renewal signal the shared web client renews and replays once.
//
// next also receives the exact token this handler verified, so a probe can read
// the signed session's own device binding (see
// [github.com/kombifyio/homelab/pkg/auth/sessionpolicy.VerifiedDeviceID])
// without a second, unverified parse.
func RenewalHandler(mgr *authsession.Manager, cookieName string, next func(http.ResponseWriter, *http.Request, *authsession.Claims, string)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mgr == nil {
			// A deployment without its session authority is a configuration
			// fault, never a person's sign-in problem: answer through the
			// shared error envelope like every other 503 of this surface.
			event := &httpx.Event{Request: r, Response: w}
			_ = httpx.Error(event, http.StatusServiceUnavailable, api.ErrCodeUnavailable,
				"Session authority is unavailable", map[string]any{
					"error_code": httpx.AuthenticationUnavailableErrorCode,
					"retryable":  true,
				})
			return
		}
		token, fromCookie := tokenFromRequest(r, cookieName)
		if token == "" {
			writeUnauthorized(w, "missing session token")
			return
		}
		claims, err := mgr.Verify(token)
		if err != nil {
			if fromCookie {
				_ = httpx.WriteSessionRenewal(w, httpx.SessionRenewalReasonSessionExpired)
				return
			}
			writeUnauthorized(w, "invalid token")
			return
		}
		next(w, r, claims, token)
	})
}

// tokenFromRequest and writeUnauthorized mirror the shared authsession
// middleware's unexported helpers; go-common does not export them, so the copy
// is deliberate and kept to the two functions.
func tokenFromRequest(r *http.Request, cookieName string) (string, bool) {
	if header := r.Header.Get("Authorization"); header != "" {
		if scheme, rest, ok := strings.Cut(header, " "); ok && strings.EqualFold(scheme, "Bearer") {
			if token := strings.TrimSpace(rest); token != "" {
				return token, false
			}
		}
	}
	if cookieName == "" {
		cookieName = authsession.DefaultSessionCookieName
	}
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(cookie.Value), true
}

func writeUnauthorized(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("WWW-Authenticate", `Bearer realm="kombify"`)
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"error":"` + msg + `"}`))
}
