//nolint:goconst
package routes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/specv2"
)

type stackServerDetailsPayload struct {
	Stack      map[string]any           `json:"stack"`
	Server     stackOperationServer     `json:"server"`
	Services   []stackOperationService  `json:"services"`
	Checks     []map[string]any         `json:"checks"`
	Logs       []map[string]any         `json:"logs"`
	Health     stackServerHealth        `json:"health"`
	Monitoring stackOperationMonitoring `json:"monitoring"`
	// PrivilegedRouteDecision is the prepared settlement of a StackSpec saved
	// before the owner opt-in rule for privileged routes; absent otherwise.
	PrivilegedRouteDecision *specv2.PrivilegedRouteDecision `json:"privileged_route_decision,omitempty"`
	// SavedSetupDecision waits for the owner after a rollback that kept the
	// saved setup; absent otherwise.
	SavedSetupDecision *stacks.SavedSetupDecision `json:"saved_setup_decision,omitempty"`
	// StackSpec is the stored StackSpec v2 a change set starts from; absent for
	// a stack without one.
	StackSpec map[string]any `json:"stack_spec,omitempty"`
}

func (h stackOperationsRouteHandlers) serverDetails(e *httpx.Event) error {
	if h.stackStore == nil || h.serverStore == nil || h.serviceStore == nil || h.workerStore == nil || h.registryStore == nil || h.jobStore == nil || h.activityStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Server details authority is temporarily unavailable", map[string]any{
				"reason_code": "server_details_authority_unavailable",
				"retryable":   true,
			})
	}
	return h.serverDetailsFromStore(e)
}

func (h stackOperationsRouteHandlers) serverDetailsFromStore(e *httpx.Event) error {
	stack, ownerID, tenantID, err := h.ownedControlPlaneStack(e)
	if err != nil {
		return err
	}

	serverID := strings.TrimSpace(e.Request.PathValue("serverId"))
	if serverID == "" {
		return httpx.BadRequest(e, "Server ID is required", nil)
	}

	ctx := e.Request.Context()
	reads := newStackOperationReads(tenantID, ownerID, *stack)
	inventory, err := h.operationServerInventoryFromStoreWithReads(ctx, ownerID, tenantID, stack.ID, reads)
	if err != nil {
		return managedRuntimeInventoryUnavailable(e)
	}
	servers := inventory.Servers
	server, found := findOperationServer(servers, serverID)
	if !found {
		server, found = findOperationServer(inventory.RetiredServers, serverID)
	}
	if !found {
		return httpx.NotFound(e, "Server not found for stack")
	}

	checks := []map[string]any{}
	if server.Source == workerRegistryInventorySource && h.workerStore != nil {
		worker, err := h.workerStore.GetWorker(ctx, tenantID, serverID)
		if err != nil {
			if errors.Is(err, controlplane.ErrNotFound) {
				return httpx.NotFound(e, "Server not found")
			}
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch server", nil)
		}
		if worker.OwnerSubjectID != ownerID {
			// Another owner's server answers exactly like a missing one
			// (platform-s95wlq).
			return httpx.NotFound(e, "Server not found")
		}
		if workerStackID := strings.TrimSpace(worker.StackID); workerStackID != "" && workerStackID != stack.ID {
			return httpx.NotFound(e, "Server not found for stack")
		}
	}

	logs := h.serverLogs(ctx, tenantID, stack.ID, server)

	return httpx.Success(e, http.StatusOK, stackServerDetailsPayload{
		Stack:      stackListItemFromControlPlane(stack),
		Server:     server,
		Services:   servicesForServer(h.operationServicesFromStoreWithReads(ctx, tenantID, stack, servers, reads), server),
		Checks:     checks,
		Logs:       logs,
		Health:     server.Health,
		Monitoring: h.monitoringSummary(ctx),

		PrivilegedRouteDecision: stacks.PrivilegedRouteDecisionForStack(ctx, stack, h.jobStore),
		SavedSetupDecision:      stacks.SavedSetupDecisionForStack(stack),
		StackSpec:               stacks.StoredStackSpec(stack),
	})
}

func (h stackOperationsRouteHandlers) assignWorker(e *httpx.Event) error {
	if h.stackStore == nil || h.serverStore == nil || h.workerStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Worker assignment authority is temporarily unavailable", map[string]any{
				"reason_code": "worker_assignment_authority_unavailable",
				"retryable":   true,
			})
	}
	return h.assignWorkerFromStore(e)
}

func (h stackOperationsRouteHandlers) assignWorkerFromStore(e *httpx.Event) error {
	ownerID, authErr := requireAuth(e)
	if authErr != nil {
		return authErr
	}
	stackID := strings.TrimSpace(e.Request.PathValue("id"))
	if stackID == "" {
		return httpx.BadRequest(e, "Stack ID is required", nil)
	}
	workerID := strings.TrimSpace(e.Request.PathValue("workerId"))
	if workerID == "" {
		return httpx.BadRequest(e, "Worker ID is required", nil)
	}

	ctx := e.Request.Context()
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.assign")
	if tenantErr != nil {
		return tenantErr
	}
	stack, err := h.stackStore.GetStack(ctx, tenantID, stackID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "Stack not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Another owner's stack or worker answers exactly like a missing one
		// (platform-s95wlq).
		return httpx.NotFound(e, "Stack not found")
	}

	worker, err := h.workerStore.GetWorker(ctx, tenantID, workerID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "Worker not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch worker", nil)
	}
	if worker.OwnerSubjectID != ownerID {
		return httpx.NotFound(e, "Worker not found")
	}
	if !worker.Approved || !workerAssignmentStatusAllowed(worker.Status) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Confirm the server registration before assigning it to a stack", map[string]any{
			"worker_id": worker.ID,
		})
	}
	currentStackID := strings.TrimSpace(worker.StackID)
	if currentStackID != "" && currentStackID != stack.ID {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Worker is already assigned to another stack", map[string]any{
			"worker_id": worker.ID,
			"stack_id":  currentStackID,
		})
	}

	if _, own := nodehome.StackTakeover(stack.Config); !own && serverCapabilitiesFromWorker(*worker).holdsOwnHome() {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server already runs a home of its own; let that home join on the server's page", map[string]any{
			"worker_id":   worker.ID,
			"reason_code": "server_holds_own_home",
		})
	}

	// Another server changes a home that already runs. One that is already part
	// of it only gets its record completed.
	if currentStackID == "" && stacks.HomeRuns(stack) {
		if refusal := tenantguard.RequireChangePlan(ctx, tenantID, ownerID); refusal != nil && !h.serverOfStack(ctx, tenantID, stack.ID, *worker) {
			return refusal
		}
	}

	updated, bindErr := h.assignCanonicalWorker(ctx, tenantID, ownerID, stack.ID, "", *worker)
	if bindErr != nil {
		switch {
		case errors.Is(bindErr, controlplane.ErrNotFound):
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The worker has no canonical runtime registration to assign", map[string]any{
				"worker_id": worker.ID,
				"stack_id":  stack.ID,
			})
		case errors.Is(bindErr, controlplane.ErrConflict):
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The canonical worker runtime cannot be assigned to this stack", map[string]any{
				"worker_id": worker.ID,
				"stack_id":  stack.ID,
			})
		default:
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Canonical server assignment is unavailable; the worker was not assigned", nil)
		}
	}

	h.operationsReads.Forget(tenantID + "\x00" + ownerID + "\x00" + stack.ID)
	server := h.operationServerFromControlPlaneWorker(ctx, ownerID, stack.ID, updated)
	return httpx.Success(e, http.StatusOK, map[string]any{
		"kit_deployment_id": stack.ID,
		"worker_id":         updated.ID,
		"server":            server,
	})
}

// serverOfStack reports that the worker's server is already bound to the stack.
func (h stackOperationsRouteHandlers) serverOfStack(ctx context.Context, tenantID, stackID string, worker controlplane.Worker) bool {
	serverID, err := assignmentServerID(worker)
	if err != nil {
		return false
	}
	server, err := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
	return err == nil && server != nil && strings.TrimSpace(server.StackID) == stackID
}

// assignCanonicalWorker shares the canonical CAS authority between explicit
// assignment and a wizard first install on an already enrolled host. A
// non-empty specNodeID also binds the server to that StackSpec node, as a
// wizard join of an enrolled host does.
func (h stackOperationsRouteHandlers) assignCanonicalWorker(ctx context.Context, tenantID, ownerID, stackID, specNodeID string, worker controlplane.Worker) (*controlplane.Worker, error) {
	if worker.TenantID != tenantID || worker.OwnerSubjectID != ownerID || !worker.Approved || !workerAssignmentStatusAllowed(worker.Status) {
		return nil, fmt.Errorf("%w: worker is not approved for this owner", controlplane.ErrConflict)
	}
	if current := strings.TrimSpace(worker.StackID); current != "" && current != stackID {
		return nil, fmt.Errorf("%w: worker is already assigned", controlplane.ErrConflict)
	}
	if _, err := h.bindCanonicalWorkerRuntime(ctx, tenantID, ownerID, stackID, specNodeID, worker); err != nil {
		return nil, err
	}
	// workers.stack_id is a projection written after canonical CAS succeeds.
	// Deploy fails closed if a partial write leaves the two bindings unequal.
	worker.StackID = stackID
	return h.workerStore.UpsertWorkerHeartbeat(ctx, worker)
}

func workerAssignmentStatusAllowed(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "approved", "connected":
		return true
	default:
		return false
	}
}

func (h stackOperationsRouteHandlers) bindCanonicalWorkerRuntime(
	ctx context.Context,
	tenantID, ownerID, stackID, specNodeID string,
	worker controlplane.Worker,
) (*controlplane.ServerRuntime, error) {
	if h.serverStore == nil {
		return nil, fmt.Errorf("canonical server store is not configured")
	}
	eventStore, ok := h.serverStore.(controlplane.ServerEventStore)
	if !ok {
		return nil, fmt.Errorf("canonical server store does not support atomic events")
	}
	serverID, err := assignmentServerID(worker)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 4; attempt++ {
		current, getErr := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
		if getErr != nil {
			return nil, getErr
		}
		if validateErr := validateWorkerRuntimeAssignment(*current, worker, tenantID, ownerID, stackID); validateErr != nil {
			return nil, validateErr
		}
		if bound, boundErr := runtimeBoundToNode(*current, stackID, specNodeID); boundErr != nil || bound {
			return current, boundErr
		}
		patch := controlplane.ServerRuntime{StackID: stackID}
		evidence := map[string]any{
			"worker_id": worker.ID,
			"stack_id":  stackID,
		}
		if specNodeID != "" {
			patch.Metadata = map[string]any{"spec_node_id": specNodeID}
			evidence["spec_node_id"] = specNodeID
		}

		result, applyErr := eventStore.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID: tenantID, ServerID: serverID,
			ExpectedRevision: current.Revision, Generation: current.Generation,
			Authority: controlplane.ServerEventAuthorityControlPlane,
			Source:    "stack-worker-assignment", SourceID: "stack-operations",
			ObservedAt: time.Now().UTC(),
			Evidence:   evidence,
			Runtime:    patch,
		})
		if applyErr == nil {
			if result == nil || result.Server == nil {
				return nil, fmt.Errorf("canonical server assignment returned no bound aggregate")
			}
			if bound, _ := runtimeBoundToNode(*result.Server, stackID, specNodeID); !bound {
				return nil, fmt.Errorf("canonical server assignment returned no bound aggregate")
			}
			return result.Server, nil
		}
		if !errors.Is(applyErr, controlplane.ErrConflict) {
			return nil, applyErr
		}

		latest, retry, resolveErr := h.resolveWorkerRuntimeAssignmentConflict(
			ctx, tenantID, ownerID, stackID, specNodeID, serverID, worker, current.Revision, applyErr,
		)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if !retry {
			return latest, nil
		}
	}
	return nil, fmt.Errorf("%w: canonical worker assignment contention exceeded retry budget", controlplane.ErrConflict)
}

func (h stackOperationsRouteHandlers) resolveWorkerRuntimeAssignmentConflict(
	ctx context.Context,
	tenantID, ownerID, stackID, specNodeID, serverID string,
	worker controlplane.Worker,
	previousRevision int64,
	conflictErr error,
) (*controlplane.ServerRuntime, bool, error) {
	latest, err := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
	if err != nil {
		return nil, false, err
	}
	if err := validateWorkerRuntimeAssignment(*latest, worker, tenantID, ownerID, stackID); err != nil {
		return nil, false, err
	}
	if bound, boundErr := runtimeBoundToNode(*latest, stackID, specNodeID); boundErr != nil || bound {
		return latest, false, boundErr
	}
	if latest.Revision == previousRevision {
		return nil, false, conflictErr
	}
	return nil, true, nil
}

// runtimeBoundToNode reports whether the runtime already carries the
// assignment: the stack and, when one is named, the StackSpec node. A server
// of the stack that is already another node of it is a conflict.
func runtimeBoundToNode(runtime controlplane.ServerRuntime, stackID, specNodeID string) (bool, error) {
	if strings.TrimSpace(runtime.StackID) != stackID {
		return false, nil
	}
	if specNodeID == "" {
		return true, nil
	}
	switch current := strings.TrimSpace(stringFromAnyMap(runtime.Metadata, "spec_node_id")); current {
	case specNodeID:
		return true, nil
	case "":
		return false, nil
	default:
		return false, fmt.Errorf("%w: canonical runtime is already node %s of this stack", controlplane.ErrConflict, current)
	}
}

func assignmentServerID(worker controlplane.Worker) (string, error) {
	leaseID := strings.TrimSpace(runtimeLeaseIDFromMetadata(worker.Capabilities))
	reportedServerID := strings.TrimSpace(stringFromAny(worker.Capabilities[workerFieldServerID]))
	if leaseID != "" {
		expectedServerID := runtimeidentity.LeaseServerID(leaseID)
		if expectedServerID == "" || (reportedServerID != "" && reportedServerID != expectedServerID) {
			return "", fmt.Errorf("%w: worker lease and server identity do not match", controlplane.ErrConflict)
		}
		return expectedServerID, nil
	}
	serverID := firstNonEmpty(reportedServerID, runtimeServerIDForWorker(worker.ID))
	if serverID == "" {
		return "", fmt.Errorf("%w: worker server identity is missing", controlplane.ErrConflict)
	}
	return serverID, nil
}

func validateWorkerRuntimeAssignment(
	runtime controlplane.ServerRuntime,
	worker controlplane.Worker,
	tenantID, ownerID, stackID string,
) error {
	if runtime.TenantID != tenantID || worker.TenantID != tenantID ||
		runtime.OwnerSubjectID != ownerID || worker.OwnerSubjectID != ownerID ||
		strings.TrimSpace(runtime.WorkerID) == "" || runtime.WorkerID != worker.ID {
		return fmt.Errorf("%w: canonical runtime identity does not match worker authority", controlplane.ErrConflict)
	}
	if currentStackID := strings.TrimSpace(runtime.StackID); currentStackID != "" && currentStackID != stackID {
		return fmt.Errorf("%w: canonical runtime is already assigned to another stack", controlplane.ErrConflict)
	}
	switch serverregistry.LifecycleState(strings.ToLower(strings.TrimSpace(runtime.LifecycleState))) {
	case serverregistry.LifecycleDecommissioning, serverregistry.LifecycleDecommissioned:
		return fmt.Errorf("%w: decommissioned canonical runtime cannot be assigned", controlplane.ErrConflict)
	}
	leaseID := strings.TrimSpace(runtimeLeaseIDFromMetadata(worker.Capabilities))
	if leaseID != "" && strings.TrimSpace(runtime.LeaseID) != leaseID {
		return fmt.Errorf("%w: canonical runtime lease does not match worker", controlplane.ErrConflict)
	}
	return nil
}
