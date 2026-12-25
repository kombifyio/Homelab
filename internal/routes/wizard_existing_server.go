package routes

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/layout"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// NewWizardExistingServers connects first installation, and a join of an
// enrolled host as a new node, to the same canonical CAS assignment used by
// the operations route. It never enrolls a new host.
func NewWizardExistingServers(stores StackOperationsRouteStores) stacks.WizardExistingServers {
	return wizardExistingServers{stackOperationsRouteHandlers{
		stackStore: stores.Stacks, serverStore: stores.Servers, workerStore: stores.Workers,
	}}
}

type wizardExistingServers struct{ operations stackOperationsRouteHandlers }

func (a wizardExistingServers) Resolve(ctx context.Context, req stacks.WizardExistingServerRequest) error {
	_, err := a.resolve(ctx, req)
	return err
}

func (a wizardExistingServers) resolve(ctx context.Context, req stacks.WizardExistingServerRequest) (*controlplane.Worker, error) {
	h := a.operations
	if h.serverStore == nil || h.workerStore == nil || h.stackStore == nil {
		return nil, fmt.Errorf("canonical assignment stores are unavailable")
	}
	if req.TenantID == "" || req.OwnerID == "" || req.StackID == "" || req.ServerID == "" {
		return nil, controlplane.ErrConflict
	}
	server, err := h.serverStore.GetServerRuntime(ctx, req.TenantID, req.ServerID)
	if err != nil {
		return nil, err
	}
	if server.TenantID != req.TenantID || server.OwnerSubjectID != req.OwnerID {
		return nil, controlplane.ErrNotFound
	}
	// A join takes a bare server: never one that already serves this or
	// another deployment, except the node this same join already bound.
	if req.SpecNodeID != "" && strings.TrimSpace(server.StackID) != "" {
		if bound, err := runtimeBoundToNode(*server, req.StackID, req.SpecNodeID); err != nil || !bound ||
			stringFromAnyMap(server.Metadata, "spec_node_id") != req.SpecNodeID {
			return nil, controlplane.ErrConflict
		}
	}
	// Managed leased machines retain provider custody; this lane binds an
	// existing self-owned server, never reassigns a provider lease.
	if server.LeaseID != "" || strings.TrimSpace(server.WorkerID) == "" ||
		stringFromAnyMap(server.Metadata, "server_node_role") == "substrate" {
		return nil, controlplane.ErrConflict
	}
	worker, err := h.workerStore.GetWorker(ctx, req.TenantID, server.WorkerID)
	if err != nil {
		return nil, err
	}
	if worker.Type == "substrate" || !workerWaitsForItsOwner(ctx, *worker, req.OwnerID) && (!worker.Approved || !workerAssignmentStatusAllowed(worker.Status)) ||
		(worker.StackID != "" && worker.StackID != req.StackID) ||
		!orchestrator.GuardRuntimeDeployEligible(*server, time.Now().UTC()) {
		return nil, controlplane.ErrConflict
	}
	// The worker row is a projection of the same binding: a join refuses a
	// worker some deployment already claims, unless this join bound it.
	if req.SpecNodeID != "" && strings.TrimSpace(worker.StackID) != "" && strings.TrimSpace(server.StackID) != req.StackID {
		return nil, controlplane.ErrConflict
	}
	if err := validateWorkerRuntimeAssignment(*server, *worker, req.TenantID, req.OwnerID, req.StackID); err != nil {
		return nil, err
	}
	// The node refuses a second home beside one its owner installed.
	if serverCapabilitiesFromWorker(*worker).holdsOwnHome() {
		return nil, controlplane.ErrConflict
	}
	canonicalID, err := assignmentServerID(*worker)
	if err != nil || canonicalID != req.ServerID {
		return nil, controlplane.ErrConflict
	}
	return worker, nil
}

// Release returns a server this founding run bound to the stack to the owner
// as a bare server. It is used only to undo the first assignment of a
// two-server founding when the second one fails, before any rollout.
func (a wizardExistingServers) Release(ctx context.Context, req stacks.WizardExistingServerRequest) error {
	releaser, ok := a.operations.serverStore.(controlplane.ServerBindingReleaser)
	if !ok {
		return fmt.Errorf("canonical server store cannot release a binding")
	}
	return releaser.ReleaseStackServerBinding(ctx, req.TenantID, req.OwnerID, req.StackID, req.ServerID)
}

// SiteKind reports where the server is as its enrollment recorded it: "home"
// for an owner-declared local server, "cloud" for a cloud VPS, "" otherwise.
func (a wizardExistingServers) SiteKind(ctx context.Context, req stacks.WizardExistingServerRequest) (string, error) {
	if a.operations.serverStore == nil {
		return "", fmt.Errorf("canonical assignment stores are unavailable")
	}
	server, err := a.operations.serverStore.GetServerRuntime(ctx, req.TenantID, req.ServerID)
	if err != nil {
		return "", err
	}
	if server.TenantID != req.TenantID || server.OwnerSubjectID != req.OwnerID {
		return "", controlplane.ErrNotFound
	}
	switch serverregistry.NormalizeRuntimeTarget(server.RuntimeTarget).EnvironmentClass {
	case serverregistry.EnvironmentLocal:
		return layout.SiteKindHome, nil
	case serverregistry.EnvironmentCloud:
		return layout.SiteKindCloud, nil
	}
	return "", nil
}

// PublicIPv4 reads the server's public IPv4 from its runtime record: lease
// addresses first, then the Guard-observed host addresses.
func (a wizardExistingServers) PublicIPv4(ctx context.Context, req stacks.WizardExistingServerRequest) (netip.Addr, bool, error) {
	if a.operations.serverStore == nil {
		return netip.Addr{}, false, fmt.Errorf("canonical assignment stores are unavailable")
	}
	server, err := a.operations.serverStore.GetServerRuntime(ctx, req.TenantID, req.ServerID)
	if err != nil {
		return netip.Addr{}, false, err
	}
	if server.TenantID != req.TenantID || server.OwnerSubjectID != req.OwnerID {
		return netip.Addr{}, false, controlplane.ErrNotFound
	}
	address, ok := jobs.ServerPublicIPv4(server.Metadata)
	return address, ok, nil
}

// workerWaitsForItsOwner reports a server its owner connected without a
// homelab. It waits for them, and no page asks: choosing it for a homelab is
// the answer. An agent's choice is none.
func workerWaitsForItsOwner(ctx context.Context, worker controlplane.Worker, ownerID string) bool {
	return !preenrollment.AgentCall(ctx) && !worker.Approved && strings.EqualFold(strings.TrimSpace(worker.Status), "pending") && ownerID != "" && worker.OwnerSubjectID == ownerID
}

func (a wizardExistingServers) Assign(ctx context.Context, req stacks.WizardExistingServerRequest) error {
	worker, err := a.resolve(ctx, req)
	if err != nil {
		return err
	}
	stack, err := a.operations.stackStore.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return err
	}
	if stack.OwnerSubjectID != req.OwnerID || stack.TenantID != req.TenantID {
		return controlplane.ErrNotFound
	}
	if workerWaitsForItsOwner(ctx, *worker, req.OwnerID) {
		if worker, err = a.operations.workerStore.ApproveWorker(ctx, req.TenantID, worker.ID, req.OwnerID, time.Now().UTC()); err != nil {
			return err
		}
	}
	_, err = a.operations.assignCanonicalWorker(ctx, req.TenantID, req.OwnerID, req.StackID, req.SpecNodeID, *worker)
	return err
}
