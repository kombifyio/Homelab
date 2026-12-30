package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/clientpairing"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/outcome"
)

const (
	clientPairingTestTenant      = "tenant-home"
	clientPairingTestFingerprint = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

var clientPairingTestNow = time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

func TestClientPairingIssueRedeemAndReplay(t *testing.T) {
	router := httpx.NewRouter()
	config := clientPairingTestConfig(clientDeploymentModeSelfHosted)
	RegisterClientPairingRoutes(router, config)

	issueRequest := httptest.NewRequest(http.MethodPost, "https://homelab.home.example"+clientPairingIssuePath, nil)
	issueRequest = issueRequest.WithContext(identity.NewContext(context.Background(), &identity.Identity{
		UserID: "owner-1", OrgID: clientPairingTestTenant, Roles: []string{"admin"},
	}))
	issueRecorder := httptest.NewRecorder()
	router.ServeHTTP(issueRecorder, issueRequest)
	if issueRecorder.Code != http.StatusCreated {
		t.Fatalf("issue status = %d body=%s", issueRecorder.Code, issueRecorder.Body.String())
	}
	if issueRecorder.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("issue Cache-Control = %q", issueRecorder.Header().Get("Cache-Control"))
	}
	var envelope clientpairing.Envelope
	if err := json.NewDecoder(issueRecorder.Body).Decode(&envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.Version != "1" || envelope.Endpoint != "https://homelab.home.example"+clientpairing.RedeemPath || envelope.InstanceID != clientDiscoveryTestInstanceID {
		t.Fatalf("envelope = %#v", envelope)
	}
	if envelope.ExpiresAt.Sub(envelope.IssuedAt) != clientpairing.DefaultLifetime {
		t.Fatalf("lifetime = %s", envelope.ExpiresAt.Sub(envelope.IssuedAt))
	}

	redeemBody, _ := json.Marshal(clientPairingRedeemRequest{
		Version: "1", InstanceID: envelope.InstanceID,
		TLSFingerprintSHA256: envelope.TLSFingerprintSHA256, OneTimeCode: envelope.OneTimeCode,
	})
	redeemRecorder := httptest.NewRecorder()
	router.ServeHTTP(redeemRecorder, httptest.NewRequest(http.MethodPost, envelope.Endpoint, bytes.NewReader(redeemBody)))
	if redeemRecorder.Code != http.StatusOK {
		t.Fatalf("redeem status = %d body=%s", redeemRecorder.Code, redeemRecorder.Body.String())
	}
	redeemResponseBody := append([]byte(nil), redeemRecorder.Body.Bytes()...)
	var response clientPairingRedeemResponse
	if err := json.Unmarshal(redeemResponseBody, &response); err != nil {
		t.Fatal(err)
	}
	if response.Status != clientPairingStatusDone || response.WorkspaceID != clientPairingTestTenant || response.AccountHandoff.Kind != "oidc" {
		t.Fatalf("redeem response = %#v", response)
	}
	if response.AccountHandoff.Issuer != config.Profile.OIDCIssuer || response.AccountHandoff.ClientID != config.Profile.OIDCClientID || !reflect.DeepEqual(response.AccountHandoff.Scopes, config.Profile.OIDCScopes) {
		t.Fatalf("account handoff = %#v", response.AccountHandoff)
	}
	var raw map[string]any
	if err := json.Unmarshal(redeemResponseBody, &raw); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"token", "session", "password", "credential", "user_id"} {
		if _, exists := raw[forbidden]; exists {
			t.Fatalf("redeem response contains forbidden authority field %q", forbidden)
		}
	}

	replayRecorder := httptest.NewRecorder()
	router.ServeHTTP(replayRecorder, httptest.NewRequest(http.MethodPost, envelope.Endpoint, bytes.NewReader(redeemBody)))
	if replayRecorder.Code != http.StatusConflict {
		t.Fatalf("replay status = %d body=%s", replayRecorder.Code, replayRecorder.Body.String())
	}
	assertClientPairingReason(t, replayRecorder, "pairing_code_already_consumed")
}

func clientPairingTestConfig(mode string) ClientPairingRouteConfig {
	profile := ClientConnectionProfileConfig{
		DeploymentMode: mode,
		BaseURL:        "https://homelab.home.example",
		InstanceID:     clientDiscoveryTestInstanceID,
		OIDCIssuer:     "https://id.home.example/oidc",
		OIDCClientID:   "homelab-native-public",
		OIDCAudience:   "https://homelab.home.example/api",
		OIDCScopes:     []string{"openid", "profile", "offline_access"},
		OIDCFlow:       clientFlowPKCE,
	}
	if mode == clientDeploymentModeLocal {
		profile.BaseURL = ""
	}
	return ClientPairingRouteConfig{
		Profile: profile, Store: clientpairing.NewMemoryStore(),
		DefaultTenantID: clientPairingTestTenant, TLSFingerprintSHA256: clientPairingTestFingerprint,
		Clock: func() time.Time { return clientPairingTestNow },
	}
}

func assertClientPairingReason(t *testing.T, recorder *httptest.ResponseRecorder, want string) {
	t.Helper()
	var envelope outcome.Decision
	if err := json.Unmarshal(recorder.Body.Bytes(), &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.ReasonCode != want || envelope.UserGuidance.Title == "" || len(envelope.UserGuidance.NextSteps) == 0 {
		t.Fatalf("error envelope = %#v", envelope)
	}
}
