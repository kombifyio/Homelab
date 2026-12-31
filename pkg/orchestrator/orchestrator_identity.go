package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

var ErrIdentityServerOffline = errors.New("identity controller is offline")

// ErrOwnerRecoveryUnsupported means the installed Guard or its StackKits release
// is too old for the owner recovery operations.
var ErrOwnerRecoveryUnsupported = errors.New("the installed Guard or StackKits does not support owner recovery")

// IdentityOperationError is an identity operation the server refused. ReasonCode
// is one of the fixed agent link codes, empty for every other answer.
type IdentityOperationError struct {
	ExitCode   int32
	ReasonCode string
}

func (e *IdentityOperationError) Error() string {
	if e.ReasonCode == "" {
		return fmt.Sprintf("StackKits identity operation failed (exit code %d)", e.ExitCode)
	}
	return fmt.Sprintf("StackKits identity operation failed (exit code %d, %s)", e.ExitCode, e.ReasonCode)
}

// StackKitIdentityCommandRequest is the closed synchronous identity operation
// admitted for one exact Owner-owned StackKit runtime.
type StackKitIdentityCommandRequest struct {
	TenantID             string
	OwnerID              string
	DeploymentID         string
	Operation            agentpb.StackKitOperation
	OwnerApproved        bool
	HouseholdUsername    string
	HouseholdEmail       string
	HouseholdDisplayName string
	// HouseholdApps are node app ids; HouseholdAppsSet false means all apps.
	HouseholdApps                  []string
	HouseholdAppsSet               bool
	HouseholdApproveExpiredReissue bool
	// HouseholdPasskeyReset names a lost-phone reset of an add projection.
	HouseholdPasskeyReset       string
	HouseholdProjectionKey      string
	HouseholdProjectionRevision uint64
	HouseholdProjectionAction   string
	// Required for managed household projections. These values come from the
	// durable owner/member binding, never from an arbitrary client selector.
	// An agent link names ExpectedAgentID only: the Guard worker its Connect
	// registration (and so its Gateway key) belongs to.
	ExpectedAgentID            string
	ExpectedStackKitInstanceID string
	// AGENT_LINK_INSTALL only: the exact stackkit.home-agent-link-request/v1
	// bytes the node pins.
	AgentLinkRequest []byte
	// OWNER_RECOVERY_SETUP only: the public key of the Owner's browser and the
	// single-use ID of this attempt.
	OwnerRecoveryEnvelopeKey string
	OwnerRecoveryAttemptID   string
	// OWNER_RECOVERY_ACKNOWLEDGE only: the sealed setup being confirmed and the
	// confirmation from its envelope, or both empty for a console setup.
	OwnerRecoverySetupID      string
	OwnerRecoveryConfirmation string
}

type StackKitIdentityTarget struct {
	AgentID, StackKitInstanceID string
	// ServerID is empty for an old binding without a canonical server.
	ServerID string
}

// ResolveStackKitIdentityTarget reads the exact approved runtime before the
// household service commits its target. It performs no node effect.
func (o *Orchestrator) ResolveStackKitIdentityTarget(ctx context.Context, tenantID, ownerID, deploymentID string) (StackKitIdentityTarget, error) {
	if o == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(ownerID) == "" || strings.TrimSpace(deploymentID) == "" {
		return StackKitIdentityTarget{}, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, deploymentID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return StackKitIdentityTarget{}, err
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID {
		return StackKitIdentityTarget{}, controlplane.ErrNotFound
	}
	binding, err := o.identityRuntimeAgentBinding(ctx, stack)
	if err != nil {
		return StackKitIdentityTarget{}, err
	}
	if binding.AgentID == "" || stack.stackKitInstanceID == "" {
		return StackKitIdentityTarget{}, ErrStackKitLifecycleUnavailable
	}
	return StackKitIdentityTarget{AgentID: binding.AgentID, StackKitInstanceID: stack.stackKitInstanceID, ServerID: binding.ServerID}, nil
}

type tenantIdentityCommandSender interface {
	SendStackKitCommandForTenant(context.Context, string, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error)
}

// RunStackKitIdentityCommand dispatches directly to the enrolled runtime. It
// deliberately creates no job or durable result because approved mutations
// may return a one-time activation credential.
func (o *Orchestrator) RunStackKitIdentityCommand(ctx context.Context, request StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
	if o == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.OwnerID = strings.TrimSpace(request.OwnerID)
	request.DeploymentID = strings.TrimSpace(request.DeploymentID)
	if request.TenantID == "" || request.OwnerID == "" || request.DeploymentID == "" {
		return nil, fmt.Errorf("%w: exact identity authority is required", ErrStackKitLifecycleUnavailable)
	}
	stack, err := o.findStackForJob(ctx, request.DeploymentID, ProvisionStackOptions{
		RequestContext: ctx, TenantID: request.TenantID, OwnerID: request.OwnerID,
	})
	if err != nil {
		return nil, err
	}
	if stack.tenantID != request.TenantID || stack.ownerID != request.OwnerID {
		return nil, controlplane.ErrNotFound
	}
	binding, err := o.identityRuntimeAgentBinding(ctx, stack)
	if err != nil {
		return nil, err
	}
	if err := o.identityControllerConnection(ctx, stack, binding); err != nil {
		return nil, err
	}
	// A caller that names the runtime (the household worker's legacy list and
	// remove included) is held to it exactly like a projection.
	expected := request.ExpectedAgentID != "" || request.ExpectedStackKitInstanceID != ""
	agentLink := stackkitcommand.IsAgentLinkOperation(request.Operation)
	if agentLink && (request.ExpectedAgentID == "" || request.ExpectedAgentID != binding.AgentID) {
		// A Gateway key is issued per Connect node, that is per Guard: it is
		// pinned only on that Guard's own identity runtime.
		return nil, fmt.Errorf("%w: the agent link belongs to another Guard than the identity runtime", ErrStackKitLifecycleUnavailable)
	}
	if !agentLink && (request.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT || expected) &&
		(request.ExpectedAgentID == "" || request.ExpectedStackKitInstanceID == "" ||
			request.ExpectedAgentID != binding.AgentID || request.ExpectedStackKitInstanceID != stack.stackKitInstanceID) {
		// Retain the original target even if its current inventory changed.
		// A pending/unknown first effect never authorizes another node.
		return nil, fmt.Errorf("%w: household identity runtime binding changed or missing", ErrStackKitLifecycleUnavailable)
	}
	timeoutSeconds := int32(30)
	if stackkitcommand.IsOwnerRecoveryOperation(request.Operation) {
		// Refused here, so an old installation gets a clear answer instead of a
		// command its Guard cannot run.
		if supported, err := o.guardSupportsOwnerRecovery(ctx, stack, binding); err != nil {
			return nil, err
		} else if !supported {
			return nil, ErrOwnerRecoveryUnsupported
		}
		timeoutSeconds = stackkitcommand.OwnerRecoveryTimeoutSeconds
	}
	release, err := jobs.TargetStackKitReleaseForStack(ctx, request.TenantID, request.DeploymentID)
	if err != nil || release == nil {
		return nil, fmt.Errorf("%w: pinned StackKits identity runtime is unavailable", ErrStackKitLifecycleUnavailable)
	}
	receipt := release.Receipt()
	home := jobs.ApplyStackKitRolloutDefaults(jobs.StackKitLifecycleRequest{}, stackKitRolloutBinding(stack), "")
	command := &agentpb.StackKitCommand{
		CommandId: uuid.NewString(), Operation: request.Operation,
		WorkingDirectory: home.WorkingDirectory, TimeoutSeconds: timeoutSeconds,
		Release: &agentpb.StackKitReleasePin{
			Version: receipt.Version, PlatformOs: receipt.Platform.OS, PlatformArch: receipt.Platform.Arch,
			ArchiveSha256: receipt.ArchiveSHA256, ReleaseIndexSha256: receipt.IndexSHA256,
		},
		// The identity commands read the StackSpec the rollout applied.
		SpecPath:      home.SpecPath,
		OwnerApproved: request.OwnerApproved, StackkitInstanceId: stack.stackKitInstanceID,
		HouseholdUsername: strings.TrimSpace(request.HouseholdUsername), HouseholdEmail: strings.TrimSpace(request.HouseholdEmail),
		HouseholdDisplayName: strings.TrimSpace(request.HouseholdDisplayName),
		HouseholdApps:        request.HouseholdApps, HouseholdAppsSet: request.HouseholdAppsSet,
		HouseholdApproveExpiredReissue: request.HouseholdApproveExpiredReissue,
		HouseholdPasskeyReset:          request.HouseholdPasskeyReset,
		HouseholdProjectionKey:         request.HouseholdProjectionKey,
		HouseholdProjectionRevision:    request.HouseholdProjectionRevision,
		HouseholdProjectionAction:      request.HouseholdProjectionAction,
		AgentLinkRequest:               append([]byte(nil), request.AgentLinkRequest...),
		OwnerRecoveryEnvelopeKey:       request.OwnerRecoveryEnvelopeKey,
		OwnerRecoveryAttemptId:         request.OwnerRecoveryAttemptID,
		OwnerRecoverySetupId:           request.OwnerRecoverySetupID,
		OwnerRecoveryConfirmation:      request.OwnerRecoveryConfirmation,
	}
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, err
	}
	o.mu.RLock()
	sender := o.stackKitCommander
	o.mu.RUnlock()
	if sender == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	if err := jobs.AddressNodeStackKitRelease(ctx, request.TenantID, binding.AgentID, command); err != nil {
		return nil, err
	}
	var result *agentpb.StackKitResult
	if scoped, ok := sender.(tenantIdentityCommandSender); ok {
		result, err = scoped.SendStackKitCommandForTenant(ctx, request.TenantID, binding.AgentID, command)
	} else {
		result, err = sender.SendStackKitCommand(ctx, binding.AgentID, command)
	}
	if err != nil {
		return nil, err
	}
	if err := stackkitcommand.ValidateResult(result, command); err != nil {
		return nil, err
	}
	if !result.Success {
		// A valid failed/denied envelope describes a failed effect, not a
		// successful transport operation. Never acknowledge a removal from it.
		return nil, &IdentityOperationError{ExitCode: result.ExitCode, ReasonCode: stackkitcommand.AgentLinkFailureReason(result)}
	}
	return result, nil
}

// CheckStackKitIdentityConnection returns ErrIdentityServerOffline when the
// identity runtime of an Owner's deployment is known to be offline. It performs
// no node effect.
func (o *Orchestrator) CheckStackKitIdentityConnection(ctx context.Context, tenantID, ownerID, deploymentID string) error {
	stack, binding, err := o.ownedIdentityRuntime(ctx, tenantID, ownerID, deploymentID)
	if err != nil {
		return err
	}
	return o.identityControllerConnection(ctx, stack, binding)
}

// SupportsOwnerRecovery reports whether the identity runtime of an Owner's
// deployment can set up recovery without a terminal. It performs no node effect.
func (o *Orchestrator) SupportsOwnerRecovery(ctx context.Context, tenantID, ownerID, deploymentID string) (bool, error) {
	stack, binding, err := o.ownedIdentityRuntime(ctx, tenantID, ownerID, deploymentID)
	if err != nil {
		return false, err
	}
	return o.guardSupportsOwnerRecovery(ctx, stack, binding)
}

// SupportsAgentLinkAttempts reports whether the identity runtime of an Owner's
// deployment answers numbered agent link attempts. It performs no node effect.
func (o *Orchestrator) SupportsAgentLinkAttempts(ctx context.Context, tenantID, ownerID, deploymentID string) (bool, error) {
	stack, binding, err := o.ownedIdentityRuntime(ctx, tenantID, ownerID, deploymentID)
	if err != nil {
		return false, err
	}
	if o.workerStore == nil {
		return false, ErrStackKitLifecycleUnavailable
	}
	worker, err := o.workerStore.GetWorker(ctx, stack.tenantID, binding.WorkerID)
	if err != nil {
		return false, err
	}
	return advertisesStackKitCapabilities(worker, stackkitcommand.AgentLinkAttemptCapability), nil
}

func (o *Orchestrator) ownedIdentityRuntime(ctx context.Context, tenantID, ownerID, deploymentID string) (*orchestratorStack, stackKitLifecycleAgentBinding, error) {
	if o == nil {
		return nil, stackKitLifecycleAgentBinding{}, ErrStackKitLifecycleUnavailable
	}
	stack, err := o.findStackForJob(ctx, deploymentID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenantID, OwnerID: ownerID})
	if err != nil {
		return nil, stackKitLifecycleAgentBinding{}, err
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID {
		return nil, stackKitLifecycleAgentBinding{}, controlplane.ErrNotFound
	}
	binding, err := o.identityRuntimeAgentBinding(ctx, stack)
	return stack, binding, err
}

func (o *Orchestrator) guardSupportsOwnerRecovery(ctx context.Context, stack *orchestratorStack, binding stackKitLifecycleAgentBinding) (bool, error) {
	// Without the instance the Guard cannot tell whose workspace it changes.
	if stackkitcommand.MinOwnerRecoveryRelease == "" || o.workerStore == nil || strings.TrimSpace(stack.stackKitInstanceID) == "" {
		return false, nil
	}
	worker, err := o.workerStore.GetWorker(ctx, stack.tenantID, binding.WorkerID)
	if err != nil {
		return false, err
	}
	return advertisesStackKitCapabilities(worker, stackkitcommand.OwnerRecoveryCapability, stackkitcommand.WorkspaceInstanceCapability), nil
}

func (o *Orchestrator) identityRuntimeAgentBinding(ctx context.Context, stack *orchestratorStack) (stackKitLifecycleAgentBinding, error) {
	if err := admitHomeOperation(stack, ""); err != nil {
		return stackKitLifecycleAgentBinding{}, err
	}
	bindings, err := o.approvedStackKitLifecycleAgentBindings(ctx, stack)
	if err != nil {
		return stackKitLifecycleAgentBinding{}, err
	}
	// The Home server of a Modern Homelab runs its identity; the Cloud server is
	// a member and never answers for it, also when it is the only one approved.
	modern := jobs.NormalizeStackKitRef(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack))) == modernHomelabKit
	if len(bindings) == 1 && !modern {
		return bindings[0], nil
	}
	var selected *stackKitLifecycleAgentBinding
	for index := range bindings {
		runsIdentity := strings.EqualFold(bindings[index].NodeRef, "main") || strings.EqualFold(bindings[index].NodeID, "main")
		if modern {
			runsIdentity = bindings[index].NodeRef == modernHomeNodeRef
		}
		if !runsIdentity {
			continue
		}
		if selected != nil {
			return stackKitLifecycleAgentBinding{}, fmt.Errorf("%w: identity controller binding is ambiguous", ErrStackKitLifecycleUnavailable)
		}
		candidate := bindings[index]
		selected = &candidate
	}
	if selected == nil {
		return stackKitLifecycleAgentBinding{}, fmt.Errorf("%w: identity controller binding is unavailable", ErrStackKitLifecycleUnavailable)
	}
	return *selected, nil
}

// Connection comes from the accepted Guard projection when available; legacy
// worker status is used only without a matching canonical server observation.
func (o *Orchestrator) identityControllerConnection(ctx context.Context, stack *orchestratorStack, binding stackKitLifecycleAgentBinding) error {
	if store := o.canonicalServerRuntimeStore(); store != nil {
		runtimes, err := store.ListServerRuntimesByTenant(ctx, stack.tenantID, stack.id)
		if err != nil {
			return err
		}
		for _, runtime := range runtimes {
			if runtime.WorkerID != binding.WorkerID || runtime.OwnerSubjectID != stack.ownerID {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(runtime.ConnectionState)) {
			case "offline", "disconnected":
				return ErrIdentityServerOffline
			}
			if runtime.LastHeartbeatAt != nil && time.Since(*runtime.LastHeartbeatAt) > runtimehealth.FreshHeartbeatWindow {
				return ErrIdentityServerOffline
			}
			return nil
		}
	}
	worker, err := o.workerStore.GetWorker(ctx, stack.tenantID, binding.WorkerID)
	if err != nil {
		return err
	}
	if worker != nil {
		switch strings.ToLower(strings.TrimSpace(worker.Status)) {
		case "offline", "disconnected":
			return ErrIdentityServerOffline
		}
	}
	return nil
}
