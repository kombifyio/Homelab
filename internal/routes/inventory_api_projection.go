package routes

import (
	"context"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"net/http"
	"strings"
	"sync"
	"time"
)

// inventoryRowReads memoizes the per-row server and stack reads of one
// collection request. A page lists many services of the same server (and many
// servers of the same stack); each used to repeat the identical read in its
// own tenant snapshot transaction. The key is the exact scope and id of the
// read, so a hit answers what an identical read answers, including
// ErrNotFound. The projections only read the shared rows.
type inventoryRowReads struct {
	read    controlplane.InventoryReadStore
	servers inventoryRowCache[controlplane.ServerRuntime]
	stacks  inventoryRowCache[controlplane.Stack]
}

type inventoryRowCache[T any] map[inventoryRowReadKey]inventoryRowRead[T]

type inventoryRowReadKey struct {
	scope controlplane.InventoryReadScope
	id    string
}

type inventoryRowRead[T any] struct {
	row *T
	err error
}

func newInventoryRowReads(read controlplane.InventoryReadStore) *inventoryRowReads {
	return &inventoryRowReads{read: read, servers: inventoryRowCache[controlplane.ServerRuntime]{}, stacks: inventoryRowCache[controlplane.Stack]{}}
}

func (c inventoryRowCache[T]) get(key inventoryRowReadKey, load func() (*T, error)) (*T, error) {
	if cached, ok := c[key]; ok {
		return cached.row, cached.err
	}
	row, err := load()
	c[key] = inventoryRowRead[T]{row: row, err: err}
	return row, err
}

func (r *inventoryRowReads) server(ctx context.Context, scope controlplane.InventoryReadScope, serverID string) (*controlplane.ServerRuntime, error) {
	return r.servers.get(inventoryRowReadKey{scope: scope, id: serverID}, func() (*controlplane.ServerRuntime, error) {
		return r.read.GetInventoryServer(ctx, scope, serverID)
	})
}

func (r *inventoryRowReads) stack(ctx context.Context, scope controlplane.InventoryReadScope, stackID string) (*controlplane.Stack, error) {
	return r.stacks.get(inventoryRowReadKey{scope: scope, id: stackID}, func() (*controlplane.Stack, error) {
		return r.read.GetInventoryStack(ctx, scope, stackID)
	})
}

func (a *inventoryApplication) authorizedServer(ctx context.Context, readScope controlplane.InventoryReadScope, serverID string) (*controlplane.ServerRuntime, error) {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return nil, inventoryValidationError("server_id_required", "Server ID is required")
	}
	server, err := a.read.GetInventoryServer(ctx, readScope, serverID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, inventoryNotFound("server_not_found", "Server not found")
	}
	if err != nil {
		return nil, inventoryStoreError(err)
	}
	return server, nil
}

func (a *inventoryApplication) authorize(ctx context.Context, scope inventoryScope, action InventoryAction, resourceType, resourceID string) (controlplane.InventoryReadScope, error) {
	resourceID = strings.TrimSpace(resourceID)
	decision, err := a.policy.AuthorizeInventory(ctx, InventoryAuthorization{
		TenantID: scope.tenantID, SubjectID: scope.ownerID, HouseholdOwnerID: scope.householdOwnerID,
		ResourceType: resourceType, ResourceID: resourceID, Action: action,
		OwnerVerified: scope.ownerVerified,
	})
	rowOwner := strings.TrimSpace(scope.ownerID)
	if scope.householdOwnerID != "" {
		rowOwner = scope.householdOwnerID
	}
	principalScopeMatches := decision.ReadScope.TenantID() == strings.TrimSpace(scope.tenantID) &&
		(!decision.ReadScope.IsOwnerScoped() || decision.ReadScope.OwnerSubjectID() == rowOwner) &&
		(scope.householdOwnerID == "" || decision.ReadScope.IsOwnerScoped())
	if err == nil && principalScopeMatches && decision.ReadScope.AuthorizesTarget(resourceType, resourceID) {
		return decision.ReadScope, nil
	}
	// A decision that does not cover the session's own principal is the
	// malformed/forged-decision guard and must stay fail-closed below, not be
	// softened into a recoverable session condition.
	if err == nil {
		err = errInventoryPolicyUnavailable
	}
	if errors.Is(err, tenantguard.ErrPlanRequired) {
		return controlplane.InventoryReadScope{}, &inventoryError{
			status: http.StatusForbidden, reasonCode: tenantguard.ReasonPlanRequired, message: "This needs a kombify plan",
			sessionTenantID: scope.tenantID, cause: err,
		}
	}
	if errors.Is(err, ErrInventoryAccessDenied) && scope.householdOwnerID != "" && action != InventoryActionRead {
		return controlplane.InventoryReadScope{}, &inventoryError{
			status: http.StatusForbidden, reasonCode: tenantguard.ReasonOwnerDecides, message: tenantguard.ErrOwnerDecides.Error(),
			sessionTenantID: scope.tenantID, cause: fmt.Errorf("%w: %w", err, tenantguard.ErrOwnerDecides),
		}
	}
	if errors.Is(err, ErrInventoryAccessDenied) {
		// The principal simply holds no grant. This used to be reported as a
		// dead session whenever the read carried no resource id, which cleared
		// the session cookie and told the user to sign in again — a loop that
		// cannot terminate, because signing in never creates an authorization
		// grant (live 2026-09-18: a fresh login was ended by its own first
		// request). A missing grant is a plain denial.
		return controlplane.InventoryReadScope{}, &inventoryError{
			status: http.StatusForbidden, reasonCode: "inventory_access_denied", message: "Inventory access denied",
			sessionTenantID: scope.tenantID,
			cause:           err,
		}
	}
	return controlplane.InventoryReadScope{}, &inventoryError{status: http.StatusServiceUnavailable, reasonCode: "inventory_policy_unavailable", message: "Inventory policy unavailable", cause: err}
}

func (a *inventoryApplication) projectServer(server controlplane.ServerRuntime, stack *controlplane.Stack, now time.Time) inventoryServer {
	base := (serverRuntimeHandlers{now: func() time.Time { return now }}).response(server)
	freshness := inventoryFreshnessAt(now, server.LastHeartbeatAt)
	connectionReason := safeReasonToken(server.ConnectionReasonCode)
	if connectionReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityGuard {
		connectionReason = safeReasonToken(server.ReasonCode)
	}
	if freshness.State != inventoryFresh {
		connectionReason = freshness.ReasonCode
	}
	healthReason := safeReasonToken(server.HealthReasonCode)
	if healthReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityGuard {
		healthReason = safeReasonToken(server.ReasonCode)
	}
	if base.Health.ReasonCode != "" {
		healthReason = base.Health.ReasonCode
	}
	if base.Health.State == string(serverregistry.HealthUnknown) {
		healthReason = firstNonEmptyString(freshness.ReasonCode, connectionReason, "health_unknown")
	}
	metadata := safeAnyMap(server.Metadata)
	host := safeAnyMap(metadata["host"])
	deployment := safeAnyMap(metadata["deployment"])
	addresses := inventoryAddressesFromMetadata(metadata, host)
	stackKit := inventoryStackKit{
		Name:    safeLabel(firstNonEmptyString(stringFromAnyMap(metadata, "stackkit"), stringFromAnyMap(deployment, "stackkit"), stackString(stack, "stackkit_catalog_ref"), stackString(stack, "stackkit_foundation"), stackString(stack, "stackkit")), 96),
		Version: safeLabel(firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_version"), stringFromAnyMap(deployment, "stackkit_version")), 96),
		Variant: safeLabel(firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_mode"), stringFromAnyMap(deployment, "stackkit_mode")), 64),
	}
	lifecycleReason := safeReasonToken(server.LifecycleReasonCode)
	if lifecycleReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityControlPlane {
		lifecycleReason = safeReasonToken(server.ReasonCode)
	}
	lifecycle := inventoryLifecycleProjection{
		State: safeState(server.LifecycleState, monitoringStatusUnknown), ReasonCode: lifecycleReason,
		ChangedAt: inventoryDimensionChangedAt(server.LifecycleChangedAt),
	}
	if lifecycle.ChangedAt == nil && server.DecommissionedAt != nil && lifecycle.State == string(serverregistry.LifecycleDecommissioned) {
		changedAt := server.DecommissionedAt.UTC()
		lifecycle.ChangedAt = &changedAt
	}
	desiredReason := safeReasonToken(server.DesiredReasonCode)
	if desiredReason == "" && server.SourceAuthority == controlplane.ServerEventAuthorityControlPlane {
		desiredReason = safeReasonToken(server.ReasonCode)
	}
	desired := inventoryDesiredProjection{
		State: canonicalInventoryDesiredState(server.DesiredState), ReasonCode: desiredReason,
		ChangedAt: inventoryDimensionChangedAt(server.DesiredChangedAt),
	}
	lease := inventoryLeaseProjection{State: string(vmleases.LeaseAuthorityStateUnbound)}
	if strings.TrimSpace(server.LeaseID) != "" {
		lease.ID = safeLabel(server.LeaseID, 256)
		lease.State = safeState(stringFromAnyMap(metadata, "lease_state"), "bound")
		if lifecycle.State == string(serverregistry.LifecycleDecommissioned) {
			lease.State = "released" // the server is gone, whatever its last report said
		}
	}
	cleanup := inventoryCleanupFromServer(server, metadata)
	return inventoryServer{
		ID: safeLabel(server.ID, 256), StackID: safeLabel(server.StackID, 256), Name: safeLabel(base.Name, 256),
		ObservedAt: server.LastHeartbeatAt, Freshness: freshness, InventoryRevision: maxInt64(server.InventoryRevision, 0), Addresses: addresses,
		Platform: inventoryPlatform{OS: safeLabel(firstNonEmptyString(stringFromAnyMap(host, "os"), stringFromAnyMap(metadata, "os")), 96), OSVersion: safeLabel(firstNonEmptyString(stringFromAnyMap(host, "os_version"), stringFromAnyMap(metadata, "os_version")), 128), Arch: safeLabel(firstNonEmptyString(stringFromAnyMap(host, "arch"), stringFromAnyMap(metadata, "arch")), 64)},
		StackKit: stackKit, Provider: safeProviderLabel(firstNonEmptyString(base.ProviderID, stringFromAnyMap(metadata, "provider_id"), stringFromAnyMap(metadata, "provider"))),
		Lifecycle: lifecycle, Desired: desired, Lease: lease, Cleanup: cleanup,
		Connection: inventoryObservedState{State: safeState(base.Connection.State, monitoringStatusUnknown), ReasonCode: connectionReason, ChangedAt: inventoryDimensionChangedAt(server.ConnectionChangedAt), ObservedAt: server.LastHeartbeatAt},
		Health:     inventoryObservedState{State: safeState(base.Health.State, monitoringStatusUnknown), ReasonCode: healthReason, ChangedAt: inventoryDimensionChangedAt(server.HealthChangedAt), ObservedAt: server.LastHeartbeatAt},
		Metrics:    inventoryMetricsFromHost(host, freshness),
	}
}

// inventoryMetricsFromHost projects the heartbeat host figures with the same
// derivation the stack-operations view uses, so list_servers and
// get_stack_operations never disagree. A figure outside the freshness window is
// reported as stale without its value rather than as a current reading.
func inventoryMetricsFromHost(host map[string]any, freshness inventoryFreshness) inventoryResourceMetrics {
	qualify := func(metric stackMetricValue) inventoryResourceMetric {
		if freshness.State != inventoryFresh {
			if metric.Status == "ok" {
				return inventoryResourceMetric{Status: inventoryStale, Unit: metric.Unit}
			}
			return inventoryResourceMetric{Status: monitoringStatusUnknown, Unit: metric.Unit}
		}
		return inventoryResourceMetric{Status: metric.Status, Value: metric.Value, Unit: metric.Unit}
	}
	return inventoryResourceMetrics{
		CPUPercent:    qualify(metricFromAnyMaps("%", []string{"cpu_percent"}, host)),
		MemoryPercent: qualify(metricPercentFromInventory(host, nil, []string{"memory_percent"}, "memory_used_bytes", "memory_total_bytes")),
		DiskPercent:   qualify(metricPercentFromInventory(host, nil, []string{"disk_percent"}, "disk_used_bytes", "disk_total_bytes")),
		UptimeSeconds: qualify(metricFromAnyMaps("s", []string{"uptime_seconds"}, host)),
	}
}

func inventoryDimensionChangedAt(value time.Time) *time.Time {
	if value.IsZero() {
		return nil
	}
	changedAt := value.UTC()
	return &changedAt
}

func canonicalInventoryDesiredState(value string) string {
	switch safeState(value, monitoringStatusUnknown) {
	case string(serverregistry.LifecycleActive), string(serverregistry.DesiredRunning):
		return string(serverregistry.DesiredRunning)
	case string(serverregistry.DesiredStopped):
		return string(serverregistry.DesiredStopped)
	case string(serverregistry.DesiredAbsent), string(serverregistry.LifecycleDecommissioned):
		return string(serverregistry.DesiredAbsent)
	default:
		return monitoringStatusUnknown
	}
}

func inventoryCleanupFromServer(server controlplane.ServerRuntime, metadata map[string]any) inventoryCleanupProjection {
	state := safeState(stringFromAnyMap(metadata, "cleanup_state"), "not_requested")
	verified, _ := metadata["provider_absence_verified"].(bool)
	cleanupComplete, _ := metadata["cleanup_complete"].(bool)
	verifiedAt := inventoryMetadataTime(metadata, "provider_absence_verified_at")
	switch state {
	case "delete_accepted", "absence_pending", "cleanup_required", inventoryCleanupStateFailed, inventoryCleanupStateUnverified:
		verified = false
	case inventoryCleanupStateAbsent:
		// A lifecycle tombstone is not provider absence evidence. Terminal
		// absence is exposed only when the provider-control projection carries
		// both definitive evidence time and complete cleanup-graph custody.
		if !verified || !cleanupComplete || verifiedAt == nil {
			state = inventoryCleanupStateUnverified
			verified = false
		}
	case "not_requested":
		if server.DecommissionedAt != nil || safeState(server.LifecycleState, "") == "decommissioned" {
			state = inventoryCleanupStateUnverified
		}
	default:
		state, verified = inventoryCleanupStateUnverified, false
	}
	result := inventoryCleanupProjection{State: state, ProviderAbsenceVerified: verified}
	if state == inventoryCleanupStateAbsent && verified {
		result.VerifiedAt = verifiedAt
	}
	return result
}

func inventoryMetadataTime(metadata map[string]any, key string) *time.Time {
	raw := strings.TrimSpace(stringFromAnyMap(metadata, key))
	if raw == "" {
		return nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || parsed.IsZero() {
		return nil
	}
	parsed = parsed.UTC()
	return &parsed
}

// withScopedStackRows lets the projection of one row see the other services of
// its stack the reader may see, which a page need not carry: a database's
// update depends on the application it belongs to. Nothing is read until a row
// asks.
func (a *inventoryApplication) withScopedStackRows(ctx context.Context, scope controlplane.InventoryReadScope) context.Context {
	all := sync.OnceValues(func() ([]controlplane.ServiceRuntime, error) {
		rows, _, err := allInventoryServiceRows(ctx, a.read, scope, "")
		return rows, err
	})
	return withStackedResolver(ctx, &stackedResolver{rows: func(_ context.Context, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
		rows, err := all()
		if err != nil {
			return nil, err
		}
		stack := make([]controlplane.ServiceRuntime, 0, len(rows))
		for i := range rows {
			if rows[i].TenantID == tenantID && rows[i].StackID == stackID {
				stack = append(stack, rows[i])
			}
		}
		return stack, nil
	}})
}
