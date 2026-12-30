package rilactionexecution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

// gatewayProof takes the Gateway's one-use claim of the issued lease and builds
// the proof the node verifies again.
func (d *StackKitDispatcher) gatewayProof(ctx context.Context, request rilaction.Request, owner, admissionDigest string) (*agentpb.RILExecutionProof, error) {
	issued, err := d.authority.IssuedLease(ctx, request, admissionDigest)
	if err != nil || !issued.Allowed || issued.Lease == "" || len(issued.Receipt) == 0 || len(issued.Effect) == 0 {
		return nil, fmt.Errorf("gateway issue denied or unavailable: %v", err)
	}
	claimed, err := d.proofGateway.RILAuthority(ctx, owner, request.TenantID, "claim", request.ActionCardID, issued.Lease, request.ExecutionID, admissionDigest)
	if err != nil || !claimed.Allowed || claimed.Claim == "" || claimed.ExecutionID != request.ExecutionID || claimed.Fence != admissionDigest || claimed.LeaseID == "" {
		return nil, fmt.Errorf("gateway claim denied or mismatched: %v", err)
	}
	proof := &agentpb.RILExecutionProof{LeaseJws: issued.Lease, ClaimJws: claimed.Claim, ReceiptJson: issued.Receipt, EffectJson: issued.Effect}
	proof.ProofDigest, err = stackkitcommand.RILProofDigest(proof)
	return proof, err
}

// addressed prepares the primitive's one typed command for the release the
// worker's home has installed. It sends nothing.
func (d *StackKitDispatcher) addressed(ctx context.Context, request rilaction.Request, profile primitives.Profile, owner, worker string, proof *agentpb.RILExecutionProof) (dispatch, error) {
	release, err := jobs.TargetStackKitReleaseForStack(ctx, request.TenantID, request.StackID)
	if err != nil {
		return dispatch{}, err
	}
	if release == nil {
		return dispatch{}, fmt.Errorf("StackKits release unavailable")
	}
	if !release.RILPrimitiveSupported(profile.ID) || release.RILPrimitiveHash(profile.ID) != request.Primitive.ContractHash {
		return dispatch{}, fmt.Errorf("pinned StackKits release lacks the qualified %s primitive", profile.ID)
	}
	prepared, err := d.command(ctx, request, profile, owner, worker, *release)
	if err != nil {
		return dispatch{}, err
	}
	command := prepared.command
	command.RilExecutionProof = proof
	if err := jobs.AddressNodeStackKitRelease(ctx, request.TenantID, worker, command); err != nil {
		return dispatch{}, err
	}
	// A home keeps the release it was installed with until its owner
	// approves an update, so addressing can select an older one than
	// Homelab's own. A restart runs with it only when the Guard measured
	// the plan check, the restart contract and the respect for a recorded
	// stop in that release's signed executable.
	restart := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART
	pinned := proto.Equal(command.Release, grpcserver.StackKitReleasePinFor(*release))
	installed := restart && !pinned && jobs.NodeQualifiesRestartRelease(ctx, request.TenantID, worker, command.Release)
	if actions.IsManagedRestart(request.ActionCardID) && (profile.ID != "restart-service" ||
		!release.ManagedRestartSupported() || !pinned && !installed) {
		return dispatch{}, fmt.Errorf("automatic restart requires a release on the addressed node that is qualified to respect a stop")
	}
	if restart && (!release.VerifyExpectedPlanSupported() || !pinned && !installed) {
		return dispatch{}, fmt.Errorf("restart requires a release on the addressed node that is qualified to verify the plan")
	}
	if restart && command.Release != nil && request.ResolvedPlanHash != "" &&
		stackkitcommand.ReleaseAtLeast(command.Release.Version, stackkitcommand.MinRestartExpectedPlanRelease) {
		command.ExpectedPlanHash = request.ResolvedPlanHash
	}
	return prepared, nil
}

// checkRestart waits until it is this restart's turn and its home is idle, and
// then has the home check its applied plan. The check holds only while nothing
// that can change the home was queued since; otherwise it is repeated. The
// deadline of ctx ends the wait. Nothing on the home is changed.
func (d *StackKitDispatcher) checkRestart(ctx context.Context, request rilaction.Request, profile primitives.Profile, owner string) (restartCheck, error) {
	checked := restartCheck{worker: request.Target.RuntimeInstanceRef}
	queue, ok := d.sender.(hostActivityReader)
	if !ok {
		return checked, fmt.Errorf("the transport does not report what else its node does")
	}
	prepared, err := d.addressed(ctx, request, profile, owner, checked.worker, nil)
	if err != nil {
		return checked, err
	}
	checked.release = prepared.command.Release
	for attempt := 1; ; {
		turn, err := d.authority.RestartTurn(ctx, request)
		if err != nil {
			return checked, err
		}
		host, err := queue.HostActivitySinceForTenant(ctx, request.TenantID, checked.worker, agentcontrol.HostObservation{CommandID: checked.command})
		if err != nil {
			return checked, err
		}
		if !turn || host.Pending {
			select {
			case <-ctx.Done():
				return checked, fmt.Errorf("the node stayed busy: %w", ctx.Err())
			case <-time.After(restartIdlePoll):
			}
			continue
		}
		if checked.command != "" && !host.Changing {
			return checked, d.authority.ReadmitRestart(ctx, request, owner)
		}
		suffix := fmt.Sprintf("-verify-before-%d", attempt)
		attempt++
		if checked.evidence, ok = d.verifyService(ctx, prepared, request.ResolvedPlanHash, suffix, true); !ok {
			if ctx.Err() != nil {
				return checked, fmt.Errorf("the node did not answer the plan check: %w", ctx.Err())
			}
			return checked, fmt.Errorf("the node does not run the approved plan")
		}
		checked.command = prepared.command.CommandId + suffix
	}
}

// command builds the primitive's one typed command. The verifier keeps its
// pinned stack-scoped command; the managed service primitives send the very
// command the managed service path builds for the same operation (for an
// adopted application: its application control command), after the managed
// job's own aggregate capture. A host primitive sends the Guard's own host
// command for exactly its verb and object, addressed to the node the effect
// names.
func (d *StackKitDispatcher) command(ctx context.Context, request rilaction.Request, profile primitives.Profile, owner, worker string, release stackkitrelease.Release) (dispatch, error) {
	out := dispatch{release: release, worker: worker}
	if profile.IsHost() {
		out.command = &agentpb.StackKitCommand{CommandId: request.ExecutionID, Operation: profile.GuardOperation,
			HostTarget: primitives.InputValue(request.Inputs, profile.HostInput()), HostAction: profile.HostAction,
			LocalNodeRef: request.Target.NodeRef, TimeoutSeconds: int32(jobs.HostActionCommandTimeout / time.Second),
			Release: grpcserver.StackKitReleasePinFor(release)}
		return out, nil
	}
	operation := profile.GuardOperationFor(request.Inputs)
	if operation == agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY {
		if !release.VerifyExpectedPlanSupported() {
			return out, fmt.Errorf("pinned StackKits release lacks the qualified plan verifier")
		}
		// The verifier reads the home where the stack's binding says it lives,
		// and the StackSpec it was applied from.
		home, err := d.lifecycle.PrepareStackKitLifecycleCommand(ctx, jobs.StackKitLifecycleRequest{
			StackID: request.StackID, TenantID: request.TenantID, OwnerID: owner, AgentID: worker, Operation: jobs.StackKitLifecycleVerify,
		})
		if err != nil {
			return out, err
		}
		if home.AgentID != worker || home.StackID != request.StackID {
			return out, fmt.Errorf("prepared lifecycle request addresses another agent or stack")
		}
		out.command = &agentpb.StackKitCommand{CommandId: request.ExecutionID, Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY,
			WorkingDirectory: home.WorkingDirectory, SpecPath: home.SpecPath, OutputDirectory: "deploy", TimeoutSeconds: 240,
			StackkitInstanceId: home.StackKitInstanceID,
			Release:            grpcserver.StackKitReleasePinFor(release), Offline: true, ExpectedPlanHash: request.ResolvedPlanHash}
		return out, nil
	}
	out.effects = d.lifecycle.RILLifecycleEffects()
	lifecycleRequest := jobs.StackKitLifecycleRequest{
		StackID: request.StackID, TenantID: request.TenantID, OwnerID: owner, AgentID: worker,
		OwnerApproved: profile.Mutation,
	}
	serverID := request.Target.SiteRef
	serviceKey := primitives.InputValue(request.Inputs, primitives.InputRuntimeInstanceRef)
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START, agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP:
		lifecycleRequest.Operation = jobs.StackKitLifecycleServiceStart
		if operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP {
			lifecycleRequest.Operation = jobs.StackKitLifecycleServiceStop
		}
		lifecycleRequest.ServiceKey = serviceKey
		// The managed start or stop anchors its declared intent on the
		// service's control; its execution is the durable identity.
		serviceID, err := out.effects.DeclaredServiceControlID(ctx, request.TenantID, request.StackID, serverID, serviceKey)
		if err != nil {
			return out, err
		}
		lifecycleRequest.ServiceID, lifecycleRequest.DurableJobID, lifecycleRequest.ServiceActionDigest = serviceID, request.ExecutionID, executionDigest(request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		lifecycleRequest.Operation = jobs.StackKitLifecycleServiceRestart
		lifecycleRequest.ServiceKey = serviceKey
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL:
		// An adopted application's power action is application control of
		// its exact container, bound to the retained application binding of
		// its current aggregate head and the release this command addresses.
		serviceID, binding, err := out.effects.ApplicationControlBinding(ctx, request.TenantID, owner, request.StackID, serverID,
			primitives.InputValue(request.Inputs, primitives.InputApplicationRef), profile.ApplicationAction, release)
		if err != nil {
			return out, err
		}
		lifecycleRequest.Operation = jobs.StackKitLifecycleApplicationControl
		lifecycleRequest.ServiceKey = "smart-home"
		lifecycleRequest.Application = binding
		lifecycleRequest.ServiceID, lifecycleRequest.DurableJobID, lifecycleRequest.ServiceActionDigest = serviceID, request.ExecutionID, executionDigest(request)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		lifecycleRequest.Operation = jobs.StackKitLifecycleUpgrade
		lifecycleRequest.TargetRelease = primitives.InputValue(request.Inputs, primitives.InputTargetReleaseRef)
		approved, err := jobs.ApprovedStackKitsUpgradeTarget(lifecycleRequest.TargetRelease, release)
		if err != nil || approved != lifecycleRequest.TargetRelease {
			return out, fmt.Errorf("the update targets %s, not the published StackKits release", lifecycleRequest.TargetRelease)
		}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS, agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		lifecycleRequest.Operation = jobs.StackKitLifecycleBackupStatus
		if operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN {
			lifecycleRequest.Operation = jobs.StackKitLifecycleBackupRun
		}
		if primitives.InputValue(request.Inputs, primitives.InputBackupContractRef) != request.StackID {
			return out, fmt.Errorf("the backup contract names another stack")
		}
	default:
		return out, fmt.Errorf("unsupported Guard operation %s", operation)
	}
	prepared, err := d.lifecycle.PrepareStackKitLifecycleCommand(ctx, lifecycleRequest)
	if err != nil {
		return out, err
	}
	out.request = prepared
	if prepared.AgentID != worker || prepared.StackID != request.StackID {
		return out, fmt.Errorf("prepared lifecycle request addresses another agent or stack")
	}
	if out.intent, err = out.effects.CaptureServiceIntent(ctx, prepared); err != nil {
		return out, err
	}
	if operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL {
		// Its command and operation id are the execution (DurableJobID).
		out.command, err = jobs.ApplicationLifecycleCommand(prepared, release)
	} else {
		out.command, err = jobs.StackKitLifecycleCommand(request.ExecutionID, prepared, release)
	}
	if err != nil {
		return out, err
	}
	return out, nil
}

// executionDigest is the durable request fingerprint of a managed request
// the execution identifies (the lifecycle request's ServiceActionDigest).
func executionDigest(request rilaction.Request) string {
	sum := sha256.Sum256([]byte(request.TenantID + "\x00" + request.ActionCardID + "\x00" + request.ExecutionID))
	return hex.EncodeToString(sum[:])
}

func (d *StackKitDispatcher) reattach(ctx context.Context, tenantID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	awaiter, ok := d.sender.(tenantCommandAwaiter)
	if !ok || command == nil {
		return nil, fmt.Errorf("RIL command outcome cannot be read back")
	}
	timeout := time.Duration(command.TimeoutSeconds)*time.Second + reattachGrace
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return awaiter.AwaitStackKitCommandForTenant(waitCtx, tenantID, command.CommandId)
}
