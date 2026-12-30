package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// JobTypeWorkloadRelocation moves PaaS workloads (Coolify projects) from one
// managed server to another. Each step runs the pinned StackKits CLI on the
// node it concerns; Homelab orders them, carries the secret-free plan
// between the nodes, and has the kombify Wallet deliver the move's transfer
// secret to both.
const JobTypeWorkloadRelocation JobType = "workload_relocation"

// JobTypeWorkloadRelocationUnwind stops the destination of an interrupted
// move and resumes its source (homelab/docs/APPLICATION-MOVE-UNWIND.md). The
// owner's unwind route claims and enqueues it.
const JobTypeWorkloadRelocationUnwind JobType = "workload_relocation_unwind"

// WorkloadRelocationUnwindStateField is the unwind job's own result field
// naming how its attempt ended; "done" means the source runs again.
const WorkloadRelocationUnwindStateField = "unwind_state"

// WorkloadRelocationResultField holds the secret-free outcome of a move.
const WorkloadRelocationResultField = "workload_relocation"

const (
	workloadRelocationPayloadField = "workload_relocation"
	// The drain waits up to two minutes for containers to stop and the
	// undrain until the restarted resources answer.
	stackKitRelocationDrainTimeout = 10 * time.Minute
	// Send backs up and shares; receive waits for the share, downloads and
	// restores. Both must return inside the command authority window, so a
	// move larger than this budget needs a detached transfer (not yet built).
	stackKitRelocationTransferTimeout = 12 * time.Minute
	// relocationResumeStatusWindow bounds the source read, its result grace
	// included, between the destination's abort and the source's resume.
	relocationResumeStatusWindow = 3 * time.Minute
)

// A transfer step and its result grace end inside its command authority
// window with the managed margin to spare.
const _ = uint64(15*time.Minute - stackKitRelocationTransferTimeout - managedStackKitResultGrace - managedStackKitAuthorityMargin)

// WorkloadRelocationNode is one side of a move, bound at enqueue from the
// stack's managed rollout and its admitted agent.
type WorkloadRelocationNode struct {
	OwnerRef           string `json:"owner_ref"`
	StackID            string `json:"stack_id"`
	StackKitInstanceID string `json:"stackkit_instance_id"`
	AgentID            string `json:"agent_id"`
	NodeID             string `json:"node_id"`
	NodeRef            string `json:"node_ref"`
	StackKit           string `json:"stackkit"`
	StackName          string `json:"stack_name"`
	WorkingDirectory   string `json:"working_directory"`
	SpecPath           string `json:"spec_path"`
}

// WorkloadRelocationRequest is the closed input of a move. A Coolify move
// names the Wallet item holding its transfer secret, never a secret value;
// the owner lists both nodes as host targets on that item. A native move
// names one installed use case or individual applications and needs no
// secret: its archive is encrypted to the destination node itself.
type WorkloadRelocationRequest struct {
	TenantID           string                 `json:"tenant_id"`
	OwnerID            string                 `json:"owner_id"`
	Engine             string                 `json:"engine,omitempty"`
	UseCase            string                 `json:"use_case,omitempty"`
	Workloads          []string               `json:"workloads,omitempty"`
	DestinationAddress string                 `json:"destination_address,omitempty"`
	Source             WorkloadRelocationNode `json:"source"`
	Destination        WorkloadRelocationNode `json:"destination"`
	Projects           []string               `json:"projects"`
	ResourceUUIDs      []string               `json:"resource_uuids,omitempty"`
	SourceAddress      string                 `json:"source_address"`
	DomainSwitches     []string               `json:"domain_switches,omitempty"`
	WalletItemID       string                 `json:"wallet_item_id"`
	WalletItemRotate   bool                   `json:"wallet_item_rotate,omitempty"`
	OwnerApproved      bool                   `json:"owner_approved"`
	TransferID         string                 `json:"transfer_id,omitempty"`
}

func ValidateWorkloadRelocationSelection(projects, uuids []string) error {
	return stackkitcommand.ValidateRelocationSelection(projects, uuids)
}

// NormalizeWorkloadRelocationRequest admits a move: two different agents of
// one owner, the projects, the source address, the Wallet item and domain switches.
// Public exposure approval is checked from authorized state before enqueue.
func NormalizeWorkloadRelocationRequest(req WorkloadRelocationRequest) (WorkloadRelocationRequest, error) {
	req.TenantID, req.OwnerID = strings.TrimSpace(req.TenantID), strings.TrimSpace(req.OwnerID)
	req.WalletItemID = strings.TrimSpace(req.WalletItemID)
	if !req.OwnerApproved {
		return req, fmt.Errorf("moving workloads stops them on the source and requires explicit Owner approval")
	}
	if req.TenantID == "" || req.OwnerID == "" {
		return req, fmt.Errorf("tenant and Owner are required")
	}
	for _, node := range []*WorkloadRelocationNode{&req.Source, &req.Destination} {
		node.StackID, node.AgentID = strings.TrimSpace(node.StackID), strings.TrimSpace(node.AgentID)
		if node.StackID == "" || node.AgentID == "" {
			return req, fmt.Errorf("source and destination each need their stack and agent")
		}
		if node.WorkingDirectory == "" {
			node.WorkingDirectory = defaultStackKitNodeWorkspace
		}
	}
	if req.Source.AgentID == req.Destination.AgentID {
		return req, fmt.Errorf("source and destination must be different servers")
	}
	if req.Engine == RelocationEngineNative {
		return normalizeNativeWorkloadRelocationRequest(req)
	}
	if req.Engine != "" && req.Engine != RelocationEngineCoolify {
		return req, fmt.Errorf("relocation engine %q is unsupported", req.Engine)
	}
	if req.UseCase != "" || len(req.Workloads) != 0 || req.DestinationAddress != "" {
		return req, fmt.Errorf("use cases and applications move with the native engine")
	}
	projects := make([]string, 0, len(req.Projects))
	for _, project := range req.Projects {
		projects = append(projects, strings.TrimSpace(project))
	}
	req.Projects = projects
	for i, uuid := range req.ResourceUUIDs {
		req.ResourceUUIDs[i] = strings.TrimSpace(uuid)
	}
	if (len(req.Projects) == 0) == (len(req.ResourceUUIDs) == 0) {
		return req, fmt.Errorf("select either whole projects or individual resource UUIDs")
	}
	if err := stackkitcommand.ValidateRelocationSelection(req.Projects, req.ResourceUUIDs); err != nil {
		return req, err
	}
	address, err := stackkitcommand.NormalizeRelocationHost(req.SourceAddress)
	if err != nil {
		return req, err
	}
	req.SourceAddress = address
	if !stackkitcommand.ValidWalletItemRef(req.WalletItemID) {
		return req, fmt.Errorf("a move requires the Wallet item id (itm_...) of its transfer secret")
	}
	if len(req.DomainSwitches) > 64 {
		return req, fmt.Errorf("too many relocation domain switches")
	}
	switches := make([]string, 0, len(req.DomainSwitches))
	for _, value := range req.DomainSwitches {
		oldHost, newHost, err := stackkitcommand.ParseRelocationDomainSwitch(value)
		if err != nil {
			return req, err
		}
		switches = append(switches, oldHost+"="+newHost)
	}
	req.DomainSwitches = switches
	// The step requests carry the rest of the validation: projects for plan.
	if _, err := NormalizeStackKitLifecycleRequest(req.step(req.Source, stackKitStepRelocatePlan)); err != nil {
		return req, err
	}
	return req, nil
}

// normalizeNativeWorkloadRelocationRequest admits a native move: one
// installed use case or one individual application, the exact addresses the
// two nodes reach each other on, and no Coolify inputs.
func normalizeNativeWorkloadRelocationRequest(req WorkloadRelocationRequest) (WorkloadRelocationRequest, error) {
	req.UseCase = strings.TrimSpace(req.UseCase)
	if len(req.Projects) != 0 || len(req.ResourceUUIDs) != 0 || req.WalletItemID != "" || len(req.DomainSwitches) != 0 || req.WalletItemRotate {
		return req, fmt.Errorf("a native move takes no Coolify projects, Wallet item or domain switches")
	}
	if err := stackkitcommand.ValidateApplicationTransferSelection(req.UseCase, req.Workloads); err != nil {
		return req, err
	}
	if len(req.Workloads) > 1 {
		return req, fmt.Errorf("move individual applications one at a time")
	}
	for _, address := range []*string{&req.SourceAddress, &req.DestinationAddress} {
		*address = strings.TrimSpace(*address)
		if *address == "" {
			continue
		}
		peer, err := stackkitcommand.ApplicationTransferPeer(*address)
		if err != nil {
			return req, err
		}
		*address = peer
	}
	for _, node := range []WorkloadRelocationNode{req.Source, req.Destination} {
		if node.OwnerRef == "" || node.StackKitInstanceID == "" || node.NodeRef == "" {
			return req, fmt.Errorf("both nodes need their enrolled Advanced Owner and StackKit instance")
		}
	}
	if req.insideModernHomelab() {
		return req, validateModernRelocation(req)
	}
	if req.Source.OwnerRef == req.Destination.OwnerRef && req.Source.NodeRef == req.Destination.NodeRef && req.Source.StackKitInstanceID == req.Destination.StackKitInstanceID {
		return req, fmt.Errorf("source and destination must be different StackKit nodes")
	}
	return req, nil
}

func isRelocationStep(operation string) bool {
	switch operation {
	case stackKitStepRelocatePlan, stackKitStepRelocateCheck, stackKitStepRelocateDrain,
		stackKitStepRelocateUndrain, stackKitStepRelocateSend, stackKitStepRelocateReceive, stackKitStepRelocateStatus, stackKitStepRelocateAbort:
		return true
	default:
		return false
	}
}

func isRelocationTransferStep(operation string) bool {
	return operation == stackKitStepRelocateSend || operation == stackKitStepRelocateReceive
}

// validateRelocationStepRequest checks the inputs of one step; the
// stackkitcommand validation repeats it on the wire command.
func validateRelocationStepRequest(req *StackKitLifecycleRequest) error {
	if req.DryRun || req.Offline || len(req.CandidateSpecJSON) != 0 || len(req.InventoryJSON) != 0 {
		return fmt.Errorf("%s takes no dry run, offline mode, candidate or Inventory", req.Operation)
	}
	readOnly := req.Operation == stackKitStepRelocatePlan || req.Operation == stackKitStepRelocateCheck || req.Operation == stackKitStepRelocateStatus
	if !readOnly && !req.OwnerApproved {
		return fmt.Errorf("%s requires explicit Owner approval", req.Operation)
	}
	if readOnly {
		req.OwnerApproved = false
	}
	switch req.Operation {
	case stackKitStepRelocatePlan, stackKitStepRelocateSend:
		if (len(req.RelocationProjects) == 0) == (len(req.RelocationResourceUUIDs) == 0) {
			return fmt.Errorf("%s requires either Coolify projects or resource UUIDs", req.Operation)
		}
	case stackKitStepRelocateCheck, stackKitStepRelocateDrain, stackKitStepRelocateReceive:
		if err := stackkitcommand.ValidateRelocationPlan(req.RelocationPlanJSON); err != nil {
			return err
		}
	}
	if isRelocationTransferStep(req.Operation) && (req.RelocationSourceAddress == "" || !stackkitcommand.ValidWalletItemRef(req.WalletItemID)) {
		return fmt.Errorf("%s requires the source address and the move's Wallet item", req.Operation)
	}
	return nil
}

// step is the lifecycle request of one step on node: only that step's inputs.
func (req WorkloadRelocationRequest) step(node WorkloadRelocationNode, operation string) StackKitLifecycleRequest {
	step := StackKitLifecycleRequest{
		StackID: node.StackID, StackKitInstanceID: node.StackKitInstanceID, TenantID: req.TenantID, OwnerID: req.OwnerID,
		AgentID: node.AgentID, NodeID: node.NodeID, NodeRef: node.NodeRef, StackKit: node.StackKit, StackName: node.StackName,
		WorkingDirectory: node.WorkingDirectory, SpecPath: node.SpecPath, Operation: operation, OwnerApproved: true,
	}
	switch operation {
	case stackKitStepRelocatePlan:
		step.RelocationProjects, step.OwnerApproved = append([]string(nil), req.Projects...), false
		step.RelocationResourceUUIDs = append([]string(nil), req.ResourceUUIDs...)
	case stackKitStepRelocateCheck:
		step.OwnerApproved = false
	case stackKitStepRelocateSend:
		step.RelocationTransferID = req.TransferID
		step.RelocationProjects = append([]string(nil), req.Projects...)
		step.RelocationResourceUUIDs = append([]string(nil), req.ResourceUUIDs...)
		step.RelocationSourceAddress, step.WalletItemID = req.SourceAddress, req.WalletItemID
	case stackKitStepRelocateReceive:
		step.RelocationTransferID = req.TransferID
		step.RelocationSourceAddress, step.WalletItemID = req.SourceAddress, req.WalletItemID
		step.RelocationSetDomains = append([]string(nil), req.DomainSwitches...)
	case stackKitStepRelocateDrain, stackKitStepRelocateUndrain, stackKitStepRelocateAbort:
		step.RelocationTransferID = req.TransferID
	case stackKitStepRelocateStatus:
		step.RelocationTransferID = req.TransferID
		step.OwnerApproved = false
	}
	return step
}

// WorkloadRelocationPayload is the persisted job payload of a move.
func WorkloadRelocationPayload(req WorkloadRelocationRequest) (map[string]interface{}, error) {
	encoded, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var payload map[string]interface{}
	if err := json.Unmarshal(encoded, &payload); err != nil {
		return nil, err
	}
	return map[string]interface{}{workloadRelocationPayloadField: payload}, nil
}

func workloadRelocationRequestFromJob(job *Job) (WorkloadRelocationRequest, error) {
	var req WorkloadRelocationRequest
	encoded, err := json.Marshal(job.Snapshot().Payload[workloadRelocationPayloadField])
	if err != nil {
		return req, err
	}
	if err := json.Unmarshal(encoded, &req); err != nil {
		return req, fmt.Errorf("decode workload relocation payload: %w", err)
	}
	return req, nil
}

// RegisterWorkloadRelocationHandler registers the move with the lifecycle
// configuration: its sender, release and Wallet host delivery.
func RegisterWorkloadRelocationHandler(q *Queue, cfg StackKitLifecycleConfig) {
	q.RegisterHandler(JobTypeWorkloadRelocation, WorkloadRelocationHandler(cfg))
}

// WorkloadRelocationHandler runs a move: Wallet item to both nodes, then
// plan (source), check (destination), drain (source), send and receive
// together, with the destination's domain switches applied by receive. A
// failure after the drain starts the source's workloads again (undrain).
func WorkloadRelocationHandler(cfg StackKitLifecycleConfig) JobHandler {
	return func(ctx context.Context, job *Job, q *Queue) error {
		if cfg.Sender == nil {
			return NewConfigError(fmt.Errorf("typed StackKits dispatcher is not configured"))
		}
		req, err := workloadRelocationRequestFromJob(job)
		if err == nil {
			req, err = NormalizeWorkloadRelocationRequest(req)
		}
		if err != nil {
			return NewPermanentError(err)
		}
		resolveRelease := cfg.releaseResolver
		if resolveRelease == nil {
			resolveRelease = func() (*stackkitrelease.Release, error) { return relocationCandidateRelease(ctx, req) }
		}
		release, err := resolveRelease()
		if err != nil {
			return NewConfigError(err)
		}
		if release == nil {
			return NewConfigError(fmt.Errorf("pinned published StackKits release is not configured"))
		}
		if req.Engine == RelocationEngineNative {
			return runNativeWorkloadRelocation(ctx, cfg, job, q, req, *release)
		}
		return runWorkloadRelocation(ctx, cfg, job, q, req, *release)
	}
}

// ErrRelocationCommandChannelUnfenced refuses a move on a command channel that
// does not enforce the execution fence, with the reason code
// NativeMoveCommandChannelReasonCode: such a move could stop the source and
// then be neither resolved nor aborted.
var ErrRelocationCommandChannelUnfenced = errors.New("moving workloads needs a StackKits command channel that enforces the execution fence")

// RelocationCommandChannelFenced reports whether sender enforces an execution
// fence bound to the context. A move starts, resolves and aborts only then.
func RelocationCommandChannelFenced(sender StackKitCommandSender) bool {
	fenced, ok := sender.(agentcontrol.FencedSender)
	return ok && fenced.EnforcesExecutionFence()
}

func runWorkloadRelocation(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req WorkloadRelocationRequest, release stackkitrelease.Release) error {
	req.TransferID = job.ID
	outcome := map[string]interface{}{
		"projects": req.Projects, "resource_uuids": req.ResourceUUIDs, "source_stack_id": req.Source.StackID, "destination_stack_id": req.Destination.StackID,
		"source_agent_id": req.Source.AgentID, "destination_agent_id": req.Destination.AgentID,
		"domain_switches": req.DomainSwitches, "wallet_item_id": req.WalletItemID,
	}
	summary := map[string]interface{}{
		"schema_version": "homelab.workload-relocation-result/v1", WorkloadRelocationResultField: outcome,
		"relocation_request_sha256": job.Snapshot().Result["relocation_request_sha256"],
	}
	finish := func(err error) error {
		summary["success"] = err == nil
		job.replaceResult(summary)
		if err == nil {
			return nil
		}
		var config *aiProviderConfigError
		if errors.As(err, &config) {
			return NewConfigError(config.err)
		}
		return NewPermanentError(err)
	}
	if !RelocationCommandChannelFenced(cfg.Sender) {
		// The start refuses this too; a move queued around it ends here.
		outcome["reason_code"], outcome["state"] = NativeMoveCommandChannelReasonCode, RelocationStatePreflightFailed
		return finish(ErrRelocationCommandChannelUnfenced)
	}
	// Every command of the move, the rollback's included, is enqueued only
	// while this job holds its execution: a recovery may follow its loss.
	ctx = agentcontrol.WithExecutionFence(ctx, agentcontrol.ExecutionFence{TenantID: req.TenantID, JobID: job.ID, OwnerID: controlplane.ProcessExecutionOwnerID()})
	for _, node := range []WorkloadRelocationNode{req.Source, req.Destination} {
		if version := AddressedStackKitVersion(ctx, req.TenantID, node.AgentID, release); !stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinWorkloadRelocationRelease) {
			outcome["reason_code"] = "stackkits_release_too_old"
			return finish(&aiProviderConfigError{fmt.Errorf("moving workloads needs StackKits %s or newer on both servers; one runs %s", stackkitcommand.MinWorkloadRelocationRelease, version)})
		}
	}

	// 1. The move's transfer secret reaches both nodes through the Wallet.
	for _, side := range []struct {
		name string
		node WorkloadRelocationNode
	}{{"source", req.Source}, {"destination", req.Destination}} {
		base := req.step(side.node, stackKitStepRelocateUndrain)
		base.RelocationTransferID = "" // Delivery has its own operation-bound command vocabulary.
		base.WalletItemID, base.WalletItemRotate = req.WalletItemID, req.WalletItemRotate
		delivered := map[string]interface{}{}
		// Both servers take the same steps, and a command id names one command.
		target, version, err := deliverWalletItemToNode(ctx, cfg, job.ID+"-"+side.name, base, release, delivered, func(step string, percent int, message string) {
			job.setStep(step)
			q.UpdateProgress(job.ID, percent, message)
		}, nil)
		outcome[side.name+"_wallet_delivery"] = delivered
		if err != nil {
			return finish(fmt.Errorf("the move's Wallet item did not reach the %s server: %w", side.name, err))
		}
		delivered["host_target"], delivered["item_version"] = hostTargetMap(target), version
	}

	// 2. Plan on the source, check on the destination: nothing changes yet.
	job.setStep("stackkit_" + stackKitStepRelocatePlan)
	q.UpdateProgress(job.ID, 50, "Planning the move on the source server")
	plan, err := relocationPlan(ctx, cfg, job, req, release)
	if err != nil {
		return finish(err)
	}
	job.setStep("stackkit_" + stackKitStepRelocateCheck)
	q.UpdateProgress(job.ID, 55, "Checking that the move can land on the destination server")
	check, err := relocationCheck(ctx, cfg, job, req, release, plan)
	if check != nil {
		outcome["check"] = check
	}
	if err != nil {
		return finish(err)
	}

	// 3. Drain the source: from here on a failure starts it again.
	outcome["state"] = "transferring"
	outcome["transfer_id"] = job.ID
	outcome["plan_sha256"] = check.PlanSHA256
	outcome["plan_json"] = string(plan)
	outcome["release_version"] = release.Receipt().Version
	outcome["release_archive_sha256"] = release.Receipt().ArchiveSHA256
	job.replaceResult(summary)
	// Persist the existing job's two-node fence before the first drain. A
	// process loss or uncertain receive keeps that fence after lease recovery.
	syncer := q.executionSnapshotSyncer()
	if syncer == nil {
		outcome["state"] = "preflight_failed"
		return finish(fmt.Errorf("durable relocation checkpoint is unavailable"))
	}
	if err := syncer(ctx, job.Snapshot()); err != nil {
		outcome["state"] = "preflight_failed"
		return finish(fmt.Errorf("persist relocation checkpoint: %w", err))
	}
	job.setStep("stackkit_" + stackKitStepRelocateDrain)
	q.UpdateProgress(job.ID, 60, "Stopping the moving applications on the source server")
	drain := req.step(req.Source, stackKitStepRelocateDrain)
	drain.RelocationPlanJSON = plan
	var drainCommand *agentpb.StackKitCommand
	result, commandID, err := dispatchManagedDelivery(ctx, cfg.Sender, job.ID, drain, release, &drainCommand)
	if err == nil {
		var record stackkitcommand.RelocationDrain
		record, err = stackkitcommand.ParseRelocationDrain(drainCommand, result)
		if err == nil {
			outcome["drained"] = record.Resources
			if !record.Complete {
				err = fmt.Errorf("the source could not stop every moving resource")
			}
		}
		if err != nil {
			err = &typedStackKitOperationError{Operation: stackKitStepRelocateDrain, CommandID: commandID, Err: err}
		}
	}
	if err != nil {
		return finish(relocationRollback(ctx, cfg, job, q, req, release, plan, outcome, err))
	}

	// 4. Send and receive together: receive waits for the source's share.
	job.setStep("stackkit_relocate_transfer")
	q.UpdateProgress(job.ID, 70, "Moving the data from the source to the destination server")
	sendErr, receiveErr := relocationTransfer(ctx, cfg, job, req, release, plan, outcome)
	if sendErr != nil {
		outcome["send_error"] = sendErr.Error()
	}
	proof, proofErr := verifyWorkloadRelocation(ctx, cfg.Sender, req, release, job.ID, plan)
	if proofErr == nil {
		outcome["node_verification"] = proof
		receiveErr, sendErr = nil, nil
	} else {
		outcome["verification_error"] = proofErr.Error()
		if receiveErr == nil {
			receiveErr = proofErr
		}
	}
	if receiveErr != nil {
		// A lost or failed receive can follow a committed destination restore.
		// Starting the source blindly could create two writers. Both copies are
		// retained until the destination's actual state is resolved.
		outcome["state"] = "destination_verification_required"
		outcome["source_retained"] = true
		outcome["source_selected_writers_stopped"] = true
		return finish(fmt.Errorf("destination restore is unconfirmed; source data is retained and source remains stopped: %w", receiveErr))
	}

	// The destination restored and started the move; the source stays
	// stopped with nothing deleted until the owner removes it there.
	outcome["state"] = "moved"
	outcome["source_retained"] = true
	outcome["source_selected_writers_stopped"] = true
	q.UpdateProgress(job.ID, 100, "The workloads run on the destination server")
	return finish(nil)
}

func verifyWorkloadRelocation(ctx context.Context, sender StackKitCommandSender, req WorkloadRelocationRequest, release stackkitrelease.Release, transferID string, plan []byte) (map[string]any, error) {
	req.TransferID = transferID
	proof := map[string]any{}
	archive := ""
	for _, side := range []struct {
		name, phase string
		node        WorkloadRelocationNode
	}{{"source", "sent", req.Source}, {"destination", "received", req.Destination}} {
		step := req.step(side.node, stackKitStepRelocateStatus)
		step.RelocationPlanJSON = plan
		var command *agentpb.StackKitCommand
		result, _, err := dispatchManagedDelivery(ctx, sender, relocationRecoveryCommandID(transferID, side.name), step, release, &command)
		if err != nil {
			return proof, err
		}
		status, err := stackkitcommand.ParseRelocationStatus(command, result)
		if err != nil {
			return proof, err
		}
		if (status.Receipt.Phase != side.phase && !(side.name == "source" && status.Receipt.Phase == "prepared")) || side.node.OwnerRef == "" || status.Receipt.Signature.OwnerRef != side.node.OwnerRef || status.Receipt.Binding.NodeRef != side.node.NodeRef {
			return proof, fmt.Errorf("%s relocation observation differs from admitted Owner custody", side.name)
		}
		var data struct {
			ArchiveSHA256 string `json:"archive_sha256"`
		}
		if json.Unmarshal(status.Receipt.Data, &data) != nil {
			return proof, fmt.Errorf("relocation archive observation unavailable")
		}
		if archive != "" && archive != data.ArchiveSHA256 {
			return proof, fmt.Errorf("source and destination observed different encrypted archives")
		}
		archive = data.ArchiveSHA256
		proof[side.name] = status
	}
	proof["archive_sha256"] = archive
	return proof, nil
}

// ReadbackWorkloadRelocation reads existing node receipts without repeating
// a drain, transfer, restore or start.
func ReadbackWorkloadRelocation(ctx context.Context, sender StackKitCommandSender, request WorkloadRelocationRequest, id string, plan []byte, version, archive string) (map[string]any, error) {
	release, err := relocationCandidateRelease(ctx, request)
	if err != nil {
		return nil, err
	}
	if release == nil || release.Receipt().Version != version || release.Receipt().ArchiveSHA256 != archive {
		return nil, fmt.Errorf("the move's original admitted StackKits artifact is unavailable")
	}
	return verifyWorkloadRelocation(ctx, sender, request, *release, id, plan)
}

func relocationPlan(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, req WorkloadRelocationRequest, release stackkitrelease.Release) ([]byte, error) {
	var command *agentpb.StackKitCommand
	result, commandID, err := dispatchManagedDelivery(ctx, cfg.Sender, job.ID, req.step(req.Source, stackKitStepRelocatePlan), release, &command)
	if err != nil {
		return nil, err
	}
	plan, err := stackkitcommand.ParseRelocationPlan(command, result)
	if err != nil {
		return nil, &typedStackKitOperationError{Operation: stackKitStepRelocatePlan, CommandID: commandID, Err: err}
	}
	return plan, nil
}

// relocationCheck returns the destination's verdict; a blocked check is an
// error that still carries its blockers.
func relocationCheck(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, req WorkloadRelocationRequest, release stackkitrelease.Release, plan []byte) (*stackkitcommand.RelocationCheck, error) {
	step := req.step(req.Destination, stackKitStepRelocateCheck)
	step.RelocationPlanJSON = plan
	var command *agentpb.StackKitCommand
	result, commandID, dispatchErr := dispatchManagedDelivery(ctx, cfg.Sender, job.ID, step, release, &command)
	if result == nil {
		return nil, dispatchErr
	}
	check, err := stackkitcommand.ParseRelocationCheck(command, result)
	if err != nil {
		if dispatchErr != nil {
			return nil, dispatchErr
		}
		return nil, &typedStackKitOperationError{Operation: stackKitStepRelocateCheck, CommandID: commandID, Err: err}
	}
	if !check.Ready {
		return &check, fmt.Errorf("the destination server cannot take the move yet: %s", strings.Join(check.Blockers, "; "))
	}
	return &check, nil
}

// relocationTransfer runs send on the source and receive on the destination
// at the same time and returns each side's error.
func relocationTransfer(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, req WorkloadRelocationRequest, release stackkitrelease.Release, plan []byte, outcome map[string]interface{}) (sendErr, receiveErr error) {
	var verification json.RawMessage
	run := func(node WorkloadRelocationNode, operation string) error {
		var command *agentpb.StackKitCommand
		step := req.step(node, operation)
		if operation == stackKitStepRelocateReceive || operation == stackKitStepRelocateSend {
			step.RelocationPlanJSON = plan
		}
		result, commandID, err := dispatchManagedDelivery(ctx, cfg.Sender, job.ID, step, release, &command)
		if err != nil {
			return err
		}
		if err := stackkitcommand.ValidateRelocationStep(command, result); err != nil {
			return &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
		}
		if operation == stackKitStepRelocateReceive {
			verification, err = stackkitcommand.ParseRelocationRestore(command, result)
			if err != nil {
				return err
			}
		}
		return nil
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); sendErr = run(req.Source, stackKitStepRelocateSend) }()
	go func() { defer wg.Done(); receiveErr = run(req.Destination, stackKitStepRelocateReceive) }()
	wg.Wait()
	if receiveErr == nil {
		outcome["destination_verification"] = verification
	}
	return sendErr, receiveErr
}

// relocationRollback starts the drained workloads on the source again and
// reports the failure that caused it, and a failed rollback with it.
func relocationRollback(ctx context.Context, cfg StackKitLifecycleConfig, job *Job, q *Queue, req WorkloadRelocationRequest, release stackkitrelease.Release, plan []byte, outcome map[string]interface{}, cause error) error {
	q.UpdateProgress(job.ID, 90, "Verifying destination abort before resuming the source")
	proof, err := AbortWorkloadRelocation(ctx, cfg.Sender, req, job.ID, plan, release.Receipt().Version, release.Receipt().ArchiveSHA256)
	if err != nil {
		outcome["state"] = "destination_verification_required"
		outcome["source_retained"] = true
		return fmt.Errorf("%w; safe source recovery remains fenced: %v", cause, err)
	}
	outcome["state"] = "aborted"
	outcome["node_verification"] = proof
	outcome["source_retained"] = true
	outcome["source_selected_writers_stopped"] = false
	return fmt.Errorf("%w; destination permanently rejected this transfer and source running state is verified restored", cause)
}

func relocationOriginalRelease(ctx context.Context, req WorkloadRelocationRequest, version, archive string) (*stackkitrelease.Release, error) {
	release, err := relocationCandidateRelease(ctx, req)
	if err != nil {
		return nil, err
	}
	if release == nil || release.Receipt().Version != version || release.Receipt().ArchiveSHA256 != archive {
		return nil, fmt.Errorf("the move's original admitted StackKits artifact is unavailable")
	}
	return release, nil
}

// relocationRecoveryCommandID is a fresh command id under the move's job id:
// the reclaim finds, withdraws and waits for the commands of a job by it.
func relocationRecoveryCommandID(jobID, purpose string) string {
	return jobID + "-" + purpose + "-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
}

func relocationNodeStatus(ctx context.Context, sender StackKitCommandSender, req WorkloadRelocationRequest, node WorkloadRelocationNode, release stackkitrelease.Release, plan []byte, operation string) (stackkitcommand.RelocationStatusEvidence, error) {
	step := req.step(node, operation)
	step.RelocationPlanJSON = plan
	var command *agentpb.StackKitCommand
	result, _, err := dispatchManagedDelivery(ctx, sender, relocationRecoveryCommandID(req.TransferID, "recovery"), step, release, &command)
	if err != nil {
		return stackkitcommand.RelocationStatusEvidence{}, err
	}
	status, err := stackkitcommand.ParseRelocationStatus(command, result)
	if err == nil && (status.Receipt.Signature.OwnerRef != node.OwnerRef || status.Signature.OwnerRef != node.OwnerRef || status.Receipt.Binding.NodeRef != node.NodeRef) {
		err = fmt.Errorf("current relocation observation differs from admitted node custody")
	}
	return status, err
}

// AbortWorkloadRelocation releases a source only after the destination has
// durably excluded this transfer before all restore effects. Unknown effects
// remain fenced. The managed observation comes from typed authenticated Guard
// delivery, never from an HTTP caller's detached proof.
func AbortWorkloadRelocation(ctx context.Context, sender StackKitCommandSender, req WorkloadRelocationRequest, id string, plan []byte, version, archive string) (map[string]any, error) {
	release, err := relocationOriginalRelease(ctx, req, version, archive)
	if err != nil {
		return nil, err
	}
	req.TransferID = id
	destination, err := relocationNodeStatus(ctx, sender, req, req.Destination, *release, plan, stackKitStepRelocateAbort)
	if err != nil {
		return nil, err
	}
	if destination.Receipt.Phase != "aborted" {
		// A valid receipt of any other phase (the data already arrived) proves
		// no exclusion: the source gets no command and stays stopped.
		return nil, fmt.Errorf("destination did not verify that this transfer is excluded")
	}
	authority := stackkitcommand.RelocationResumeAuthority{APIVersion: "stackkit.relocation-resume/v1", TransferID: id, PlanJSON: string(plan), Destination: destination, SourceOwnerRef: req.Source.OwnerRef, SourceNodeRef: req.Source.NodeRef, DestinationOwnerRef: req.Destination.OwnerRef, DestinationNodeRef: req.Destination.NodeRef}
	// The source refuses an abort observation older than five minutes, so the
	// read in between may take only part of that time.
	statusCtx, cancel := context.WithTimeout(ctx, relocationResumeStatusWindow)
	defer cancel()
	if source, statusErr := relocationNodeStatus(statusCtx, sender, req, req.Source, *release, plan, stackKitStepRelocateStatus); statusErr == nil {
		var v struct {
			Archive string `json:"archive_sha256"`
		}
		if json.Unmarshal(source.Receipt.Data, &v) != nil {
			return nil, fmt.Errorf("source archive observation is malformed")
		}
		authority.ArchiveSHA256 = v.Archive
	}
	authority.ExpiresAt = time.Now().UTC().Add(4 * time.Minute)
	envelope, err := json.Marshal(authority)
	if err != nil {
		return nil, err
	}
	source, err := relocationNodeStatus(ctx, sender, req, req.Source, *release, envelope, stackKitStepRelocateUndrain)
	if err != nil {
		return nil, err
	}
	if source.Receipt.Phase != "resumed" {
		return nil, fmt.Errorf("source did not verify resumed runtime")
	}
	return map[string]any{"source": source, "destination": destination, "outcome": "aborted", "archive_sha256": authority.ArchiveSHA256}, nil
}
func ReadbackAbortedWorkloadRelocation(ctx context.Context, sender StackKitCommandSender, req WorkloadRelocationRequest, id string, plan []byte, version, archive string) (map[string]any, error) {
	release, err := relocationOriginalRelease(ctx, req, version, archive)
	if err != nil {
		return nil, err
	}
	req.TransferID = id
	proof := map[string]any{"outcome": "aborted"}
	for _, side := range []struct {
		name, phase string
		node        WorkloadRelocationNode
	}{{"source", "resumed", req.Source}, {"destination", "aborted", req.Destination}} {
		v, err := relocationNodeStatus(ctx, sender, req, side.node, *release, plan, stackKitStepRelocateStatus)
		if err != nil {
			return nil, err
		}
		if v.Receipt.Phase != side.phase {
			return nil, fmt.Errorf("aborted relocation runtime differs")
		}
		proof[side.name] = v
	}
	return proof, nil
}
