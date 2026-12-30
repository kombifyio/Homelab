package trust

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
)

// The raw token reaches only the person's own call. An agent, however its call
// was marked or signed, gets the id, the expiry and the person's own route.
func TestCreatePairingTokenAnswersTheTokenOnlyToThePerson(t *testing.T) {
	signed := func(principalType, agentID string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return middleware.WithVerifiedStepUp(ctx, middleware.StepUpClaims{PrincipalType: principalType, AgentID: agentID})
		}
	}
	for name, tc := range map[string]struct {
		origin    func(context.Context) context.Context
		wantToken bool
	}{
		"local session":            {func(ctx context.Context) context.Context { return ctx }, true},
		"signed person":            {signed(middleware.PrincipalTypeUser, ""), true},
		"MCP":                      {preenrollment.MarkAgentCall, false},
		"MCP with a signed person": {func(ctx context.Context) context.Context { return preenrollment.MarkAgentCall(signed("user", "")(ctx)) }, false},
		"signed agent":             {signed(middleware.PrincipalTypeAgent, "agent-1"), false},
		"on behalf of the person":  {signed(middleware.PrincipalTypeDelegatedUser, "agent-1"), false},
		"person type with agent":   {signed(middleware.PrincipalTypeUser, "agent-1"), false},
		"no signed principal type": {signed("", ""), false},
	} {
		t.Run(name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			if _, err := store.CreateStack(t.Context(), controlplane.CreateStackRequest{
				ID: "stack-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "Stack",
			}); err != nil {
				t.Fatal(err)
			}
			event, recorder := pairingRouteTestEvent(http.MethodPost, "/api/v1/trust/pairing-tokens", "owner-1", "tenant-1", []byte(`{"name":"node","stack_id":"stack-1"}`))
			event.Request.Header.Set("Content-Type", "application/json")
			event.Request = event.Request.WithContext(tc.origin(event.Request.Context()))
			if err := createPairingTokenFromStore(RouteStores{Stacks: store, Workers: store, Jobs: store})(event); err != nil {
				t.Fatal(err)
			}
			var response struct {
				Data struct {
					ID        string    `json:"id"`
					Token     string    `json:"token"`
					ExpiresAt time.Time `json:"expires_at"`
					Guidance  string    `json:"guidance"`
					StackID   string    `json:"stack_id"`
					JobID     string    `json:"job_id"`
				} `json:"data"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			data := response.Data
			if recorder.Code != http.StatusCreated || data.ID == "" || !data.ExpiresAt.After(time.Now()) || data.StackID != "stack-1" || data.JobID == "" {
				t.Fatalf("status %d, incomplete pairing answer", recorder.Code)
			}
			if tc.wantToken {
				if data.Token == "" || data.Guidance != "" {
					t.Fatal("the person's own call must receive the token")
				}
				return
			}
			job, err := store.GetJob(t.Context(), "tenant-1", data.JobID)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := job.Result["registration_token"].(string)
			if raw == "" || strings.Contains(recorder.Body.String(), raw) || strings.Contains(recorder.Body.String(), "kpt1.") ||
				strings.Contains(recorder.Body.String(), `"token"`) || !strings.Contains(data.Guidance, "/stacks/stack-1/servers/new") {
				t.Fatal("an agent received the token or no route for the person")
			}
		})
	}
}

func TestListPairingTokensIsTenantAndOwnerScoped(t *testing.T) {
	store := controlplane.NewMemoryStore()
	ctx := context.Background()
	for _, token := range []controlplane.PairingToken{
		{ID: "visible", TenantID: "tenant-1", OwnerSubjectID: "owner-1", TokenHash: "hash-1", Status: "active"},
		{ID: "other-owner", TenantID: "tenant-1", OwnerSubjectID: "owner-2", TokenHash: "hash-2", Status: "active"},
		{ID: "other-tenant", TenantID: "tenant-2", OwnerSubjectID: "owner-1", TokenHash: "hash-3", Status: "active"},
	} {
		if _, err := store.UpsertPairingToken(ctx, token); err != nil {
			t.Fatalf("seed token: %v", err)
		}
	}

	event, recorder := pairingRouteTestEvent(http.MethodGet, "/api/v1/trust/pairing-tokens", "owner-1", "tenant-1", nil)
	if err := listPairingTokensFromStore(store)(event); err != nil {
		t.Fatalf("list pairing tokens: %v", err)
	}
	var response struct {
		Data struct {
			Tokens []struct {
				ID string `json:"id"`
			} `json:"tokens"`
			Count int `json:"count"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Data.Count != 1 || len(response.Data.Tokens) != 1 || response.Data.Tokens[0].ID != "visible" {
		t.Fatalf("list crossed tenant or owner boundary: %#v", response.Data)
	}
}

func pairingRouteTestEvent(method, target, ownerID, tenantID string, body []byte) (*httpx.Event, *httptest.ResponseRecorder) {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	req = req.WithContext(identity.NewContext(req.Context(), &identity.Identity{UserID: ownerID, OrgID: tenantID}))
	recorder := httptest.NewRecorder()
	return &httpx.Event{Request: req, Response: recorder}, recorder
}
