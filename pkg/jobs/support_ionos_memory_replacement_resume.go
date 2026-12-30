package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	agentpb "github.com/kombifyio/homelab/pkg/api/agentpb"
	"strings"
)

func (o *DefaultSupportReplacementStepOps) resolveServicesToResume(ctx context.Context, state SupportReplacementState) ([]string, supportReplacementExecContext, error) {
	cp, err := o.loadCheckpoint(ctx, state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, supportReplacementExecContext{}, fmt.Errorf("load support replacement checkpoint: %w", err)
	}
	services := filterStoppableServiceKeys(cp.FencedServices)
	if len(services) == 0 && cp.FenceVerified == nil {
		return nil, supportReplacementExecContext{}, nil
	}
	execCtx, cp, err := o.loadExecContext(ctx, state, false)
	if err != nil {
		return nil, supportReplacementExecContext{}, err
	}
	services = filterStoppableServiceKeys(cp.FencedServices)
	if len(services) == 0 && cp.FenceVerified != nil {
		services = filterStoppableServiceKeys(execCtx.StoppableServices)
	}
	return services, execCtx, nil
}

// PreflightResumeSourceWriters verifies fail-closed that fenced source writers
// can be resumed before any irreversible rollback state is committed.
func (o *DefaultSupportReplacementStepOps) PreflightResumeSourceWriters(ctx context.Context, state SupportReplacementState) error {
	services, execCtx, err := o.resolveServicesToResume(ctx, state)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}
	if o == nil || o.Sender == nil {
		return &preDispatchValidationError{
			Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
			Err:       fmt.Errorf("StackKitCommandSender is not configured to resume fenced source services (%s)", strings.Join(services, ",")),
		}
	}
	if execCtx.SourceAgentID == "" {
		return fmt.Errorf("source server %q has no enrolled worker_id to resume services", state.SourceServerID)
	}
	return nil
}

// PreflightResumeDestinationWriters verifies fail-closed that fenced destination
// writers can be resumed before any irreversible cutover custody or terminal phase is committed.
func (o *DefaultSupportReplacementStepOps) PreflightResumeDestinationWriters(ctx context.Context, state SupportReplacementState) error {
	if strings.TrimSpace(state.DestinationServerID) == "" {
		return nil
	}
	services, _, err := o.resolveServicesToResume(ctx, state)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}
	if o == nil || o.Sender == nil {
		return &preDispatchValidationError{
			Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
			Err:       fmt.Errorf("StackKitCommandSender is not configured to resume fenced destination services (%s)", strings.Join(services, ",")),
		}
	}
	if _, err := o.resolveServerAgentID(ctx, state.TenantID, state.DestinationServerID); err != nil {
		return fmt.Errorf("resolve destination server %q for service resume: %w", state.DestinationServerID, err)
	}
	return nil
}

func (o *DefaultSupportReplacementStepOps) resumeCubeServices(
	ctx context.Context,
	state SupportReplacementState,
	role string,
	agentID string,
	cmdPrefix string,
	specPath string,
	services []string,
	execCtx supportReplacementExecContext,
) error {
	var errs []error
	for _, svc := range services {
		cmd := execCtx.command(freshCommandID(state.ReplacementID+cmdPrefix+svc), agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START, specPath, stackKitWriteCommandTimeout)
		cmd.OwnerApproved, cmd.ServiceKey = true, svc
		if _, err := o.validateAndSend(ctx, state.TenantID, agentID, cmd); err != nil {
			errs = append(errs, fmt.Errorf("resume %s service %q: %w", role, svc, err))
		}
	}
	return errors.Join(errs...)
}

// ResumeSourceWriters starts the applications of the source once after each
// fence.
func (o *DefaultSupportReplacementStepOps) ResumeSourceWriters(ctx context.Context, state SupportReplacementState) error {
	cp, err := o.loadCheckpoint(ctx, state)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("load support replacement checkpoint: %w", err)
	}
	if cp.SourceResumed {
		return nil
	}
	services, execCtx, err := o.resolveServicesToResume(ctx, state)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}
	if execCtx.SourceAgentID == "" {
		return fmt.Errorf("source server %q has no enrolled worker_id to resume services", state.SourceServerID)
	}
	if err := o.resumeCubeServices(ctx, state, "source", execCtx.SourceAgentID, "-resume-", execCtx.SpecPath, services, execCtx); err != nil {
		return err
	}
	cp.SourceResumed = true
	return o.persistCheckpoint(ctx, state, cp)
}

// ResumeDestinationWriters starts services on the destination Cube after a
// fenced_conflict is reconciled forward to completed.
func (o *DefaultSupportReplacementStepOps) ResumeDestinationWriters(ctx context.Context, state SupportReplacementState) error {
	if strings.TrimSpace(state.DestinationServerID) == "" {
		return nil
	}
	services, execCtx, err := o.resolveServicesToResume(ctx, state)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return nil
	}
	destAgentID, err := o.resolveServerAgentID(ctx, state.TenantID, state.DestinationServerID)
	if err != nil {
		return fmt.Errorf("resolve destination server %q for service resume: %w", state.DestinationServerID, err)
	}
	return o.resumeCubeServices(ctx, state, "destination", destAgentID, "-resume-dest-", execCtx.DestinationSpecPath, services, execCtx)
}
