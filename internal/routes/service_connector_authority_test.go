package routes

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
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type connectorAuthorityStore struct {
	*controlplane.MemoryStore
	row              controlplane.ServiceRuntime
	observed         *controlplane.ServiceRuntime
	server           controlplane.ServerRuntime
	stack            controlplane.Stack
	reviewed         bool
	busy             string
	workerGeneration int64
	refreshes        int
	changes          []jobs.StackKitLifecycleRequest
}

func (s *connectorAuthorityStore) GetServiceRuntime(context.Context, string, string) (*controlplane.ServiceRuntime, error) {
	if s.observed != nil {
		return s.observed, nil
	}
	return &s.row, nil
}
func (s *connectorAuthorityStore) ReadServiceEventHead(context.Context, string, string) (*controlplane.ServiceEventResult, error) {
	return &controlplane.ServiceEventResult{Service: &s.row, Revision: s.row.Revision}, nil
}
func (s *connectorAuthorityStore) GetStack(context.Context, string, string) (*controlplane.Stack, error) {
	return &s.stack, nil
}
func (s *connectorAuthorityStore) GetServerRuntime(context.Context, string, string) (*controlplane.ServerRuntime, error) {
	return &s.server, nil
}
func (s *connectorAuthorityStore) FindUnresolvedServiceJob(context.Context, string, string, string, string) (string, error) {
	return s.busy, nil
}
func (s *connectorAuthorityStore) ReviewApplicationConnector(_ context.Context, req jobs.StackKitLifecycleRequest) (string, int64, error) {
	if req.AgentID != "worker" || req.Connector.ServerID != "server" || req.OwnerID != "owner" {
		return "", 0, controlplane.ErrNotFound
	}
	return "runtime-agent", s.workerGeneration, nil
}
func (s *connectorAuthorityStore) EnqueueStackKitLifecycle(_ context.Context, req jobs.StackKitLifecycleRequest) (string, error) {
	s.changes = append(s.changes, req)
	return req.DurableJobID, nil
}
func (s *connectorAuthorityStore) StackKitLifecycleJobQueued(string) bool { return false }

func (s *connectorAuthorityStore) RefreshApplicationConnector(_ context.Context, tenant, owner, service string) (string, error) {
	if tenant != "org" || owner != "owner" || service != "measured" {
		return "", controlplane.ErrNotFound
	}
	s.refreshes++
	return "refresh-1", nil
}

type connectorCards struct{ actions.Authority }

func (connectorCards) ActiveServiceMutationCard(context.Context, string, string, string, string) (string, error) {
	return "", nil
}

func connectorOwnerDecision(_ context.Context, auth InventoryAuthorization) (InventoryDecision, error) {
	if auth.Action != InventoryActionOperate || auth.SubjectID != "owner" || auth.ResourceID != "server" || !auth.OwnerVerified {
		return InventoryDecision{}, ErrInventoryAccessDenied
	}
	scope, err := controlplane.NewOwnerInventoryReadScope(auth.TenantID, auth.SubjectID)
	return InventoryDecision{ReadScope: scope}, err
}

func connectorOwnerFixture(now time.Time) (*connectorAuthorityStore, *serviceRuntimeHandlers) {
	s := &connectorAuthorityStore{MemoryStore: controlplane.NewMemoryStore(), reviewed: true,
		stack:  controlplane.Stack{ID: "stack", TenantID: "org", OwnerSubjectID: "owner", StackKitInstanceID: "workspace"},
		server: controlplane.ServerRuntime{ID: "server", TenantID: "org", StackID: "stack", WorkerID: "worker", OwnerSubjectID: "owner", NodeID: "node", Generation: 3, InventoryRevision: 9, ConnectionState: "connected", Metadata: map[string]any{"identity_binding": controlplane.IdentityBindingHostKey}},
		row: controlplane.ServiceRuntime{ID: "measured", TenantID: "org", ServerID: "server", StackID: "stack", Revision: 7, ServiceKey: "home-assistant", Source: serviceregistry.SourceStackKitsInventory, ManagementState: "managed", ObservedAt: &now, Metadata: map[string]any{
			"runtime_identity": map[string]any{"kind": "docker_compose_service", "adapter": "application-compose", "service": "home-assistant", "container_name": "stackkit-smart-home-node-home-assistant-1"},
			"application_key":  "smart-home", "image": "ghcr.io/home-assistant/home-assistant@sha256:" + strings.Repeat("b", 64), "container_id": strings.Repeat("a", 64), "inventory_revision": int64(9),
		}},
	}
	h := &serviceRuntimeHandlers{store: s, stacks: s, servers: s, jobs: s, orch: s, now: func() time.Time { return now }, actionCards: &ServiceActionCards{Authority: connectorCards{}},
		policy: InventoryPolicyFunc(connectorOwnerDecision),
		connectorAdmission: func() (jobs.ConnectorRelease, error) {
			return jobs.ConnectorRelease{Pin: &agentpb.StackKitReleasePin{}, Reviewed: s.reviewed}, nil
		}}
	return s, h
}

type ownerConnectorView struct {
	Connector struct {
		LastHandover time.Time `json:"last_handover_at"`
	} `json:"connector"`
	Change       *connectorChange `json:"change"`
	Pending      bool             `json:"pending"`
	Dispatchable bool             `json:"dispatchable"`
}

func callOwnerConnector(t *testing.T, h *serviceRuntimeHandlers, owner string, body any, code int) ownerConnectorView {
	t.Helper()
	var raw []byte
	method, handler := http.MethodGet, h.readConnector
	if body != nil {
		method, handler = http.MethodPost, h.setupConnector
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, "/api/v1/services/measured/connector", bytes.NewReader(raw))
	req.SetPathValue("serviceId", "measured")
	req.Header.Set("Idempotency-Key", "one-owner-choice")
	rec := httptest.NewRecorder()
	event := &httpx.Event{Request: req, Response: rec, Auth: &httpx.Principal{Id: owner, Identity: &identity.Identity{UserID: owner, OrgID: "org"}}}
	err := handler(event)
	if (err != nil && err != httpx.ErrResponseWritten) || rec.Code != code {
		t.Fatalf("expected %d, got %d (%v) %s", code, rec.Code, err, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), strings.Repeat("a", 64)) || strings.Contains(rec.Body.String(), "ghcr.io/") {
		t.Fatal("leaked internal deployment identity")
	}
	var out struct {
		Data ownerConnectorView `json:"data"`
	}
	if code == 200 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	}
	return out.Data
}

func TestHomeAssistantConnectorOwnerRefresh(t *testing.T) {
	s, h := connectorOwnerFixture(time.Now().UTC())
	canOperate := false
	h.policy = InventoryPolicyFunc(func(ctx context.Context, auth InventoryAuthorization) (InventoryDecision, error) {
		canOperate = true
		return connectorOwnerDecision(ctx, auth)
	})
	call := func(owner, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/services/measured/connector/verify", strings.NewReader(body))
		req.SetPathValue("serviceId", "measured")
		rec := httptest.NewRecorder()
		e := &httpx.Event{Request: req, Response: rec, Auth: &httpx.Principal{Id: owner, Identity: &identity.Identity{UserID: owner, OrgID: "org"}}}
		err := h.verifyConnector(e)
		if (err != nil && err != httpx.ErrResponseWritten) || rec.Code != want {
			t.Fatalf("expected refresh status %d, received %d (%v)", want, rec.Code, err)
		}
	}
	call("other", "{}", 404)
	for _, bad := range []string{"null", "", `{"owner_approved":true}`, `{"source":"other"}`, "{}" + strings.Repeat(" ", 4096) + "{}"} {
		call("owner", bad, 400)
	}
	if s.refreshes != 0 || len(s.changes) != 0 {
		t.Fatal("an invalid refresh changed the service")
	}
	s.server.TenantID = "elsewhere"
	call("owner", "{}", 403)
	s.server.TenantID = "org"
	canOperate = false
	call("owner", "{}", 202)
	if !canOperate || s.refreshes != 1 || len(s.changes) != 0 {
		t.Fatal("refresh must require owner operate permission and issue only one check")
	}
}

func TestHomeAssistantConnectorOwnerReview(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s, h := connectorOwnerFixture(now)
	read := func() ownerConnectorView { return callOwnerConnector(t, h, "owner", nil, 200) }
	first := read()
	if first.Change == nil || first.Change.Action != "ensure" || !first.Change.EnableAssistIfMissing || first.Dispatchable || len(s.changes) != 0 {
		t.Fatal("the measured component did not offer just a reviewed enrollment")
	}
	callOwnerConnector(t, h, "other", nil, 404)
	post := serviceConnectorRequest{connectorChange: *first.Change}
	callOwnerConnector(t, h, "owner", post, 400)
	post.OwnerApproved = true
	callOwnerConnector(t, h, "other", post, 404)
	altered := post
	altered.EnableAssistIfMissing = false
	callOwnerConnector(t, h, "owner", altered, 400)
	s.workerGeneration++
	callOwnerConnector(t, h, "owner", post, 409)
	s.workerGeneration--
	s.row.Revision++
	callOwnerConnector(t, h, "owner", post, 409)
	s.row.Revision--
	s.reviewed = false
	if read().Change != nil {
		t.Fatal("old pin offered enrollment")
	}
	callOwnerConnector(t, h, "owner", post, 503)
	s.reviewed = true
	s.busy = "uncertain"
	if v := read(); v.Change != nil || !v.Pending {
		t.Fatal("unresolved job did not fence the next change")
	}
	callOwnerConnector(t, h, "owner", post, 409)
	s.busy = ""
	if len(s.changes) != 0 {
		t.Fatal("a denied request enqueued a job")
	}
	callOwnerConnector(t, h, "owner", post, 202)
	if len(s.changes) != 1 {
		t.Fatal("expected one job")
	}
	req := s.changes[0]
	if req.AgentID != "runtime-agent" || req.ServiceKey != "smart-home" || req.ServiceID != "measured" || req.Connector.Request.Connector.Binding.ServiceRevision != 7 ||
		req.Connector.Request.Connector.Binding.ResourceID != "measured" || !req.OwnerApproved || !req.Connector.Request.Connector.EnableAssistIfMissing {
		t.Fatal("review and actual command differ")
	}
	s.row.Revision = 8
	for _, key := range []string{"application_connector_projection_revision", "application_intent_revision"} {
		s.row.Metadata[key] = int64(8)
	}
	s.row.Metadata["application_connector_job_id"] = req.DurableJobID
	projection := map[string]any{"status": "active", "operation_id": req.DurableJobID, "verified_at": now, "expires_at": now.Add(time.Hour), "server_generation": 3, "worker_generation": 0, "node_id": "node", "lease_id": "", "provider_ref": "", "container_id": jobs.ApplicationContainerIdentity(&s.row), "image_digest": jobs.ApplicationConnectorImageDigest(&s.row)}
	projection["handed_over"] = true
	projection["guard_identity"] = "guard:server/worker"
	s.row.Metadata["application_connector"] = projection
	v := read()
	if !v.Dispatchable || v.Change == nil || v.Change.Action != "revoke" || v.Change.EnableAssistIfMissing {
		t.Fatal("active connection must offer withdrawal only")
	}
	if req.Connector.Request.Connector.ExpectedGuard != "guard:server/worker" {
		t.Fatal("the runtime agent was mistaken for the enrolled worker")
	}
	last := now.Add(-15 * time.Minute)
	projection["verified_at"] = last
	if between := read(); between.Dispatchable || !between.Connector.LastHandover.Equal(last) || between.Change == nil || between.Change.Action != "revoke" {
		t.Fatal("a recent handover is history only, with withdrawal still available")
	}
	projection["verified_at"] = now.Add(-31 * time.Minute)
	if old := read(); old.Dispatchable || !old.Connector.LastHandover.IsZero() {
		t.Fatal("old handover reported as recent")
	}
	projection["verified_at"] = last
	projection["guard_identity"] = "guard:server/other"
	if other := read(); other.Dispatchable || !other.Connector.LastHandover.IsZero() {
		t.Fatal("previous Guard's handover was displayed")
	}
	projection["guard_identity"] = "guard:server/worker"
	projection["verified_at"] = now
	delete(projection, "handed_over")
	if missing := read(); missing.Dispatchable || missing.Change == nil || missing.Change.Action != "revoke" {
		t.Fatal("failed handover must stay removable without reporting an active connection")
	}
	projection["handed_over"] = true
	projection["guard_identity"] = "guard:server/runtime-agent"
	if other := read(); other.Dispatchable || other.Change == nil || other.Change.Action != "revoke" {
		t.Fatal("only the correct enrolled worker can supply this connection")
	}
	projection["guard_identity"] = "guard:server/worker"
	delete(projection, "worker_generation")
	if read().Dispatchable {
		t.Fatal("absent worker generation read as generation zero")
	}
	projection["worker_generation"] = 0
	projection["expires_at"] = now
	if v := read(); v.Dispatchable || v.Change == nil || v.Change.Action != "revoke" {
		t.Fatal("expired access must remain removable and never appear current")
	}
	callOwnerConnector(t, h, "owner", post, 409)
	callOwnerConnector(t, h, "owner", serviceConnectorRequest{connectorChange: *v.Change, OwnerApproved: true}, 202)
	if len(s.changes) != 2 || s.changes[1].Connector.Request.Connector.Action != "revoke" || s.changes[1].Connector.Request.Connector.EnableAssistIfMissing {
		t.Fatal("incorrect withdrawal")
	}
	projection["status"] = "revoked"
	projection["expires_at"] = now.Add(time.Hour)
	s.row.Revision++
	if v := read(); v.Dispatchable || v.Change == nil || v.Change.Action != "ensure" || v.Change.ReviewDigest == first.Change.ReviewDigest {
		t.Fatal("revocation must require fresh consent")
	}
}

func TestHomeAssistantConnectorOwnerUnchangedInventory(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s, h := connectorOwnerFixture(now)
	old := now.Add(-10 * time.Minute)
	s.row.ObservedAt = &old
	s.server.SourceAuthority = controlplane.ServerEventAuthorityGuard
	s.server.LastHeartbeatAt = &now
	s.server.SourceObservedAt = &now
	s.server.Metadata["guard_inventory_material_digest"] = strings.Repeat("c", 64)
	read := func() ownerConnectorView { return callOwnerConnector(t, h, "owner", nil, 200) }
	if read().Change != nil {
		t.Fatal("an unrelated heartbeat refreshed a stale service")
	}
	// This is the timestamp supplied by serviceRuntimeReadColumns for
	// an unchanged service, while the event head retains the old time.
	observed := s.row
	observed.ObservedAt = &now
	s.observed = &observed
	fresh := read()
	if fresh.Change == nil {
		t.Fatal("an unchanged, freshly re-observed inventory was rejected")
	}
	post := serviceConnectorRequest{connectorChange: *fresh.Change, OwnerApproved: true}
	s.server.InventoryRevision++
	if read().Change != nil {
		t.Fatal("a different inventory revision refreshed a stale service")
	}
	callOwnerConnector(t, h, "owner", post, 409)
	s.server.InventoryRevision--
	s.observed.Metadata = make(map[string]any)
	for name, value := range s.row.Metadata {
		s.observed.Metadata[name] = value
	}
	s.observed.Metadata["container_id"] = strings.Repeat("b", 64)
	if read().Change != nil {
		t.Fatal("a different container refreshed a stale service")
	}
	s.observed.Metadata["container_id"] = s.row.Metadata["container_id"]
	callOwnerConnector(t, h, "owner", post, 202)
	if len(s.changes) != 1 {
		t.Fatal("expected one reviewed change")
	}
}

func TestHomeAssistantConnectorOwnerExactApproval(t *testing.T) {
	const prefix = `{"action":"revoke","expected_inventory_revision":9,"owner_approved":true,"review_digest":"`
	for _, extra := range []string{
		`,"enable_assist_if_missing":false}`, `,"enable_assist_if_missing":null}`, `,"enable_assist_if_missing":true}`,
		`,"owner_approved":true}`, `,"Owner_Approved":true}`, `,"origin":"https://example.test"}`, `}{}`,
	} {
		if _, ok := readConnectorApproval(strings.NewReader(prefix + strings.Repeat("a", 64) + `"` + extra)); ok {
			t.Fatalf("ambiguous withdrawal accepted, suffix %q", extra)
		}
	}
}

func TestHomeAssistantConnectorOwnerReplacement(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	s, h := connectorOwnerFixture(now)
	guard := s.row
	guard.ServiceInstance = "default"
	guard.ObservedState = "running"
	guard.Metadata["application_connector_retirement"] = "forged"
	commit := func(authority string, row controlplane.ServiceRuntime) {
		t.Helper()
		result, err := s.MemoryStore.ApplyServiceEvent(t.Context(), controlplane.ServiceEvent{
			TenantID: "org", ServiceID: "measured", Authority: authority, Runtime: row, ObservedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		s.row = *result.Service
	}
	commit(controlplane.ServiceEventAuthorityGuard, guard)
	if s.row.Metadata["application_connector_retirement"] != nil {
		t.Fatal("an inventory observation invented withdrawal authority")
	}
	commit(controlplane.ServiceEventAuthorityControlPlane, controlplane.ServiceRuntime{Metadata: map[string]any{
		"application_connector_job_id": "original", "application_connector": map[string]any{"status": "active", "operation_id": "original"},
	}})
	guard.Metadata["container_id"] = strings.Repeat("d", 64)
	for range 2 {
		commit(controlplane.ServiceEventAuthorityGuard, guard)
		if s.row.Metadata["application_connector"] != nil || s.row.Metadata["application_connector_job_id"] != nil ||
			s.row.Metadata["application_connector_retirement"] != "original" {
			t.Fatal("a replacement must keep only the original withdrawal marker")
		}
	}
	v := callOwnerConnector(t, h, "owner", nil, 200)
	if v.Dispatchable || v.Change == nil || v.Change.Action != "revoke" {
		t.Fatal("a replacement was offered new access before withdrawal")
	}
	callOwnerConnector(t, h, "owner", serviceConnectorRequest{connectorChange: *v.Change, OwnerApproved: true}, 202)
	if len(s.changes) != 1 || s.changes[0].Connector.Request.Connector.Binding.ContainerID != strings.Repeat("d", 64) {
		t.Fatal("withdrawal was not reviewed for the current container")
	}
}

func TestHomeAssistantConnectorOwnerDefiniteRefusal(t *testing.T) {
	const denied = `{"schemaVersion":"stackkit.command-result/v1","command":"stackkit setup connector","status":"denied","data":{"schemaVersion":"stackkit.actionable-error/v1","code":"stackkit_command_failed","reasonCode":"home_assistant_connector_not_started","retryable":false}}`
	pin := &agentpb.StackKitReleasePin{Version: "v0.64.18", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)}
	command := &agentpb.StackKitCommand{Release: pin, CommandId: "job-1", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR}
	result := &agentpb.StackKitResult{Release: pin, CommandId: "job-1", ExitCode: 1, CommandResultSchemaVersion: stackkitcommand.CommandResultVersion, EventsSchemaVersion: stackkitcommand.RolloutEventVersion}
	for _, wire := range []string{
		denied,
		strings.Replace(denied, "denied", "failed", 1),
		strings.Replace(denied, "setup connector", "setup", 1),
		strings.Replace(denied, "home_assistant_connector_not_started", "connector_failed", 1),
		strings.Replace(denied, "false", "true", 1),
		strings.Replace(denied, "false", `true,"retryable":false`, 1),
		strings.Replace(denied, "false", "null", 1),
	} {
		result.CommandResultJson = []byte(wire)
		if stackkitcommand.ConnectorRefusedBeforeChange(command, result) != (wire == denied) {
			t.Fatalf("incorrect settlement of connector result %s", wire)
		}
	}
	result.CommandResultJson = []byte(denied)
	result.CommandId = "other"
	if stackkitcommand.ConnectorRefusedBeforeChange(command, result) {
		t.Fatal("a response for another job released the change")
	}
}

func TestHomeAssistantConnectorOwnerSource(t *testing.T) {
	for label, change := range map[string]func(*connectorAuthorityStore){
		"different owner": func(s *connectorAuthorityStore) { s.server.OwnerSubjectID = "stranger" },
		"foreign server":  func(s *connectorAuthorityStore) { s.server.TenantID = "elsewhere" },
		"foreign stack":   func(s *connectorAuthorityStore) { s.stack.TenantID = "elsewhere" },
		"wrong service":   func(s *connectorAuthorityStore) { s.row.ID = "different" },
		"wrong stack":     func(s *connectorAuthorityStore) { s.server.StackID = "different" },
	} {
		t.Run(label, func(t *testing.T) {
			s, h := connectorOwnerFixture(time.Now().UTC())
			view := callOwnerConnector(t, h, "owner", nil, http.StatusOK)
			post := serviceConnectorRequest{connectorChange: *view.Change, OwnerApproved: true}
			change(s)
			callOwnerConnector(t, h, "owner", nil, http.StatusForbidden)
			callOwnerConnector(t, h, "owner", post, http.StatusForbidden)
			if len(s.changes) != 0 {
				t.Fatal("foreign source accepted a previously reviewed change")
			}
		})
	}
	for label, change := range map[string]func(*connectorAuthorityStore){
		"unmeasured parent": func(s *connectorAuthorityStore) {
			s.row.ServiceKey = "smart-home"
			delete(s.row.Metadata, "container_id")
		},
		"sibling": func(s *connectorAuthorityStore) { s.row.ServiceKey = "mqtt" },
		"external": func(s *connectorAuthorityStore) {
			s.row.Metadata["runtime_identity"].(map[string]any)["adapter"] = "external"
		},
		"truncated id":     func(s *connectorAuthorityStore) { s.row.Metadata["container_id"] = "abcdef" },
		"invalid digest":   func(s *connectorAuthorityStore) { s.row.Metadata["image"] = "sha256:" + strings.Repeat("g", 64) },
		"observed":         func(s *connectorAuthorityStore) { s.row.ManagementState = "observed" },
		"missing host key": func(s *connectorAuthorityStore) { delete(s.server.Metadata, "identity_binding") },
		"stale service":    func(s *connectorAuthorityStore) { s.server.InventoryRevision++ },
		"stale observation": func(s *connectorAuthorityStore) {
			old := s.row.ObservedAt.Add(-24 * time.Hour)
			s.row.ObservedAt = &old
		},
		"future observation": func(s *connectorAuthorityStore) {
			future := s.row.ObservedAt.Add(time.Hour)
			s.row.ObservedAt = &future
		},
		"unknown projection": func(s *connectorAuthorityStore) {
			s.row.Metadata["application_connector"] = map[string]any{"status": "unknown"}
		},
	} {
		t.Run(label, func(t *testing.T) {
			s, h := connectorOwnerFixture(time.Now().UTC())
			change(s)
			v := callOwnerConnector(t, h, "owner", nil, 200)
			if v.Change != nil || v.Dispatchable || len(s.changes) > 0 {
				t.Fatal("unproven service offered a change")
			}
		})
	}
}
