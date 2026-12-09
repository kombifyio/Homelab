package trust

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/pairingtoken"
)

const (
	homeNodeTestOrigin   = "https://homelab.kombify.io"
	homeNodeTestClientID = "homelab-web-client"
	homeNodeTestSubject  = "auth0|person-a"
	homeNodeTestTenant   = "tenant-a"
	homeNodeTestDevice   = "dvr_01HZY3K4M5N6P7Q8R9S0T1V2W3"
	homeNodeTestProof    = "eyJ0eXAiOiJkcG9wK2p3dCJ9.e30.c2ln"
)

type homeNodeTestMemberships struct {
	membership *controlplane.Membership
	err        error
}

func (m homeNodeTestMemberships) GetMembership(_ context.Context, tenantID, userID string) (*controlplane.Membership, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.membership == nil || m.membership.TenantID != tenantID || m.membership.UserID != userID {
		return nil, controlplane.ErrNotFound
	}
	return m.membership, nil
}

type homeNodeTestGateway struct {
	calls     int
	deviceID  string
	proof     string
	assertion HomeNodeDeviceAssertion
	refusal   *DeviceGatewayRefusal
	err       error
}

func (g *homeNodeTestGateway) ForwardDeviceProof(_ context.Context, deviceID, proof string) (HomeNodeDeviceAssertion, *DeviceGatewayRefusal, error) {
	g.calls++
	g.deviceID, g.proof = deviceID, proof
	return g.assertion, g.refusal, g.err
}

func activeHomeNodeMembership() *controlplane.Membership {
	return &controlplane.Membership{
		TenantID: homeNodeTestTenant, UserID: homeNodeTestSubject, SubjectID: homeNodeTestSubject,
		ProviderKey: "cloud", Status: "active",
	}
}

func matchingHomeNodeAssertion() HomeNodeDeviceAssertion {
	return HomeNodeDeviceAssertion{DeviceID: homeNodeTestDevice, ClientID: homeNodeTestClientID, Subject: homeNodeTestSubject}
}

// homeNodeSessionFromCookie stands in for the browser-session verifier: a
// request carries the person's session only with the test cookie.
func homeNodeSessionFromCookie(r *http.Request) (HomeNodeSession, error) {
	if c, err := r.Cookie("homelab_session"); err != nil || c.Value != "valid" {
		return HomeNodeSession{}, errors.New("no session")
	}
	return HomeNodeSession{Subject: homeNodeTestSubject, TenantID: homeNodeTestTenant}, nil
}

func homeNodePairingRequest(mutate func(*http.Request)) *http.Request {
	r := httptest.NewRequest(http.MethodPost, HomeNodePairingPath, strings.NewReader(`{"device_id":"`+homeNodeTestDevice+`"}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("DPoP", homeNodeTestProof)
	r.AddCookie(&http.Cookie{Name: "homelab_session", Value: "valid"})
	if mutate != nil {
		mutate(r)
	}
	return r
}

func decodeHomeNodeRefusal(t *testing.T, body []byte) homeNodeRefusal {
	t.Helper()
	var refusal homeNodeRefusal
	if err := json.Unmarshal(body, &refusal); err != nil {
		t.Fatalf("refusal body %q: %v", body, err)
	}
	return refusal
}

func TestHomeNodePairingBindsPersonAndDevice(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

	refusals := []struct {
		name        string
		mutate      func(*http.Request)
		memberships homeNodeTestMemberships
		gateway     homeNodeTestGateway
		status      int
		code        string
		class       string
		forwards    int
	}{
		{name: "no session", mutate: func(r *http.Request) { r.Header.Del("Cookie") },
			status: http.StatusUnauthorized, code: "session_required", class: "definite"},
		{name: "invalid session", mutate: func(r *http.Request) {
			r.Header.Del("Cookie")
			r.AddCookie(&http.Cookie{Name: "homelab_session", Value: "forged"})
		}, status: http.StatusUnauthorized, code: "session_required", class: "definite"},
		{name: "foreign origin", mutate: func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") },
			status: http.StatusForbidden, code: "origin_refused", class: "definite"},
		{name: "not JSON", mutate: func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") },
			status: http.StatusUnsupportedMediaType, code: "json_required", class: "configuration"},
		{name: "missing proof", mutate: func(r *http.Request) { r.Header.Del("DPoP") },
			status: http.StatusBadRequest, code: "device_request_invalid", class: "configuration"},
		{name: "two proofs", mutate: func(r *http.Request) { r.Header.Add("DPoP", homeNodeTestProof) },
			status: http.StatusBadRequest, code: "device_request_invalid", class: "configuration"},
		{name: "oversized proof", mutate: func(r *http.Request) { r.Header.Set("DPoP", strings.Repeat("a", homeNodeProofLimit+1)) },
			status: http.StatusBadRequest, code: "device_request_invalid", class: "configuration"},
		{name: "no body", mutate: func(r *http.Request) {
			r.Body = http.NoBody
			r.ContentLength = 0
		}, status: http.StatusBadRequest, code: "device_request_invalid", class: "configuration"},
		{name: "malformed device id", mutate: func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(`{"device_id":"dvr_../../admin"}`))
			r.ContentLength = -1
		}, status: http.StatusBadRequest, code: "device_request_invalid", class: "configuration"},
		{name: "inactive membership", memberships: homeNodeTestMemberships{membership: &controlplane.Membership{
			TenantID: homeNodeTestTenant, UserID: homeNodeTestSubject, SubjectID: homeNodeTestSubject,
			ProviderKey: "cloud", Status: "suspended",
		}}, status: http.StatusForbidden, code: "membership_required", class: "definite"},
		{name: "no membership", memberships: homeNodeTestMemberships{},
			status: http.StatusForbidden, code: "membership_required", class: "definite"},
		{name: "membership store fault", memberships: homeNodeTestMemberships{err: errors.New("db down")},
			status: http.StatusServiceUnavailable, code: "home_node_pairing_unavailable", class: "transient"},
		{name: "gateway transport fault", gateway: homeNodeTestGateway{err: errors.New("dial")},
			status: http.StatusServiceUnavailable, code: "home_node_pairing_unavailable", class: "transient", forwards: 1},
		{name: "other device record", gateway: homeNodeTestGateway{assertion: HomeNodeDeviceAssertion{
			DeviceID: "dvr_01HZY3K4M5N6P7Q8R9S0T1V2W4", ClientID: homeNodeTestClientID, Subject: homeNodeTestSubject,
		}}, status: http.StatusForbidden, code: "device_client_mismatch", class: "definite", forwards: 1},
		{name: "other client", gateway: homeNodeTestGateway{assertion: HomeNodeDeviceAssertion{
			DeviceID: homeNodeTestDevice, ClientID: "another-client", Subject: homeNodeTestSubject,
		}}, status: http.StatusForbidden, code: "device_client_mismatch", class: "definite", forwards: 1},
		{name: "device of another account", gateway: homeNodeTestGateway{assertion: HomeNodeDeviceAssertion{
			DeviceID: homeNodeTestDevice, ClientID: homeNodeTestClientID, Subject: "auth0|person-b",
		}}, status: http.StatusForbidden, code: "device_account_mismatch", class: "definite", forwards: 1},
		{name: "assertion without subject", gateway: homeNodeTestGateway{assertion: HomeNodeDeviceAssertion{
			DeviceID: homeNodeTestDevice, ClientID: homeNodeTestClientID,
		}}, status: http.StatusForbidden, code: "device_account_mismatch", class: "definite", forwards: 1},
	}
	for _, test := range refusals {
		t.Run(test.name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			memberships := test.memberships
			if memberships.membership == nil && memberships.err == nil && test.name != "no membership" {
				memberships.membership = activeHomeNodeMembership()
			}
			gateway := test.gateway
			if gateway.err == nil && gateway.refusal == nil && gateway.assertion == (HomeNodeDeviceAssertion{}) {
				gateway.assertion = matchingHomeNodeAssertion()
			}
			handler := NewHomeNodePairingHandler(HomeNodePairingConfig{
				Origin: homeNodeTestOrigin, ClientID: homeNodeTestClientID, Session: homeNodeSessionFromCookie,
				Gateway: &gateway, Memberships: memberships, Log: log,
				Stores: func() RouteStores { return RouteStores{Workers: store} },
			})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, homeNodePairingRequest(test.mutate))

			if response.Code != test.status {
				t.Fatalf("status = %d, want %d (body %s)", response.Code, test.status, response.Body.String())
			}
			refusal := decodeHomeNodeRefusal(t, response.Body.Bytes())
			if refusal.Error != test.code || refusal.Class != test.class {
				t.Fatalf("refusal = %+v, want %s/%s", refusal, test.code, test.class)
			}
			if test.class != "transient" && response.Code >= 500 {
				t.Fatalf("a non-transient refusal must be 4xx, got %d", response.Code)
			}
			if gateway.calls != test.forwards {
				t.Fatalf("gateway forwards = %d, want %d", gateway.calls, test.forwards)
			}
			if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Referrer-Policy") != "no-referrer" {
				t.Fatalf("refusal headers = %v", response.Header())
			}
			if tokens, _ := store.ListPairingTokensByOwner(context.Background(), homeNodeTestTenant, homeNodeTestSubject); len(tokens) != 0 {
				t.Fatalf("a refused request minted %d token(s)", len(tokens))
			}
		})
	}

	t.Run("gateway refusal is relayed unchanged", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		body := []byte(`{"error":"use_dpop_nonce","class":"transient","retryable":true,"ask":false}`)
		gateway := homeNodeTestGateway{refusal: &DeviceGatewayRefusal{
			Status: http.StatusUnauthorized, DPoPNonce: "nonce-1", RetryAfter: "2", Body: body,
		}}
		handler := NewHomeNodePairingHandler(HomeNodePairingConfig{
			Origin: homeNodeTestOrigin, ClientID: homeNodeTestClientID, Session: homeNodeSessionFromCookie,
			Gateway: &gateway, Memberships: homeNodeTestMemberships{membership: activeHomeNodeMembership()}, Log: log,
			Stores: func() RouteStores { return RouteStores{Workers: store} },
		})
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, homeNodePairingRequest(nil))
		if response.Code != http.StatusUnauthorized || !bytes.Equal(response.Body.Bytes(), body) ||
			response.Header().Get("DPoP-Nonce") != "nonce-1" || response.Header().Get("Retry-After") != "2" {
			t.Fatalf("relay = %d %v %s", response.Code, response.Header(), response.Body.String())
		}
		if gateway.deviceID != homeNodeTestDevice || gateway.proof != homeNodeTestProof {
			t.Fatalf("forwarded %q/%q", gateway.deviceID, gateway.proof)
		}
		if tokens, _ := store.ListPairingTokensByOwner(context.Background(), homeNodeTestTenant, homeNodeTestSubject); len(tokens) != 0 {
			t.Fatalf("a relayed refusal minted %d token(s)", len(tokens))
		}
	})

	t.Run("mints one single-use ten-minute token for the matching device and person", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		gateway := homeNodeTestGateway{assertion: matchingHomeNodeAssertion()}
		handler := NewHomeNodePairingHandler(HomeNodePairingConfig{
			Origin: homeNodeTestOrigin, ClientID: homeNodeTestClientID, Session: homeNodeSessionFromCookie,
			Gateway: &gateway, Memberships: homeNodeTestMemberships{membership: activeHomeNodeMembership()}, Log: log,
			Stores: func() RouteStores { return RouteStores{Workers: store} },
		})
		before := time.Now().UTC()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, homeNodePairingRequest(func(r *http.Request) { r.Header.Set("Origin", homeNodeTestOrigin) }))
		if response.Code != http.StatusCreated {
			t.Fatalf("status = %d (body %s)", response.Code, response.Body.String())
		}
		if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Fatalf("mint headers = %v", response.Header())
		}
		var answer struct {
			ID        string    `json:"id"`
			Token     string    `json:"token"`
			ExpiresAt time.Time `json:"expires_at"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || answer.ID == "" || answer.Token == "" {
			t.Fatalf("answer %s: %v", response.Body.String(), err)
		}
		if answer.ExpiresAt.After(time.Now().UTC().Add(10*time.Minute)) || !answer.ExpiresAt.After(before.Add(9*time.Minute)) {
			t.Fatalf("expires_at = %s, want ten minutes from %s", answer.ExpiresAt, before)
		}
		parsed, err := pairingtoken.Parse(answer.Token)
		if err != nil || parsed.TenantID != homeNodeTestTenant {
			t.Fatalf("token is not a pairing token of the session's tenant: %+v %v", parsed, err)
		}

		tokens, err := store.ListPairingTokensByOwner(context.Background(), homeNodeTestTenant, homeNodeTestSubject)
		if err != nil || len(tokens) != 1 {
			t.Fatalf("stored tokens = %d, %v", len(tokens), err)
		}
		stored := tokens[0]
		if stored.ID != answer.ID || stored.StackID != "" || stored.Status != "active" ||
			stored.Name != homeNodeTokenNamePrefix+homeNodeTestDevice || stored.ExpiresAt == nil ||
			!stored.ExpiresAt.Equal(answer.ExpiresAt) {
			t.Fatalf("stored token = %+v", stored)
		}
		if stored.Metadata["server_provisioning_mode"] != "install-command" ||
			stored.Metadata[nodehandoff.KeyRuntimeEnvironmentClass] != "local" {
			t.Fatalf("stored metadata = %v", stored.Metadata)
		}
		if _, err := store.ClaimPairingToken(context.Background(), homeNodeTestTenant, parsed.TokenHash, time.Now().UTC()); err != nil {
			t.Fatalf("first use refused: %v", err)
		}
		if _, err := store.ClaimPairingToken(context.Background(), homeNodeTestTenant, parsed.TokenHash, time.Now().UTC()); err == nil {
			t.Fatal("the pairing token was usable twice")
		}

		if strings.Contains(logs.String(), answer.Token) {
			t.Fatal("the pairing token reached the log")
		}
		if !strings.Contains(logs.String(), "home_node_pairing_minted") {
			t.Fatalf("log capture saw no mint: %s", logs.String())
		}
	})
}

func TestHomeNodePairingNeedsEveryBinding(t *testing.T) {
	complete := HomeNodePairingConfig{
		Origin: homeNodeTestOrigin, ClientID: homeNodeTestClientID, Session: homeNodeSessionFromCookie,
		Gateway: &homeNodeTestGateway{}, Memberships: homeNodeTestMemberships{},
		Stores: func() RouteStores { return RouteStores{} },
	}
	if NewHomeNodePairingHandler(complete) == nil {
		t.Fatal("a complete configuration must serve the route")
	}
	for name, mutate := range map[string]func(*HomeNodePairingConfig){
		"origin":      func(c *HomeNodePairingConfig) { c.Origin = "" },
		"client":      func(c *HomeNodePairingConfig) { c.ClientID = "" },
		"session":     func(c *HomeNodePairingConfig) { c.Session = nil },
		"gateway":     func(c *HomeNodePairingConfig) { c.Gateway = nil },
		"memberships": func(c *HomeNodePairingConfig) { c.Memberships = nil },
		"stores":      func(c *HomeNodePairingConfig) { c.Stores = nil },
	} {
		cfg := complete
		mutate(&cfg)
		if NewHomeNodePairingHandler(cfg) != nil {
			t.Fatalf("without %s the route must not exist", name)
		}
	}
}
