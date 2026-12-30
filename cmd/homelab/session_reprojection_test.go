package main

// Classification-matrix tests for the silent session-recovery seam
// (kombify-Techstack-nzy1.14): a signature-valid v2 session whose
// identity/tenant projection cannot resolve must first be re-projected
// server-side and only fail with the retryable 401
// session renewal signal (reason session_reprojection, plus a cleared session cookie) when
// unrecoverable. Genuine resource-level denials keep their 403 semantics
// (covered in internal/routes inventory tests).

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func sessionReprojectionTestEvent(t *testing.T, mgr *authsession.Manager, claims authsession.Claims) (*httpx.Event, *httptest.ResponseRecorder) {
	t.Helper()
	token, err := mgr.Issue(claims)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/stacks", nil)
	req.AddCookie(&http.Cookie{Name: "homelab_session", Value: token})
	recorder := httptest.NewRecorder()
	return &httpx.Event{Request: req, Response: recorder}, recorder
}

func clearedSessionCookie(t *testing.T, recorder *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, cookie := range recorder.Result().Cookies() {
		if cookie.Name == "homelab_session" {
			return cookie
		}
	}
	return nil
}
