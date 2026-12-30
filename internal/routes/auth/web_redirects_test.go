package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func TestCloudLogoutRedirectIgnoresUntrustedNextWithoutClient(t *testing.T) {
	t.Setenv("AUTH0_CLIENT_ID", "")
	t.Setenv("HOMELAB_AUTH_CLOUD_CLIENT_ID", "")

	router := httpx.NewRouter()
	router.GET("/auth/cloud-logout", handleCloudLogoutRedirect(config.ModeSaaS))
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "https://homelab.kombify.io/auth/cloud-logout?next=https://evil.example", nil)
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", recorder.Code)
	}
	if got := recorder.Header().Get("Location"); got != webLoggedOutPath {
		t.Fatalf("location = %q, want %q", got, webLoggedOutPath)
	}
}
