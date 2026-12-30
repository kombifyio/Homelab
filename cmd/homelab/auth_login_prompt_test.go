package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

const (
	testCallbackPath = "/api/v2/auth/callback"
	testChallenge    = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMN-_1" // 43 characters
)

func authorizeRedirect(extra string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://login.kombify.io/authorize?client_id=abc&state=sealed-1"+extra, http.StatusFound)
	})
}

func promptLogin(t *testing.T, inner http.Handler, rawURL string) (url.Values, *httptest.ResponseRecorder) {
	t.Helper()
	recorder := httptest.NewRecorder()
	v2AuthForwardLoginPrompt(inner, testCallbackPath, true).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, rawURL, nil))
	if recorder.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", recorder.Code)
	}
	target, err := url.Parse(recorder.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	return target.Query(), recorder
}

func TestV2AuthForwardLoginPromptSilentNeverWeakensReauthentication(t *testing.T) {
	inner := authorizeRedirect("&prompt=login&max_age=0")
	query, _ := promptLogin(t, inner, "/api/v2/auth/login?prompt=none&reauth_purpose=wallet.reveal&reauth_resource=w1")
	if query.Get("prompt") != "login" || query.Get("max_age") != "0" {
		t.Fatalf("authorize query = %v, a fresh re-authentication must keep prompt=login&max_age=0", query)
	}
}
