package guardidentity

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAppliancePairingNeverRedirectsTheAccountCredential(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("credential followed a redirect") }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	if got, err := AppliancePairing(context.Background(), origin.Client(), origin.URL, "test-account-access", "mini-pc"); err == nil || got != "" {
		t.Fatal("redirect admitted as a pairing")
	}
}
