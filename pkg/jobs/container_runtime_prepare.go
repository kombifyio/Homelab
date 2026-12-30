package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// containerRuntimePrepareTimeout covers the 1800 s budget of the script and
	// the engine's start.
	containerRuntimePrepareTimeout = 35 * time.Minute
	// ContainerRuntimeReceiptsField holds, per server ID, what a preparation did,
	// also when it failed part-way.
	ContainerRuntimeReceiptsField = "container_runtime_receipts"
)

// Whether a failed preparation changed the server.
const (
	ContainerRuntimeChangedNo      = "no"
	ContainerRuntimeChangedYes     = "yes"
	ContainerRuntimeChangedUnknown = "unknown"
)

// ContainerRuntimeError stops a setup whose container runtime was not prepared.
type ContainerRuntimeError struct {
	Reason, ServerID string
	// Changed is one of the ContainerRuntimeChanged values. Only "no" says that
	// the server is as it was.
	Changed string
	Cause   error
}

func (e *ContainerRuntimeError) Error() string {
	text := fmt.Sprintf("container runtime preparation stopped: %s (changed: %s)", e.Reason, e.Changed)
	if e.Cause != nil {
		text += ": " + e.Cause.Error()
	}
	return text
}

func (e *ContainerRuntimeError) Unwrap() error { return e.Cause }

// containerRuntimeCommandID names one approved preparation in one job. A
// restarted job finds the first execution; another job or approval never does.
func containerRuntimeCommandID(jobID, approvalDigest string, approved containerruntime.Approved) string {
	sum := sha256.Sum256([]byte(strings.Join(append([]string{jobID, approvalDigest, approved.ServerID, approved.ObservedDigest}, approved.Changes...), "\x00")))
	return "runtime-prepare-" + hex.EncodeToString(sum[:16])
}

// prepareContainerRuntime makes the approved changes, server by server, and
// stops at the first one that does not end ready. It decides nothing about a
// rollout: the caller reads the inventory again and admits what it then finds.
func (r *deployRollout) prepareContainerRuntime(ctx context.Context, approvalDigest string, approved []containerruntime.Approved) error {
	stop := func(serverID, reason, changed string, cause error) error {
		return &ContainerRuntimeError{Reason: reason, ServerID: serverID, Changed: changed, Cause: cause}
	}
	agents := map[string]string{}
	if enrollment := r.actionReq.HomelabEnrollment; enrollment != nil {
		agents[enrollment.ServerID] = enrollment.RuntimeAgentID
	}
	if r.modernSeam != nil {
		agents[r.modernSeam.Home.ServerID] = r.modernSeam.Home.AgentID
		agents[r.modernSeam.Cloud.ServerID] = r.modernSeam.Cloud.AgentID
	}
	// Nothing is sent while one entry is not exact.
	seen := map[string]bool{}
	for _, server := range approved {
		if server.ServerID == "" || agents[server.ServerID] == "" || seen[server.ServerID] ||
			!containerruntime.ValidDigest(approvalDigest) || !containerruntime.ValidDigest(server.ObservedDigest) || !containerruntime.ValidChanges(server.Changes) {
			return stop(server.ServerID, "runtime_not_approved", ContainerRuntimeChangedNo, nil)
		}
		seen[server.ServerID] = true
	}
	if len(approved) == 0 {
		return nil
	}
	if r.cfg == nil || r.cfg.StackKitCommander == nil {
		return stop(approved[0].ServerID, "runtime_dispatch_unavailable", ContainerRuntimeChangedNo, ErrHostOperationsUnavailable)
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.job.TargetID)
	if err != nil || release == nil {
		return stop(approved[0].ServerID, "runtime_dispatch_unavailable", ContainerRuntimeChangedNo, errors.Join(errors.New("the StackKits release is unavailable"), err))
	}
	for _, server := range approved {
		command := &agentpb.StackKitCommand{
			CommandId:      containerRuntimeCommandID(r.job.ID, approvalDigest, server),
			Operation:      agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE,
			TimeoutSeconds: int32(containerRuntimePrepareTimeout / time.Second),
			Release:        grpcserver.StackKitReleasePinFor(*release),
			OwnerApproved:  true,
			HostRuntimePrepare: &agentpb.HostRuntimePrepare{
				ObservedDigest: server.ObservedDigest, Changes: server.Changes, ApprovalDigest: approvalDigest,
			},
		}
		if err := stackkitcommand.ValidateCommand(command); err != nil {
			return stop(server.ServerID, "runtime_not_approved", ContainerRuntimeChangedNo, err)
		}
		result, err := sendStackKitCommandBoundedWithGraceForTenant(ctx, r.cfg.StackKitCommander, r.actionReq.TenantID, agents[server.ServerID], command, hostOperationGrace)
		if errors.Is(err, agentcontrol.ErrCommandExists) {
			if awaiter, ok := r.cfg.StackKitCommander.(stackKitCommandAwaiter); ok {
				result, err = awaiter.AwaitStackKitCommandForTenant(ctx, r.actionReq.TenantID, command.CommandId)
			}
		}
		if errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
			return stop(server.ServerID, "runtime_not_delivered", ContainerRuntimeChangedNo, err)
		}
		if err != nil || result == nil {
			// The Guard may have begun; its inventory carries the receipt.
			return stop(server.ServerID, "runtime_outcome_unknown", ContainerRuntimeChangedUnknown, err)
		}
		if receipt := containerRuntimeReceipt(command, result); receipt != nil {
			r.keepContainerRuntimeReceipt(server.ServerID, receipt)
		}
		if _, err := parseHostOperationResult(command, result); err != nil {
			var refusal *HostOperationRefusal
			var failure *HostOperationFailure
			switch {
			case errors.As(err, &refusal):
				return stop(server.ServerID, refusal.Code, ContainerRuntimeChangedNo, err)
			case errors.As(err, &failure) && containerRuntimeReceipt(command, result) != nil:
				return stop(server.ServerID, failure.Code, ContainerRuntimeChangedYes, err)
			case errors.As(err, &failure):
				return stop(server.ServerID, failure.Code, ContainerRuntimeChangedUnknown, err)
			default:
				return stop(server.ServerID, "runtime_outcome_unknown", ContainerRuntimeChangedUnknown, err)
			}
		}
	}
	return nil
}

// containerRuntimeReceipt reads the receipt of a finished or failed
// preparation; nil unless it answers exactly this command.
func containerRuntimeReceipt(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) *containerruntime.Receipt {
	var envelope struct {
		Data struct {
			ContainerRuntime *containerruntime.Receipt `json:"container_runtime"`
		} `json:"data"`
	}
	if json.Unmarshal(result.CommandResultJson, &envelope) != nil || !stackkitcommand.AnswersRuntimePreparation(command, envelope.Data.ContainerRuntime) {
		return nil
	}
	return envelope.Data.ContainerRuntime
}

func (r *deployRollout) keepContainerRuntimeReceipt(serverID string, receipt *containerruntime.Receipt) {
	raw, err := json.Marshal(receipt)
	var document map[string]any
	if err != nil || json.Unmarshal(raw, &document) != nil {
		return
	}
	r.job.mutateResult(func(result map[string]interface{}) {
		receipts := map[string]any{}
		if earlier, ok := result[ContainerRuntimeReceiptsField].(map[string]any); ok {
			for id, entry := range earlier {
				receipts[id] = entry
			}
		}
		receipts[serverID] = document
		result[ContainerRuntimeReceiptsField] = receipts
	})
}
