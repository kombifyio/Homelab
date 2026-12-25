package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// modernHomeAgentIDField names Home's agent in the payload of such a test.
const modernHomeAgentIDField = "modern_home_agent_id"

// onCloudMember: the step is the restore test of the Cloud server of a Modern
// Homelab. That server holds no Advanced trust and runs the test on Home's
// approval.
func (d *advancedDispatcher) onCloudMember(step string) bool {
	return step == stackKitStepRestoreDrill && strings.EqualFold(d.request.StackKit, ModernHomelabStackKit) && d.request.NodeRef == modernCloudNodeRef
}

// memberNotConfirmed is how StackKits names a Cloud server the person has not
// confirmed at home (fleetmember.ErrMemberNotConfirmed).
const memberNotConfirmed = "member_not_confirmed:"

// homeRefusalError is Home's own answer that it approves no test.
type homeRefusalError struct {
	code   string
	detail string
}

func (e *homeRefusalError) Error() string { return "the home server refused: " + e.detail }

func homeRefusal(result *agentpb.StackKitResult) error {
	if result == nil {
		return errors.New("the home server gave no answer")
	}
	refusal := &homeRefusalError{code: RestoreCheckNotStarted, detail: boundedFailureMessage(result.Stderr)}
	switch {
	case strings.Contains(result.Stderr, memberNotConfirmed):
		refusal.code = RestoreCheckServerUnconfirmed
	case strings.Contains(result.Stderr, stackKitReasonPrivilegedRouteOwnerDecision):
		refusal.code = RestoreCheckOwnerDecision
	}
	return refusal
}

// approveMemberRestoreDrill has Home check the capability and sign the approval
// of exactly this test of exactly this backup. Until the Cloud server has that
// approval nothing was tested, so whatever goes wrong here lets the test wait
// and says nothing about the backup.
func (d *advancedDispatcher) approveMemberRestoreDrill(ctx context.Context, drill *agentpb.StackKitCommand, capability []byte) ([]byte, error) {
	document, err := d.askHomeForRestoreDrill(ctx, drill, capability)
	if err == nil {
		err = stackkitcommand.CheckMemberRestoreDrill(document, drill.LocalNodeRef, drill.CommandId, drill.SnapshotAnchorId)
	}
	if err == nil {
		return document, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return nil, ctx.Err()
	}
	var outdated *agentcontrol.MissingCapabilityError
	var refused *homeRefusalError
	code := RestoreCheckNotStarted
	switch {
	case errors.As(err, &refused):
		code = refused.code
	case errors.Is(err, errStackKitServerBusy):
		code = RestoreCheckServerBusy
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch):
		code = RestoreCheckHomeOff
	case errors.As(err, &outdated):
		code = RestoreCheckNeedsUpdate
	}
	return nil, errors.Join(&restoreCheckBlockedError{code: code}, fmt.Errorf("the home server approved no restore test of the Cloud server: %w", err))
}

func (d *advancedDispatcher) askHomeForRestoreDrill(ctx context.Context, drill *agentpb.StackKitCommand, capability []byte) ([]byte, error) {
	if d.request.ModernHomeAgentID == "" {
		return nil, errors.New("this home has no approved home server")
	}
	request := d.request
	request.AgentID, request.NodeRef, request.SpecPath, request.BoundSpecPath = d.request.ModernHomeAgentID, modernHomeNodeRef, "", ""
	request.Operation, request.OwnerApproved = StackKitLifecycleFederationHandoff, true
	request.HandoffStep, request.HandoffRef, request.HandoffRef2 = stackkitcommand.HandoffMemberRestoreDrillAuthorize, drill.LocalNodeRef, drill.CommandId
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return nil, err
	}
	command, err := stackKitLifecycleCommand(drill.CommandId+"-approval", request, d.release)
	if err != nil {
		return nil, err
	}
	command.SnapshotAnchorId, command.AdvancedCapability = drill.SnapshotAnchorId, capability
	if err = stackkitcommand.ValidateCommand(command); err != nil {
		return nil, err
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, d.sender, request.TenantID, request.AgentID, command)
	if err != nil {
		return nil, err
	}
	if stackKitServerBusy(result) {
		return nil, errStackKitServerBusy
	}
	if result == nil || !result.Success {
		return nil, homeRefusal(result)
	}
	handoff, err := stackkitcommand.ParseHandoffResult(command, result)
	return handoff.Document, err
}
