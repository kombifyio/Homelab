package routes

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func TestWalletRevealRequiresFreshReauth(t *testing.T) {
	app := newWalletRouteTestApp(t)
	item := createWalletRouteTestItem(t, app, "owner-1", "secret-value")

	handler := walletRouteHandlers{wst: app, ast: app}
	event, recorder := walletRevealRequestEvent("owner-1", item.Id, `{"reason":"copy recovery credential"}`)

	if err := handler.reveal(event); err != nil {
		t.Fatalf("reveal returned unexpected error: %v", err)
	}
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want 403", recorder.Code, recorder.Body.String())
	}
	assertWalletRouteActivity(t, app, "owner-1", walletRevealActionDenied)
}

func TestWalletReauthProofRejectsSessionOnly(t *testing.T) {
	app := newWalletRouteTestApp(t)
	item := createWalletRouteTestItem(t, app, "owner-1", "secret-value")
	secret := "test-reauth-secret" // #nosec G101 -- test-only signing key.
	t.Setenv("HOMELAB_REAUTH_SECRET", secret)
	now := time.Date(2026, 5, 14, 10, 0, 0, 0, time.UTC)

	handler := walletRouteHandlers{
		wst: app,
		ast: app,
		now: func() time.Time { return now },
	}
	event, recorder := walletReauthProofRequestEvent("owner-1", item.Id, `{"reason":"copy recovery credential"}`)
	event.Request.AddCookie(secureWalletTestCookie("fresh-session-without-platform-proof"))

	if err := handler.reauthProof(event); err != nil {
		t.Fatalf("reauthProof returned unexpected error: %v", err)
	}
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d body=%s, want 403", recorder.Code, recorder.Body.String())
	}
}

func TestWalletRevealRejectsDifferentOwner(t *testing.T) {
	app := newWalletRouteTestApp(t)
	item := createWalletRouteTestItem(t, app, "owner-1", "secret-value")
	secret := "test-reauth-secret" // #nosec G101 -- test-only signing key.
	t.Setenv("HOMELAB_REAUTH_SECRET", secret)
	timestamp, signature := signWalletRevealTestAssertion("owner-2", item.Id, secret, time.Now())

	body := `{"reason":"copy recovery credential","reauth_timestamp":` +
		strconv.Quote(timestamp) +
		`,"reauth_signature":` +
		strconv.Quote(signature) +
		`}`
	handler := walletRouteHandlers{wst: app, ast: app}
	event, recorder := walletRevealRequestEvent("owner-2", item.Id, body)

	if err := handler.reveal(event); err != nil {
		t.Fatalf("reveal returned unexpected error: %v", err)
	}
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d body=%s, want 404", recorder.Code, recorder.Body.String())
	}
	assertWalletRouteActivity(t, app, "owner-2", walletRevealActionDenied)
}

func newWalletRouteTestApp(t *testing.T) *controlplane.MemoryStore {
	t.Helper()
	return controlplane.NewMemoryStore()
}

type walletRouteTestItem struct {
	Id string
}

func createWalletRouteTestItem(t *testing.T, app controlplane.WalletStore, ownerID, secret string) *walletRouteTestItem {
	t.Helper()
	item := controlplane.WalletItem{
		ID:       "wallet-" + ownerID,
		TenantID: ownerID,
		ItemType: "password",
		Metadata: map[string]any{
			"owner_id": ownerID, "name": "Recovery", "kind": "password",
			"secret": secret, "has_secret": true, "revealable": true, "item_class": "recovery",
		},
	}
	if _, err := app.UpsertWalletItem(context.Background(), item); err != nil {
		t.Fatalf("save wallet item: %v", err)
	}
	return &walletRouteTestItem{Id: item.ID}
}

func walletRevealRequestEvent(ownerID, itemID, body string) (*httpx.Event, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/wallet/"+itemID+"/reveal", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", itemID)
	req = req.WithContext(identity.NewContext(context.Background(), &identity.Identity{UserID: ownerID}))
	rec := httptest.NewRecorder()
	return &httpx.Event{Request: req, Response: rec}, rec
}

func walletReauthProofRequestEvent(ownerID, itemID, body string) (*httpx.Event, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/wallet/"+itemID+"/reauth-proof", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.SetPathValue("id", itemID)
	req = req.WithContext(identity.NewContext(context.Background(), &identity.Identity{UserID: ownerID}))
	rec := httptest.NewRecorder()
	return &httpx.Event{Request: req, Response: rec}, rec
}

func secureWalletTestCookie(value string) *http.Cookie {
	return &http.Cookie{
		Name:     "homelab_session",
		Value:    value,
		Secure:   true,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

func signWalletRevealTestAssertion(userID, walletID, secret string, at time.Time) (string, string) {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	return timestamp, hex.EncodeToString(signWalletAssertion(walletRevealAssertionPurpose, userID, walletID, timestamp, secret))
}

func assertWalletRouteActivity(t *testing.T, app controlplane.ActivityStore, tenantID, action string) {
	t.Helper()
	records, err := app.ListActivity(context.Background(), tenantID, "", 100)
	if err != nil {
		t.Fatalf("find activity: %v", err)
	}
	for _, record := range records {
		if record.Action == action {
			return
		}
	}
	t.Fatalf("expected activity action %q", action)
}
