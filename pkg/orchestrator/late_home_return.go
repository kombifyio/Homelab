package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// lateHomeReturnTimeout bounds the bookkeeping of one late answer.
const lateHomeReturnTimeout = 15 * time.Second

// ConfigureLateHomeReturns installs who tells the owner how an update ended when
// the server could say so only after the update's job had ended, and that a
// repair or a change set did not arrive back.
func (o *Orchestrator) ConfigureLateHomeReturns(update, change func(context.Context, jobs.JobSnapshot) error) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.lateHomeReturns, o.homeChangeNotReturned = update, change
	o.mu.Unlock()
}

// ObserveSettledCommand takes the settlement of a command that was cut off on
// its server (agentcontrol.Hub.OnSettled). The job of an update that still waits
// for it gets it itself; the failed job of a repair or a change set says nothing
// about the home, so that line leaves from here in either case.
func (o *Orchestrator) ObserveSettledCommand(ctx context.Context, tenantID, commandID string, command *agentpb.StackKitCommand, reason string) {
	if o == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, lateHomeReturnTimeout)
	defer cancel()
	var err error
	switch command.GetOperation() {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		err = o.tellLateHomeReturn(ctx, o.jobStore, tenantID, jobs.LifecycleJobID(commandID), reason)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:
		if strings.Contains(reason, stackkitcommand.HomeChangeNotReturned) {
			err = o.tellHomeChangeNotReturned(ctx, tenantID, jobs.LifecycleJobID(commandID))
		}
	}
	if err != nil {
		o.log.Error("late_home_return_not_told", "command_id", commandID, "tenant_id", tenantID, "error", err)
	}
}

func (o *Orchestrator) tellHomeChangeNotReturned(ctx context.Context, tenantID, jobID string) error {
	o.mu.RLock()
	notify := o.homeChangeNotReturned
	o.mu.RUnlock()
	job, err := settledJob(ctx, o.jobStore, tenantID, jobID)
	if job == nil || notify == nil {
		return err
	}
	return notify(ctx, *job)
}

// settledJob is the job of a settled command; nil when the store has none.
func settledJob(ctx context.Context, store any, tenantID, jobID string) (*jobs.JobSnapshot, error) {
	reader, ok := store.(relocationRecoveryReader)
	if !ok {
		return nil, nil
	}
	row, err := reader.GetJobForRecovery(ctx, tenantID, jobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the job of a late answer: %w", err)
	}
	return &jobs.JobSnapshot{
		ID: row.ID, Type: jobs.JobType(row.Type), TargetType: targetTypeStack, TargetID: row.StackID,
		State: jobs.JobState(row.State), Payload: row.Payload, Result: row.Result,
	}, nil
}

// tellReclaimedHomeReturn is the other order: the server settled the command
// before the job of a stopped Homelab was reclaimed.
func (o *Orchestrator) tellReclaimedHomeReturn(ctx context.Context, store any, lease controlplane.JobExecutionLease) error {
	if o == nil || !strings.EqualFold(strings.TrimSpace(lease.Type), string(jobs.JobTypeStackKitLifecycle)) {
		return nil
	}
	hub, ok := o.StackKitCommander().(interface {
		InspectStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (agentcontrol.CommandInspection, error)
	})
	if !ok {
		return nil
	}
	// A command that a busy server refused was sent again with a number.
	for id, attempt := lease.JobID, 2; ; id, attempt = fmt.Sprintf("%s-%d", lease.JobID, attempt), attempt+1 {
		command, err := hub.InspectStackKitCommandForTenant(ctx, lease.TenantID, id)
		if err != nil {
			return fmt.Errorf("read the command of reclaimed job %s: %w", lease.JobID, err)
		}
		if !command.Found || command.Command.GetOperation() != agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE {
			return nil
		}
		if command.State == agentcontrol.CommandStateFailed {
			return o.tellLateHomeReturn(ctx, store, lease.TenantID, lease.JobID, command.Error)
		}
	}
}

func (o *Orchestrator) tellLateHomeReturn(ctx context.Context, store any, tenantID, jobID, settlement string) error {
	o.mu.RLock()
	notify := o.lateHomeReturns
	o.mu.RUnlock()
	ended, err := settledJob(ctx, store, tenantID, jobID)
	if ended == nil {
		return err
	}
	recorder, _ := o.workerStore.(controlplane.WorkerStackKitsTargetRecorder)
	job, told, err := jobs.LateUpgradeReturn(ctx, recorder, *ended, settlement)
	if !told || notify == nil {
		return err
	}
	return errors.Join(err, notify(ctx, job))
}
