package routes

// Helpers of retired unit tests that the remaining boundary tests of this package still use.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/httpx"
)

const clientDiscoveryTestInstanceID = "11111111-2222-4333-8444-555555555555"

func setMCPTestHeaders(request *http.Request) {
	if request.Header.Get("Content-Type") == "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if request.Header.Get("Accept") == "" {
		request.Header.Set("Accept", "application/json, text/event-stream")
	}
}

func registryRouteStoreTestEvent(method, target, ownerID, tenantID string, body map[string]any) (*httpx.Event, *httptest.ResponseRecorder) {
	var payload []byte
	if body != nil {
		payload, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, target, bytes.NewReader(payload))
	if ownerID != "" || tenantID != "" {
		req = req.WithContext(identity.NewContext(context.Background(), &identity.Identity{UserID: ownerID, OrgID: tenantID}))
	}
	rec := httptest.NewRecorder()
	return &httpx.Event{Request: req, Response: rec}, rec
}

type fakeWizardRemoteSSHTester struct {
	lastHost     string
	lastPort     int
	lastUser     string
	lastPassword string
	lastKey      string
	err          error
}

func (f *fakeWizardRemoteSSHTester) TestSSH(_ context.Context, host string, port int, username, password string) error {
	f.lastHost = host
	f.lastPort = port
	f.lastUser = username
	f.lastPassword = password
	return f.err
}

func (f *fakeWizardRemoteSSHTester) TestSSHWithKey(_ context.Context, host string, port int, username, privateKey string) error {
	f.lastHost = host
	f.lastPort = port
	f.lastUser = username
	f.lastKey = privateKey
	return f.err
}

func wizardRemoteSSHTestEvent(body string) (*httpx.Event, *httptest.ResponseRecorder) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/wizard/remote/test-ssh", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(identity.NewContext(req.Context(), &identity.Identity{
		UserID: "owner-1",
		OrgID:  "tenant-1",
	}))
	event := &httpx.Event{
		Request:  req,
		Response: rec,
		Auth:     &httpx.Principal{Id: "owner-1"},
	}
	return event, rec
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func workerRouteTestEvent(method, target, body string) (*httpx.Event, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if strings.HasPrefix(target, "/v1/ril/servers/connect") {
		req.Header.Set("Idempotency-Key", "worker-route-test-connect-v1")
	}
	rec := httptest.NewRecorder()
	return &httpx.Event{Request: req, Response: rec}, rec
}
