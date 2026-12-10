package session

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/golang-jwt/jwt/v5"

	"github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
)

const renewalTestCookie = "homelab_session"

func renewalTestManager(t *testing.T) *authsession.Manager {
	t.Helper()
	manager, err := NewManager(authsession.Config{Audience: "frontend", Secret: testSecret})
	if err != nil {
		t.Fatalf("NewManager returned error: %v", err)
	}
	return manager
}

func expiredSessionToken(t *testing.T, audience string) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": DefaultIssuer,
		"aud": audience,
		"sub": "user-1",
		"tid": "tenant-1",
		"iat": time.Now().Add(-time.Hour).Unix(),
		"exp": time.Now().Add(-time.Minute).Unix(),
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(testSecret)
	if token == "" || err != nil {
		t.Fatalf("sign expired token: %v", err)
	}
	return token
}

func renewalRequest(t *testing.T, cookie, bearer string) *http.Request {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/api/v2/whoami", nil)
	if cookie != "" {
		request.AddCookie(&http.Cookie{Name: renewalTestCookie, Value: cookie, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	}
	if bearer != "" {
		request.Header.Set("Authorization", "Bearer "+bearer)
	}
	return request
}

func serveRenewal(t *testing.T, manager *authsession.Manager, request *http.Request) (*httptest.ResponseRecorder, bool) {
	t.Helper()
	next := false
	handler := RenewalHandler(manager, renewalTestCookie, func(http.ResponseWriter, *http.Request, *authsession.Claims, string) {
		next = true
	})
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder, next
}

func TestRenewalHandlerAdmitsAValidSession(t *testing.T) {
	manager := renewalTestManager(t)
	token, err := manager.Issue(authsession.Claims{Subject: "user-1", TenantID: "tenant-1"})
	if err != nil {
		t.Fatalf("Issue returned error: %v", err)
	}
	recorder, next := serveRenewal(t, manager, renewalRequest(t, token, ""))
	if !next {
		t.Fatalf("valid session did not reach the next handler: status %d body %s", recorder.Code, recorder.Body)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want no rejection", recorder.Code)
	}
}

func TestRenewalHandlerSignalsRenewalForAnExpiredCookie(t *testing.T) {
	manager := renewalTestManager(t)
	recorder, next := serveRenewal(t, manager, renewalRequest(t, expiredSessionToken(t, "frontend"), ""))
	if next {
		t.Fatal("expired session reached the next handler")
	}
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	if got := recorder.Header().Get(httpx.SessionRenewalHeader); got != httpx.SessionRenewalHeaderValue {
		t.Fatalf("%s = %q, want %q", httpx.SessionRenewalHeader, got, httpx.SessionRenewalHeaderValue)
	}
	if got := recorder.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("renewal answered a credential challenge %q", got)
	}
	var body struct {
		ErrorCode string `json:"error_code"`
		Reason    string `json:"reason"`
		RenewURL  string `json:"renew_url"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("renewal body is not JSON: %v (%s)", err, recorder.Body)
	}
	if body.ErrorCode != string(httpx.SessionRenewalErrorCode) ||
		body.Reason != httpx.SessionRenewalReasonSessionExpired ||
		body.RenewURL != httpx.SessionRenewalURL {
		t.Fatalf("renewal body = %+v, want the platform renewal contract", body)
	}
}

func TestRenewalHandlerKeepsTheOrdinary401ForABadBearer(t *testing.T) {
	manager := renewalTestManager(t)
	recorder, next := serveRenewal(t, manager, renewalRequest(t, "", expiredSessionToken(t, "frontend")))
	if next {
		t.Fatal("rejected bearer reached the next handler")
	}
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	if got := recorder.Header().Get(httpx.SessionRenewalHeader); got != "" {
		t.Fatalf("rejected bearer carries a renewal signal %q", got)
	}
	if got := recorder.Header().Get("WWW-Authenticate"); got != `Bearer realm="kombify"` {
		t.Fatalf("WWW-Authenticate = %q, want the ordinary challenge", got)
	}
}

func TestRenewalHandlerChallengesAMissingCredential(t *testing.T) {
	manager := renewalTestManager(t)
	recorder, next := serveRenewal(t, manager, renewalRequest(t, "", ""))
	if next {
		t.Fatal("anonymous request reached the next handler")
	}
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", recorder.Code)
	}
	if got := recorder.Header().Get(httpx.SessionRenewalHeader); got != "" {
		t.Fatalf("anonymous request carries a renewal signal %q", got)
	}
	if got := recorder.Header().Get("WWW-Authenticate"); got != `Bearer realm="kombify"` {
		t.Fatalf("WWW-Authenticate = %q, want the ordinary challenge", got)
	}
}

func TestRenewalHandlerWithoutSessionAuthorityIs503(t *testing.T) {
	recorder, next := serveRenewal(t, nil, renewalRequest(t, "any-token", ""))
	if next {
		t.Fatal("request without session authority reached the next handler")
	}
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", recorder.Code)
	}
	if got := recorder.Header().Get(httpx.SessionRenewalHeader); got != "" {
		t.Fatalf("configuration fault carries a renewal signal %q", got)
	}
	if got := recorder.Header().Get("WWW-Authenticate"); got != "" {
		t.Fatalf("configuration fault answered a credential challenge %q", got)
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("503 body is not the shared envelope: %v (%s)", err, recorder.Body)
	}
	if body.Error.Code != string(api.ErrCodeUnavailable) || body.Error.Details["retryable"] != true {
		t.Fatalf("503 body = %s, want the shared unavailable envelope", recorder.Body)
	}
}
