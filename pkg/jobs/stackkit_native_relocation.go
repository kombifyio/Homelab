package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Workload relocation engines. The Coolify engine moves PaaS projects with
// `stackkit relocate`; the native engine moves an installed use case or
// individual applications with the StackKits application transfer.
const (
	RelocationEngineCoolify = "coolify"
	RelocationEngineNative  = "native"
)

// TransferConfigurationOperation is the source-side Advanced catalog entry
// that projects a selection's portable public configuration. A pinned release
// must list it, in addition to the receive operation, before a native move
// dispatches anything.
const TransferConfigurationOperation = "application-transfer.configuration"

// TransferReceiveIssuer issues the application-transfer.receive capability of
// one receiving step: the exact receiving desired intent and the one source
// Owner of the move. The installation's Advanced issuer provides it through the
// pinned StackKits contract that carries the receive scope.
type TransferReceiveIssuer interface {
	IssueTransferReceive(ctx context.Context, request advancedissuer.Request, scope wire.TransferReceive) (advancedissuer.Capability, error)
}

// NativeMoveCommandChannelReasonCode is the reason a move of either engine is
// refused before anything changes when the installation's StackKits command
// channel cannot carry the move protocol (homelab/docs/APPLICATION-MOVE-UNWIND.md,
// section 5.3): today the mTLS gRPC channel of a self-hosted installation.
const NativeMoveCommandChannelReasonCode = "command_channel_unfenced"

// ErrNativeMoveCommandChannelUnfenced refuses a native move on a command
// channel without the execution fence and the durable command reads.
var ErrNativeMoveCommandChannelUnfenced = errors.New("native application moves need a StackKits command channel that enforces the execution fence and keeps durable command records")

// NativeMoveCommandChannelSupported reports whether sender carries the move
// protocol: it enforces an execution fence bound to the context (section 6)
// and reads back, withdraws and lists its durable commands (section 7).
func NativeMoveCommandChannelSupported(sender StackKitCommandSender) bool {
	if !RelocationCommandChannelFenced(sender) {
		return false
	}
	_, ok := sender.(unwindCommandStore)
	return ok
}

// Transports of a native move as the transferring checkpoint records them
// (section 5.1); the unwind's attempt deadline counts their budgets.
const (
	relocationTransportPresigned = "presigned"
	relocationTransportDirect    = "direct"
	relocationTransportInProcess = "in_process"
)

// errTransferStepUnanswered marks a step whose node answer never arrived: its
// effect is unknown and the step is never repeated.
var errTransferStepUnanswered = errors.New("the node's answer to the transfer step did not arrive")

// nativeRelocation carries one native move through its steps.
type nativeRelocation struct {
	cfg     StackKitLifecycleConfig
	job     *Job
	q       *Queue
	req     WorkloadRelocationRequest
	release stackkitrelease.Release
	receive TransferReceiveIssuer
	// modern is a move inside one Modern Homelab; nil for every move between
	// two deployments.
	modern  *modernRelocation
	outcome map[string]interface{}
	summary map[string]interface{}
	clock   unwindClock
	// keepSlot skips the deferred relay slot release (section 5.3): on a
	// fence, a shutdown, a cancellation and an epoch 0 that ends retryable.
	keepSlot bool
	// fenced marks a run that lost its execution: it writes nothing more.
	fenced bool
	// send replaces the typed dispatch (tests only).
	send func(ctx context.Context, name string, node WorkloadRelocationNode, request stackkitcommand.ApplicationTransferRequest, capability []byte) (json.RawMessage, error)
}

func validateApplicationTransferStepRequest(req *StackKitLifecycleRequest) error {
	if req.DryRun || req.Offline || len(req.CandidateSpecJSON) != 0 || len(req.InventoryJSON) != 0 || req.ExpectedSpecHash != "" {
		return fmt.Errorf("application transfer takes no dry run, offline mode, candidate, Inventory or spec hash")
	}
	request, err := stackkitcommand.DecodeApplicationTransferRequest(req.ApplicationTransferJSON)
	if err != nil {
		return err
	}
	if request.Mutating() != req.OwnerApproved {
		return fmt.Errorf("application transfer step %s requires Owner approval exactly when it changes the node", request.Step)
	}
	return nil
}

// transferStep is the lifecycle request of one native transfer step on node.
func (req WorkloadRelocationRequest) transferStep(node WorkloadRelocationNode, request stackkitcommand.ApplicationTransferRequest, capability []byte) (StackKitLifecycleRequest, error) {
	encoded, err := request.Encode()
	if err != nil {
		return StackKitLifecycleRequest{}, err
	}
	step := req.step(node, stackKitStepApplicationTransfer)
	step.OwnerApproved = request.Mutating()
	step.ApplicationTransferJSON, step.ApplicationTransferCapability = encoded, capability
	return step, nil
}

// dispatch runs one step and returns its document. A failed step still
// returns the document the CLI wrote (for example the scope a retirement
// awaits) together with the error.
func (m *nativeRelocation) dispatch(ctx context.Context, name string, node WorkloadRelocationNode, request stackkitcommand.ApplicationTransferRequest, capability []byte) (json.RawMessage, error) {
	request.APIVersion = stackkitcommand.ApplicationTransferRequestVersion
	if m.send != nil {
		return m.send(ctx, name, node, request, capability)
	}
	step, err := m.req.transferStep(node, request, capability)
	if err != nil {
		return nil, err
	}
	var command *agentpb.StackKitCommand
	result, commandID, dispatchErr := dispatchTypedStackKitOperation(ctx, m.cfg.Sender, m.job.ID+"-"+name, step, m.release, func(c *agentpb.StackKitCommand) { command = c })
	if result == nil || command == nil {
		return nil, errors.Join(errTransferStepUnanswered, dispatchErr)
	}
	evidence, parseErr := stackkitcommand.ParseApplicationTransferEvidence(command, result)
	if parseErr != nil {
		return nil, &typedStackKitOperationError{Operation: stackKitStepApplicationTransfer + "." + request.Step, CommandID: commandID, Err: errors.Join(dispatchErr, parseErr)}
	}
	if m.modern != nil && len(evidence.MemberKeyRequest) != 0 {
		m.modern.keyRequest = evidence.MemberKeyRequest
	}
	if dispatchErr != nil {
		return evidence.Document, &typedStackKitOperationError{Operation: stackKitStepApplicationTransfer + "." + request.Step, CommandID: commandID, Err: dispatchErr}
	}
	return evidence.Document, nil
}

func (m *nativeRelocation) checkpoint(ctx context.Context) error {
	if m.job.Snapshot().PersistenceSuppressed {
		detachLostExecution(m.q, m.job)
		return ErrExecutionSnapshotFenced
	}
	m.job.replaceResult(m.summary)
	syncer := m.q.executionSnapshotSyncer()
	if syncer == nil {
		return fmt.Errorf("durable relocation checkpoint is unavailable")
	}
	err := syncer(ctx, m.job.Snapshot())
	detachIfLost(m.q, m.job, err)
	return err
}

func (m *nativeRelocation) finish(err error, configuration bool) error {
	if m.fenced || (err != nil && lostExecution(err, m.job)) {
		// Cause 1, on every path of the move: a job that lost its execution
		// writes and releases nothing.
		m.fenced, m.keepSlot = true, true
		detachLostExecution(m.q, m.job)
		return NewPermanentError(err)
	}
	m.summary["success"] = err == nil
	m.job.replaceResult(m.summary)
	if err == nil {
		return nil
	}
	if configuration {
		return NewConfigError(err)
	}
	return NewPermanentError(err)
}

// issueReceive mints the receive capability of one step on the destination.
func (m *nativeRelocation) issueReceive(ctx context.Context, step, candidateSpecHash string) ([]byte, error) {
	dest, sourceOwner := m.req.Destination, m.req.Source.OwnerRef
	if m.modern != nil {
		// Only Home takes a capability, and it names Home's own Owner as the
		// source: the Cloud server has none.
		dest, sourceOwner = m.modern.home, m.modern.home.OwnerRef
	}
	capability, err := m.receive.IssueTransferReceive(ctx, advancedissuer.Request{
		TenantID: m.req.TenantID, DeploymentID: dest.StackID, StackID: dest.StackKitInstanceID, OwnerRef: dest.OwnerRef,
		Operations: []string{wire.OperationApplicationTransferReceive}, TTL: time.Duration(wire.TransferReceiveMaxLifetimeSeconds) * time.Second,
	}, wire.TransferReceive{CandidateSpecHash: candidateSpecHash, SourceOwnerRef: sourceOwner, Step: step})
	if err != nil {
		return nil, &AdvancedPrerequisiteError{Prerequisite: "the application-transfer.receive capability", Err: err}
	}
	return capability.Raw, nil
}

// issueRetirement mints the retire capability for the exact scope a node
// reported, after Core checked every field it can reconstruct itself.
func (m *nativeRelocation) issueRetirement(ctx context.Context, node WorkloadRelocationNode, scope wire.TransferRetirement) ([]byte, error) {
	if m.cfg.AdvancedIssuer == nil {
		return nil, advancedissuer.ErrUnavailable
	}
	capability, err := m.cfg.AdvancedIssuer.Issue(ctx, advancedissuer.Request{
		TransferRetirement: &scope, TenantID: m.req.TenantID, DeploymentID: node.StackID, StackID: node.StackKitInstanceID, OwnerRef: node.OwnerRef,
		Operations: []string{wire.OperationApplicationTransferRetire}, TTL: 15 * time.Minute,
	})
	if err != nil {
		return nil, err
	}
	return capability.Raw, nil
}
