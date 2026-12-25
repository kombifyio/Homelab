package routes

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/apisurface"
	commonedgeauth "github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/servicecall"
	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agent/postureagent"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/servermaintenance"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/tunnel"
)

func TestManagedServiceActionPlacementPinSurvivesProjectionAndGuardsTheLock(t *testing.T) {
	operation := &apisurface.Operation{
		OperationID: "runManagedServiceAction", Method: http.MethodPost, Path: "/api/v1/registry/services/{serviceId}/actions",
		Arguments: []apisurface.Argument{{Name: "service_id", WireName: "serviceId", In: apisurface.InPath}},
	}
	args := map[string]any{"service_id": "service-1", "expected_server_id": "server-2"}
	request, err := inventoryMCPRouteRequest(t.Context(), operation, operation.Path, args, &httpx.Event{
		Request: httptest.NewRequest(http.MethodPost, inventoryMCPServerBoundServicePath+"?expected_server_id=server-1", nil),
	})
	if err != nil || request.URL.Query().Get("expected_server_id") != "server-1" {
		t.Fatalf("origin placement pin was not preserved: %v %v", request, err)
	}
	request, err = inventoryMCPRouteRequest(t.Context(), operation, operation.Path, args, nil)
	if err != nil || request.URL.Query().Has("expected_server_id") {
		t.Fatalf("caller argument supplied a placement pin: %v %v", request, err)
	}
	if _, err := inventoryMCPRouteRequest(t.Context(), operation, operation.Path, args, &httpx.Event{
		Request: httptest.NewRequest(http.MethodPost, inventoryMCPServerBoundServicePath, nil),
	}); err == nil {
		t.Fatal("server-bound route accepted an unpinned action")
	}
	// The two log reads carry the same pin; no other operation reaches the
	// server-bound route.
	for _, logs := range []*apisurface.Operation{
		{OperationID: "requestManagedServiceLogs", Method: http.MethodPost, Path: "/api/v1/registry/services/{serviceId}/logs",
			Arguments: []apisurface.Argument{{Name: "service_id", WireName: "serviceId", In: apisurface.InPath}}},
		{OperationID: "getManagedServiceLogs", Method: http.MethodGet, Path: "/api/v1/registry/services/{serviceId}/logs",
			Arguments: []apisurface.Argument{{Name: "service_id", WireName: "serviceId", In: apisurface.InPath}}},
	} {
		request, err := inventoryMCPRouteRequest(t.Context(), logs, logs.Path, args, &httpx.Event{
			Request: httptest.NewRequest(http.MethodPost, inventoryMCPServerBoundServicePath+"?expected_server_id=server-1", nil),
		})
		if err != nil || request.URL.Query().Get("expected_server_id") != "server-1" {
			t.Fatalf("%s lost the placement pin: %v %v", logs.OperationID, request, err)
		}
	}
	health := &apisurface.Operation{
		OperationID: "getInventoryServerHealth", Method: http.MethodGet, Path: "/api/v1/inventory/servers/{serverId}/health",
		Arguments: []apisurface.Argument{{Name: "server_id", WireName: "serverId", In: apisurface.InPath}},
	}
	if _, err := inventoryMCPRouteRequest(t.Context(), health, health.Path, map[string]any{"server_id": "server-1"}, &httpx.Event{
		Request: httptest.NewRequest(http.MethodPost, inventoryMCPServerBoundServicePath+"?expected_server_id=server-1", nil),
	}); err == nil {
		t.Fatal("server-bound route accepted an operation other than the service action and the log reads")
	}
	store := controlplane.NewMemoryStore()
	if _, err := store.UpsertServiceRuntime(t.Context(), controlplane.ServiceRuntime{
		TenantID: "tenant-1", ID: "service-1", StackID: "stack-1", ServerID: "server-2", ServiceKey: "service",
	}); err != nil {
		t.Fatal(err)
	}
	lock := controlplane.ServiceMutationLock{State: serviceregistry.MutationLocked, ReasonCode: "owner_locked", Actor: "owner-1"}
	if _, err := store.SetServiceMutationLock(t.Context(), "tenant-1", "service-1", "server-1", lock, "owner_locked"); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("moved service lock was not refused: %v", err)
	}
	if service, err := store.SetServiceMutationLock(t.Context(), "tenant-1", "service-1", "server-2", lock, "owner_locked"); err != nil || !service.MutationLock.Locked() {
		t.Fatalf("same-server service lock was not applied: %v %v", service, err)
	}
}

func TestPinnedServiceLogReadReturnsOnlyThePinnedServersPage(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	for _, server := range []controlplane.ServerRuntime{
		{ID: "server-a", TenantID: "tenant-1", OwnerSubjectID: "owner-1", WorkerID: "agent-a", StackID: "stack-1"},
		{ID: "server-b", TenantID: "tenant-1", OwnerSubjectID: "owner-1", WorkerID: "agent-b", StackID: "stack-1"},
	} {
		if _, err := store.UpsertServerRuntime(ctx, server); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: "stack-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "stack"}); err != nil {
		t.Fatal(err)
	}
	// The service moved from server-a to server-b; its last page was collected on server-a.
	if _, err := store.UpsertServiceRuntime(ctx, controlplane.ServiceRuntime{
		TenantID: "tenant-1", ID: "service-1", StackID: "stack-1", ServerID: "server-b", ServiceKey: "service",
	}); err != nil {
		t.Fatal(err)
	}
	page := func(id, agent, message string) {
		t.Helper()
		if _, err := store.UpsertJob(ctx, controlplane.UpsertJobRequest{ID: id, TenantID: "tenant-1", StackID: "stack-1",
			Type: "stackkit_lifecycle", State: "completed", Result: map[string]any{
				"agent_id":               agent,
				"service_action_receipt": map[string]any{"service_id": "service-1", "action": "logs", "log_cursor": ""},
				"service_logs":           map[string]any{"entries": []any{map[string]any{"timestamp": "2026-11-29T10:00:00Z", "message": message}}},
			}}); err != nil {
			t.Fatal(err)
		}
	}
	page("job-old", "agent-a", "collected-on-server-a")
	h := &serviceRuntimeHandlers{store: store, stacks: store, servers: store, jobs: store, now: time.Now}
	read := func(target string) *httptest.ResponseRecorder {
		t.Helper()
		event, recorder := registryRouteStoreTestEvent(http.MethodGet, target, "owner-1", "tenant-1", nil)
		event.Request.SetPathValue("serviceId", "service-1")
		if err := h.logs(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
			t.Fatal(err)
		}
		return recorder
	}
	if pinned := read("/api/v1/registry/services/service-1/logs?expected_server_id=server-b"); pinned.Code != http.StatusOK ||
		strings.Contains(pinned.Body.String(), "collected-on-server-a") || !strings.Contains(pinned.Body.String(), `"status":"empty"`) {
		t.Fatalf("a page collected on the previous server reached a read pinned to the new one: %d %s", pinned.Code, pinned.Body.String())
	}
	if moved := read("/api/v1/registry/services/service-1/logs?expected_server_id=server-a"); moved.Code != http.StatusConflict ||
		!strings.Contains(moved.Body.String(), "service_server_changed") {
		t.Fatalf("a read pinned to a server the service left was not refused: %d %s", moved.Code, moved.Body.String())
	}
	page("job-new", "agent-b", "collected-on-server-b")
	if pinned := read("/api/v1/registry/services/service-1/logs?expected_server_id=server-b"); pinned.Code != http.StatusOK ||
		!strings.Contains(pinned.Body.String(), "collected-on-server-b") || strings.Contains(pinned.Body.String(), "collected-on-server-a") {
		t.Fatalf("the pinned server's own page was not returned: %d %s", pinned.Code, pinned.Body.String())
	}
	// A collection that failed is reported as failed, never as an empty log.
	if _, err := store.UpsertJob(ctx, controlplane.UpsertJobRequest{ID: "job-failed", TenantID: "tenant-1", StackID: "stack-1",
		Type: "stackkit_lifecycle", State: "failed", Result: map[string]any{
			"agent_id":               "agent-b",
			"service_action_receipt": map[string]any{"service_id": "service-1", "action": "logs", "log_cursor": "next"},
		}}); err != nil {
		t.Fatal(err)
	}
	if failed := read("/api/v1/registry/services/service-1/logs?cursor=next"); failed.Code != http.StatusOK ||
		!strings.Contains(failed.Body.String(), `"status":"failed"`) || !strings.Contains(failed.Body.String(), "job-failed") ||
		strings.Contains(failed.Body.String(), "collected-on-server") {
		t.Fatalf("a failed collection was not reported as failed: %d %s", failed.Code, failed.Body.String())
	}
}

type fakeInventoryRelationshipChecker struct {
	allowed  bool
	err      error
	calls    int
	user     string
	relation string
	object   string
}

type countingInventoryReadStore struct {
	controlplane.InventoryReadStore
	reads int
}

func (s *countingInventoryReadStore) GetInventoryServer(ctx context.Context, scope controlplane.InventoryReadScope, serverID string) (*controlplane.ServerRuntime, error) {
	s.reads++
	return s.InventoryReadStore.GetInventoryServer(ctx, scope, serverID)
}

func (s *countingInventoryReadStore) GetInventoryStack(ctx context.Context, scope controlplane.InventoryReadScope, stackID string) (*controlplane.Stack, error) {
	s.reads++
	return s.InventoryReadStore.GetInventoryStack(ctx, scope, stackID)
}

func (s *countingInventoryReadStore) ListInventoryServers(ctx context.Context, scope controlplane.InventoryReadScope, page controlplane.InventoryPageRequest) (controlplane.InventoryServerPage, error) {
	s.reads++
	return s.InventoryReadStore.ListInventoryServers(ctx, scope, page)
}

func (s *countingInventoryReadStore) ListInventoryServices(ctx context.Context, scope controlplane.InventoryReadScope, serverID string, page controlplane.InventoryPageRequest) (controlplane.InventoryServicePage, error) {
	s.reads++
	return s.InventoryReadStore.ListInventoryServices(ctx, scope, serverID, page)
}

func (f *fakeInventoryRelationshipChecker) Check(_ context.Context, user, relation, object string) (bool, error) {
	f.calls++
	f.user, f.relation, f.object = user, relation, object
	return f.allowed, f.err
}

func TestInventoryFGAPolicyRequiresEntitlementAndRelationship(t *testing.T) {
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	policy := NewInventoryFGAPolicy(checker)
	authorization := InventoryAuthorization{
		TenantID: "tenant-1", SubjectID: "owner-1",
		ResourceType: "server", ResourceID: "server-1", Action: InventoryActionRead,
	}
	if _, err := policy.AuthorizeInventory(t.Context(), authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("missing entitlement error = %v, want access denied", err)
	}
	if checker.calls != 0 {
		t.Fatalf("FGA called before entitlement gate: %d", checker.calls)
	}
	featureFlagOnly := commonedgeauth.FlagsToContext(t.Context(), commonedgeauth.FlagSet{Flags: map[string]bool{InventoryEntitlementRead: true}})
	if _, err := policy.AuthorizeInventory(featureFlagOnly, authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("feature flag was treated as signed entitlement: %v", err)
	}
	if checker.calls != 0 {
		t.Fatalf("FGA called for feature-flag-only request: %d", checker.calls)
	}

	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)
	decision, err := policy.AuthorizeInventory(ctx, authorization)
	if err != nil {
		t.Fatalf("authorized read: %v", err)
	}
	targetType, targetID := decision.ReadScope.Target()
	if decision.ReadScope.IsOwnerScoped() || decision.ReadScope.TenantID() != "tenant-1" || targetType != "server" || targetID != "server-1" {
		t.Fatalf("exact-object read scope = %#v", decision.ReadScope)
	}
	if checker.user != "user:owner-1" || checker.relation != inventoryFGARelationAccessor || checker.object != "surface:tenant-1/inventory/servers" {
		t.Fatalf("FGA tuple = (%q,%q,%q)", checker.user, checker.relation, checker.object)
	}

	wildcardCtx := middleware.WithSignedEntitlements(t.Context(), "*")
	if _, err := policy.AuthorizeInventory(wildcardCtx, authorization); err != nil {
		t.Fatalf("canonical signed wildcard read: %v", err)
	}
	if checker.calls != 2 {
		t.Fatalf("FGA wildcard read calls = %d, want 2 total", checker.calls)
	}

	authorization.Action = InventoryActionOperate
	if _, err := policy.AuthorizeInventory(ctx, authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("read entitlement authorized operate: %v", err)
	}
	if checker.calls != 2 {
		t.Fatalf("FGA called for entitlement denial: %d", checker.calls)
	}
	for _, action := range []InventoryAction{InventoryActionWrite, InventoryActionProvision, InventoryActionOperate, InventoryActionTransfer, InventoryActionAdmin, InventoryActionRILRead} {
		restricted := authorization
		restricted.Action = action
		if _, err := policy.AuthorizeInventory(middleware.WithSignedEntitlements(t.Context(), "mcp.customer.access"), restricted); !errors.Is(err, ErrInventoryAccessDenied) {
			t.Fatalf("customer inventory baseline authorized %s: %v", action, err)
		}
	}

	operateCtx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementOperate)
	if _, err := policy.AuthorizeInventory(operateCtx, authorization); err != nil {
		t.Fatalf("authorized operate: %v", err)
	}
	if checker.calls != 3 {
		t.Fatalf("FGA operate calls = %d, want 3 total", checker.calls)
	}
	if checker.user != "user:owner-1" || checker.relation != inventoryFGARelationCaller || checker.object != "server:tenant-1/server-1" {
		t.Fatalf("operate FGA tuple = (%q,%q,%q)", checker.user, checker.relation, checker.object)
	}
}

func TestInventoryFGAPolicyKeepsRILSummaryEntitlementRouteScoped(t *testing.T) {
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	policy := NewInventoryFGAPolicy(checker)
	authorization := InventoryAuthorization{
		TenantID: "tenant-1", SubjectID: "owner-1",
		ResourceType: controlplane.InventoryReadTargetServerCollection,
		Action:       InventoryActionRILRead,
	}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRILRead)
	decision, err := policy.AuthorizeInventory(ctx, authorization)
	if err != nil {
		t.Fatalf("authorized RIL summary read: %v", err)
	}
	if !decision.ReadScope.IsOwnerScoped() || checker.relation != inventoryFGARelationAccessor || checker.object != "surface:tenant-1/inventory/servers" {
		t.Fatalf("RIL summary decision = scope:%#v relation:%q object:%q", decision.ReadScope, checker.relation, checker.object)
	}

	authorization.Action = InventoryActionRead
	if _, err := policy.AuthorizeInventory(ctx, authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("RIL entitlement widened the general inventory API: %v", err)
	}
}

func TestInventoryFGAObjectEncodesPersonalTenantTypeSeparators(t *testing.T) {
	authorization := InventoryAuthorization{
		TenantID: "usr:auth0|fixture", SubjectID: "auth0|fixture",
		ResourceType: controlplane.InventoryReadTargetServerCollection,
		Action:       InventoryActionRILRead,
	}
	object, err := inventoryFGAObject(authorization)
	if err != nil {
		t.Fatal(err)
	}
	if object != "surface:b64_dXNyOmF1dGgwfGZpeHR1cmU/inventory/servers" {
		t.Fatalf("personal tenant object = %q", object)
	}

	authorization.TenantID = "tenant-1"
	object, err = inventoryFGAObject(authorization)
	if err != nil || object != "surface:tenant-1/inventory/servers" {
		t.Fatalf("existing organization object changed: %q, %v", object, err)
	}
}

func TestInventoryFGAPolicyRejectsRelationsMissingFromThePinnedModel(t *testing.T) {
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	policy := NewInventoryFGAPolicy(checker)
	authorization := InventoryAuthorization{
		TenantID: "tenant-1", SubjectID: "admin-1",
		ResourceType: "server_collection", Action: InventoryActionAdmin,
	}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementAdmin)
	if _, err := policy.AuthorizeInventory(ctx, authorization); !errors.Is(err, ErrInventoryAccessDenied) {
		t.Fatalf("unmodeled admin relation error = %v, want access denied", err)
	}
	if checker.calls != 0 {
		t.Fatalf("unmodeled admin relation reached FGA %d times", checker.calls)
	}
}

func TestInventoryApplicationUsesFGAExactObjectScopeForCrossOwnerRead(t *testing.T) {
	store := controlplane.NewMemoryStore()
	if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
		ID: "server-owner-2", TenantID: "tenant-1", OwnerSubjectID: "owner-2", Name: "Delegated",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
		ID: "server-other-tenant", TenantID: "tenant-2", OwnerSubjectID: "reader-1", Name: "Other tenant",
	}); err != nil {
		t.Fatal(err)
	}
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	app := &inventoryApplication{read: store, policy: NewInventoryFGAPolicy(checker), now: time.Now}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)

	result, err := app.serverHealth(ctx, inventoryScope{tenantID: "tenant-1", ownerID: "reader-1"}, "server-owner-2")
	if err != nil {
		t.Fatalf("cross-owner FGA read: %v", err)
	}
	if result.ServerID != "server-owner-2" {
		t.Fatalf("server health = %#v", result)
	}
	if checker.object != "surface:tenant-1/inventory/servers" || checker.relation != inventoryFGARelationAccessor {
		t.Fatalf("FGA tuple = (%q,%q)", checker.relation, checker.object)
	}

	if _, err := app.serverHealth(ctx, inventoryScope{tenantID: "tenant-1", ownerID: "reader-1"}, "server-other-tenant"); err == nil {
		t.Fatal("exact-object scope crossed the authenticated tenant")
	}
}

func TestInventoryAdminMembershipDoesNotImplicitlyWidenRESTOrMCPScope(t *testing.T) {
	store := controlplane.NewMemoryStore()
	for _, server := range []controlplane.ServerRuntime{
		{ID: "server-admin-1", TenantID: "tenant-1", OwnerSubjectID: "admin-1"},
		{ID: "server-owner-2", TenantID: "tenant-1", OwnerSubjectID: "owner-2"},
		{ID: "server-other-tenant", TenantID: "tenant-2", OwnerSubjectID: "owner-1"},
	} {
		if _, err := store.UpsertServerRuntime(t.Context(), server); err != nil {
			t.Fatal(err)
		}
	}
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	app := &inventoryApplication{read: store, policy: NewInventoryFGAPolicy(checker), now: time.Now}
	h := inventoryHandlers{app: app, version: "test"}
	event, recorder := registryRouteStoreTestEvent(http.MethodGet, "/api/v1/inventory/servers?limit=10", "admin-1", "tenant-1", nil)
	ctx := identity.NewContext(event.Request.Context(), &identity.Identity{
		UserID: "admin-1", OrgID: "tenant-1", Roles: []string{"admin"},
	})
	event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(ctx, "*"))

	if err := h.httpListServers(event); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("admin membership read status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"server-admin-1"`) || strings.Contains(body, `"server-owner-2"`) || strings.Contains(body, `"server-other-tenant"`) {
		t.Fatalf("admin membership implicitly widened inventory scope: %s", body)
	}
	if checker.calls != 1 || checker.relation != inventoryFGARelationAccessor ||
		checker.object != "surface:tenant-1/inventory/servers" {
		t.Fatalf("admin membership FGA decision = calls:%d relation:%q object:%q", checker.calls, checker.relation, checker.object)
	}

	mcpEvent, mcpRecorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "admin-1", "tenant-1", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list",
	})
	mcpContext := identity.NewContext(mcpEvent.Request.Context(), &identity.Identity{
		UserID: "admin-1", OrgID: "tenant-1", Roles: []string{"admin"},
	})
	mcpEvent.Request = mcpEvent.Request.WithContext(middleware.WithSignedEntitlements(mcpContext, "*"))
	if err := h.handleMCP(mcpEvent); err != nil {
		t.Fatal(err)
	}
	if mcpRecorder.Code != http.StatusOK || !strings.Contains(mcpRecorder.Body.String(), `"tools"`) {
		t.Fatalf("admin membership MCP tools/list = %d %s", mcpRecorder.Code, mcpRecorder.Body.String())
	}
	if checker.calls != 2 || checker.relation != inventoryFGARelationAccessor ||
		checker.object != "surface:tenant-1/inventory/tools" {
		t.Fatalf("admin membership MCP FGA decision = calls:%d relation:%q object:%q", checker.calls, checker.relation, checker.object)
	}
}

func TestInventoryBackupReadNarrowsToOneOwnedServer(t *testing.T) {
	store := controlplane.NewMemoryStore()
	for _, server := range []controlplane.ServerRuntime{
		{ID: "server-a", TenantID: "tenant-1", OwnerSubjectID: "owner-1"},
		{ID: "server-b", TenantID: "tenant-1", OwnerSubjectID: "owner-1"},
		{ID: "server-other-owner", TenantID: "tenant-1", OwnerSubjectID: "owner-2"},
	} {
		if _, err := store.UpsertServerRuntime(t.Context(), server); err != nil {
			t.Fatal(err)
		}
	}
	h := inventoryHandlers{app: &inventoryApplication{read: store, policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true}), now: time.Now}, version: "test"}
	read := func(target string) *httptest.ResponseRecorder {
		event, recorder := registryRouteStoreTestEvent(http.MethodGet, target, "owner-1", "tenant-1", nil)
		event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementRead))
		if err := h.httpInventoryBackups(event); err != nil {
			t.Fatal(err)
		}
		return recorder
	}
	own := read("/api/v1/inventory/backups?server_id=server-b")
	body := own.Body.String()
	if own.Code != http.StatusOK || !strings.Contains(body, `"server_id":"server-b"`) || strings.Contains(body, `"server-a"`) || strings.Contains(body, `"server-other-owner"`) {
		t.Fatalf("server-scoped backup read = %d %s", own.Code, body)
	}
	// The memory store keeps no applied-state record: the Apply is named as
	// unavailable, never as verified.
	if !strings.Contains(body, `"verified_apply":{"status":"unavailable","reason_code":"applied_state_not_provisioned","snapshot_after_apply":false}`) {
		t.Fatalf("server-scoped backup read named an Apply it cannot know: %s", body)
	}
	if foreign := read("/api/v1/inventory/backups?server_id=server-other-owner"); foreign.Code != http.StatusNotFound || strings.Contains(foreign.Body.String(), `"servers"`) {
		t.Fatalf("another owner's server was readable through the backup read: %d %s", foreign.Code, foreign.Body.String())
	}
	if all := read("/api/v1/inventory/backups"); all.Code != http.StatusOK || !strings.Contains(all.Body.String(), `"server-a"`) || !strings.Contains(all.Body.String(), `"server-b"`) ||
		strings.Contains(all.Body.String(), `"server-other-owner"`) {
		t.Fatalf("owner-wide backup read = %d %s", all.Code, all.Body.String())
	}
}

func TestInventoryApplicationRegularCollectionKeepsOwnerPredicateAfterFGAAllow(t *testing.T) {
	store := controlplane.NewMemoryStore()
	for _, server := range []controlplane.ServerRuntime{
		{ID: "server-owner-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1"},
		{ID: "server-owner-2", TenantID: "tenant-1", OwnerSubjectID: "owner-2"},
	} {
		if _, err := store.UpsertServerRuntime(t.Context(), server); err != nil {
			t.Fatal(err)
		}
	}
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	app := &inventoryApplication{read: store, policy: NewInventoryFGAPolicy(checker), now: time.Now}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)

	result, err := app.listServers(ctx, inventoryScope{tenantID: "tenant-1", ownerID: "owner-1"}, inventoryPageOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Servers) != 1 || result.Servers[0].ID != "server-owner-1" {
		t.Fatalf("regular FGA collection widened owner predicate: %#v", result.Servers)
	}
}

func TestInventoryRESTAndMCPShareFGAExactObjectApplicationScope(t *testing.T) {
	store := controlplane.NewMemoryStore()
	if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
		ID: "delegated-server", TenantID: "tenant-1", OwnerSubjectID: "owner-2", Name: "Delegated",
	}); err != nil {
		t.Fatal(err)
	}
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	h := inventoryHandlers{app: &inventoryApplication{read: store, policy: NewInventoryFGAPolicy(checker), now: time.Now}, version: "test"}

	restEvent, restRecorder := registryRouteStoreTestEvent(http.MethodGet, "/api/v1/inventory/servers/delegated-server/health", "reader-1", "tenant-1", nil)
	restEvent.Request.SetPathValue("serverId", "delegated-server")
	restEvent.Request = restEvent.Request.WithContext(middleware.WithSignedEntitlements(restEvent.Request.Context(), InventoryEntitlementRead))
	if err := h.httpServerHealth(restEvent); err != nil {
		t.Fatal(err)
	}
	if restRecorder.Code != http.StatusOK || !strings.Contains(restRecorder.Body.String(), `"server_id":"delegated-server"`) {
		t.Fatalf("REST delegated read = %d %s", restRecorder.Code, restRecorder.Body.String())
	}

	mcpEvent, mcpRecorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "reader-1", "tenant-1", map[string]any{
		"jsonrpc": "2.0", "id": 7, "method": "tools/call",
		"params": map[string]any{"name": "server_health", "arguments": map[string]any{"server_id": "delegated-server"}},
	})
	mcpEvent.Request = mcpEvent.Request.WithContext(middleware.WithSignedEntitlements(mcpEvent.Request.Context(), InventoryEntitlementRead))
	if err := h.handleMCP(mcpEvent); err != nil {
		t.Fatal(err)
	}
	if mcpRecorder.Code != http.StatusOK || !strings.Contains(mcpRecorder.Body.String(), `"server_id":"delegated-server"`) || strings.Contains(mcpRecorder.Body.String(), `"isError":true`) {
		t.Fatalf("MCP delegated read = %d %s", mcpRecorder.Code, mcpRecorder.Body.String())
	}
	if checker.calls != 2 {
		t.Fatalf("shared FGA policy calls = %d, want one per transport request", checker.calls)
	}
}

func TestInventoryApplicationFGADenialHappensBeforeStoreRead(t *testing.T) {
	read := &countingInventoryReadStore{InventoryReadStore: controlplane.NewMemoryStore()}
	checker := &fakeInventoryRelationshipChecker{allowed: false}
	app := &inventoryApplication{read: read, policy: NewInventoryFGAPolicy(checker), now: time.Now}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)

	if _, err := app.listServers(ctx, inventoryScope{tenantID: "tenant-1", ownerID: "reader-1"}, inventoryPageOptions{Limit: 10}); err == nil {
		t.Fatal("FGA denial returned no error")
	}
	if checker.calls != 1 || read.reads != 0 {
		t.Fatalf("denial calls = fga:%d store:%d, want FGA once and zero reads", checker.calls, read.reads)
	}
}

func TestInventoryApplicationRejectsMalformedPolicyDecisionBeforeStoreRead(t *testing.T) {
	otherTenant, err := controlplane.NewTenantInventoryCollectionReadScope("tenant-2", controlplane.InventoryReadTargetServerCollection)
	if err != nil {
		t.Fatal(err)
	}
	otherOwner, err := controlplane.NewOwnerInventoryReadScope("tenant-1", "owner-2")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name     string
		decision InventoryDecision
	}{
		{name: "zero decision"},
		{name: "wrong tenant", decision: InventoryDecision{ReadScope: otherTenant}},
		{name: "forged owner", decision: InventoryDecision{ReadScope: otherOwner}},
	} {
		t.Run(test.name, func(t *testing.T) {
			read := &countingInventoryReadStore{InventoryReadStore: controlplane.NewMemoryStore()}
			app := &inventoryApplication{
				read: read,
				policy: InventoryPolicyFunc(func(context.Context, InventoryAuthorization) (InventoryDecision, error) {
					return test.decision, nil
				}),
				now: time.Now,
			}

			_, err := app.listServers(t.Context(), inventoryScope{tenantID: "tenant-1", ownerID: "reader-1"}, inventoryPageOptions{Limit: 10})
			var inventoryErr *inventoryError
			if !errors.As(err, &inventoryErr) || inventoryErr.status != http.StatusServiceUnavailable {
				t.Fatalf("malformed policy decision error = %#v, want fail-closed unavailable", err)
			}
			if read.reads != 0 {
				t.Fatalf("malformed decision reached store %d times", read.reads)
			}
		})
	}
}

func TestInventoryFGAPolicyFailsUnavailableWithoutCheckerOrOnError(t *testing.T) {
	authorization := InventoryAuthorization{
		TenantID: "tenant-1", SubjectID: "owner-1",
		ResourceType: "service_collection", Action: InventoryActionRead,
	}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)
	if _, err := NewInventoryFGAPolicy(nil).AuthorizeInventory(ctx, authorization); !errors.Is(err, errInventoryPolicyUnavailable) {
		t.Fatalf("nil checker error = %v, want unavailable", err)
	}
	checker := &fakeInventoryRelationshipChecker{err: errors.New("backend unavailable")}
	if _, err := NewInventoryFGAPolicy(checker).AuthorizeInventory(ctx, authorization); !errors.Is(err, errInventoryPolicyUnavailable) {
		t.Fatalf("backend error = %v, want unavailable", err)
	}
}

func TestInventoryFGAPolicyMapsMCPToolCatalogToTenantSurface(t *testing.T) {
	checker := &fakeInventoryRelationshipChecker{allowed: true}
	policy := NewInventoryFGAPolicy(checker)
	authorization := InventoryAuthorization{
		TenantID: "tenant-1", SubjectID: "owner-1",
		ResourceType: "inventory_tools", Action: InventoryActionRead,
	}
	ctx := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementRead)
	if _, err := policy.AuthorizeInventory(ctx, authorization); err != nil {
		t.Fatalf("authorized tool catalog: %v", err)
	}
	if checker.relation != inventoryFGARelationAccessor || checker.object != "surface:tenant-1/inventory/tools" {
		t.Fatalf("tool catalog FGA tuple = (%q,%q)", checker.relation, checker.object)
	}
}

type creationDraftScopeProbe struct {
	controlplane.CreationDraftStore
	read  controlplane.CreationDraft
	write controlplane.CreationDraft
}

func (probe *creationDraftScopeProbe) GetCreationDraft(_ context.Context, tenantID, ownerID, key string) (*controlplane.CreationDraft, error) {
	probe.read = controlplane.CreationDraft{TenantID: tenantID, OwnerSubjectID: ownerID, Key: key}
	return nil, controlplane.ErrNotFound
}

func (probe *creationDraftScopeProbe) PutCreationDraft(_ context.Context, draft controlplane.CreationDraft) (*controlplane.CreationDraft, error) {
	probe.write = draft
	return &draft, nil
}

func TestCreationDraftMCPUsesAuthenticatedOwnerAndTenantAfterInventoryAuthorization(t *testing.T) {
	const key = "stack-create"
	const tenant = "tenant-1"
	const owner = "owner-1"

	for _, test := range []struct {
		name, tool, grant, wantResult string
		allowed, wantRead, wantWrite  bool
		arguments                     map[string]any
	}{
		{
			name: "read", tool: "read_creation_draft", grant: InventoryEntitlementRead, allowed: true,
			arguments: map[string]any{"key": key}, wantRead: true, wantResult: `"draft":null`,
		},
		{
			name: "write", tool: "put_creation_draft", grant: InventoryEntitlementWrite, allowed: true,
			wantWrite: true, wantResult: `"process":"stack"`,
		},
		{
			name: "read grant cannot write", tool: "put_creation_draft", grant: InventoryEntitlementRead, allowed: true,
			wantResult: `"reason_code":"inventory_access_denied"`,
		},
		{
			name: "FGA denial cannot write", tool: "put_creation_draft", grant: InventoryEntitlementWrite,
			wantResult: `"reason_code":"inventory_access_denied"`,
		},
		{
			name: "reject supplied tenant", tool: "read_creation_draft", grant: InventoryEntitlementRead, allowed: true,
			arguments: map[string]any{"key": key, "tenant_id": "tenant-2"}, wantResult: `"isError":true`,
		},
		{
			name: "reject invalid key", tool: "read_creation_draft", grant: InventoryEntitlementRead, allowed: true,
			arguments: map[string]any{"key": "bad/key"}, wantResult: `"isError":true`,
		},
		{
			name: "reject invalid answers", tool: "put_creation_draft", grant: InventoryEntitlementWrite, allowed: true,
			arguments:  map[string]any{"key": key, "process": "stack", "step": "goals", "furthest": "goals", "answers": []any{}},
			wantResult: `"isError":true`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			checker := &fakeInventoryRelationshipChecker{allowed: test.allowed}
			handlers := inventoryHandlers{app: &inventoryApplication{policy: NewInventoryFGAPolicy(checker)}, version: "test"}
			store := &creationDraftScopeProbe{}
			router := httpx.NewRouter()
			registerCreationDraftRoutes(router, store)
			arguments := test.arguments
			if arguments == nil {
				arguments = map[string]any{
					"key": key, "process": "stack", "step": "goals", "furthest": "goals", "answers": map[string]any{"goal": "files"},
				}
			}
			event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", owner, tenant, map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": test.tool, "arguments": arguments},
			})
			setMCPTestHeaders(event.Request)
			event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(event.Request.Context(), test.grant))
			if err := newInventoryMCPHandler(handlers, router.LeafHandler)(event); err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), test.wantResult) {
				t.Fatalf("MCP response = %d %s, want %s", recorder.Code, recorder.Body.String(), test.wantResult)
			}
			if (store.read.Key != "") != test.wantRead || (store.write.Key != "") != test.wantWrite {
				t.Fatalf("unexpected draft store calls: read=%t write=%t", store.read.Key != "", store.write.Key != "")
			}
			if test.wantRead && (store.read.TenantID != tenant || store.read.OwnerSubjectID != owner || store.read.Key != key) {
				t.Fatal("read is not scoped to the authenticated tenant, subject and requested key")
			}
			if test.wantWrite && (store.write.TenantID != tenant || store.write.OwnerSubjectID != owner || store.write.Key != key || string(store.write.Answers) != `{"goal":"files"}`) {
				t.Fatal("write is not scoped to the authenticated tenant, subject and requested key, or dropped the answers")
			}
		})
	}
}

// Re-pairing a server hands the token to the person alone; for an agent
// nothing is minted, over MCP and over REST.
func TestServerBindingRepairAnswersTheTokenOnlyToThePerson(t *testing.T) {
	signed := func(principalType, agentID string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return middleware.WithVerifiedStepUp(ctx, middleware.StepUpClaims{PrincipalType: principalType, AgentID: agentID})
		}
	}
	for _, test := range []struct {
		name           string
		origin         func(context.Context) context.Context
		mcp, wantToken bool
	}{
		{name: "local session", wantToken: true},
		{name: "signed person", origin: signed(middleware.PrincipalTypeUser, ""), wantToken: true},
		{name: "signed agent", origin: signed(middleware.PrincipalTypeAgent, "agent-1")},
		{name: "on behalf of the person", origin: signed(middleware.PrincipalTypeDelegatedUser, "agent-1")},
		{name: "MCP", mcp: true},
		{name: "MCP with a signed person", origin: signed(middleware.PrincipalTypeUser, ""), mcp: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			if _, err := store.UpsertWorkerHeartbeat(t.Context(), controlplane.Worker{
				ID: "worker-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
				Capabilities: map[string]any{"guard_posture": map[string]any{"binding_pin": guardbinding.BindingPinAbsent}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
				ID: "server-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", WorkerID: "worker-1",
			}); err != nil {
				t.Fatal(err)
			}
			handlers := serverRuntimeHandlers{
				store: store, workers: store, now: time.Now,
				bindingRepair: NewBindingRepairAuthority(TrustRouteStores{Stacks: store, Workers: store, Jobs: store}),
			}
			router := httpx.NewRouter()
			router.POST("/api/v1/servers/{serverId}/binding-repair", handlers.bindingRepairPair)

			target, body := "/api/v1/servers/server-1/binding-repair", map[string]any(nil)
			if test.mcp {
				target, body = "/api/v1/mcp", map[string]any{
					"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": "repair_server_binding", "arguments": map[string]any{"server_id": "server-1"}},
				}
			}
			event, recorder := registryRouteStoreTestEvent(http.MethodPost, target, "owner-1", "tenant-1", body)
			ctx := middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementWrite)
			if test.origin != nil {
				ctx = test.origin(ctx)
			}
			event.Request = event.Request.WithContext(ctx)
			if test.mcp {
				setMCPTestHeaders(event.Request)
				// The owner's switch for changes by agents is on for this server.
				gate, err := NewAgentActionGate(store, store, nil)
				if err != nil {
					t.Fatal(err)
				}
				inventory := inventoryHandlers{app: &inventoryApplication{policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true})}, version: "test", agentActions: gate}
				if err := newInventoryMCPHandler(inventory, router.LeafHandler)(event); err != nil {
					t.Fatal(err)
				}
			} else {
				event.Request.SetPathValue("serverId", "server-1")
				if err := handlers.bindingRepairPair(event); err != nil {
					t.Fatal(err)
				}
			}

			minted, err := store.ListPairingTokensByOwner(t.Context(), "tenant-1", "owner-1")
			if err != nil {
				t.Fatal(err)
			}
			answer := recorder.Body.String()
			if test.wantToken {
				if recorder.Code != http.StatusCreated || !strings.Contains(answer, `"token":"kpt1.`) || !strings.Contains(answer, `"expires_at"`) || len(minted) != 1 {
					t.Fatalf("the person's own call must receive the token: status %d, %d minted", recorder.Code, len(minted))
				}
				return
			}
			if strings.Contains(answer, "kpt1.") || len(minted) != 0 {
				t.Fatalf("an agent call received or minted a token: %d minted", len(minted))
			}
			if recorder.Code != http.StatusOK || strings.Contains(answer, `"isError":true`) || !strings.Contains(answer, "Re-pair this server") ||
				!strings.Contains(answer, guardbinding.CodeBindingRepairRequired) {
				t.Fatalf("the agent answer names no route for the person: %d %s", recorder.Code, answer)
			}
		})
	}
}

// An agent is sent to the person's page only when that page would serve the
// person: a server whose stack is gone is refused to both alike.
func TestServerBindingRepairRefusesAnAgentAsItRefusesThePerson(t *testing.T) {
	for name, origin := range map[string]func(context.Context) context.Context{
		"person": func(ctx context.Context) context.Context { return ctx },
		"agent": func(ctx context.Context) context.Context {
			return middleware.WithVerifiedStepUp(ctx, middleware.StepUpClaims{PrincipalType: middleware.PrincipalTypeAgent, AgentID: "agent-1"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			if _, err := store.UpsertWorkerHeartbeat(t.Context(), controlplane.Worker{
				ID: "worker-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
				Capabilities: map[string]any{"guard_posture": map[string]any{"binding_pin": guardbinding.BindingPinAbsent}},
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
				ID: "server-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", WorkerID: "worker-1", StackID: "stack-gone",
			}); err != nil {
				t.Fatal(err)
			}
			handlers := serverRuntimeHandlers{
				store: store, workers: store, now: time.Now,
				bindingRepair: NewBindingRepairAuthority(TrustRouteStores{Stacks: store, Workers: store, Jobs: store}),
			}
			event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/servers/server-1/binding-repair", "owner-1", "tenant-1", nil)
			event.Request = event.Request.WithContext(origin(middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementWrite)))
			event.Request.SetPathValue("serverId", "server-1")
			if err := handlers.bindingRepairPair(event); err != nil {
				t.Fatal(err)
			}
			minted, err := store.ListPairingTokensByOwner(t.Context(), "tenant-1", "owner-1")
			if err != nil {
				t.Fatal(err)
			}
			if recorder.Code != http.StatusNotFound || strings.Contains(recorder.Body.String(), "guidance") || len(minted) != 0 {
				t.Fatalf("status %d, %d minted: %s", recorder.Code, len(minted), recorder.Body.String())
			}
		})
	}
}

// The Gateway's own envelope decides who called: only a request it signed for
// the person receives the token. An envelope that signs no principal type
// cannot tell a person from an agent, so it receives none.
func TestPairingTokenThroughTheGatewayEnvelopeGoesOnlyToThePerson(t *testing.T) {
	v9 := commonedgeauth.EdgeSignatureVersionV9
	for name, tc := range map[string]struct {
		caller    edgeCaller
		wantToken bool
	}{
		"person":                 {edgeCaller{version: v9, principal: middleware.PrincipalTypeUser}, true},
		"agent":                  {edgeCaller{version: v9, principal: middleware.PrincipalTypeAgent, agent: "agent-1"}, false},
		"on behalf of a person":  {edgeCaller{version: v9, principal: middleware.PrincipalTypeDelegatedUser, agent: "agent-1"}, false},
		"machine":                {edgeCaller{version: v9, principal: "machine"}, false},
		"no principal type (v2)": {edgeCaller{version: edgeSignatureV2}, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			router := httpx.NewRouter()
			router.BindFunc(middleware.EdgeIdentityMiddlewareWithConfig(middleware.EdgeIdentityConfig{Mode: config.ModeSaaS, EdgeAuthSecret: terminalEdgeSecret}))
			RegisterTrustRoutesWithStores(router, TrustRouteStores{Stacks: store, Workers: store, Jobs: store})
			request := httptest.NewRequest(http.MethodPost, "https://homelab.example/api/v1/trust/pairing-tokens", strings.NewReader(`{"name":"node"}`))
			request.Header.Set("Content-Type", "application/json")
			caller := tc.caller
			caller.subject, caller.tenant = "owner-1", "tenant-1"
			if caller.version == v9 {
				caller.authTime = time.Now()
			}
			signEdge(t, request, caller)
			recorder := httptest.NewRecorder()
			router.BuildMux().ServeHTTP(recorder, request)
			answer := recorder.Body.String()
			if recorder.Code != http.StatusCreated {
				t.Fatalf("status %d: %s", recorder.Code, answer)
			}
			if got := strings.Contains(answer, `"token":"kpt1.`); got != tc.wantToken {
				t.Fatalf("token in the answer = %v, want %v", got, tc.wantToken)
			}
			if !tc.wantToken && (strings.Contains(answer, "kpt1.") || !strings.Contains(answer, "/servers/connect")) {
				t.Fatalf("an answer without a token must name the person's route: %s", answer)
			}
		})
	}
}

// The install command carries a pairing token, so an agent gets the person's
// route instead and no token is minted, over MCP and over REST.
func TestInstallCommandIsAnsweredOnlyToThePerson(t *testing.T) {
	signed := func(principalType, agentID string) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			return middleware.WithVerifiedStepUp(ctx, middleware.StepUpClaims{PrincipalType: principalType, AgentID: agentID})
		}
	}
	for name, test := range map[string]struct {
		origin       func(context.Context) context.Context
		body         map[string]any
		mcp, command bool
		want         string
	}{
		"local session":           {command: true},
		"signed person":           {origin: signed(middleware.PrincipalTypeUser, ""), command: true},
		"signed person, connect":  {origin: signed(middleware.PrincipalTypeUser, ""), body: map[string]any{"mode": "connect"}, command: true},
		"signed agent":            {origin: signed(middleware.PrincipalTypeAgent, "agent-1"), want: "/servers/connect"},
		"on behalf of the person": {origin: signed(middleware.PrincipalTypeDelegatedUser, "agent-1"), want: "/servers/connect"},
		"agent, connect":          {origin: signed(middleware.PrincipalTypeAgent, "agent-1"), body: map[string]any{"mode": "connect"}, want: "/servers/connect"},
		"agent, own token":        {origin: signed(middleware.PrincipalTypeAgent, "agent-1"), body: map[string]any{"token": "kpt1.example"}, want: "/servers/connect"},
		"MCP":                     {mcp: true, want: "/servers/connect"},
		"MCP, reinstall":          {mcp: true, body: map[string]any{"mode": "reinstall-guard"}, want: "Reinstall the Guard"},
	} {
		t.Run(name, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			router := httpx.NewRouter()
			RegisterTunnelRoutes(router, tunnel.NewRegistryURLResolver(tunnel.Config{Mode: tunnel.NetworkModeCustom, CustomURL: "https://homelab.example"}, logger.Default()),
				TrustRouteStores{Stacks: store, Workers: store, Jobs: store})
			target, body := "/api/v1/tunnel/install-command", test.body
			if body == nil {
				body = map[string]any{}
			}
			if test.mcp {
				target, body = "/api/v1/mcp", map[string]any{
					"jsonrpc": "2.0", "id": 1, "method": "tools/call",
					"params": map[string]any{"name": "create_install_command", "arguments": body},
				}
			}
			event, recorder := registryRouteStoreTestEvent(http.MethodPost, target, "owner-1", "tenant-1", body)
			event.Request.Header.Set("Content-Type", "application/json")
			ctx := middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementWrite)
			if test.origin != nil {
				ctx = test.origin(ctx)
			}
			event.Request = event.Request.WithContext(ctx)
			if test.mcp {
				setMCPTestHeaders(event.Request)
				gate, err := NewAgentActionGate(store, store, nil)
				if err != nil {
					t.Fatal(err)
				}
				inventory := inventoryHandlers{app: &inventoryApplication{policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true})}, version: "test", agentActions: gate}
				if err := newInventoryMCPHandler(inventory, router.LeafHandler)(event); err != nil {
					t.Fatal(err)
				}
			} else {
				handler, _, found := router.LeafHandler(http.MethodPost, target)
				if !found {
					t.Fatal("the install command route is not registered")
				}
				if err := handler(event); err != nil {
					t.Fatal(err)
				}
			}
			minted, err := store.ListPairingTokensByOwner(t.Context(), "tenant-1", "owner-1")
			if err != nil {
				t.Fatal(err)
			}
			answer := recorder.Body.String()
			if recorder.Code != http.StatusOK || strings.Contains(answer, `"isError":true`) || !strings.Contains(answer, "https://homelab.example") {
				t.Fatalf("status %d: %s", recorder.Code, answer)
			}
			if test.command {
				if !strings.Contains(answer, "kpt1.") || strings.Contains(answer, `"guidance"`) || len(minted) != 1 {
					t.Fatalf("the person's own call must receive the command, %d minted", len(minted))
				}
				return
			}
			if strings.Contains(answer, "kpt1.") || strings.Contains(answer, `"linux"`) || len(minted) != 0 || !strings.Contains(answer, test.want) {
				t.Fatalf("an agent received a command or no route for the person, %d minted", len(minted))
			}
		})
	}
}

func TestCreateHostPairingMCPResultCarriesNoToken(t *testing.T) {
	store := controlplane.NewMemoryStore()
	router := httpx.NewRouter()
	RegisterTrustRoutesWithStores(router, TrustRouteStores{Stacks: store, Workers: store, Jobs: store})
	// No server has the owner's switch for changes by agents off.
	gate, err := NewAgentActionGate(store, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	handlers := inventoryHandlers{app: &inventoryApplication{policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true})}, version: "test", agentActions: gate}
	event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "owner-1", "tenant-1", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "create_host_pairing", "arguments": map[string]any{"name": "home-pc"}},
	})
	setMCPTestHeaders(event.Request)
	event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementWrite))
	if err := newInventoryMCPHandler(handlers, router.LeafHandler)(event); err != nil {
		t.Fatal(err)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "kpt1.") || strings.Contains(body, `"token"`) || strings.Contains(body, `\"token\"`) {
		t.Fatal("the MCP tool result carries the pairing token")
	}
	var response struct {
		Result struct {
			IsError           bool `json:"isError"`
			StructuredContent struct {
				ID        string    `json:"id"`
				ExpiresAt time.Time `json:"expires_at"`
				Guidance  string    `json:"guidance"`
			} `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	result := response.Result
	if recorder.Code != http.StatusOK || result.IsError || result.StructuredContent.ID == "" ||
		!result.StructuredContent.ExpiresAt.After(time.Now()) || !strings.Contains(result.StructuredContent.Guidance, "/servers/connect") {
		t.Fatalf("incomplete MCP pairing result: %d %s", recorder.Code, body)
	}
}

func TestInventoryFGAPolicyUnavailableUsesSameFailClosedRESTAndMCPApplication(t *testing.T) {
	checker := &fakeInventoryRelationshipChecker{err: errors.New("FGA backend unavailable")}
	h := inventoryHandlers{
		app: &inventoryApplication{
			read: controlplane.NewMemoryStore(), policy: NewInventoryFGAPolicy(checker), now: time.Now,
		},
		version: "test",
	}

	restEvent, restRecorder := registryRouteStoreTestEvent(http.MethodGet, "/api/v1/inventory/servers", "owner-1", "tenant-1", nil)
	restEvent.Request = restEvent.Request.WithContext(middleware.WithSignedEntitlements(restEvent.Request.Context(), InventoryEntitlementRead))
	if err := h.httpListServers(restEvent); err != nil {
		t.Fatalf("REST inventory request: %v", err)
	}
	if restRecorder.Code != http.StatusServiceUnavailable || !strings.Contains(restRecorder.Body.String(), `"reason_code":"inventory_policy_unavailable"`) {
		t.Fatalf("REST response = %d %s, want fail-closed 503", restRecorder.Code, restRecorder.Body.String())
	}

	mcpEvent, mcpRecorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/mcp", "owner-1", "tenant-1", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "list_servers", "arguments": map[string]any{}},
	})
	mcpEvent.Request = mcpEvent.Request.WithContext(middleware.WithSignedEntitlements(mcpEvent.Request.Context(), InventoryEntitlementRead))
	if err := h.handleMCP(mcpEvent); err != nil {
		t.Fatalf("MCP inventory request: %v", err)
	}
	if mcpRecorder.Code != http.StatusOK || !strings.Contains(mcpRecorder.Body.String(), `"isError":true`) ||
		!strings.Contains(mcpRecorder.Body.String(), `"status":503`) ||
		!strings.Contains(mcpRecorder.Body.String(), `"reason_code":"inventory_policy_unavailable"`) {
		t.Fatalf("MCP response = %d %s, want fail-closed tool error", mcpRecorder.Code, mcpRecorder.Body.String())
	}
}

// An owner operates their own server on the signed grant alone: nothing
// provisions a per-server FGA grant for the owner. Another subject, a missing
// entitlement and a household member still need the grant.
func TestInventoryOwnerOperatesOwnServerWithoutAServerGrant(t *testing.T) {
	store := controlplane.NewMemoryStore()
	if _, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
		ID: "server-1", TenantID: "tenant-1", StackID: "stack-1", OwnerSubjectID: "owner-1", WorkerID: "worker-1",
		Name: "Node", LifecycleState: "active", ConnectionState: "connected", HealthState: "healthy",
	}); err != nil {
		t.Fatal(err)
	}
	checker := &fakeInventoryRelationshipChecker{allowed: false}
	policy := NewInventoryFGAPolicy(checker)
	signed := middleware.WithSignedEntitlements(t.Context(), InventoryEntitlementOperate)

	if err := authorizeOwnerServerOperate(signed, policy, store, inventoryScope{tenantID: "tenant-1", ownerID: "owner-1"}, "server-1"); err != nil {
		t.Fatalf("the owner was denied without a server grant: %v", err)
	}
	if err := authorizeOwnerServerOperate(signed, policy, store, inventoryScope{tenantID: "tenant-1", ownerID: "owner-2"}, "server-1"); !isInventoryDenied(err) {
		t.Fatalf("another subject got %v", err)
	}
	if err := authorizeOwnerServerOperate(t.Context(), policy, store, inventoryScope{tenantID: "tenant-1", ownerID: "owner-1"}, "server-1"); !isInventoryDenied(err) {
		t.Fatalf("the owner without the signed entitlement got %v", err)
	}
	household := inventoryScope{tenantID: householdOwnerTenantID("owner-1"), ownerID: "member-1", householdOwnerID: "owner-1"}
	var denied *inventoryError
	if err := authorizeOwnerServerOperate(signed, policy, store, household, "server-1"); !errors.As(err, &denied) || denied.reasonCode != tenantguard.ReasonOwnerDecides {
		t.Fatalf("a household member without a grant got %v", err)
	}
}

func isInventoryDenied(err error) bool {
	var inventoryErr *inventoryError
	return errors.As(err, &inventoryErr) && inventoryErr.reasonCode == "inventory_access_denied"
}

// cloudServiceCallerFixture registers a test-only Ed25519 public key for
// caller "cloud" before serviceauth parses the environment once.
var cloudServiceCallerFixture = func() string {
	private, public, err := servicecall.GenerateSigningKey("cloud", "cloud-summary-fixture")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv(servicecall.EnvEd25519PublicKeys, public); err != nil {
		panic(err)
	}
	return private
}()

// The signed Cloud read projects owner intent independently of runtime inventory.
func TestRuntimeSummaryProjectsSavedPlanAfterFailedJob(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	intent := map[string]any{"wizard": map[string]any{"goals": []any{"photos", "media", "files", "documents"}, "last_run_id": "run-1", "use_case_settings": map[string]any{"photos": map[string]any{"machine-learning": false}}, "use_case_setup_answers": map[string]any{"photos": map[string]any{"library-volume": []any{"dedicated-disk"}, "extras": []any{"machine-learning", "public-sharing"}}, "media": map[string]any{"extras-2": []any{"music-server"}}}}}
	if _, err := store.CreateHomelab(ctx, controlplane.CreateHomelabRequest{ID: "home-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "Home", Intent: intent}); err != nil {
		t.Fatal(err)
	}
	spec := map[string]any{"apiVersion": "stackkit/v2alpha2", "kind": "StackSpec", "kit": map[string]any{"slug": "basement-kit"}, "workloads": map[string]any{"photos": map[string]any{"enabled": true, "alternative": "immich-lite", "params": map[string]any{"token": "never-return"}}, "media": map[string]any{"alternative": "jellyfin"}, "files": map[string]any{"alternative": "cloudreve"}, "documents": map[string]any{"enabled": false, "alternative": "paperless-ngx"}}}
	foreignSpec := map[string]any{"apiVersion": "stackkit/v2alpha2", "kind": "StackSpec", "kit": map[string]any{"slug": "basement-kit"}, "workloads": map[string]any{"documents": map[string]any{"alternative": "paperless-ngx"}}}
	for _, req := range []controlplane.CreateStackRequest{{ID: "owned", TenantID: "tenant-1", OwnerSubjectID: "owner-1", HomelabID: "home-1", Name: "owned", Config: map[string]any{"stack_spec_v2": spec}}, {ID: "legacy", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "legacy"}, {ID: "foreign", TenantID: "tenant-1", OwnerSubjectID: "other", HomelabID: "home-1", Name: "foreign", Config: map[string]any{"stack_spec_v2": foreignSpec}}} {
		if _, err := store.CreateStack(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.UpsertWizardRun(ctx, controlplane.WizardRun{ID: "run-1", RequestSHA256: "fixture", RunKind: "create", RequestedRunKind: "create", Status: "failed", TenantID: "tenant-1", OwnerSubjectID: "owner-1", HomelabID: "home-1", StackID: "owned", JobID: "job-1", Intent: map[string]any{"intent": map[string]any{"goals": []any{"photos", "media", "files", "documents"}}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertJob(ctx, controlplane.UpsertJobRequest{ID: "job-1", TenantID: "tenant-1", StackID: "owned", State: "failed", Step: "stackkit_rollout", Result: map[string]any{"reason_code": "provision_failed", "retryable": true, "user_guidance": map[string]any{"body": "host db.internal /var/log leak"}, "support_context": map[string]any{"failed_step": "other", "stackkit_reason_code": "acme_rate_limited", "target_id": "db.internal"}}}); err != nil {
		t.Fatal(err)
	}
	const secret = "runtime-summary-fixture-secret"
	t.Setenv(servicecall.EnvSecret, secret)
	t.Setenv(servicecall.EnvRequireEd25519, "")
	router := httpx.NewRouter()
	RegisterInventoryRoutes(router, InventoryRouteConfig{RuntimeSummaryContext: func(ctx context.Context, tenant, owner string) (context.Context, string, error) {
		return ctx, tenant, nil
	}, ReadStore: store, Homelabs: store, WizardRuns: store, Jobs: store, OwnerStackSpecs: store, Now: time.Now})
	mux := router.BuildMux()

	hsToken, err := servicecall.IssueToken(servicecall.Config{ServiceName: "cloud", Secret: secret, TokenTTL: time.Minute}, "homelab", &servicecall.OnBehalfOf{Sub: "owner-1", OrgID: "tenant-1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	hsReq := httptest.NewRequest(http.MethodGet, "/api/v1/internal/runtime/summary", nil)
	hsReq.Header.Set(servicecall.HeaderServiceAuth, hsToken)
	hsRec := httptest.NewRecorder()
	mux.ServeHTTP(hsRec, hsReq)
	if hsRec.Code != http.StatusUnauthorized {
		t.Fatalf("HS256 token status = %d, want 401: %s", hsRec.Code, hsRec.Body.String())
	}

	kid, signingKey, err := servicecall.ParseSigningKey(cloudServiceCallerFixture)
	if err != nil {
		t.Fatal(err)
	}
	token, err := servicecall.IssueToken(servicecall.Config{ServiceName: "cloud", SigningKey: signingKey, SigningKeyID: kid, TokenTTL: time.Minute}, "homelab", &servicecall.OnBehalfOf{Sub: "owner-1", OrgID: "tenant-1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/runtime/summary", nil)
	req.Header.Set(servicecall.HeaderServiceAuth, token)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var result struct {
		Configured []configuredUseCase `json:"configured_use_cases"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	items := map[string]configuredUseCase{}
	for _, item := range result.Configured {
		items[item.Goal] = item
	}
	for _, id := range []string{"photos", "media", "files", "documents"} {
		if items[id].Status != "failed" {
			t.Errorf("%s status = %q", id, items[id].Status)
		}
	}
	if items["photos"].Settings["library-volume"] != "dedicated-disk" || items["photos"].Settings["machine-learning"] != false || items["photos"].Settings["public-sharing"] != true || items["media"].Settings["music-server"] != true {
		t.Errorf("settings = %#v / %#v", items["photos"].Settings, items["media"].Settings)
	}
	for goal, want := range map[string]string{"photos": "immich-lite", "media": "jellyfin", "files": "cloudreve"} {
		apps := items[goal].PlannedApps
		if len(apps) != 1 || apps[0].ID != want {
			t.Errorf("%s apps = %#v", goal, apps)
		}
	}
	if f := items["photos"].Failure; f == nil || f.Code != "provision_failed" || f.DetailCode != "acme_rate_limited" || f.Step != "stackkit_rollout" || f.OperationID != "job-1" || !f.Retryable || f.OccurredAt == "" || strings.Contains(rec.Body.String(), "db.internal") {
		t.Errorf("failure = %#v in %s", f, rec.Body.String())
	}
	if len(items["documents"].PlannedApps) != 0 || strings.Contains(rec.Body.String(), "never-return") {
		t.Errorf("unexpected app or private params: %s", rec.Body.String())
	}
}

// The service card offers a container terminal only to the server's owner,
// for a running container StackKits manages there; the session route admits
// exactly those containers and nothing named by the caller alone.
func TestRuntimeSummaryServiceCardTerminalIsOwnerManagedRunningOnly(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	for _, stack := range []controlplane.CreateStackRequest{{ID: "stack-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "home"}, {ID: "stack-2", TenantID: "tenant-1", OwnerSubjectID: "other", Name: "other"}} {
		if _, err := store.CreateStack(ctx, stack); err != nil {
			t.Fatal(err)
		}
	}
	for _, server := range []controlplane.ServerRuntime{
		{ID: "server-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1", WorkerID: "agent-1", LeaseID: "lease-1", ConnectionState: "connected"},
		{ID: "server-local-no-relay", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1", WorkerID: "agent-local-off", ConnectionState: "connected"},
		{ID: "server-local-relay", TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: "stack-1", WorkerID: "agent-local-on", ConnectionState: "connected", Metadata: map[string]any{"guard_terminal_relay": true}},
		{ID: "server-2", TenantID: "tenant-1", OwnerSubjectID: "other", StackID: "stack-2", WorkerID: "agent-2", LeaseID: "lease-2", ConnectionState: "connected"},
	} {
		if _, err := store.UpsertServerRuntime(ctx, server); err != nil {
			t.Fatal(err)
		}
	}
	identity := func(name string) map[string]any {
		return map[string]any{"image": "ghcr.io/immich-app/immich-server:v2.4.0", "runtime_identity": map[string]any{"container_name": name}}
	}
	observed := time.Now().UTC()
	for _, service := range []controlplane.ServiceRuntime{
		{ID: "managed-running", TenantID: "tenant-1", StackID: "stack-1", ServerID: "server-1", ServiceKey: "immich", Name: "immich", ManagementState: "managed", DesiredState: "running", ObservedState: "running", ObservedAt: &observed, Metadata: identity("immich-server")},
		{ID: "managed-local-no-relay", TenantID: "tenant-1", StackID: "stack-1", ServerID: "server-local-no-relay", ServiceKey: "immich", Name: "immich", ManagementState: "managed", DesiredState: "running", ObservedState: "running", ObservedAt: &observed, Metadata: identity("immich-local-off")},
		{ID: "managed-local-relay", TenantID: "tenant-1", StackID: "stack-1", ServerID: "server-local-relay", ServiceKey: "immich", Name: "immich", ManagementState: "managed", DesiredState: "running", ObservedState: "running", ObservedAt: &observed, Metadata: identity("immich-local-on")},
		{ID: "managed-stopped", TenantID: "tenant-1", StackID: "stack-1", ServerID: "server-1", ServiceKey: "immich-ml", Name: "immich-ml", ManagementState: "managed", DesiredState: "stopped", ObservedState: "stopped", ObservedAt: &observed, Metadata: identity("immich-ml")},
		{ID: "observed-running", TenantID: "tenant-1", StackID: "stack-1", ServerID: "server-1", ServiceKey: "stray", Name: "stray", ManagementState: "observed", ObservedState: "running", ObservedAt: &observed, Metadata: identity("stray")},
		{ID: "foreign-running", TenantID: "tenant-1", StackID: "stack-2", ServerID: "server-2", ServiceKey: "immich", Name: "immich", ManagementState: "managed", DesiredState: "running", ObservedState: "running", ObservedAt: &observed, Metadata: identity("foreign-immich")},
	} {
		if _, err := store.UpsertServiceRuntime(ctx, service); err != nil {
			t.Fatal(err)
		}
	}
	router := httpx.NewRouter()
	// The terminal routes bind the server-level fact; without a flag service
	// the guard_terminal_relay flag reads off.
	facts := &ServerTerminalFacts{}
	facts.handlers.Store(&serverTerminalHandlers{})
	RegisterInventoryRoutes(router, InventoryRouteConfig{RuntimeSummaryContext: func(ctx context.Context, tenant, owner string) (context.Context, string, error) {
		return ctx, tenant, nil
	}, ReadStore: store, Now: time.Now, TerminalFacts: facts})
	kid, signingKey, err := servicecall.ParseSigningKey(cloudServiceCallerFixture)
	if err != nil {
		t.Fatal(err)
	}
	token, err := servicecall.IssueToken(servicecall.Config{ServiceName: "cloud", SigningKey: signingKey, SigningKeyID: kid, TokenTTL: time.Minute}, "homelab", &servicecall.OnBehalfOf{Sub: "owner-1", OrgID: "tenant-1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/runtime/summary", nil)
	req.Header.Set(servicecall.HeaderServiceAuth, token)
	rec := httptest.NewRecorder()
	router.BuildMux().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var result struct {
		Services struct {
			Services []struct {
				ID      string `json:"id"`
				Catalog *struct {
					ID    string `json:"id"`
					Embed string `json:"embed"`
				} `json:"catalog"`
				Terminal struct {
					Available bool   `json:"available"`
					Href      string `json:"href"`
					Reason    string `json:"reason"`
				} `json:"terminal"`
			} `json:"services"`
		} `json:"services"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, service := range result.Services.Services {
		seen[service.ID] = true
		if service.ID == "foreign-running" {
			t.Fatalf("another owner's service reached the summary: %s", rec.Body.String())
		}
		// A server without a lease offers no container terminal while the
		// guard_terminal_relay flag is off, whatever its Guard reports; each
		// refusal names its closed reason (design 9.2).
		wantAvailable := service.ID == "managed-running"
		if service.Terminal.Available != wantAvailable || (service.Terminal.Href != "") != wantAvailable {
			t.Errorf("%s terminal = %+v", service.ID, service.Terminal)
		}
		// Flag off: the card answers as before slice 4, without a reason.
		if service.Terminal.Reason != "" {
			t.Errorf("%s terminal reason with the flag off = %q", service.ID, service.Terminal.Reason)
		}
		if service.Catalog == nil || service.Catalog.Embed != "blocked" {
			t.Errorf("%s catalog = %+v", service.ID, service.Catalog)
		}
	}
	if !seen["managed-running"] || !seen["observed-running"] {
		t.Fatalf("services = %s", rec.Body.String())
	}
	if want := "/services?service=managed-running&terminal=1"; !strings.Contains(rec.Body.String(), strings.ReplaceAll(want, "&", "\\u0026")) {
		t.Errorf("terminal href missing %s: %s", want, rec.Body.String())
	}

	// Flag on: each card names its closed reason, the server's first. The
	// leased server's managed SSH does not resolve here (no target
	// resolver), so its terminal is not offered (F3 of the slice 4 review).
	facts.handlers.Store(&serverTerminalHandlers{features: &terminalFlag{on: true}})
	rec = httptest.NewRecorder()
	router.BuildMux().ServeHTTP(rec, req)
	result.Services.Services = nil
	if err = json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, service := range result.Services.Services {
		want := map[string]string{
			"managed-running": "managed_access_unavailable", "managed-stopped": "managed_access_unavailable", "observed-running": "managed_access_unavailable",
			"managed-local-no-relay": terminalReasonGuardNotConnected, "managed-local-relay": terminalReasonGuardNotConnected,
		}[service.ID]
		if service.Terminal.Available || service.Terminal.Href != "" || service.Terminal.Reason != want {
			t.Errorf("flag on %s terminal = %+v, want reason %q", service.ID, service.Terminal, want)
		}
	}

	// Flag off again over a server its owner left turned off (the flag was
	// withdrawn afterwards): every open refuses turned_off, so the card
	// offers no terminal either, still without a reason.
	switched, err := store.GetServerRuntime(ctx, "tenant-1", "server-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.ApplyServerEvent(ctx, controlplane.ServerEvent{
		TenantID: switched.TenantID, ServerID: switched.ID, ExpectedRevision: switched.Revision, Generation: switched.Generation,
		Authority: controlplane.ServerEventAuthorityControlPlane, Source: "test", SourceID: "test", ObservedAt: time.Now().UTC(),
		Runtime: controlplane.ServerRuntime{Metadata: map[string]any{terminalAccessMetadataKey: terminalAccessOff}},
	}); err != nil {
		t.Fatal(err)
	}
	facts.handlers.Store(&serverTerminalHandlers{})
	rec = httptest.NewRecorder()
	router.BuildMux().ServeHTTP(rec, req)
	result.Services.Services = nil
	if err = json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	for _, service := range result.Services.Services {
		if service.Terminal.Available || service.Terminal.Href != "" || service.Terminal.Reason != "" {
			t.Errorf("flag off, stored off: %s terminal = %+v", service.ID, service.Terminal)
		}
	}

	terminals := &serverTerminalHandlers{services: store}
	owned, err := store.GetServerRuntime(ctx, "tenant-1", "server-1")
	if err != nil {
		t.Fatal(err)
	}
	for container, want := range map[string]bool{
		"immich-server": true, "immich-ml": true, "stray": false, "foreign-immich": false,
		"immich-server; reboot": false, "": false,
	} {
		if got := terminals.managedContainer(ctx, *owned, "owner-1", container); got != want {
			t.Errorf("owner container %q admitted = %v, want %v", container, got, want)
		}
	}
	if terminals.managedContainer(ctx, *owned, "other", "immich-server") {
		t.Error("a non-owner opened a container terminal on the owner's server")
	}
}

type recordingServiceActionOrchestrator struct {
	enqueued []jobs.StackKitLifecycleRequest
}

func (o *recordingServiceActionOrchestrator) EnqueueStackKitLifecycle(_ context.Context, req jobs.StackKitLifecycleRequest) (string, error) {
	o.enqueued = append(o.enqueued, req)
	return req.DurableJobID, nil
}

func (o *recordingServiceActionOrchestrator) StackKitLifecycleJobQueued(string) bool { return false }

// One Idempotency-Key names one service action (platform-po08g7), and closing
// an application update stays inside the owner's own service
// (platform-bw2gnw).
func TestServiceActionKeyNamesOneOperationAndCloseStaysOwnerScoped(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	if _, err := store.UpsertServerRuntime(ctx, controlplane.ServerRuntime{ID: "server-a", TenantID: "tenant-1", OwnerSubjectID: "owner-1", WorkerID: "agent-a", StackID: "stack-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: "stack-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "stack"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertServiceRuntime(ctx, controlplane.ServiceRuntime{
		TenantID: "tenant-1", ID: "service-1", StackID: "stack-1", ServerID: "server-a", ServiceKey: "service",
		ManagementState: string(serviceregistry.ManagementManaged),
	}); err != nil {
		t.Fatal(err)
	}
	// A finished application update reserved its lifecycle job under the key.
	if _, err := store.UpsertJob(ctx, controlplane.UpsertJobRequest{
		ID: jobs.StackKitServiceActionJobID("tenant-1", "owner-1", "key-app-update"), TenantID: "tenant-1", StackID: "stack-1",
		Type: "stackkit_lifecycle", State: "completed", Result: map[string]any{
			"service_action_receipt":          map[string]any{"service_id": "service-1", "action": "application_update"},
			jobs.ApplicationUpdateResultField: map[string]any{"result": "updated", "operation_id": "release.vault.20261129T120000Z"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	orch := &recordingServiceActionOrchestrator{}
	h := &serviceRuntimeHandlers{store: store, stacks: store, servers: store, jobs: store, orch: orch, now: time.Now}
	act := func(ownerID, key string, body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/registry/services/service-1/actions", ownerID, "tenant-1", body)
		event.Request.SetPathValue("serviceId", "service-1")
		event.Request.Header.Set("Idempotency-Key", key)
		if err := h.action(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
			t.Fatal(err)
		}
		return recorder
	}
	// The same key cannot start the unversioned stack update afterwards.
	if reused := act("owner-1", "key-app-update", map[string]any{"action": "update", "expected_inventory_revision": 1}); reused.Code != http.StatusConflict ||
		!strings.Contains(reused.Body.String(), "Idempotency-Key was already used") {
		t.Fatalf("a key held by an application update job started a governed stack update: %d %s", reused.Code, reused.Body.String())
	}
	closeBody := map[string]any{"action": "rollback_update", "expected_inventory_revision": 1, "operation_id": "release.vault.20261129T120000Z"}
	// Another person of the tenant never reaches the owner's service.
	if other := act("owner-2", "key-close", closeBody); other.Code != http.StatusNotFound {
		t.Fatalf("another owner reached the rollback of the owner's application update: %d %s", other.Code, other.Body.String())
	}
	// The closing actions name exactly one release operation.
	for _, body := range []map[string]any{
		{"action": "accept_update", "expected_inventory_revision": 1},
		{"action": "rollback_update", "expected_inventory_revision": 1, "operation_id": "release.vault.20261129T120000Z", "version": "1.2.3", "digest": "sha256:" + strings.Repeat("a", 64)},
		{"action": "start", "expected_inventory_revision": 1, "operation_id": "release.vault.20261129T120000Z"},
	} {
		if bad := act("owner-1", "key-bad", body); bad.Code != http.StatusBadRequest {
			t.Fatalf("malformed closing action %v was not refused: %d %s", body, bad.Code, bad.Body.String())
		}
	}
	if invalid := act("owner-1", "key-invalid", map[string]any{"action": "accept_update", "expected_inventory_revision": 1, "operation_id": "release.vault.x"}); invalid.Code != http.StatusConflict ||
		!strings.Contains(invalid.Body.String(), reasonApplicationReleaseOperationInvalid) {
		t.Fatalf("an invalid release operation was not refused: %d %s", invalid.Code, invalid.Body.String())
	}
	// A key the update's job holds is a different request for the rollback.
	if reused := act("owner-1", "key-app-update", closeBody); reused.Code != http.StatusConflict {
		t.Fatalf("a rollback reused the application update's key: %d %s", reused.Code, reused.Body.String())
	}
	if len(orch.enqueued) != 0 {
		t.Fatalf("a refused request enqueued a job: %+v", orch.enqueued)
	}
}

// Guard knows the binding it observed. Only today's owner and verified Apply
// may join that evidence to an inventory read, never a delegated server view.
func TestInventoryBackupPhotoAuthority(t *testing.T) {
	now := time.Now().UTC()
	applied := now.Add(-60 * 24 * time.Hour)
	hash := func(c string) string { return "sha256:" + strings.Repeat(c, 64) }
	for _, tc := range []struct{ name, coverage, verdict, action string }{
		{"included", "included", "verified", "compare_changes"},
		{"excluded", "excluded", "excluded", "review_exclusions"},
		{"excluded_folder", "unknown", "unknown", "recheck_status"},
		{"stale", "unknown", "stale", "review_current_copy"},
		{"deleted", "unknown", "historical", "review_current_copy"},
		{"server_only", "included", "server_only", "review_drill_scope"},
		{"missing", "unknown", "unknown", "recheck_status"},
		{"sample", "included", "sample_verified", "compare_changes"},
		{"changed_version", "included", "historical", "review_current_copy"},
		{"changed_snapshot", "included", "historical", "review_current_copy"},
		{"replacement_destination", "unknown", "unknown", "recheck_status"},
		{"different_app", "unknown", "unknown", "recheck_status"},
		{"different_storage", "unknown", "unknown", "recheck_status"},
		{"wrong_scope", "unknown", "unknown", "recheck_status"},
		{"changed_plan", "unknown", "unknown", "recheck_status"},
		{"missing_integrity", "unknown", "unknown", "recheck_status"},
		{"failed_drill", "unknown", "unknown", "recheck_status"},
		{"revoked", "unknown", "unknown", "recheck_status"},
		{"reapplied", "unknown", "unknown", "recheck_status"},
		{"removed_workload", "unknown", "unknown", "recheck_status"},
		{"foreign_server", "unknown", "unknown", "recheck_status"},
		{"expired_observation", "unknown", "unknown", "recheck_status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, owner := "node", "owner"
			apply := runtimeBackupApplyFrom(serverAppliedStateResponse{
				Status: appliedStateCurrent, PlanHash: hash("1"), ApplyResultHash: hash("2"), VerifiedAt: &applied,
				Workloads: []controlplane.AppliedWorkload{{WorkloadRef: "photos", State: "applied"}},
			}, nil)
			snapshot := guardposture.PhotoSnapshot{SnapshotID: hash("3"), Anchor: hash("4"), ObjectVersion: hash("5"), CapturedAt: now.Add(-time.Hour), Available: true, CopySet: true}
			library := guardposture.PhotoLibrary{
				App: "photos", Library: "library", Component: "immich-server", Storage: hash("6"), Destination: hash("7"),
				ObservedAt: now, Snapshot: &snapshot, PlanHash: apply.PlanHash, ApplyHash: apply.ApplyHash,
			}
			drill := guardposture.PhotoDrill{
				App: library.App, Library: library.Library, Component: library.Component,
				Storage: library.Storage, Destination: library.Destination, Scope: "library", Result: "passed",
				VerifiedAt: now.Add(-time.Minute), ResultID: hash("8"), TreeDigest: hash("9"), SampleDigest: hash("a"), PhotoSnapshot: snapshot,
			}
			library.Drill = &drill
			r := guardposture.BackupRecord{Status: guardposture.ObservationObserved, Ready: true, ReportedAt: now, SnapshotState: "recorded", LastSnapshotAt: &snapshot.CapturedAt}
			switch tc.name {
			case "excluded":
				library.Excluded = true
				library.Drill = nil
				library.Snapshot = nil
			case "excluded_folder":
				library.ExcludedFolders = []string{"private/trips"}
				library.Drill = nil
			case "stale":
				snapshot.CapturedAt = now.Add(-40 * 24 * time.Hour)
				drill.PhotoSnapshot = snapshot
				drill.VerifiedAt = now.Add(-39 * 24 * time.Hour)
			case "deleted":
				snapshot.Available = false
				drill.Available = false
			case "server_only":
				library.Drill = nil
				r.RestoreState = "recorded"
				r.LastRestoreAt = &drill.VerifiedAt
			case "sample":
				drill.Scope = "sample"
				drill.TreeDigest = ""
			case "changed_version":
				snapshot.ObjectVersion = hash("b")
			case "changed_snapshot":
				snapshot.SnapshotID = hash("c")
			case "replacement_destination":
				library.Destination = hash("d")
			case "different_app":
				drill.App = "other"
			case "different_storage":
				drill.Storage = hash("f")
			case "wrong_scope":
				drill.Scope = "server"
			case "changed_plan":
				apply.PlanHash = hash("b")
			case "missing_integrity":
				drill.TreeDigest = ""
			case "failed_drill":
				drill.Result = "failed"
			case "revoked":
				owner = "former-reader"
			case "foreign_server":
				server = "different"
			case "reapplied":
				apply.ApplyHash = hash("a")
			case "removed_workload":
				apply.workloads = nil
			case "expired_observation":
				library.ObservedAt = now.Add(-2 * time.Hour)
			}
			if tc.name != "missing" {
				r.PhotoLibraries = []guardposture.PhotoLibrary{library}
			}
			status, err := json.Marshal(map[string]any{
				"schemaVersion": "stackkit.command-result/v1", "command": "stackkit backup status", "status": "success",
				"data": map[string]any{"ready": r.Ready, "history": map[string]any{
					"snapshot":       map[string]any{"state": r.SnapshotState, "recordedAt": r.LastSnapshotAt},
					"stagedRestore":  map[string]any{"state": r.RestoreState, "recordedAt": r.LastRestoreAt},
					"photoLibraries": r.PhotoLibraries,
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			report := guardposture.Report{SchemaVersion: guardposture.ReportSchema, SourceEpoch: "guard", Sequence: 1, ObservedAt: now,
				Backup: postureagent.BackupReport(guardexec.Observation{Stdout: status})}
			body, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			svc, err := guardposture.NewService(guardposture.ServiceConfig{Store: guardposture.NewMemoryStore(nil), Now: func() time.Time { return now }})
			if err != nil {
				t.Fatal(err)
			}
			defer svc.Close()
			id := guardposture.Identity{TenantID: "tenant", OwnerSubjectID: "owner", ServerID: "node", WorkerID: "worker"}
			if _, err := svc.Ingest(t.Context(), id, "", body); err != nil {
				t.Fatal(err)
			}
			views, err := svc.Views(t.Context(), id.TenantID)
			if err != nil {
				t.Fatal(err)
			}
			v := views[id.WorkerID]
			raw, err := json.Marshal(v)
			if err != nil || strings.Contains(string(raw), library.Storage) {
				t.Fatal("unscoped posture exposed library")
			}
			rows := apply.photos(v, owner, server)
			if len(rows) != 1 {
				t.Fatalf("expected one scoped result: %+v", rows)
			}
			got := rows[0]
			if got.Coverage != tc.coverage || got.Verdict != tc.verdict || got.NextAction != tc.action || got.Source == "" {
				t.Fatalf("wrong scope verdict: %+v", got)
			}
			if tc.name == "excluded_folder" {
				if got.PhotoLibrary == nil || len(got.Exclusions) != 1 || got.Exclusions[0].Folder != "private/trips" || got.Exclusions[0].Verdict != "excluded" {
					t.Fatal("lost explicit exclusion")
				}
				t.Log(got.Exclusions[0])
			} else if tc.verdict == "unknown" && got.PhotoLibrary != nil {
				t.Fatal("unavailable authority exposed library identifiers")
			}
			t.Log(got.Coverage, got.Verdict, got.Source, got.NextAction)
		})
	}
}

// The per-container terminal fact (design 9.5) lands on the service runtime
// row whose container name a terminal opens by, only while the measured
// container ID agrees; a malformed fact is dropped whole and no row gets
// evidence from it.
func TestInventoryTerminalEligibilityRowMatching(t *testing.T) {
	id := func(c string) string { return strings.Repeat(c, 64) }
	worker := controlplane.Worker{ID: "agent-1", TenantID: "tenant-1", StackID: "stack-1"}
	service := func(name, container, containerID string) workerInventoryService {
		return workerInventoryService{ServiceID: name, Name: name, Status: "running", ContainerID: containerID,
			PlatformType: "docker", RuntimeIdentity: map[string]string{"container_name": container}}
	}
	build := func(fact []guardbinding.TerminalEligibility) map[string]any {
		req := workerInventoryRequest{
			Services: []workerInventoryService{
				service("immich", "stackkit-media-main-immich-1", id("a")),
				service("wings", "/stackkit-game-main-wings-1", ""),
				service("replaced", "stackkit-files-main-app-1", id("c")),
				service("unmatched", "stackkit-other-main-app-1", id("d")),
			},
			TerminalEligibility: fact,
		}
		if err := req.normalize("agent-1"); err != nil {
			t.Fatal(err)
		}
		_, projected := buildInventoryRegistryProjection(worker, "server-1", req, 1, time.Now().UTC())
		out := map[string]any{}
		for _, p := range projected {
			if evidence, ok := p.Runtime.Metadata[serviceTerminalEligibilityKey]; ok {
				out[p.Runtime.ServiceKey] = evidence
			}
		}
		return out
	}
	fact := []guardbinding.TerminalEligibility{
		{ID: id("a"), Name: "stackkit-media-main-immich-1", Eligible: true},
		{ID: id("b"), Name: "stackkit-game-main-wings-1", Reason: guardbinding.TerminalReasonHostEquivalent},
		{ID: id("e"), Name: "stackkit-files-main-app-1", Eligible: true}, // another container under the row's name
	}
	got := build(fact)
	if len(got) != 2 {
		t.Fatalf("evidence on %d rows, want immich and wings: %v", len(got), got)
	}
	if e, _ := got["immich"].(map[string]any); e["eligible"] != true || e["reason"] != nil {
		t.Errorf("immich evidence %v", got["immich"])
	}
	if e, _ := got["wings"].(map[string]any); e["eligible"] != false || e["reason"] != guardbinding.TerminalReasonHostEquivalent {
		t.Errorf("wings evidence %v", got["wings"])
	}
	malformed := append(fact, guardbinding.TerminalEligibility{ID: "short", Name: "x", Eligible: true})
	if got := build(malformed); len(got) != 0 {
		t.Errorf("a malformed fact left evidence: %v", got)
	}
	if got := build(nil); len(got) != 0 {
		t.Errorf("no fact left evidence: %v", got)
	}
}

type journalDispatcher struct {
	HostOperationsDispatcher
	calls int
	unit  string
	limit int32
	since int32
	agent jobs.HostOperationTarget
	err   error
}

func (d *journalDispatcher) ReadUnitJournal(_ context.Context, target jobs.HostOperationTarget, unit string, limit, since int32) (stackkitcommand.HostOperationData, error) {
	d.calls, d.agent, d.unit, d.limit, d.since = d.calls+1, target, unit, limit, since
	return stackkitcommand.HostOperationData{Truncated: true, Journal: &stackkitcommand.HostUnitJournal{
		Unit: unit, LoadState: "loaded", ActiveState: "failed", SinceMinutes: 60, Entries: []stackkitcommand.HostJournalEntry{{Message: "DB_PASSWORD=hunter2"}},
	}}, d.err
}

type journalEntitlement struct {
	EntitlementGate
	granted bool
}

func (g journalEntitlement) SignedGrant(context.Context, string) bool { return g.granted }

// The unit journal is a host read: the owner's own server, the signed
// maintenance entitlement and a current Guard that advertises exactly this
// read, then a closed set of bounds.
func TestServerUnitJournalAdmissionAndBounds(t *testing.T) {
	ctx, now := t.Context(), time.Now().UTC()
	store := controlplane.NewMemoryStore()
	if _, err := store.UpsertServerRuntime(ctx, controlplane.ServerRuntime{ID: "server-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
		WorkerID: "agent-1", LifecycleState: "active", ConnectionState: "connected", LastHeartbeatAt: &now}); err != nil {
		t.Fatal(err)
	}
	heartbeat := func(capabilities ...string) {
		t.Helper()
		if _, err := store.UpsertWorkerHeartbeat(ctx, controlplane.Worker{ID: "agent-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Status: "active",
			Capabilities: map[string]any{"stackkit_capabilities": append([]string{"stackkit"}, capabilities...)}}); err != nil {
			t.Fatal(err)
		}
	}
	dispatcher := &journalDispatcher{}
	read := func(owner, query string, granted bool) (int, string) {
		t.Helper()
		h := serverRuntimeHandlers{store: store, now: time.Now, hostOps: newServerHostOperationsHandlers(&ServerHostOperationsRouteConfig{
			Dispatcher: dispatcher, Workers: store, Entitlements: journalEntitlement{granted: granted}})}
		event, recorder := registryRouteStoreTestEvent(http.MethodGet, "/api/v1/servers/server-1/host/unit-journal?"+query, owner, "tenant-1", nil)
		event.Request.SetPathValue("serverId", "server-1")
		err := h.hostUnitJournal(event)
		var refusal *httpx.APIError
		if errors.As(err, &refusal) {
			return refusal.Status, refusal.Message
		}
		if err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
			t.Fatal(err)
		}
		return recorder.Code, recorder.Body.String()
	}

	heartbeat(stackkitcommand.HostInspectCapability, stackkitcommand.HostOperateCapability)
	if code, body := read("owner-1", "unit=nginx.service", true); code != http.StatusConflict || !strings.Contains(body, hostOpsReasonCapabilityMissing) {
		t.Errorf("a Guard without the read: %d %s", code, body)
	}
	heartbeat(stackkitcommand.HostUnitJournalCapability)
	if code, _ := read("owner-2", "unit=nginx.service", true); code != http.StatusNotFound {
		t.Errorf("another person's server: %d", code)
	}
	if code, _ := read("owner-1", "unit=nginx.service", false); code != http.StatusForbidden {
		t.Errorf("without the entitlement: %d", code)
	}
	for _, query := range []string{"", "unit=nginx", "unit=-f.service", "unit=*.service", "unit=nginx.service&limit=201", "unit=nginx.service&limit=0",
		"unit=nginx.service&since_minutes=10081", "unit=nginx.service&since_minutes=1h"} {
		if code, _ := read("owner-1", query, true); code != http.StatusBadRequest {
			t.Errorf("%q: %d", query, code)
		}
	}
	if dispatcher.calls != 0 {
		t.Fatalf("a refused read reached the Guard %d times", dispatcher.calls)
	}
	code, body := read("owner-1", "unit=docker.service&limit=20&since_minutes=60", true)
	if code != http.StatusOK || strings.Contains(body, "hunter2") || !strings.Contains(body, `"active_state":"failed"`) || !strings.Contains(body, `"truncated":true`) {
		t.Fatalf("read: %d %s", code, body)
	}
	if dispatcher.unit != "docker.service" || dispatcher.limit != 20 || dispatcher.since != 60 || dispatcher.agent.AgentID != "agent-1" || dispatcher.agent.TenantID != "tenant-1" {
		t.Errorf("dispatched %+v", dispatcher)
	}
	dispatcher.err = &jobs.HostOperationRefusal{Code: "unit_not_found", Message: "unit x.service is not-found"}
	if code, body := read("owner-1", "unit=x.service", true); code != http.StatusConflict || !strings.Contains(body, `"reason_code":"unit_not_found"`) {
		t.Errorf("Guard refusal: %d %s", code, body)
	}
}

// undoHost is one server's host behind the governed card path: the card store,
// the launcher that runs an admitted card through the real StackKitDispatcher,
// the Guard that answers its command, and the two Guard reads.
type undoHost struct {
	actions.Authority
	HostOperationsDispatcher
	mu       sync.Mutex
	cards    map[string]*actions.GovernedCard
	states   map[string]string
	reads    int
	sent     []string
	readErr  error
	dispatch *rilactionexecution.StackKitDispatcher
}

const undoHostContractHash = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// newUndoHost pins a stand-in release whose executable declares the host
// primitives, as the real one does, and builds the dispatcher on it.
func newUndoHost(t *testing.T, states map[string]string) *undoHost {
	t.Helper()
	root := t.TempDir()
	binary := `stackkit.binary-capabilities/v1:{"capabilities":["stackkit.ril-primitive-hash.v2"]}:end-stackkit.binary-capabilities`
	for _, object := range []string{"unit", "container"} {
		for _, verb := range []string{"start", "stop", "restart"} {
			binary += "\nstackkit.ril-primitive-contract/v2:" + verb + "-host-" + object + ":" + undoHostContractHash + ":end-stackkit.ril-primitive-contract"
		}
	}
	pin, err := json.Marshal(map[string]any{
		"schemaVersion": stackkitrelease.PinSchemaVersion, "kit": "basement-kit", "version": "v0.65.4",
		"platform":      map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH},
		"archiveSha256": strings.Repeat("a", 64), "indexSha256": strings.Repeat("b", 64),
		"binarySha256": fmt.Sprintf("%x", sha256.Sum256([]byte(binary))), "binaryPath": filepath.Join(root, "stackkit"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{"stackkit": []byte(binary), "stackkits-release-pin.json": pin} {
		if err := os.WriteFile(filepath.Join(root, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOMELAB_STACKKIT_RELEASE_PIN", filepath.Join(root, "stackkits-release-pin.json"))
	t.Setenv("HOMELAB_STACKKIT_RELEASE_CACHE", root)
	t.Setenv("HOMELAB_STACKKIT_RELEASE_BUNDLE", "")
	t.Setenv("HOMELAB_STACKKIT_TARGET_METADATA_DIR", "")
	t.Setenv("HOMELAB_RIL_QUEUE_ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	host := &undoHost{cards: map[string]*actions.GovernedCard{}, states: states}
	host.dispatch, err = rilactionexecution.NewStackKitDispatcher(rilactionexecution.StackKitDispatcherConfig{
		Sender: host, Authority: undoHostAuthority{}, ProofGateway: undoHostAuthority{}, Lifecycle: host, StackKitsTargets: undoHostAuthority{}})
	if err != nil {
		t.Fatal(err)
	}
	return host
}

// undoHostAuthority admits every dispatch: authority is not what this proves.
type undoHostAuthority struct {
	rilactionexecution.DispatchAuthority
	controlplane.WorkerStackKitsTargetRecorder
}

func (undoHostAuthority) OwnerFor(context.Context, rilaction.Request, string) (string, error) {
	return "owner-1", nil
}

func (undoHostAuthority) IssuedLease(context.Context, rilaction.Request, string) (guardreach.RILAuthorityResult, error) {
	return guardreach.RILAuthorityResult{Allowed: true, Lease: "lease", Receipt: json.RawMessage(`{}`), Effect: json.RawMessage(`{}`)}, nil
}

func (undoHostAuthority) RILAuthority(_ context.Context, _, _, _, _, _, executionID, fence string) (guardreach.RILAuthorityResult, error) {
	return guardreach.RILAuthorityResult{Allowed: true, Claim: "claim", ExecutionID: executionID, Fence: fence, LeaseID: "lease-1"}, nil
}

func (undoHostAuthority) WithWorker(ctx context.Context, request rilaction.Request, _ string, _ *agentpb.RILExecutionProof, send func(context.Context, string) error) error {
	return send(ctx, request.Target.RuntimeInstanceRef)
}

func (u *undoHost) RILLifecycleEffects() jobs.RILLifecycleEffects { return jobs.RILLifecycleEffects{} }

// SendStackKitCommandForTenant is the Guard: it runs the one typed command and
// answers with its receipt. The caller holds the lock.
func (u *undoHost) SendStackKitCommandForTenant(_ context.Context, _, _ string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	unit := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION
	after, kind := "running", "container"
	switch {
	case unit && command.HostAction == "stop":
		after, kind = "inactive", "unit"
	case unit:
		after, kind = "active", "unit"
	case command.HostAction == "stop":
		after = "exited"
	}
	receipt := &stackkitcommand.HostActionReceipt{Target: command.HostTarget, Action: command.HostAction, StateBefore: u.states[command.HostTarget], StateAfter: after}
	u.states[command.HostTarget] = after
	u.sent = append(u.sent, command.HostAction+"-host-"+kind+" "+command.HostTarget)
	raw, err := json.Marshal(map[string]any{"schemaVersion": stackkitcommand.CommandResultVersion, "command": stackkitcommand.ResultCommandName(command.Operation), "status": "success",
		"data": stackkitcommand.HostOperationData{SchemaVersion: stackkitcommand.HostOperationsSchema, Receipt: receipt}})
	return &agentpb.StackKitResult{CommandId: command.CommandId, CommandResultSchemaVersion: stackkitcommand.CommandResultVersion, EventsSchemaVersion: stackkitcommand.RolloutEventVersion, Success: true, Release: command.Release, CommandResultJson: raw}, err
}

func (u *undoHost) SendStackKitCommand(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	return nil, errors.New("only tenant-scoped commands reach a Guard")
}

func (u *undoHost) Get(_ context.Context, tenantID, ownerID, cardID string) (*actions.GovernedCard, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	card := u.cards[cardID]
	if card == nil || card.TenantID != tenantID || card.OwnerSubjectID != ownerID {
		return nil, actions.ErrCardNotFound
	}
	copied := *card
	return &copied, nil
}

func (u *undoHost) List(context.Context, string, string) ([]actions.GovernedCard, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var out []actions.GovernedCard
	for _, card := range u.cards {
		out = append(out, *card)
	}
	return out, nil
}

func (u *undoHost) Create(ctx context.Context, input actions.CreateGovernedCard) (*actions.GovernedCard, error) {
	u.mu.Lock()
	// The store derives the target from the server's current worker.
	input.Template.Target = rilaction.TargetBinding{Scope: input.Template.Target.Scope, SiteRef: input.ServerID, NodeRef: "main", RuntimeInstanceRef: "agent-1", ExecutionChannelRef: "agent-1"}
	input.Template.Primitive.ContractHash = undoHostContractHash
	u.cards[input.ID] = &actions.GovernedCard{ID: input.ID, TenantID: input.TenantID, OwnerSubjectID: input.OwnerSubjectID, ServerID: input.ServerID,
		Title: input.Title, Status: "awaiting_approval", Template: input.Template, CreatedAt: time.Now().UTC()}
	u.mu.Unlock()
	return u.Get(ctx, input.TenantID, input.OwnerSubjectID, input.ID)
}

func (u *undoHost) Admit(ctx context.Context, input actions.BeginExecution) (*actions.GovernedCard, bool, error) {
	u.mu.Lock()
	u.cards[input.CardID].Status = "executing"
	u.mu.Unlock()
	card, err := u.Get(ctx, input.TenantID, input.OwnerSubjectID, input.CardID)
	return card, true, err
}

func (u *undoHost) Execute(ctx context.Context, input actions.BeginExecution) (*actions.GovernedCard, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	card := u.cards[input.CardID]
	profile, _ := primitives.For(card.Template.Primitive)
	from := time.Now().UTC().Add(-time.Second)
	issued, until, digest := from.Format(time.RFC3339Nano), from.Add(4*time.Minute).Format(time.RFC3339Nano), "sha256:"+strings.Repeat("d", 64)
	evidence, err := u.dispatch.Execute(ctx, rilaction.Request{APIVersion: rilaction.APIVersionV1Alpha1, ActionCardID: card.ID, ExecutionID: input.ExecutionID, TraceID: input.TraceID,
		TenantID: card.TenantID, StackID: card.Template.StackID, Primitive: card.Template.Primitive, ResolvedPlanHash: card.Template.ResolvedPlanHash,
		Approval: rilaction.ApprovalBinding{ReceiptRef: "approval:1", ReceiptHash: digest, Decision: "approved", Class: rilaction.ApprovalClassAgentEquipment, ApprovedAt: issued, ValidUntil: until},
		Grant:    rilaction.GrantBinding{BindingRef: "grant:1", BindingHash: digest, Audience: "stackkits", Scopes: []string{profile.GrantScope}, GrantedAt: issued, ValidUntil: until},
		Target:   card.Template.Target, Inputs: card.Template.Inputs, EvidenceSinkRef: card.Template.EvidenceSinkRef, IssuedAt: issued, ValidUntil: until,
		Nonce: "nonce-0123456789abcdef", IdempotencyKey: input.IdempotencyKey}, digest)
	ended := time.Now().UTC()
	card.Status, card.Evidence, card.CompletedAt = "completed", &evidence, &ended
	if err != nil {
		card.Status, card.ErrorCode = "failed", err.Error()
	}
	return card, err
}

func (u *undoHost) AppliedPlanHash(context.Context, *controlplane.Stack, string) (string, error) {
	return "sha256:" + strings.Repeat("a", 64), nil
}

func (u *undoHost) PrepareStackKitLifecycleCommand(context.Context, jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, error) {
	return jobs.StackKitLifecycleRequest{}, errors.New("no host action prepares a lifecycle command")
}

func (u *undoHost) ReadUnitJournal(_ context.Context, _ jobs.HostOperationTarget, unit string, _, _ int32) (stackkitcommand.HostOperationData, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reads++
	if u.readErr != nil {
		return stackkitcommand.HostOperationData{}, u.readErr
	}
	return stackkitcommand.HostOperationData{Journal: &stackkitcommand.HostUnitJournal{Unit: unit, ActiveState: u.states[unit]}}, nil
}

func (u *undoHost) ListContainers(context.Context, jobs.HostOperationTarget, int32) (stackkitcommand.HostOperationData, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.reads++
	return stackkitcommand.HostOperationData{Containers: []stackkitcommand.HostContainer{{ID: strings.Repeat("c", 64), Name: "plex", State: u.states["plex"]}}}, nil
}

// A completed start or stop names the state before and after on its card and
// is undone once, by the inverse action as a card of its own. Everything that
// is not that exact change any more is refused by name and sends nothing.
func TestHostActionUndo(t *testing.T) {
	ctx, now := t.Context(), time.Now().UTC()
	store := controlplane.NewMemoryStore()
	stack, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: "stack-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "home"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"server-1", "server-2"} {
		if _, err := store.UpsertServerRuntime(ctx, controlplane.ServerRuntime{ID: id, TenantID: "tenant-1", OwnerSubjectID: "owner-1", StackID: stack.ID,
			WorkerID: "agent-1", LifecycleState: "active", ConnectionState: "connected", LastHeartbeatAt: &now}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat := func(capabilities ...string) {
		t.Helper()
		if _, err := store.UpsertWorkerHeartbeat(ctx, controlplane.Worker{ID: "agent-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Status: "active",
			Capabilities: map[string]any{"stackkit_capabilities": append([]string{"stackkit", stackkitcommand.HostOperateCapability}, capabilities...)}}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat(stackkitcommand.HostInspectCapability, stackkitcommand.HostUnitJournalCapability)
	host := newUndoHost(t, map[string]string{"nginx.service": "active", "cron.service": "active", "plex": "exited"})
	cards := &ServiceActionCards{Authority: host, Launcher: host, Lifecycle: host, Background: func(ctx context.Context) context.Context { return ctx }}
	h := serverRuntimeHandlers{store: store, now: time.Now, policy: NewInventoryFGAPolicy(&fakeInventoryRelationshipChecker{allowed: true}),
		hostOps: newServerHostOperationsHandlers(&ServerHostOperationsRouteConfig{Dispatcher: host, Workers: store, Entitlements: journalEntitlement{granted: true}, ActionCards: cards, Stacks: store})}
	keys := 0
	post := func(handler httpx.HandlerFunc, owner, server, key string, body map[string]any) (int, map[string]any) {
		t.Helper()
		event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/", owner, "tenant-1", body)
		event.Request = event.Request.WithContext(middleware.WithSignedEntitlements(event.Request.Context(), InventoryEntitlementOperate))
		event.Request.SetPathValue("serverId", server)
		if key == "" {
			keys++
			key = fmt.Sprint("key-", keys)
		}
		event.Request.Header.Set("Idempotency-Key", key)
		if err := handler(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
			t.Fatal(err)
		}
		var answer struct {
			Data  map[string]any `json:"data"`
			Error struct {
				Message string         `json:"message"`
				Details map[string]any `json:"details"`
			} `json:"error"`
		}
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatalf("%d %s", recorder.Code, recorder.Body)
		}
		if answer.Data == nil {
			answer.Data = map[string]any{"message": answer.Error.Message}
			for key, value := range answer.Error.Details {
				answer.Data[key] = value
			}
		}
		return recorder.Code, answer.Data
	}
	// completed waits for the background run and reads the card as REST, the
	// CLI and get_action_card do.
	completed := func(code int, answer map[string]any) (string, string) {
		t.Helper()
		id, _ := answer["action_card_id"].(string)
		if code != http.StatusAccepted || id == "" {
			t.Fatalf("not admitted: %d %v", code, answer)
		}
		for range 500 {
			if card, err := host.Get(ctx, "tenant-1", "owner-1", id); err == nil && card.Status == "completed" {
				break
			} else if err == nil && card.Status == "failed" {
				t.Fatalf("the action failed: %s", card.ErrorCode)
			}
			time.Sleep(2 * time.Millisecond)
		}
		event, recorder := registryRouteStoreTestEvent(http.MethodGet, "/v1/ril/action-cards/"+id, "owner-1", "tenant-1", nil)
		event.Request.SetPathValue("cardId", id)
		if err := (governedActionHandler{config: GovernedActionRouteConfig{Authority: host, Servers: store}}).get(event); err != nil {
			t.Fatal(err)
		}
		return id, recorder.Body.String()
	}
	act := func(object, verb string) (string, string) {
		t.Helper()
		if strings.HasSuffix(object, ".service") {
			return completed(post(h.hostSystemdAction, "owner-1", "server-1", "", map[string]any{"unit": object, "action": verb}))
		}
		return completed(post(h.hostContainerAction, "owner-1", "server-1", "", map[string]any{"container": object, "action": verb}))
	}
	undo := func(card string) (int, map[string]any) {
		t.Helper()
		return post(h.hostActionUndo, "owner-1", "server-1", "", map[string]any{"card_id": card})
	}
	refused := func(name, reason, card string) {
		t.Helper()
		before := len(host.sent)
		if code, answer := undo(card); code != http.StatusConflict || answer["reason_code"] != reason || len(host.sent) != before {
			t.Errorf("%s: %d %v, sent %v", name, code, answer, host.sent[before:])
		}
	}

	stopped, body := act("nginx.service", "stop")
	if !strings.Contains(body, `"state-before-active"`) || !strings.Contains(body, `"state-after-inactive"`) || strings.Contains(body, "undo_of") {
		t.Errorf("card of the stop: %s", body)
	}
	for name, call := range map[string][2]string{"another owner": {"owner-2", "server-1"}, "another server": {"owner-1", "server-2"}, "unknown card": {"owner-1", "server-1"}} {
		card := stopped
		if name == "unknown card" {
			card = "card-unknown"
		}
		if code, _ := post(h.hostActionUndo, call[0], call[1], "", map[string]any{"card_id": card}); code != http.StatusNotFound {
			t.Errorf("%s: %d", name, code)
		}
	}
	host.cards["card-foreign"] = &actions.GovernedCard{ID: "card-foreign", TenantID: "tenant-1", OwnerSubjectID: "owner-2", ServerID: "server-1", Status: "completed"}
	if code, _ := undo("card-foreign"); code != http.StatusNotFound {
		t.Errorf("card of another owner: %d", code)
	}

	// Undo of a stop starts the unit again, and a retry reads the same undo.
	arguments := map[string]any{"card_id": stopped}
	undone, body := completed(post(h.hostActionUndo, "owner-1", "server-1", "undo-1", arguments))
	if !strings.Contains(body, `"undo_of":"`+stopped+`"`) || !strings.Contains(body, `"start-host-unit"`) || !strings.Contains(body, `"state-after-active"`) || undone == stopped {
		t.Errorf("card of the undo: %s", body)
	}
	if code, answer := post(h.hostActionUndo, "owner-1", "server-1", "undo-1", arguments); code != http.StatusAccepted || answer["action_card_id"] != undone || answer["undo_of"] != stopped || len(host.sent) != 2 {
		t.Errorf("retry: %d %v, sent %v", code, answer, host.sent)
	}
	refused("undone twice", hostUndoReasonAlreadyUndone, stopped)
	if completed(undo(undone)); host.states["nginx.service"] != "inactive" {
		t.Errorf("undo of the undo left %s", host.states["nginx.service"])
	}
	refused("an undo that was undone", hostUndoReasonAlreadyUndone, undone)

	started, body := act("plex", "start")
	if !strings.Contains(body, `"state-before-exited"`) || !strings.Contains(body, `"state-after-running"`) {
		t.Errorf("card of the start: %s", body)
	}
	host.states["plex"] = "paused"
	refused("changed since", hostUndoReasonStateChanged, started)
	host.states["plex"] = "running"
	if completed(undo(started)); host.sent[len(host.sent)-1] != "stop-host-container plex" {
		t.Errorf("undo of a start sent %v", host.sent)
	}

	nothing := func(name, reason, state, card string) {
		t.Helper()
		before := len(host.sent)
		if code, answer := undo(card); code != http.StatusOK || answer["status"] != "nothing_to_undo" || answer["reason_code"] != reason || answer["current_state"] != state || len(host.sent) != before {
			t.Errorf("%s: %d %v", name, code, answer)
		}
	}
	restarted, _ := act("nginx.service", "restart")
	nothing("restart", hostUndoReasonRestart, "active", restarted)
	idle, _ := act("nginx.service", "start")
	nothing("start of a running unit", hostUndoReasonNoChange, "active", idle)

	// A template instance and an escaped name run and undo like any other unit.
	// An earlier Guard cannot read their reference: that is said by name, before
	// a card or a command exists.
	host.states["app@1.service"], host.states[`mnt-data\x2dhome.service`] = "active", "active"
	sent, known := len(host.sent), len(host.cards)
	if code, answer := post(h.hostSystemdAction, "owner-1", "server-1", "", map[string]any{"unit": "app@1.service", "action": "stop"}); code != http.StatusConflict ||
		answer["reason_code"] != hostOpsReasonCapabilityMissing || answer["capability"] != stackkitcommand.HostUnitNamesCapability ||
		!strings.Contains(fmt.Sprint(answer["message"]), "Update the Guard") || len(host.sent) != sent || len(host.cards) != known {
		t.Errorf("an earlier Guard: %d %v, sent %v", code, answer, host.sent[sent:])
	}
	heartbeat(stackkitcommand.HostInspectCapability, stackkitcommand.HostUnitJournalCapability, stackkitcommand.HostUnitNamesCapability)
	for _, unit := range []string{"app@1.service", `mnt-data\x2dhome.service`} {
		stop, _ := act(unit, "stop")
		if host.states[unit] != "inactive" || strings.ContainsAny(strings.TrimPrefix(host.cards[stop].Template.Inputs[0].OpaqueRef, primitives.HostUnitPrefix), `@:\`) {
			t.Errorf("stop of %s left %s under %v", unit, host.states[unit], host.cards[stop].Template.Inputs)
		}
		if completed(undo(stop)); host.states[unit] != "active" || host.sent[len(host.sent)-1] != "start-host-unit "+unit {
			t.Errorf("undo of the stop of %s sent %v", unit, host.sent)
		}
		refused("an instance undone twice", hostUndoReasonAlreadyUndone, stop)
	}
	sent = len(host.sent)
	for _, unit := range []string{"sshd@1.service", "docker@x.service", "getty@tty1.service", "wg-quick@wg0.service", `docker\x2dx.service`} {
		if code, answer := post(h.hostSystemdAction, "owner-1", "server-1", "", map[string]any{"unit": unit, "action": "stop"}); code < 400 || len(host.sent) != sent {
			t.Errorf("protected %s: %d %v", unit, code, answer)
		}
	}

	// Stopped, started and stopped again on purpose: the state is the one the
	// first stop left, but that stop is not the last word any more.
	first, _ := act("cron.service", "stop")
	act("cron.service", "start")
	second, _ := act("cron.service", "stop")
	refused("a newer action", hostUndoReasonStateChanged, first)
	if completed(undo(second)); host.states["cron.service"] != "active" {
		t.Errorf("undo of the newest stop left %s", host.states["cron.service"])
	}
	// The newer action can name the same container by its id.
	host.states["plex"] = "exited"
	first, _ = act("plex", "start")
	id := strings.Repeat("c", 12)
	host.states[id] = "running"
	act(id, "stop")
	act(id, "start")
	refused("a newer action by container id", hostUndoReasonStateChanged, first)

	last, _ := act("nginx.service", "stop")
	host.cards["card-undo"] = &actions.GovernedCard{ID: "card-undo", TenantID: "tenant-1", OwnerSubjectID: "owner-1", ServerID: "server-1", Status: "executing", Template: actions.ActionTemplate{UndoOf: last}}
	refused("an undo is running", hostUndoReasonRunning, last)
	delete(host.cards, "card-undo")
	host.cards["card-service"] = &actions.GovernedCard{ID: "card-service", TenantID: "tenant-1", OwnerSubjectID: "owner-1", ServerID: "server-1", Status: "completed",
		Template: actions.ActionTemplate{Primitive: rilaction.PrimitiveBinding{ID: "stop-service", OperationClass: "runtime-service-stop"}}}
	refused("a managed service action", hostUndoReasonNotHostAction, "card-service")
	codes := host.cards[last].Evidence.SummaryCodes
	host.cards[last].Evidence.SummaryCodes = []string{"host-unit-stop-succeeded", "state-after-inactive", "state-before-unknown"}
	refused("a state neither verb restores", hostUndoReasonNotRestorable, last)
	host.cards[last].Evidence.SummaryCodes = codes
	host.cards[last].Template.Target.RuntimeInstanceRef = "agent-0"
	refused("another machine", hostUndoReasonServerReplaced, last)
	host.cards[last].Template.Target.RuntimeInstanceRef = "agent-1"
	host.readErr = context.DeadlineExceeded
	sent = len(host.sent)
	if code, answer := undo(last); code != http.StatusServiceUnavailable || answer["reason_code"] != hostOpsReasonNotConnected || !strings.Contains(fmt.Sprint(answer["message"]), "nothing was changed") || len(host.sent) != sent {
		t.Errorf("unreadable state: %d %v", code, answer)
	}
	host.readErr = nil
	heartbeat(stackkitcommand.HostInspectCapability)
	refused("a Guard that cannot tell the state", hostOpsReasonCapabilityMissing, last)
	host.cards[last].Evidence.SummaryCodes = []string{"host-unit-stop-succeeded"}
	refused("a card without states", hostUndoReasonStateUnrecorded, last)
	host.cards[last].Status = "failed"
	refused("not completed", hostUndoReasonNotCompleted, last)

	// Only the undo route may say what a card undoes.
	event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/v1/ril/action-cards", "owner-1", "tenant-1", map[string]any{
		"server_id": "server-1", "title": "x", "action": map[string]any{"stack_id": "stack-1", "undo_of": stopped}})
	if err := (governedActionHandler{config: GovernedActionRouteConfig{Authority: host}}).create(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusBadRequest {
		t.Errorf("a caller recorded an undo: %d", recorder.Code)
	}
}

// restorePointCards keeps the cards the restore point route creates.
type restorePointCards struct {
	actions.Authority
	cards   map[string]*actions.GovernedCard
	created []actions.CreateGovernedCard
	active  string
}

func (c *restorePointCards) Create(_ context.Context, in actions.CreateGovernedCard) (*actions.GovernedCard, error) {
	c.created = append(c.created, in)
	card := &actions.GovernedCard{ID: in.ID, TenantID: in.TenantID, OwnerSubjectID: in.OwnerSubjectID, ServerID: in.ServerID, Title: in.Title, Status: "awaiting_approval", Template: in.Template}
	c.cards[in.ID] = card
	return card, nil
}

func (c *restorePointCards) Get(_ context.Context, tenantID, ownerID, id string) (*actions.GovernedCard, error) {
	card, ok := c.cards[id]
	if !ok || card.TenantID != tenantID || card.OwnerSubjectID != ownerID {
		return nil, actions.ErrCardNotFound
	}
	return card, nil
}

func (c *restorePointCards) List(_ context.Context, tenantID, ownerID string) ([]actions.GovernedCard, error) {
	var out []actions.GovernedCard
	for _, card := range c.cards {
		if card.TenantID == tenantID && card.OwnerSubjectID == ownerID {
			out = append(out, *card)
		}
	}
	return out, nil
}

func (c *restorePointCards) ActiveServiceMutationCard(context.Context, string, string, string, string) (string, error) {
	return c.active, nil
}

// restorePointLauncher admits every card and reports each run it is handed.
// While down it stands for a Gateway that cannot be reached: the card stays as
// it was created, never admitted.
type restorePointLauncher struct {
	cards    *restorePointCards
	admitted int
	down     bool
	ran      chan string
}

func (l *restorePointLauncher) Admit(_ context.Context, in actions.BeginExecution) (*actions.GovernedCard, bool, error) {
	if l.down {
		return nil, false, errors.Join(actions.ErrAdmissionUnavailable, errors.New("gateway down"))
	}
	l.admitted++
	card := l.cards.cards[in.CardID]
	card.Status = "executing"
	return card, true, nil
}

func (l *restorePointLauncher) Execute(_ context.Context, in actions.BeginExecution) (*actions.GovernedCard, error) {
	l.ran <- in.CardID
	return &actions.GovernedCard{ID: in.CardID, Status: "completed"}, nil
}

// restorePointLifecycle stands for the orchestrator: it owns backup custody
// and names the plan the server runs.
type restorePointLifecycle struct {
	managed  bool
	plan     string
	prepared []jobs.StackKitLifecycleRequest
}

func (l *restorePointLifecycle) PrepareStackKitLifecycleCommand(_ context.Context, req jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, error) {
	l.prepared = append(l.prepared, req)
	if l.managed {
		return req, orchestrator.ErrStackKitBackupCustodyManaged
	}
	return req, nil
}

func (l *restorePointLifecycle) AppliedPlanHash(context.Context, *controlplane.Stack, string) (string, error) {
	return l.plan, nil
}

// restorePointUnreadable is a posture store that cannot be read.
type restorePointUnreadable struct{ ServerRestorePointPosture }

func (p restorePointUnreadable) Posture(context.Context, string, string) (*guardposture.Posture, error) {
	return nil, errors.New("posture store down")
}

// restorePointFixture is one owner with a Basement server (it keeps its own
// backups), a Cloud Kit server (it backs itself up), a server without a Guard,
// one that is degraded and one whose Guard stopped answering ten minutes ago
// while its stored state still says connected, the Guard posture they report
// to and the governed card path.
type restorePointFixture struct {
	now       time.Time
	store     *controlplane.MemoryStore
	posture   *guardposture.Service
	cards     *restorePointCards
	launcher  *restorePointLauncher
	lifecycle *restorePointLifecycle
	denied    bool
	asked     []InventoryAuthorization
	h         serverRuntimeHandlers
	sequence  int64
}

func newRestorePointFixture(t *testing.T) *restorePointFixture {
	t.Helper()
	fx := &restorePointFixture{now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC), store: controlplane.NewMemoryStore(),
		cards: &restorePointCards{cards: map[string]*actions.GovernedCard{}}, lifecycle: &restorePointLifecycle{plan: "sha256:" + strings.Repeat("a", 64)}}
	fx.launcher = &restorePointLauncher{cards: fx.cards, ran: make(chan string, 8)}
	heartbeat, silent := fx.now, fx.now.Add(-10*time.Minute)
	for _, server := range []controlplane.ServerRuntime{
		{ID: "home", WorkerID: "guard-home", StackID: "stack-home", Metadata: map[string]any{"stackkit": "basement-kit"}},
		{ID: "home-2", WorkerID: "guard-home-2", StackID: "stack-home", Metadata: map[string]any{"stackkit": "basement"}},
		{ID: "cloud", WorkerID: "guard-cloud", StackID: "stack-cloud", Metadata: map[string]any{"stackkit": "cloud-kit"}},
		{ID: "offline", WorkerID: "guard-offline", StackID: "stack-home", ConnectionState: "offline", Metadata: map[string]any{"stackkit": "basement-kit"}},
		{ID: "degraded", WorkerID: "guard-degraded", StackID: "stack-home", ConnectionState: "degraded", Metadata: map[string]any{"stackkit": "basement-kit"}},
		{ID: "silent", WorkerID: "guard-silent", StackID: "stack-home", Metadata: map[string]any{"stackkit": "basement-kit"},
			SourceAuthority: serverregistry.AuthorityGuard, SourceID: "guard-silent", SourceEpoch: "epoch-1", LastHeartbeatAt: &silent},
		{ID: "bare"},
	} {
		server.TenantID, server.OwnerSubjectID, server.Name, server.LifecycleState = "tenant-1", "owner-1", server.ID, "active"
		if server.LastHeartbeatAt == nil {
			server.LastHeartbeatAt = &heartbeat
		}
		if server.ConnectionState == "" {
			server.ConnectionState = "connected"
		}
		if _, err := fx.store.UpsertServerRuntime(t.Context(), server); err != nil {
			t.Fatal(err)
		}
	}
	for _, stack := range []string{"stack-home", "stack-cloud"} {
		if _, err := fx.store.CreateStack(t.Context(), controlplane.CreateStackRequest{ID: stack, TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: stack}); err != nil {
			t.Fatal(err)
		}
	}
	posture, err := guardposture.NewService(guardposture.ServiceConfig{Store: guardposture.NewMemoryStore(nil), Now: func() time.Time { return fx.now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(posture.Close)
	fx.posture = posture
	fx.h = serverRuntimeHandlers{store: fx.store, now: func() time.Time { return fx.now },
		policy: InventoryPolicyFunc(func(_ context.Context, auth InventoryAuthorization) (InventoryDecision, error) {
			fx.asked = append(fx.asked, auth)
			if fx.denied || auth.Action != InventoryActionOperate || !auth.OwnerVerified {
				return InventoryDecision{}, ErrInventoryAccessDenied
			}
			scope, scopeErr := controlplane.NewOwnerInventoryReadScope(auth.TenantID, auth.SubjectID)
			return InventoryDecision{ReadScope: scope}, scopeErr
		}),
		restorePoints: &ServerRestorePointRouteConfig{Posture: posture, Stacks: fx.store, ActionCards: &ServiceActionCards{
			Authority: fx.cards, Launcher: fx.launcher, Lifecycle: fx.lifecycle, Background: func(ctx context.Context) context.Context { return ctx },
		}},
	}
	return fx
}

// report is one backup observation of a server's Guard at the fixture's time.
func (fx *restorePointFixture) report(t *testing.T, worker string, backup guardposture.BackupReport) {
	t.Helper()
	fx.reportFor(t, worker, strings.TrimPrefix(worker, "guard-"), "owner-1", backup)
}

// reportFor is one backup observation that a Guard sends for the server and
// the owner it is bound to at that moment.
func (fx *restorePointFixture) reportFor(t *testing.T, worker, server, owner string, backup guardposture.BackupReport) {
	t.Helper()
	fx.sequence++
	body, err := json.Marshal(guardposture.Report{SchemaVersion: guardposture.ReportSchema, SourceEpoch: "guard", Sequence: fx.sequence, ObservedAt: fx.now, Backup: &backup})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.posture.Ingest(t.Context(), guardposture.Identity{TenantID: "tenant-1", OwnerSubjectID: owner, ServerID: server, WorkerID: worker}, "", body); err != nil {
		t.Fatal(err)
	}
}

func (fx *restorePointFixture) call(t *testing.T, handler func(*httpx.Event) error, method, target, owner, server, key string) (int, string) {
	t.Helper()
	event, recorder := registryRouteStoreTestEvent(method, target, owner, "tenant-1", nil)
	event.Request.SetPathValue("serverId", server)
	if key != "" {
		event.Request.Header.Set("Idempotency-Key", key)
	}
	if err := handler(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
		t.Fatal(err)
	}
	return recorder.Code, recorder.Body.String()
}

func (fx *restorePointFixture) read(t *testing.T, owner, server string) (int, serverRestorePoint, string) {
	t.Helper()
	code, body := fx.call(t, fx.h.restorePointRead, http.MethodGet, "/api/v1/servers/"+server+"/restore-point", owner, server, "")
	var envelope struct {
		Data serverRestorePoint `json:"data"`
	}
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(body), &envelope); err != nil {
			t.Fatal(err)
		}
	}
	return code, envelope.Data, body
}

func (fx *restorePointFixture) create(t *testing.T, owner, server, key string) (int, string) {
	t.Helper()
	return fx.call(t, fx.h.restorePointCreate, http.MethodPost, "/api/v1/servers/"+server+"/restore-point", owner, server, key)
}

// The read is what the server's Guard last reported. Only a snapshot that a
// current, readable report names is a restore point; everything Homelab cannot
// tell is unknown with its reason, also when an older snapshot is known.
func TestServerRestorePointReadsWhatTheGuardLastReported(t *testing.T) {
	fx := newRestorePointFixture(t)
	want := func(server, state, reason string) serverRestorePoint {
		t.Helper()
		code, point, body := fx.read(t, "owner-1", server)
		if code != http.StatusOK || point.ServerID != server || point.State != state || point.ReasonCode != reason {
			t.Fatalf("%s: want %s/%q, got %d %s", server, state, reason, code, body)
		}
		if (state == restorePointAvailable) != (point.TakenAt != nil && point.AgeSeconds != nil && point.Freshness != "") {
			t.Fatalf("%s: only an available restore point has a time, an age and a freshness: %s", server, body)
		}
		return point
	}
	at := func(age time.Duration) *time.Time {
		taken := fx.now.Add(-age)
		return &taken
	}

	if point := want("home", restorePointUnknown, guardposture.ReasonNotObserved); point.ObservedAt != nil || !point.Create.Available {
		t.Errorf("before the first report: %+v", point)
	}

	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: at(2 * time.Hour)})
	point := want("home", restorePointAvailable, "")
	if !point.TakenAt.Equal(fx.now.Add(-2*time.Hour)) || *point.AgeSeconds != 7200 || point.Freshness != guardposture.BackupFresh || point.PolicyMaxAge != "P1DT12H" ||
		point.ObservedAt == nil || !point.ObservedAt.Equal(fx.now) || !point.Create.Available || point.Create.ReasonCode != "" {
		t.Errorf("a fresh restore point: %+v", point)
	}
	_, _, body := fx.read(t, "owner-1", "home")
	var raw struct {
		Data map[string]json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		t.Fatal(err)
	}
	shown := map[string]bool{"server_id": true, "state": true, "taken_at": true, "age_seconds": true, "freshness": true, "policy_max_age": true, "observed_at": true, "create": true}
	for field := range raw.Data {
		if !shown[field] {
			t.Errorf("the read shows %q, which is no part of a restore point", field)
		}
	}

	// A report that is too old decides nothing.
	fx.now = fx.now.Add(2 * time.Hour)
	want("home", restorePointUnknown, guardposture.ReasonObservationStale)

	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: at(40 * time.Hour)})
	if point := want("home", restorePointAvailable, ""); point.Freshness != guardposture.BackupStale || *point.AgeSeconds != int64(40*time.Hour/time.Second) {
		t.Errorf("an old restore point: %+v", point)
	}

	// The server could not read its backups. The snapshot it named before is
	// carried in the record and is still not read as a restore point.
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationFailed, ReasonCode: guardposture.ReasonRuntimeUnavailable})
	if stored, err := fx.posture.Posture(t.Context(), "tenant-1", "guard-home"); err != nil || stored == nil || stored.Backup.LastSnapshotAt == nil {
		t.Fatalf("the failed report did not carry the earlier snapshot: %+v %v", stored, err)
	}
	if point := want("home", restorePointUnknown, guardposture.ReasonRuntimeUnavailable); point.ObservedAt == nil {
		t.Errorf("a failed read of the backups: %+v", point)
	}

	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "unverified"})
	want("home", restorePointNone, guardposture.ReasonNoReceipt)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "unverified", ReasonCode: stackkitcommand.BackupConfigurationStale})
	want("home", restorePointNone, stackkitcommand.BackupConfigurationStale)
	// "None" is as old as its report: an outdated one says nothing either way.
	fx.now = fx.now.Add(2 * time.Hour)
	want("home", restorePointUnknown, guardposture.ReasonObservationStale)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "clock-skew", LastSnapshotAt: at(-time.Hour)})
	want("home", restorePointUnknown, guardposture.ReasonClockSkew)
	// A report without the receipt state says nothing either way.
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true})
	want("home", restorePointUnknown, guardposture.ReasonNoReceipt)

	// The server lists a snapshot of a repository it calls not ready (not the
	// configured one, or its source policy drifted). That is no restore point,
	// and the server would refuse a new one.
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, SnapshotState: "recorded", LastSnapshotAt: at(time.Hour)})
	if point := want("home", restorePointUnknown, restorePointReasonNotReady); point.Create.Available || point.Create.ReasonCode != restorePointReasonNotReady {
		t.Errorf("a repository that is not ready: %+v", point)
	}
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, SnapshotState: "unverified"})
	want("home", restorePointUnknown, restorePointReasonNotReady)

	// The record is kept by worker. What the Guard reported for another server
	// or another owner is not this server's restore point.
	fx.reportFor(t, "guard-home", "home-before", "owner-1", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: at(time.Hour)})
	want("home", restorePointUnknown, guardposture.ReasonNotObserved)
	fx.reportFor(t, "guard-home", "home", "owner-before", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: at(time.Hour)})
	if point := want("home", restorePointUnknown, guardposture.ReasonNotObserved); !point.Create.Available {
		t.Errorf("a record of another owner: %+v", point)
	}

	// A server that backs itself up shows its nightly snapshot and says that
	// none can be made by hand.
	fx.report(t, "guard-cloud", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: at(3 * time.Hour)})
	if point := want("cloud", restorePointAvailable, ""); point.Create.Available || point.Create.ReasonCode != restorePointReasonManagedCustody {
		t.Errorf("a server that backs itself up: %+v", point)
	}
	if point := want("bare", restorePointUnknown, restorePointReasonNoGuard); point.Create.Available || point.Create.ReasonCode != restorePointReasonNoGuard {
		t.Errorf("a server without a Guard: %+v", point)
	}
	if point := want("offline", restorePointUnknown, guardposture.ReasonNotObserved); point.Create.Available || point.Create.ReasonCode != hostOpsReasonNotConnected {
		t.Errorf("a server that is not connected: %+v", point)
	}
	// The stored state lags: a Guard that has been silent for ten minutes is
	// offline, as the server detail shows it.
	if stored, err := fx.store.GetServerRuntime(t.Context(), "tenant-1", "silent"); err != nil || stored.ConnectionState != "connected" {
		t.Fatalf("the silent server is stored as %+v %v", stored, err)
	}
	if point := want("silent", restorePointUnknown, guardposture.ReasonNotObserved); point.Create.Available || point.Create.ReasonCode != hostOpsReasonNotConnected {
		t.Errorf("a server whose Guard stopped answering: %+v", point)
	}
	// The card of a backup is admitted on a connected server only, so a
	// degraded one is not offered a restore point it would then be refused.
	if point := want("degraded", restorePointUnknown, guardposture.ReasonNotObserved); point.Create.Available || point.Create.ReasonCode != hostOpsReasonNotConnected {
		t.Errorf("a degraded server: %+v", point)
	}
	// Whatever the read offers must pass the card's own admission. This asks
	// the real derivation of a run-backup card (executorBoundServer), not the
	// fake card store of this fixture. The same rule is checked once more in
	// SQL under the server lock (actions.lockLifecycleAuthorityTx), which this
	// test cannot reach: there the read is connected-only by its own check.
	admission := &serviceRuntimeHandlers{servers: fx.store, now: fx.h.now, actionCards: fx.h.restorePoints.ActionCards}
	admits := func(id string) error {
		stored, err := fx.store.GetServerRuntime(t.Context(), "tenant-1", id)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = admission.deriveExecutorBoundTarget(t.Context(), actions.ExecutorBoundTarget{TenantID: "tenant-1", OwnerSubjectID: "owner-1", ServerID: id,
			Profile: serviceActionPrimitive(serviceActionBackup), Template: actions.ActionTemplate{StackID: stored.StackID}})
		return err
	}
	for _, id := range []string{"home", "home-2", "cloud", "offline", "degraded", "silent"} {
		if _, point, _ := fx.read(t, "owner-1", id); point.Create.Available && admits(id) != nil {
			t.Errorf("%s: the read offers a restore point that the card's admission refuses: %v", id, admits(id))
		}
	}
	if admits("home") != nil || admits("degraded") == nil {
		t.Errorf("the card's admission changed: home %v, degraded %v", admits("home"), admits("degraded"))
	}
	if code, _, _ := fx.read(t, "owner-2", "home"); code != http.StatusNotFound {
		t.Errorf("another person's server: %d", code)
	}

	// An unreadable store and a Homelab without posture are unknown, never none.
	fx.h.restorePoints.Posture = restorePointUnreadable{}
	want("cloud", restorePointUnknown, restorePointReasonPostureUnavailable)
	fx.h.restorePoints.Posture = nil
	want("cloud", restorePointUnknown, restorePointReasonPostureUnavailable)
	// A Homelab without a Gateway decides only a start, a stop and a restart
	// by its owner. A backup card would wait for ever, so none is offered.
	fx.h.restorePoints.ActionCards.OwnerDecides = true
	if point := want("home-2", restorePointUnknown, restorePointReasonPostureUnavailable); point.Create.Available || point.Create.ReasonCode != restorePointReasonUnavailable {
		t.Errorf("a Homelab whose owner decides: %+v", point)
	}
	fx.h.restorePoints.ActionCards.OwnerDecides = false
	// Without the governed card path nothing can be made, and the read says so.
	fx.h.restorePoints.ActionCards = nil
	if point := want("home", restorePointUnknown, restorePointReasonPostureUnavailable); point.Create.Available || point.Create.ReasonCode != restorePointReasonUnavailable {
		t.Errorf("without the card path: %+v", point)
	}
}

// Making a restore point is the governed run-backup card of the stack the
// server runs: one card per Idempotency-Key, bound to the server, refused where
// the server backs itself up, and for everyone but the owner in person only
// through the operate gate.
func TestServerRestorePointCreateRunsTheGovernedBackupCard(t *testing.T) {
	fx := newRestorePointFixture(t)
	refused := func(name string, code int, body string, status int, reason string) {
		t.Helper()
		if code != status || (reason != "" && !strings.Contains(body, reason)) {
			t.Fatalf("%s: want %d %s, got %d %s", name, status, reason, code, body)
		}
		if len(fx.cards.created) != 0 || fx.launcher.admitted != 0 {
			t.Fatalf("%s: a refused restore point created or admitted a card", name)
		}
	}
	code, body := fx.create(t, "owner-1", "home", "")
	refused("no Idempotency-Key", code, body, http.StatusBadRequest, "")
	code, body = fx.create(t, "owner-1", "home", strings.Repeat("k", 129))
	refused("an unbounded Idempotency-Key", code, body, http.StatusBadRequest, "")
	code, body = fx.create(t, "owner-2", "home", "key-0")
	refused("another person's server", code, body, http.StatusNotFound, "")
	code, body = fx.create(t, "owner-1", "cloud", "key-0")
	refused("a server that backs itself up", code, body, http.StatusForbidden, `"reason_code":"managed_backup_custody"`)
	code, body = fx.create(t, "owner-1", "bare", "key-0")
	refused("a server without a Guard", code, body, http.StatusConflict, `"reason_code":"no_guard"`)
	code, body = fx.create(t, "owner-1", "offline", "key-0")
	refused("a server that is not connected", code, body, http.StatusConflict, `"reason_code":"agent_not_connected"`)
	code, body = fx.create(t, "owner-1", "silent", "key-0")
	refused("a server whose Guard stopped answering", code, body, http.StatusConflict, `"reason_code":"agent_not_connected"`)
	code, body = fx.create(t, "owner-1", "degraded", "key-0")
	refused("a degraded server", code, body, http.StatusConflict, `"reason_code":"agent_not_connected"`)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, SnapshotState: "recorded", LastSnapshotAt: &fx.now})
	code, body = fx.create(t, "owner-1", "home", "key-0")
	refused("a backup repository that is not ready", code, body, http.StatusConflict, `"reason_code":"backup_repository_not_ready"`)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "unverified"})
	// Self-hosted without a Gateway: the owner decides a start, a stop and a
	// restart, and a backup card could never begin.
	fx.h.restorePoints.ActionCards.OwnerDecides = true
	code, body = fx.create(t, "owner-1", "home", "key-0")
	refused("a Homelab whose owner decides", code, body, http.StatusServiceUnavailable, `"reason_code":"restore_point_unavailable"`)
	fx.h.restorePoints.ActionCards.OwnerDecides = false
	if len(fx.lifecycle.prepared) != 0 {
		t.Fatalf("a server that cannot take a restore point reached the orchestrator: %+v", fx.lifecycle.prepared)
	}

	// The orchestrator owns backup custody: its refusal ends the request
	// before a card exists, whatever the server's own description says.
	fx.lifecycle.managed = true
	code, body = fx.create(t, "owner-1", "home", "key-0")
	refused("custody the orchestrator refuses", code, body, http.StatusForbidden, `"reason_code":"managed_backup_custody"`)
	fx.lifecycle.managed = false

	fx.lifecycle.plan = ""
	code, body = fx.create(t, "owner-1", "home", "key-0")
	refused("a stack without an applied plan", code, body, http.StatusConflict, `"reason_code":"restore_point_plan_unavailable"`)
	fx.lifecycle.plan = "sha256:" + strings.Repeat("a", 64)

	fx.cards.active = "card-of-an-update"
	code, body = fx.create(t, "owner-1", "home", "key-0")
	refused("another change of the stack", code, body, http.StatusConflict, `"reason_code":"service_action_active"`)
	fx.cards.active = ""

	// Everyone but the owner in person takes the operate gate.
	fx.denied = true
	code, body = fx.create(t, "owner-1", "home", "key-0")
	refused("without the right to operate", code, body, http.StatusForbidden, "")
	fx.denied = false
	if last := fx.asked[len(fx.asked)-1]; last.Action != InventoryActionOperate || last.ResourceID != "home" || !last.OwnerVerified {
		t.Fatalf("the operate gate was asked %+v", last)
	}

	if _, err := fx.store.CreateServerMaintenanceJob(t.Context(), controlplane.ServerMaintenanceJob{ID: "maintenance-1", TenantID: "tenant-1", ServerID: "home",
		AgentID: "guard-home", OwnerSubjectID: "owner-1", RequestDigest: "digest", Action: controlplane.ServerMaintenanceActionReboot, State: controlplane.ServerMaintenanceStateQueued}); err != nil {
		t.Fatal(err)
	}
	code, body = fx.create(t, "owner-1", "home", "key-0")
	refused("during maintenance of the server", code, body, http.StatusConflict, maintenanceReasonActive)
	if _, err := fx.store.UpdateServerMaintenanceJob(t.Context(), "tenant-1", "maintenance-1", controlplane.ServerMaintenanceUpdate{
		ExpectedState: controlplane.ServerMaintenanceStateQueued, State: controlplane.ServerMaintenanceStateCancelled, ReasonCode: "owner_cancelled", At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	code, body = fx.create(t, "owner-1", "home", "key-1")
	var accepted struct {
		Data serverRestorePointAccepted `json:"data"`
	}
	if err := json.Unmarshal([]byte(body), &accepted); err != nil || code != http.StatusAccepted {
		t.Fatalf("make a restore point: %d %s %v", code, body, err)
	}
	if len(fx.cards.created) != 1 || fx.launcher.admitted != 1 {
		t.Fatalf("one restore point is one admitted card: %d created, %d admitted", len(fx.cards.created), fx.launcher.admitted)
	}
	card := fx.cards.created[0]
	if card.ID != accepted.Data.ActionCardID || accepted.Data.JobID == "" || accepted.Data.ServerID != "home" || accepted.Data.Status != "running" {
		t.Errorf("answer %+v for card %s", accepted.Data, card.ID)
	}
	if card.ServerID != "home" || card.TenantID != "tenant-1" || card.OwnerSubjectID != "owner-1" || card.Template.StackID != "stack-home" ||
		card.Template.Primitive.ID != "run-backup" || card.Template.Primitive.OperationClass != "backup-run" ||
		card.Template.Target.Scope != serviceActionPrimitive(serviceActionBackup).TargetScope || card.Template.ResolvedPlanHash != fx.lifecycle.plan ||
		len(card.Template.Inputs) != 1 || card.Template.Inputs[0] != primitives.Input(primitives.InputBackupContractRef, "stack-home") {
		t.Errorf("the card is not the stack's run-backup card on this server: %+v", card)
	}
	if last := fx.lifecycle.prepared[len(fx.lifecycle.prepared)-1]; last.Operation != jobs.StackKitLifecycleBackupRun || last.StackID != "stack-home" || last.AgentID != "guard-home" {
		t.Errorf("custody was asked for %+v", last)
	}
	select {
	case ran := <-fx.launcher.ran:
		if ran != card.ID {
			t.Errorf("ran card %s, created %s", ran, card.ID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the admitted card did not run")
	}

	// A retry returns the same card. It is never created or admitted twice,
	// also when the server has gone away since.
	offline, err := fx.store.GetServerRuntime(t.Context(), "tenant-1", "home")
	if err != nil {
		t.Fatal(err)
	}
	offline.ConnectionState = "offline"
	if _, err := fx.store.UpsertServerRuntime(t.Context(), *offline); err != nil {
		t.Fatal(err)
	}
	code, body = fx.create(t, "owner-1", "home", "key-1")
	if code != http.StatusAccepted || !strings.Contains(body, `"action_card_id":"`+card.ID+`"`) || len(fx.cards.created) != 1 || fx.launcher.admitted != 1 {
		t.Fatalf("retry: %d %s, %d created, %d admitted", code, body, len(fx.cards.created), fx.launcher.admitted)
	}
	// The same key for another server is another request.
	if code, body := fx.create(t, "owner-1", "home-2", "key-1"); code != http.StatusConflict || !strings.Contains(body, "Idempotency-Key") || len(fx.cards.created) != 1 {
		t.Fatalf("the key of another server: %d %s", code, body)
	}

	// A backup card of this server that ended less than 30 minutes ago holds a
	// further one back, whoever asks. The answer names the card and how it
	// ended.
	offline.ConnectionState = "connected"
	if _, err := fx.store.UpsertServerRuntime(t.Context(), *offline); err != nil {
		t.Fatal(err)
	}
	held := func(name string, code int, body string, created int, details ...string) {
		t.Helper()
		if code != http.StatusConflict || !strings.Contains(body, `"reason_code":"restore_point_recent"`) || len(fx.cards.created) != created || fx.launcher.admitted != created {
			t.Fatalf("%s: want 409 restore_point_recent, got %d %s, %d created, %d admitted", name, code, body, len(fx.cards.created), fx.launcher.admitted)
		}
		for _, detail := range details {
			if !strings.Contains(body, detail) {
				t.Fatalf("%s: the answer lacks %s: %s", name, detail, body)
			}
		}
	}
	first, done := fx.cards.cards[card.ID], fx.now.Add(-29*time.Minute)
	first.Status, first.CompletedAt = string(actions.StatusCompleted), &done
	code, body = fx.create(t, "owner-1", "home", "key-3")
	held("right after a backup", code, body, 1, `"action_card_id":"`+card.ID+`"`, `"status":"completed"`, `"completed_at":"`+done.Format(time.RFC3339)+`"`)
	// Its own retry still reads that card back.
	if code, body := fx.create(t, "owner-1", "home", "key-1"); code != http.StatusAccepted || !strings.Contains(body, `"action_card_id":"`+card.ID+`"`) || len(fx.cards.created) != 1 {
		t.Fatalf("retry of the completed card: %d %s", code, body)
	}
	// A run that failed may have stopped the applications before it failed,
	// so it holds the next one back as well. The answer does not call it
	// completed.
	first.Status = string(actions.StatusFailed)
	code, body = fx.create(t, "owner-1", "home", "key-3")
	held("right after a failed backup", code, body, 1, `"action_card_id":"`+card.ID+`"`, `"status":"failed"`)
	if strings.Contains(body, "completed less") || strings.Contains(body, `"status":"completed"`) {
		t.Fatalf("the refusal after a failed backup says that it completed: %s", body)
	}
	// A card that ended 30 minutes ago or earlier holds nothing back.
	older := fx.now.Add(-30 * time.Minute)
	first.CompletedAt = &older
	if code, body := fx.create(t, "owner-1", "home", "key-4"); code != http.StatusAccepted || len(fx.cards.created) != 2 || fx.launcher.admitted != 2 {
		t.Fatalf("after an older backup: %d %s, %d created", code, body, len(fx.cards.created))
	}
	second := fx.cards.cards[fx.cards.created[1].ID]
	second.Status, second.CompletedAt = string(actions.StatusCompleted), &older

	// The server's own nightly backup creates no card. The restore point the
	// read shows holds a further backup back in the same way, by its time.
	taken := fx.now.Add(-10 * time.Minute)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: &taken})
	code, body = fx.create(t, "owner-1", "home", "key-5")
	held("right after the server's own backup", code, body, 2, `"taken_at":"`+taken.Format(time.RFC3339)+`"`)
	if strings.Contains(body, "action_card_id") {
		t.Fatalf("the refusal by the newest restore point names a card: %s", body)
	}
	taken = fx.now.Add(-30 * time.Minute)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: &taken})
	if code, body := fx.create(t, "owner-1", "home", "key-5"); code != http.StatusAccepted || len(fx.cards.created) != 3 || fx.launcher.admitted != 3 {
		t.Fatalf("after an older restore point: %d %s, %d created", code, body, len(fx.cards.created))
	}
	third := fx.cards.cards[fx.cards.created[2].ID]
	third.Status, third.CompletedAt = string(actions.StatusCompleted), &older

	// A card that was created and never admitted, because its Decision could
	// not be reached, starts a backup when it is retried. That retry takes the
	// same rules as a new request.
	fx.launcher.down = true
	code, body = fx.create(t, "owner-1", "home", "key-6")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"reason_code":"governed_action_unavailable"`) || len(fx.cards.created) != 4 || fx.launcher.admitted != 3 {
		t.Fatalf("a Decision that cannot be reached: %d %s, %d created, %d admitted", code, body, len(fx.cards.created), fx.launcher.admitted)
	}
	fx.launcher.down = false
	waiting := fx.cards.cards[fx.cards.created[3].ID]
	if waiting.Status != "awaiting_approval" {
		t.Fatalf("the card that was never admitted is %s", waiting.Status)
	}
	retried := func(name string, status int, reason string, admitted int) {
		t.Helper()
		code, body := fx.create(t, "owner-1", "home", "key-6")
		if code != status || (reason != "" && !strings.Contains(body, `"reason_code":"`+reason+`"`)) || len(fx.cards.created) != 4 || fx.launcher.admitted != admitted {
			t.Fatalf("retry of the card that was never admitted, %s: want %d %s, got %d %s, %d created, %d admitted", name, status, reason, code, body, len(fx.cards.created), fx.launcher.admitted)
		}
	}
	// Another backup ended in between.
	justNow := fx.now.Add(-time.Minute)
	third.CompletedAt = &justNow
	retried("right after another backup", http.StatusConflict, "restore_point_recent", 3)
	third.CompletedAt = &older
	// The server calls its repository not ready in between.
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, SnapshotState: "recorded", LastSnapshotAt: &taken})
	retried("with a repository that is not ready", http.StatusConflict, "backup_repository_not_ready", 3)
	// Another governed action of the stack runs in between.
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: &taken})
	fx.cards.active = "card-of-an-update"
	retried("while another action runs", http.StatusConflict, "service_action_active", 3)
	fx.cards.active = ""
	// Once nothing stands against it, the same retry begins the card.
	retried("when the rules allow it", http.StatusAccepted, "", 4)
	if waiting.Status != "executing" {
		t.Fatalf("the retried card is %s", waiting.Status)
	}

	// Without the governed card path the operation is closed, not degraded.
	fx.h.restorePoints.ActionCards.Launcher = nil
	if code, body := fx.create(t, "owner-1", "home-2", "key-2"); code != http.StatusServiceUnavailable || !strings.Contains(body, restorePointReasonUnavailable) || len(fx.cards.created) != 4 {
		t.Fatalf("without the card path: %d %s", code, body)
	}
}

// restoreDrillFake answers as the restore checker does and records what it was
// asked to start.
type restoreDrillFake struct {
	status  backupjobs.RestoreCheckStatus
	blocker string
	err     error
	asked   []backupjobs.RestoreCheckRequest
}

func (f *restoreDrillFake) Status(_ context.Context, tenantID, ownerID, stackID, serverID string) (backupjobs.RestoreCheckStatus, error) {
	if tenantID != "tenant-1" || ownerID != "owner-1" || stackID != "stack-home" || serverID != "home" {
		return backupjobs.RestoreCheckStatus{}, fmt.Errorf("asked about %s %s %s %s", tenantID, ownerID, stackID, serverID)
	}
	return f.status, f.err
}

func (f *restoreDrillFake) StartNow(_ context.Context, req backupjobs.RestoreCheckRequest) (backupjobs.RestoreCheckRun, string, error) {
	f.asked = append(f.asked, req)
	if f.blocker != "" || f.err != nil {
		return backupjobs.RestoreCheckRun{}, f.blocker, f.err
	}
	return backupjobs.RestoreCheckRun{JobID: req.JobID, State: backupjobs.RestoreCheckRunQueued}, "", nil
}

// A restore drill on request is the drill Homelab repeats by itself, bound to
// the server of the path and its owner. The record names who asked.
func TestServerRestoreDrillStartsTheScheduledDrillOfThatServer(t *testing.T) {
	fx, drills := newRestorePointFixture(t), &restoreDrillFake{}
	fx.h.restoreDrills = &ServerRestoreDrillRouteConfig{Drills: drills, ActionCards: fx.h.restorePoints.ActionCards}
	run := func(owner, server, key string) (int, string) {
		t.Helper()
		return fx.call(t, fx.h.restoreDrillRun, http.MethodPost, "/api/v1/servers/"+server+"/restore-drill", owner, server, key)
	}
	read := func(owner string) (int, string) {
		t.Helper()
		return fx.call(t, fx.h.restoreDrillRead, http.MethodGet, "/api/v1/servers/home/restore-drill", owner, "home", "")
	}
	refused := func(name string, code int, body string, status int, reason string, asked int) {
		t.Helper()
		if code != status || !strings.Contains(body, reason) || len(drills.asked) != asked {
			t.Fatalf("%s: want %d %s after %d requests, got %d %s after %d", name, status, reason, asked, code, body, len(drills.asked))
		}
	}
	code, body := run("owner-1", "home", "")
	refused("no Idempotency-Key", code, body, http.StatusBadRequest, "", 0)
	code, body = run("owner-2", "home", "key-1")
	refused("another person's server", code, body, http.StatusNotFound, "", 0)
	code, body = read("owner-2")
	refused("another person's drills", code, body, http.StatusNotFound, "", 0)
	fx.denied = true
	code, body = run("owner-1", "home", "key-1")
	refused("without the right to operate", code, body, http.StatusForbidden, "", 0)
	fx.denied = false
	fx.cards.active = "card-of-an-update"
	code, body = run("owner-1", "home", "key-1")
	refused("another change of the stack", code, body, http.StatusConflict, `"reason_code":"service_action_active"`, 0)
	fx.cards.active = ""

	for _, key := range []string{"key-1", "key-1", "key-2"} {
		code, body = run("owner-1", "home", key)
		if last := drills.asked[len(drills.asked)-1]; code != http.StatusAccepted || !strings.Contains(body, `"job_id":"`+last.JobID+`"`) ||
			last.TenantID != "tenant-1" || last.OwnerID != "owner-1" || last.StackID != "stack-home" || last.ServerID != "home" || last.RequestedBy != "person:owner-1" {
			t.Fatalf("run a drill: %d %s for %+v", code, body, last)
		}
	}
	if code, body = run("owner-1", "home-2", "key-1"); code != http.StatusAccepted {
		t.Fatalf("a drill of another server: %d %s", code, body)
	}
	if ids := drills.asked; ids[0].JobID != ids[1].JobID || ids[0].JobID == ids[2].JobID || ids[0].JobID == ids[3].JobID {
		t.Fatalf("one key and server is one drill: %+v", ids)
	}

	// The record tells an agent and a tool key from the owner in person.
	for want, claims := range map[string]middleware.StepUpClaims{
		"agent_instance:agent-7": {PrincipalType: middleware.PrincipalTypeAgent, AgentID: "agent-7"},
		"delegated:owner-1":      {PrincipalType: middleware.PrincipalTypeUser},
	} {
		if got := restoreDrillRequester(middleware.WithVerifiedStepUp(t.Context(), claims), "owner-1"); got != want {
			t.Errorf("requested by %s, want %s", got, want)
		}
	}

	drills.blocker = backupjobs.RestoreCheckProven
	code, body = run("owner-1", "home", "key-3")
	refused("a backup that is proven already", code, body, http.StatusConflict, `"reason_code":"backup_already_proven"`, 5)
	drills.blocker, drills.err = "", errors.New("no node")
	code, body = run("owner-1", "home", "key-3")
	refused("a drill that could not be started", code, body, http.StatusServiceUnavailable, `"reason_code":"restore_drill_not_started"`, 6)
	code, body = read("owner-1")
	refused("a schedule that cannot be read", code, body, http.StatusServiceUnavailable, "", 6)

	drills.err, drills.status = nil, backupjobs.RestoreCheckStatus{Blocker: jobs.RestoreCheckServerBusy, ProvenAt: &fx.now,
		Last: &backupjobs.RestoreCheckRun{JobID: "job-1", State: jobs.RestoreCheckFailed, Code: jobs.RestoreCheckBackupUnreadable, EndedAt: &fx.now}}
	if code, body = read("owner-1"); code != http.StatusOK || !strings.Contains(body, `"run":{"available":false,"reason_code":"server_busy"}`) ||
		!strings.Contains(body, `"proven_at":"2026-12-24T12:00:00Z"`) || !strings.Contains(body, `"status":"failed","reason_code":"backup_unreadable"`) {
		t.Fatalf("read the drills: %d %s", code, body)
	}

	// An installation without the drill says so and starts nothing.
	fx.h.restoreDrills = &ServerRestoreDrillRouteConfig{}
	code, body = run("owner-1", "home", "key-4")
	refused("a Homelab without the drill", code, body, http.StatusServiceUnavailable, `"reason_code":"restore_drill_unavailable"`, 6)
	if code, body = read("owner-1"); code != http.StatusOK || !strings.Contains(body, `"run":{"available":false,"reason_code":"restore_drill_unavailable"}`) {
		t.Fatalf("read without the drill: %d %s", code, body)
	}
}

// The maintenance impact shows the newest restore point and its age beside
// the impact. An unknown restore point is shown as unknown and does not
// refuse the read.
func TestServerMaintenanceImpactShowsTheNewestRestorePoint(t *testing.T) {
	fx := newRestorePointFixture(t)
	fx.h.maintenance = newServerMaintenanceHandlers(&ServerMaintenanceRouteConfig{Jobs: fx.store, Services: fx.store, Entitlements: journalEntitlement{granted: true}})
	impact := func() (serverRestorePoint, map[string]json.RawMessage) {
		t.Helper()
		code, body := fx.call(t, fx.h.maintenanceImpact, http.MethodGet, "/api/v1/servers/home/maintenance-impact?action=reboot", "owner-1", "home", "")
		var envelope struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &envelope); err != nil || code != http.StatusOK {
			t.Fatalf("impact: %d %s %v", code, body, err)
		}
		for _, field := range []string{"server_id", "action", "inventory_revision", "snapshot_digest", "inventory", "services", "stacks", "confirmable", "restore_point"} {
			if _, ok := envelope.Data[field]; !ok {
				t.Fatalf("the impact lost %q: %s", field, body)
			}
		}
		var point serverRestorePoint
		if err := json.Unmarshal(envelope.Data["restore_point"], &point); err != nil {
			t.Fatal(err)
		}
		return point, envelope.Data
	}
	before, first := impact()
	if before.State != restorePointUnknown || before.ReasonCode != guardposture.ReasonNotObserved {
		t.Errorf("before the first report: %+v", before)
	}
	taken := fx.now.Add(-90 * time.Minute)
	fx.report(t, "guard-home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded", LastSnapshotAt: &taken})
	after, second := impact()
	if after.State != restorePointAvailable || after.AgeSeconds == nil || *after.AgeSeconds != 5400 || after.TakenAt == nil || !after.TakenAt.Equal(taken) {
		t.Errorf("after a backup: %+v", after)
	}
	// The restore point is information beside the impact: the digest a
	// confirmation binds does not move with it.
	if string(first["snapshot_digest"]) != string(second["snapshot_digest"]) {
		t.Errorf("the impact digest moved with the restore point: %s %s", first["snapshot_digest"], second["snapshot_digest"])
	}
}

// An agent starts an OS update only with a restore point that is at most a day
// old; an unknown backup state refuses it too. The plan, the reboot and the
// person's own update need none, and the impact shows the same rule.
func TestAgentOSUpdateNeedsARecentRestorePoint(t *testing.T) {
	fx := newRestorePointFixture(t)
	fx.h.maintenance = newServerMaintenanceHandlers(&ServerMaintenanceRouteConfig{Jobs: fx.store, Services: fx.store, Entitlements: journalEntitlement{granted: true},
		Dispatcher:        struct{ servermaintenance.Dispatcher }{},
		AgentCapabilities: func(controlplane.ServerRuntime) []string { return []string{servermaintenance.AgentCapability} }})
	for _, id := range []string{"home", "cloud"} {
		server, err := fx.store.GetServerRuntime(t.Context(), "tenant-1", id)
		if err != nil {
			t.Fatal(err)
		}
		server.InventoryRevision = 1
		if _, err := fx.store.UpsertServerRuntime(t.Context(), *server); err != nil {
			t.Fatal(err)
		}
	}
	digest, keys := "sha256:"+strings.Repeat("d", 64), 0
	act := func(agent bool, server, action string) (int, string) {
		t.Helper()
		body := map[string]any{"action": action, "expected_inventory_revision": 1}
		if action == controlplane.ServerMaintenanceActionUpdate {
			body["expected_plan_digest"] = digest
		}
		if action != controlplane.ServerMaintenanceActionPlan {
			body["expected_impact_digest"] = digest
		}
		event, recorder := registryRouteStoreTestEvent(http.MethodPost, "/api/v1/servers/"+server+"/actions", "owner-1", "tenant-1", body)
		if agent {
			event.Request = event.Request.WithContext(preenrollment.MarkAgentCall(event.Request.Context()))
		}
		event.Request.SetPathValue("serverId", server)
		keys++
		event.Request.Header.Set("Idempotency-Key", fmt.Sprint("maintenance-", keys))
		if err := fx.h.maintenanceAction(event); err != nil && !errors.Is(err, httpx.ErrResponseWritten) {
			t.Fatal(err)
		}
		return recorder.Code, recorder.Body.String()
	}
	// want checks the agent's update and the impact. "" is an update that passes
	// the restore point: the next rule answers, because no plan exists here.
	want := func(name, server, reason string) {
		t.Helper()
		code, body := act(true, server, "os_update")
		expected := reason
		if expected == "" {
			expected = maintenanceReasonPlanStale
		}
		if code != http.StatusConflict || !strings.Contains(body, `"reason_code":"`+expected+`"`) {
			t.Errorf("%s: want 409 %s, got %d %s", name, expected, code, body)
		}
		if reason != "" && (!strings.Contains(body, "create_server_restore_point") || !strings.Contains(body, `"max_age_seconds":86400`)) {
			t.Errorf("%s: the refusal names no next step: %s", name, body)
		}
		code, body = fx.call(t, fx.h.maintenanceImpact, http.MethodGet, "/api/v1/servers/"+server+"/maintenance-impact?action=os_update", "owner-1", server, "")
		var envelope struct {
			Data struct {
				AgentRestorePoint *agentRestorePointRequirement `json:"agent_restore_point"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &envelope); err != nil || code != http.StatusOK {
			t.Fatalf("%s: impact %d %s %v", name, code, body, err)
		}
		if shown := envelope.Data.AgentRestorePoint; shown == nil || shown.Met != (reason == "") || shown.ReasonCode != reason || shown.MaxAgeSeconds != 86400 {
			t.Errorf("%s: the impact shows another rule: %s", name, body)
		}
	}
	backup := func(server string, report guardposture.BackupReport, age time.Duration) {
		t.Helper()
		if age > 0 {
			taken := fx.now.Add(-age)
			report.LastSnapshotAt = &taken
		}
		fx.report(t, "guard-"+server, report)
	}
	recorded := guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "recorded"}

	want("never reported", "home", maintenanceReasonRestorePoint)
	want("never reported, nightly backup", "cloud", maintenanceReasonNightlyBackup)
	if code, body := act(false, "home", "os_update"); code != http.StatusConflict || !strings.Contains(body, maintenanceReasonPlanStale) {
		t.Errorf("a person's own update asks for a restore point: %d %s", code, body)
	}
	if code, body := act(true, "home", "reboot"); !strings.Contains(body, maintenanceReasonBootIDUnknown) {
		t.Errorf("an agent's reboot asks for a restore point: %d %s", code, body)
	}
	if code, body := act(true, "home", "os_update_plan"); code != http.StatusAccepted {
		t.Errorf("an agent's plan asks for a restore point: %d %s", code, body)
	}

	backup("home", guardposture.BackupReport{Status: guardposture.ObservationObserved, Ready: true, SnapshotState: "unverified"}, 0)
	want("no snapshot recorded", "home", maintenanceReasonRestorePoint)
	// The posture policy still calls 30 hours fresh; the update does not.
	backup("home", recorded, 30*time.Hour)
	want("older than a day", "home", maintenanceReasonRestorePoint)
	backup("home", recorded, 24*time.Hour+time.Second)
	want("a second over a day", "home", maintenanceReasonRestorePoint)
	backup("home", recorded, 24*time.Hour)
	want("a day", "home", "")
	backup("cloud", recorded, 2*time.Hour)
	want("a recent nightly backup", "cloud", "")
	backup("cloud", recorded, 26*time.Hour)
	want("a missed nightly backup", "cloud", maintenanceReasonNightlyBackup)

	notReady := recorded
	notReady.Ready = false
	backup("home", notReady, time.Hour)
	want("a repository that is not ready", "home", maintenanceReasonRestorePoint)
	backup("home", recorded, time.Hour)
	want("recent again", "home", "")
	readable := fx.h.restorePoints.Posture
	fx.h.restorePoints.Posture = restorePointUnreadable{readable}
	want("an unreadable backup state", "home", maintenanceReasonRestorePoint)
	fx.h.restorePoints.Posture = readable
	fx.h.restorePoints = nil
	want("a Homelab without restore points", "home", maintenanceReasonRestorePoint)
}
