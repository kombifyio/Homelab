package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCSRFMiddleware_POSTWithoutToken(t *testing.T) {
	cfg := CSRFConfig{
		Secure: false,
	}
	csrf := NewCSRFMiddleware(cfg)

	handler := csrf.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/test", nil)
	req.AddCookie(testSessionCookie())
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Errorf("expected status 403 for POST without token, got %d", rec.Code)
	}

	body := rec.Body.String()
	if !strings.Contains(body, "invalid or missing CSRF token") {
		t.Errorf("expected CSRF error message, got: %s", body)
	}
	if !strings.Contains(body, CSRFInvalidTokenCode) {
		t.Errorf("expected the machine-readable %q code, got: %s", CSRFInvalidTokenCode, body)
	}
}

func TestCSRFMiddleware_POSTWithMismatchedToken(t *testing.T) {
	cfg := CSRFConfig{
		Secure: false,
	}
	csrf := NewCSRFMiddleware(cfg)

	handler := csrf.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	// Use different tokens in cookie and header
	postReq := httptest.NewRequest(http.MethodPost, "/api/test", nil)
	postReq.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"})
	postReq.Header.Set(CSRFHeaderName, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	postRec := httptest.NewRecorder()

	handler.ServeHTTP(postRec, postReq)

	if postRec.Code != http.StatusForbidden {
		t.Errorf("expected status 403 for mismatched tokens, got %d", postRec.Code)
	}
}

func testSessionCookie() *http.Cookie {
	return &http.Cookie{
		Name:     "homelab_session",
		Value:    "session",
		Path:     "/",
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteStrictMode,
	}
}
