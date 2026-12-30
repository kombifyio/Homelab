package routes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
)

// workerConnectIdentity is the normalized identity one connect command binds.
type workerConnectIdentity struct {
	tenantID       string
	ownerID        string
	stackID        string
	leaseID        string
	serverID       string
	runtimeAgentID string
	req            workerConnectRequest
}

// connectServerApplication is the single application-level composition for
// user-facing Connect and trusted demo reconciliation. It owns the stable
// worker/server binding and one-way credential persistence; authenticated
// heartbeat/inventory routes remain the sole observation and service authority.
func (h workerRouteHandlers) connectServerApplication(ctx context.Context, command workerConnectCommand) (*workerConnectResult, error) {
	if h.wst == nil {
		return nil, fmt.Errorf("worker store is required")
	}
	identity, err := h.resolveWorkerConnectIdentity(ctx, command)
	if err != nil {
		return nil, err
	}
	serverMissing, serverNeedsEnrollment, err := h.inspectConnectServer(ctx, identity)
	if err != nil {
		return nil, err
	}
	result := &workerConnectResult{
		ServerCreated: serverMissing,
		Enrollment: workerEnrollmentContext{
			WorkerID: identity.runtimeAgentID, ServerID: identity.serverID, RuntimeAgentID: identity.runtimeAgentID,
			TenantID: identity.tenantID, OwnerID: identity.ownerID, StackID: identity.stackID,
			LeaseID: identity.leaseID, Accepted: true,
		},
	}
	workerClaim, err := h.claimConnectWorker(ctx, identity)
	if err != nil {
		return nil, err
	}
	worker := workerClaim.Worker
	result.WorkerCreated = workerClaim.Created
	if h.serverStore != nil && (serverMissing || serverNeedsEnrollment) {
		source := firstNonEmpty(command.EnrollmentSource, "connect-request")
		if err := h.projectServerEnrollmentWithMetadata(
			ctx, *worker, identity.serverID, identity.leaseID, time.Now().UTC(), source, command.EnrollmentMetadata,
		); err != nil {
			return nil, err
		}
	}
	if err := h.applyWorkerConnectCredential(ctx, command, identity, worker, result); err != nil {
		return nil, err
	}
	return result, nil
}

// resolveWorkerConnectIdentity derives the stable server and runtime agent IDs.
func (h workerRouteHandlers) resolveWorkerConnectIdentity(ctx context.Context, command workerConnectCommand) (workerConnectIdentity, error) {
	tenantID := strings.TrimSpace(command.TenantID)
	ownerID := strings.TrimSpace(command.OwnerID)
	req := normalizeWorkerConnectRequest(command.Request)
	stackID := strings.TrimSpace(req.StackID)
	leaseID := strings.TrimSpace(req.LeaseID)
	if tenantID == "" || ownerID == "" {
		return workerConnectIdentity{}, fmt.Errorf("%w: tenant and owner are required", controlplane.ErrConflict)
	}
	serverID := strings.TrimSpace(req.ServerID)
	if leaseID != "" {
		serverID = runtimeidentity.LeaseServerID(leaseID)
	}
	if serverID == "" {
		serverID = h.plannedServerIDForStack(ctx, tenantID, ownerID, stackID, false)
	}
	if serverID == "" {
		serverID = "server_" + stableRouteID(tenantID, ownerID, stackID, req.Hostname)
	}
	runtimeAgentID := strings.TrimSpace(req.RuntimeAgentID)
	if runtimeAgentID == "" {
		runtimeAgentID = "runtime_" + stableRouteID(tenantID, serverID)
	}
	return workerConnectIdentity{
		tenantID: tenantID, ownerID: ownerID, stackID: stackID, leaseID: leaseID,
		serverID: serverID, runtimeAgentID: runtimeAgentID, req: req,
	}, nil
}

// inspectConnectServer reports whether the server has no projection yet or is a
// planned one to claim, and refuses a server bound to somebody else.
func (h workerRouteHandlers) inspectConnectServer(
	ctx context.Context,
	identity workerConnectIdentity,
) (missing bool, needsEnrollment bool, err error) {
	if h.serverStore == nil {
		return false, false, nil
	}
	tenantID, ownerID, stackID := identity.tenantID, identity.ownerID, identity.stackID
	serverID, runtimeAgentID := identity.serverID, identity.runtimeAgentID
	existingServer, serverErr := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
	if errors.Is(serverErr, controlplane.ErrNotFound) {
		return true, false, nil
	}
	if serverErr != nil {
		return false, false, serverErr
	}
	if canClaimPlannedServer(*existingServer, tenantID, ownerID, stackID, serverID) {
		return false, true, nil
	}
	if err := validateServerConnectBinding(*existingServer, tenantID, ownerID, stackID, serverID, runtimeAgentID); err != nil {
		return false, false, err
	}
	return false, false, nil
}

// claimConnectWorker takes the immutable worker binding for one identity. It
// returns a claim that always carries a worker.
func (h workerRouteHandlers) claimConnectWorker(
	ctx context.Context,
	identity workerConnectIdentity,
) (*controlplane.WorkerEnrollmentClaimResult, error) {
	tenantID, ownerID, stackID, leaseID := identity.tenantID, identity.ownerID, identity.stackID, identity.leaseID
	serverID, runtimeAgentID, req := identity.serverID, identity.runtimeAgentID, identity.req
	now := time.Now().UTC()
	connectCapabilities := map[string]any{
		inventoryServerIDField:           serverID,
		workerInventoryRuntimeAgentIDKey: runtimeAgentID,
		serviceAccessModeKey:             firstNonEmpty(req.Mode, "advanced"),
		"connection_mode":                req.ConnectionMode,
		"liveness_required":              "guard_inventory",
	}
	if leaseID != "" {
		connectCapabilities[runtimeLeaseIDKey] = leaseID
	}
	// Claim the immutable tenant+worker binding before any server projection or
	// credential write. This is a declarative enrollment, not a heartbeat:
	// LastSeenAt remains nil until authenticated Guard traffic arrives.
	workerProjection := controlplane.Worker{
		ID:             runtimeAgentID,
		TenantID:       tenantID,
		StackID:        stackID,
		Hostname:       firstNonEmpty(req.Hostname, serverID),
		OS:             req.OS,
		Arch:           req.Arch,
		Status:         monthlyRuntimeEnrollmentStatusPending,
		Approved:       true,
		ApprovedAt:     &now,
		LastSeenAt:     nil,
		Type:           "runtime",
		Provider:       req.Provider,
		OwnerSubjectID: ownerID,
		Capabilities:   connectCapabilities,
	}
	enrollmentStore, ok := h.workerEnrollmentStore()
	if !ok {
		return nil, errors.New("worker enrollment store is required")
	}
	workerClaim, workerErr := enrollmentStore.ClaimWorkerEnrollment(ctx, controlplane.WorkerEnrollmentClaim{
		Binding: controlplane.WorkerEnrollmentBinding{
			TenantID: tenantID, WorkerID: runtimeAgentID, OwnerSubjectID: ownerID,
			StackID: stackID, ServerID: serverID, RuntimeAgentID: runtimeAgentID, LeaseID: leaseID,
		},
		Worker: workerProjection,
	})
	if workerErr != nil {
		return nil, workerErr
	}
	if workerClaim == nil || workerClaim.Worker == nil {
		return nil, errors.New("worker enrollment claim returned no worker")
	}
	return workerClaim, nil
}
