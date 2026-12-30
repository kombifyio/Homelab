package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/nodehome"
)

func bindStackKitLifecycleInstance(request jobs.StackKitLifecycleRequest, stack *orchestratorStack) (jobs.StackKitLifecycleRequest, error) {
	if request.Operation == jobs.StackKitLifecycleHomeTakeover || request.WorkingDirectory != nodehome.DefaultWorkspace {
		// Every command into a folder of the owner's own names the home it is
		// for, so the node refuses it when another home lives there by now.
		bound := ""
		if stack != nil {
			bound = strings.TrimSpace(stack.stackKitInstanceID)
		}
		if bound == "" || (request.Operation == jobs.StackKitLifecycleHomeTakeover && request.StackKitInstanceID != bound) {
			return request, fmt.Errorf("%w: stack has no matching StackKits instance identity", ErrStackKitLifecycleUnavailable)
		}
		request.StackKitInstanceID = bound
		return request, nil
	}
	if request.Operation == jobs.StackKitLifecycleAdvancedTrustImport || jobs.IsAdvancedStackKitLifecycleOperation(request.Operation) {
		// The trust binding records the StackKit stack id when the stack has one.
		if stack != nil {
			request.StackKitInstanceID = strings.TrimSpace(stack.stackKitInstanceID)
		}
		return request, nil
	}
	if request.Operation == jobs.StackKitLifecycleApply && !request.DryRun {
		// The Apply stays with the home it was started for, also when another
		// home takes its place meanwhile. A home without a recorded identity
		// keeps none.
		bound := ""
		if stack != nil {
			bound = strings.TrimSpace(stack.stackKitInstanceID)
		}
		if named := strings.TrimSpace(request.StackKitInstanceID); named != "" && named != bound {
			return request, fmt.Errorf("%w: the request names another StackKits instance", ErrStackKitLifecycleUnavailable)
		}
		request.StackKitInstanceID = bound
		return request, nil
	}
	if !jobs.IsApplicationSetupOperation(request.Operation) && !jobs.IsApplicationLifecycleOperation(request.Operation) && !jobs.IsApplicationConnectorLifecycleOperation(request.Operation) && !jobs.IsStackKitServiceLifecycleOperation(request.Operation) && request.Operation != jobs.StackKitLifecycleRemove &&
		!jobs.IsStackKitBackupOperation(request.Operation) && request.Operation != jobs.StackKitLifecycleBackupRestoreAbandon && request.Operation != jobs.StackKitLifecycleHomeReach && !(request.Operation == jobs.StackKitLifecycleGenerate && request.ManagedRuntimeLeaseID != "") {
		return request, nil
	}
	if stack == nil || strings.TrimSpace(stack.stackKitInstanceID) == "" {
		return request, fmt.Errorf("%w: stack has no StackKits instance identity", ErrStackKitLifecycleUnavailable)
	}
	request.StackKitInstanceID = strings.TrimSpace(stack.stackKitInstanceID)
	return request, nil
}

// PrepareStackKitLifecycleCommand binds an operator lifecycle request to the
// canonical stack, its recorded rollout, its StackKits instance, the approved
// agent and the node that agent owns, exactly as EnqueueStackKitLifecycle
// does, without reserving a job. A RIL executor-bound primitive builds its one
// typed StackKits command from this request.
func (o *Orchestrator) PrepareStackKitLifecycleCommand(ctx context.Context, request jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, error) {
	if o == nil {
		return jobs.StackKitLifecycleRequest{}, ErrStackKitLifecycleUnavailable
	}
	prepared, _, _, err := o.prepareStackKitLifecycle(ctx, request)
	return prepared, err
}

func (o *Orchestrator) prepareStackKitLifecycle(ctx context.Context, request jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, *orchestratorStack, stackKitLifecycleAgentBinding, error) {
	var none stackKitLifecycleAgentBinding
	normalized, err := jobs.NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return normalized, nil, none, err
	}
	if jobs.IsAIProviderStep(normalized.Operation) {
		// The delivery steps run only inside ai_provider, which supplies the
		// Wallet's sealed envelope and its delivering key.
		return normalized, nil, none, fmt.Errorf("%w: %s runs only as a step of %s", ErrStackKitLifecycleUnavailable, normalized.Operation, jobs.StackKitLifecycleAIProvider)
	}
	if jobs.IsSSHTrustStep(normalized.Operation) {
		return normalized, nil, none, fmt.Errorf("%w: %s runs only as a step of %s", ErrStackKitLifecycleUnavailable, normalized.Operation, jobs.StackKitLifecycleSSHTrustApply)
	}
	// These fields belong to canonical runtime admission, never the caller.
	normalized.ManagedRuntimeLeaseID, normalized.ManagedRuntimeServerID = "", ""
	stack, err := o.findStackForJob(ctx, normalized.StackID, ProvisionStackOptions{
		RequestContext: ctx,
		TenantID:       normalized.TenantID,
		OwnerID:        normalized.OwnerID,
	})
	if err != nil {
		return normalized, nil, none, err
	}
	if stack.tenantID != normalized.TenantID || stack.ownerID != normalized.OwnerID {
		return normalized, nil, none, controlplane.ErrNotFound
	}
	if err := admitHomeOperation(stack, normalized.Operation); err != nil {
		return normalized, nil, none, err
	}
	if settlementHoldsOperation(normalized.Operation, normalized.DryRun) {
		held := controlplane.RequireNoUnfinishedChange
		if normalized.Operation == jobs.StackKitLifecycleHomeReach {
			held = controlplane.RequireNoPendingSettlement // it is the open change
		}
		if err := held(stack.config); err != nil {
			return normalized, nil, none, err
		}
	}
	// Only an operation that sends the saved setup waits for a decided rollback:
	// the others, the rollback itself included, work on the setup the server holds.
	if operationAppliesSavedSetup(normalized.Operation, len(normalized.CandidateSpecJSON) > 0) {
		if err := controlplane.RequireDecidedRollback(stack.config); err != nil {
			return normalized, nil, none, err
		}
	}
	normalized = jobs.ApplyStackKitRolloutDefaults(normalized, stackKitRolloutBinding(stack), stackKitCatalogRef(stack))
	if normalized.Operation == jobs.StackKitLifecycleBackupRestoreActivate || normalized.Operation == jobs.StackKitLifecycleBackupRestoreRecover {
		actualKit := stackKitRolloutBinding(stack).StackKit
		if actualKit == "" {
			actualKit = stackKitCatalogRef(stack)
		}
		// Basement admits activation on its one node. A Modern Homelab admits
		// it on its Cloud server only (checked against the admitted agent's
		// node below); Home keeps the refusal.
		switch jobs.NormalizeStackKitRef(actualKit) {
		case jobs.DefaultBasementKitRef, "modern-homelab":
		default:
			return normalized, nil, none, ErrStackKitBackupCustodyManaged
		}
	}
	// The backup status is the one backup operation that only reads (the
	// local repository and its authenticated receipts): it costs nothing,
	// changes nothing and opens no credential the node does not already hold,
	// so it is admitted for every kit. Run, configure and restore stay with the
	// server.
	managedBackupOperation := jobs.IsStackKitBackupOperation(normalized.Operation) && !jobs.IsStackKitBackupRead(normalized.Operation)
	// A caller cannot use a Basement spelling to bypass managed backup custody.
	if (managedBackupOperation || normalized.Operation == jobs.StackKitLifecycleRestoreDrill) && stackKitRolloutBinding(stack).StackKit == "cloud-kit" && normalized.StackKit != "cloud-kit" {
		return normalized, nil, none, ErrStackKitBackupCustodyManaged
	}
	// Each server of a Modern Homelab is tested by the rules of that kit.
	if normalized.Operation == jobs.StackKitLifecycleRestoreDrill && stackKitRolloutBinding(stack).StackKit == modernHomelabKit && normalized.StackKit != modernHomelabKit {
		return normalized, nil, none, fmt.Errorf("%w: the restore test names %q, the stack runs %q", ErrStackKitLifecycleUnavailable, normalized.StackKit, modernHomelabKit)
	}
	// A backup operation addresses the kit the stack runs: a spelling of
	// another kit (a Basement spelling on a Modern Homelab stack) neither
	// reaches the Basement-only operations nor reads another kit's facts.
	if jobs.IsStackKitBackupOperation(normalized.Operation) {
		if bound := jobs.NormalizeStackKitRef(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack))); bound != "" && jobs.NormalizeStackKitRef(normalized.StackKit) != bound {
			return normalized, nil, none, fmt.Errorf("%w: the backup operation names %q, the stack runs %q", ErrStackKitLifecycleUnavailable, normalized.StackKit, bound)
		}
	}
	// A Modern Homelab's nodes each keep their own backup custody: a staged
	// restore is admitted on either server for its own applications, and
	// activation/recovery on the Cloud server only (checked by node below).
	// Run and configure stay with the servers' own schedules there, as on a
	// Cloud Kit.
	modernStagedRestore := jobs.NormalizeStackKitRef(normalized.StackKit) == "modern-homelab" &&
		(normalized.Operation == jobs.StackKitLifecycleBackupRestore ||
			normalized.Operation == jobs.StackKitLifecycleBackupRestoreActivate ||
			normalized.Operation == jobs.StackKitLifecycleBackupRestoreRecover)
	if managedBackupOperation &&
		normalized.StackKit != jobs.DefaultBasementKitRef && !modernStagedRestore {
		// Typed activation is native node custody, not admission to bypass the
		// released Advanced restore contract.
		return normalized, nil, none, ErrStackKitBackupCustodyManaged
	}
	normalized, err = bindStackKitLifecycleInstance(normalized, stack)
	if err != nil {
		return normalized, nil, none, err
	}
	binding, err := o.admitStackKitLifecycleAgent(ctx, stack, normalized.AgentID)
	if err != nil {
		return normalized, nil, none, err
	}
	if stackKitLifecycleRequiresFirstSetup(normalized) {
		if err := o.AdmitExistingServerFirstSetup(ctx, stack.tenantID, stack.ownerID, stack.id, o.serverIDForLifecycleBinding(ctx, stack, binding)); err != nil {
			return normalized, nil, none, err
		}
	}
	normalized.AgentID = binding.AgentID
	normalized.NodeID = binding.NodeID
	if normalized.Operation == jobs.StackKitLifecycleUpgrade && !normalized.DryRun {
		if err := o.requireUpgradeNotHeld(ctx, normalized); err != nil {
			return normalized, nil, none, err
		}
	}
	// The node the admitted agent owns picks the Site and channel of a
	// multi-node kit (Modern Homelab); an agent that owns none of its nodes is
	// refused here, before a job exists.
	if normalized.WizardExtend != nil && normalized.WizardExtend.ExecutionBinding != nil {
		if err := o.admitWizardExecutionNode(ctx, stack, normalized, binding); err != nil {
			return normalized, nil, none, err
		}
	} else {
		normalized.NodeRef = binding.NodeRef
		if normalized.NodeRef == modernCloudNodeRef && jobs.NormalizeStackKitRef(normalized.StackKit) == "modern-homelab" {
			// The rollout's spec path is Home's, not the member's.
			normalized.SpecPath, normalized.BoundSpecPath = modernCloudSpecPath, ""
			if normalized.Operation == jobs.StackKitLifecycleRestoreDrill {
				// The Cloud server holds no Advanced trust: Home approves its test.
				home, err := o.resolveStackKitNodeAgent(ctx, stack.tenantID, stack.ownerID, stack.id, modernHomeNodeRef)
				if err != nil {
					return normalized, nil, none, err
				}
				if home.AgentID == "" {
					return normalized, nil, none, fmt.Errorf("stack %s %w for its home server to approve the restore test", stack.id, jobs.ErrServerNotConnected)
				}
				normalized.ModernHomeAgentID = home.AgentID
			}
		}
		if err := jobs.RequireStackKitNode(normalized.StackKit, normalized.NodeRef); err != nil {
			return normalized, nil, none, fmt.Errorf("%w: %v", ErrStackKitLifecycleUnavailable, err)
		}
		if jobs.IsStackKitBackupRead(normalized.Operation) {
			// A node that makes no backup of its own is refused here, before
			// any Decision, lease or claim exists, with the node that does.
			if err := jobs.RequireBackupReadable(normalized.StackKit, normalized.NodeRef); err != nil {
				return normalized, nil, none, err
			}
		}
		if (normalized.Operation == jobs.StackKitLifecycleBackupRestoreActivate ||
			normalized.Operation == jobs.StackKitLifecycleBackupRestoreRecover) &&
			jobs.NormalizeStackKitRef(normalized.StackKit) == "modern-homelab" &&
			normalized.NodeRef != modernCloudNodeRef {
			// Only the Cloud server activates a staged restore; Home's
			// activation stays refused (its restore authority does not yet
			// know the Modern Home node).
			return normalized, nil, none, ErrStackKitBackupCustodyManaged
		}
	}
	return normalized, stack, binding, nil
}

// stackKitLifecycleRequiresFirstSetup reports a lifecycle operation that can
// mutate a host without its own adoption or home-takeover consent boundary.
func stackKitLifecycleRequiresFirstSetup(req jobs.StackKitLifecycleRequest) bool {
	if req.DryRun || jobs.IsStackKitObservationOperation(req.Operation) {
		return false
	}
	switch {
	case jobs.IsApplicationLifecycleOperation(req.Operation),
		jobs.IsApplicationConnectorLifecycleOperation(req.Operation),
		req.Operation == jobs.StackKitLifecycleApplicationHomeGraphAdopt,
		req.Operation == jobs.StackKitLifecycleApplicationHomeGraphSync,
		req.Operation == jobs.StackKitLifecycleOwnApplication,
		req.Operation == jobs.StackKitLifecycleHomeTakeover,
		req.Operation == jobs.StackKitLifecycleSSHTrustRecipient,
		req.Operation == jobs.StackKitLifecycleBackupTargetRecipient:
		return false
	default:
		return true
	}
}

func (o *Orchestrator) serverIDForLifecycleBinding(ctx context.Context, stack *orchestratorStack, binding stackKitLifecycleAgentBinding) string {
	if serverID := strings.TrimSpace(binding.ServerID); serverID != "" {
		return serverID
	}
	store := o.canonicalServerRuntimeStore()
	if store == nil || stack == nil || strings.TrimSpace(binding.WorkerID) == "" {
		return ""
	}
	servers, err := store.ListServerRuntimesByTenant(ctx, stack.tenantID, stack.id)
	if err != nil {
		return ""
	}
	for _, server := range servers {
		if server.OwnerSubjectID == stack.ownerID && server.WorkerID == binding.WorkerID &&
			server.DecommissionedAt == nil && server.DesiredState != "decommissioned" {
			return server.ID
		}
	}
	return ""
}
