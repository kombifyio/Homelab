package orchestrator

import (
	"context"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Reuse the approved lifecycle binding at execution and intent projection; a
// queued card action cannot follow a service moved onto another worker.
func (o *Orchestrator) authorizeDeclaredServiceRuntime(ctx context.Context, req jobs.StackKitLifecycleRequest, serverID string) error {
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil {
		return err
	}
	if stack.tenantID != req.TenantID || stack.ownerID != req.OwnerID || stack.stackKitInstanceID != req.StackKitInstanceID {
		return ErrStackKitLifecycleUnavailable
	}
	binding, err := o.admitStackKitLifecycleAgentOnServer(ctx, stack, req.AgentID, serverID)
	if err != nil {
		return err
	}
	store := o.canonicalServerRuntimeStore()
	if store == nil {
		return ErrStackKitLifecycleUnavailable
	}
	runtime, err := store.GetServerRuntime(ctx, req.TenantID, serverID)
	if err != nil || runtime == nil || runtime.ID != serverID || runtime.TenantID != req.TenantID || runtime.StackID != req.StackID || runtime.OwnerSubjectID != req.OwnerID || runtime.WorkerID != binding.WorkerID {
		return ErrStackKitLifecycleUnavailable
	}
	return nil
}

func (o *Orchestrator) ConfigureApplicationOperationAuthorization(authorize func(context.Context, string, string, string) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.applicationAuthorize = authorize
}

// ConfigureApplicationConnectorRefreshAuthorization installs the current
// backend read policy used for ordinary and owner-requested reconciliation.
func (o *Orchestrator) ConfigureApplicationConnectorRefreshAuthorization(authorize func(context.Context, string, string, string) error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.connectorReadAuthorize = authorize
}

func (o *Orchestrator) authorizeApplicationOperation(ctx context.Context, tenantID, ownerID, serverID string) error {
	o.mu.RLock()
	authorize := o.applicationAuthorize
	o.mu.RUnlock()
	if authorize == nil {
		return fmt.Errorf("application operate policy is unavailable")
	}
	return authorize(ctx, tenantID, ownerID, serverID)
}

// ReviewApplicationConnector resolves the approved worker on this exact
// server before the owner can consent. It neither reserves nor dispatches a
// job. The worker's runtime agent id can differ from its registry id.
func (o *Orchestrator) ReviewApplicationConnector(ctx context.Context, req jobs.StackKitLifecycleRequest) (string, int64, error) {
	if o == nil || o.workerStore == nil || req.Connector == nil || req.AgentID == "" {
		return "", 0, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil {
		return "", 0, err
	}
	rollout := stackKitRolloutBinding(stack)
	req.StackKit, req.SpecPath = rollout.StackKit, rollout.SpecPath
	bindings, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return "", 0, err
	}
	for _, binding := range bindings {
		if binding.WorkerID != req.AgentID || binding.ServerID != req.Connector.ServerID || binding.NodeID != req.NodeID {
			continue
		}
		worker, err := o.workerStore.GetWorker(ctx, req.TenantID, binding.WorkerID)
		if err != nil || worker == nil {
			return "", 0, ErrStackKitLifecycleUnavailable
		}
		generation, ok := o.commandAuthorityGeneration(ctx, req.TenantID, *worker)
		if !ok {
			return "", 0, ErrStackKitLifecycleUnavailable
		}
		req.AgentID = binding.AgentID
		current := *req.Connector
		current.WorkerGeneration = generation
		// Check the same transport and recovery support before showing a
		// change as we require at enqueue and before dispatch.
		req.Operation = jobs.StackKitLifecycleApplicationConnector
		req.Connector = &current
		if err := o.authorizeApplicationConnector(ctx, req); err != nil {
			return "", 0, err
		}
		return req.AgentID, generation, nil
	}
	return "", 0, ErrStackKitLifecycleUnavailable
}

// Both enrollment and scheduled maintenance require a Guard that can
// recover interrupted work using signed observations.
func supportsConnectorChanges(worker *controlplane.Worker) bool {
	return advertisesStackKitCapabilities(worker, stackkitcommand.ApplicationConnectorCapability, stackkitcommand.ReviewedConnectorCapability)
}

// commandAuthorityGeneration is the worker's credential generation for
// connector authority: generation 0 counts only for a Guard whose bound host
// key it last proved, unreadable state never (controlplane.CommandAuthorityGeneration).
func (o *Orchestrator) commandAuthorityGeneration(ctx context.Context, tenantID string, worker controlplane.Worker) (int64, bool) {
	return controlplane.CommandAuthorityGeneration(worker, func() (*controlplane.WorkerIdentity, error) {
		identities, ok := o.workerStore.(controlplane.WorkerIdentityStore)
		if !ok {
			return nil, ErrStackKitLifecycleUnavailable
		}
		return identities.GetWorkerIdentity(ctx, tenantID, worker.ID)
	})
}

// Rejoin canonical backend authority before dispatch, read reconciliation and
// projection. Stored grants and caller-selected servers cannot substitute it.
func (o *Orchestrator) authorizeApplicationConnector(ctx context.Context, req jobs.StackKitLifecycleRequest) error {
	if req.Connector == nil || o.workerStore == nil {
		return ErrStackKitLifecycleUnavailable
	}
	b := req.Connector
	if b.OriginalOperationID != "" {
		o.mu.RLock()
		authorize := o.connectorReadAuthorize
		o.mu.RUnlock()
		if authorize == nil {
			return ErrStackKitLifecycleUnavailable
		}
		if err := authorize(ctx, req.TenantID, req.OwnerID, b.ServerID); err != nil {
			return err
		}
	}
	if err := o.authorizeDeclaredServiceRuntime(ctx, req, b.ServerID); err != nil {
		return err
	}
	stack, err := o.findStackForJob(ctx, req.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID})
	if err != nil {
		return err
	}
	rollout := stackKitRolloutBinding(stack)
	if rollout.SpecPath != req.SpecPath || rollout.StackKit != req.StackKit {
		return ErrStackKitLifecycleUnavailable
	}
	binding, err := o.admitStackKitLifecycleAgentOnServer(ctx, stack, req.AgentID, b.ServerID)
	if err != nil {
		return err
	}
	runtime, err := o.canonicalServerRuntimeStore().GetServerRuntime(ctx, req.TenantID, b.ServerID)
	if err != nil || runtime == nil || runtime.Generation != b.ServerGeneration || runtime.NodeID != b.NodeID || runtime.NodeID != req.NodeID || runtime.WorkerID != binding.WorkerID || runtime.LeaseID != b.LeaseID || runtime.ProviderRef != b.ProviderRef || !serverRuntimeAllowsStackDeploy(stack, *runtime, time.Now().UTC()) {
		return ErrStackKitLifecycleUnavailable
	}
	worker, err := o.workerStore.GetWorker(ctx, req.TenantID, binding.WorkerID)
	if err != nil || worker == nil {
		return ErrStackKitLifecycleUnavailable
	}
	if req.Operation == jobs.StackKitLifecycleApplicationConnector || req.Operation == jobs.StackKitLifecycleApplicationConnectorVerify {
		if !jobs.SupportsConnectorRecovery(o.StackKitCommander()) || !supportsConnectorChanges(worker) {
			return ErrStackKitLifecycleUnavailable
		}
	}
	// A key-bound Guard that was never rotated holds generation 0; it is
	// admitted only with the bound host key that the checks below require of
	// every generation (kombify-StackKits-4czp).
	if generation, admitted := o.commandAuthorityGeneration(ctx, req.TenantID, *worker); !admitted || generation != b.WorkerGeneration {
		return ErrStackKitLifecycleUnavailable
	}
	// The generation alone survives key withdrawal. This capability requires
	// the existing authenticated host-key channel and its current bound key;
	// legacy bearer observations do not grant connector execution authority.
	identities, ok := o.workerStore.(controlplane.WorkerIdentityStore)
	if !ok || worker.Capabilities["identity_binding"] != controlplane.IdentityBindingHostKey || runtime.Metadata["identity_binding"] != controlplane.IdentityBindingHostKey {
		return ErrStackKitLifecycleUnavailable
	}
	identity, err := identities.GetWorkerIdentity(ctx, req.TenantID, binding.WorkerID)
	if err != nil || identity == nil || identity.State != controlplane.WorkerIdentityBound || !identity.AcceptsThumbprint(identity.Thumbprint, time.Now().UTC()) {
		return ErrStackKitLifecycleUnavailable
	}
	if runtime.LeaseID != "" {
		lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, runtime.LeaseID)
		if err != nil || lease == nil {
			return ErrManagedRuntimeLeaseNotNativeActive
		}
		if _, ok := exactManagedRuntimeDeployEligibleRuntime(stack, runtime.LeaseID, runtime.ID, []controlplane.ServerRuntime{*runtime}, time.Now().UTC()); !ok {
			return ErrManagedRuntimeLeaseNotNativeActive
		}
	}
	return nil
}
