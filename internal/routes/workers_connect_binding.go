package routes

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func canClaimPlannedServer(server controlplane.ServerRuntime, tenantID, ownerID, stackID, serverID string) bool {
	return strings.TrimSpace(server.ID) == serverID &&
		strings.TrimSpace(server.TenantID) == tenantID &&
		strings.TrimSpace(server.OwnerSubjectID) == ownerID &&
		strings.TrimSpace(server.StackID) == stackID &&
		strings.TrimSpace(server.WorkerID) == "" &&
		strings.TrimSpace(server.NodeID) == "" &&
		strings.TrimSpace(server.LifecycleState) == string(serverregistry.LifecyclePlanned)
}

func validateWorkerConnectBinding(worker controlplane.Worker, tenantID, ownerID, stackID, serverID, runtimeAgentID string) error {
	if strings.TrimSpace(worker.ID) != runtimeAgentID ||
		strings.TrimSpace(worker.TenantID) != tenantID ||
		strings.TrimSpace(worker.OwnerSubjectID) != ownerID ||
		strings.TrimSpace(worker.StackID) != stackID ||
		strings.TrimSpace(stringFromAny(worker.Capabilities["server_id"])) != serverID ||
		strings.TrimSpace(stringFromAny(worker.Capabilities["runtime_agent_id"])) != runtimeAgentID {
		return fmt.Errorf("%w: runtime agent is already bound to another tenant, owner, stack, or server", controlplane.ErrConflict)
	}
	return nil
}

func validateServerConnectBinding(server controlplane.ServerRuntime, tenantID, ownerID, stackID, serverID, runtimeAgentID string) error {
	if strings.TrimSpace(server.ID) != serverID ||
		strings.TrimSpace(server.TenantID) != tenantID ||
		strings.TrimSpace(server.OwnerSubjectID) != ownerID ||
		strings.TrimSpace(server.StackID) != stackID ||
		strings.TrimSpace(server.WorkerID) != runtimeAgentID ||
		strings.TrimSpace(server.NodeID) != serverID {
		return fmt.Errorf("%w: server is already bound to another tenant, owner, stack, or runtime agent", controlplane.ErrConflict)
	}
	return nil
}

func (h workerRouteHandlers) plannedServerIDForStack(ctx context.Context, tenantID, ownerID, stackID string, requireUnboundWorker bool) string {
	if h.serverStore == nil || strings.TrimSpace(stackID) == "" {
		return ""
	}
	servers, err := h.serverStore.ListServerRuntimesByTenant(ctx, tenantID, stackID)
	if err != nil {
		return ""
	}
	for _, server := range servers {
		// A fresh pairing grants access to an additional machine, not permission
		// to replace an incumbent worker's identity or runtime credential.
		if requireUnboundWorker && (strings.TrimSpace(server.WorkerID) != "" || strings.TrimSpace(server.LeaseID) != "") {
			continue
		}
		if server.OwnerSubjectID == ownerID && server.LifecycleState != "decommissioned" {
			return server.ID
		}
	}
	return ""
}

// validateManagedRuntimeLeaseForConnect keeps the user-facing connect route
// from minting a lease-bound agent token for an arbitrary, inactive, or
// cross-tenant lease. The configured lease lister is the authority; if it is
// absent or unavailable, the managed enrollment fails closed.
func (h workerRouteHandlers) validateManagedRuntimeLeaseForConnect(e *httpx.Event, tenantID, ownerID, stackID, leaseID string) bool {
	if h.managedRuntimeLeases == nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Managed runtime lease authority is unavailable; enrollment was not issued", nil)
		return false
	}
	inventory, ok := h.managedRuntimeLeases.(managedRuntimeLeaseInventoryLister)
	if !ok {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Managed runtime execution authority is unavailable; enrollment was not issued", nil)
		return false
	}
	records, err := inventory.ListInventoryByTenant(e.Request.Context(), strings.TrimSpace(tenantID))
	if err != nil {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Managed runtime lease authority could not be verified; enrollment was not issued", nil)
		return false
	}
	var matched *vmleases.LeaseInventoryRecord
	for index := range records {
		if strings.TrimSpace(string(records[index].Lease.ID)) != strings.TrimSpace(leaseID) {
			continue
		}
		if matched != nil {
			_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Managed runtime lease authority returned duplicate inventory; enrollment was not issued", nil)
			return false
		}
		matched = &records[index]
	}
	if matched == nil {
		_ = httpx.Forbidden(e, "Managed runtime lease was not found for this tenant")
		return false
	}
	lease := matched.Lease
	if strings.TrimSpace(lease.Subject.OrgID) != strings.TrimSpace(tenantID) ||
		!managedRuntimeLeaseVisibleToOwner(lease, tenantID, ownerID) ||
		!managedRuntimeLeaseActive(lease) ||
		!monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) ||
		strings.TrimSpace(lease.Metadata["stack_id"]) != strings.TrimSpace(stackID) {
		_ = httpx.Forbidden(e, "Managed runtime lease does not match this tenant, owner, stack, or lifecycle")
		return false
	}
	if !matched.NativeActive() {
		_ = httpx.Forbidden(e, "Managed runtime lease is not active under Homelab Runtime provider control")
		return false
	}
	return true
}
