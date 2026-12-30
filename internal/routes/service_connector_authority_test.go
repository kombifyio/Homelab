package routes

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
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

func (connectorCards) ServiceMutationConflict(context.Context, string, string, string, string, string) (actions.MutationConflict, error) {
	return actions.MutationConflict{}, nil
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
