package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// The owner's unwind of an interrupted native move and the owner's notices
// of a move (homelab/docs/APPLICATION-MOVE-UNWIND.md, sections 8, 10 and 11).

// ErrRelocationUnwindNotEnqueued reports a claimed unwind attempt this
// process could not wake. Its job stays pending; the next claim after 60 s
// cancels it (section 3.3).
var ErrRelocationUnwindNotEnqueued = errors.New("the claimed unwind attempt could not be enqueued")

// relocationUnwindMoveStore is the job store as the unwind job reads and
// writes the move row, or nil when the store cannot read a move with its
// payload.
func (o *Orchestrator) relocationUnwindMoveStore() jobs.RelocationUnwindMoveStore {
	if o == nil || o.jobStore == nil {
		return nil
	}
	store, ok := o.jobStore.(jobs.RelocationUnwindMoveStore)
	if !ok {
		return nil
	}
	return store
}

// UnwindWorkloadRelocation claims an unwind attempt of the owner's move on
// its source stack and enqueues the attempt's job (section 10, "Route"). It
// refuses before anything is claimed on a command channel without the
// execution fence (jobs.ErrNativeMoveCommandChannelUnfenced) and on a store
// or a process that cannot run the attempt (ErrStackKitLifecycleUnavailable). The claim
// answers ErrNotFound for another owner's move or another stack,
// ErrMoveRunning, ErrUnwindRunning or ErrNotUnwindable; a refused claim
// creates nothing.
func (o *Orchestrator) UnwindWorkloadRelocation(ctx context.Context, tenant, owner, stackID, moveID string) (*controlplane.RelocationUnwindClaim, error) {
	if o == nil || o.jobStore == nil || o.StackKitCommander() == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	if !jobs.NativeMoveCommandChannelSupported(o.StackKitCommander()) {
		return nil, jobs.ErrNativeMoveCommandChannelUnfenced
	}
	claimer, ok := o.jobStore.(controlplane.WorkloadRelocationUnwindStore)
	moveStore := o.relocationUnwindMoveStore()
	if !ok || moveStore == nil || !o.ownsJobType(jobs.JobTypeWorkloadRelocationUnwind) {
		// A process that cannot run the attempt claims nothing.
		return nil, ErrStackKitLifecycleUnavailable
	}
	claim, err := claimer.ClaimRelocationUnwind(ctx, controlplane.ClaimRelocationUnwindRequest{
		TenantID: tenant, SourceStackID: stackID, MoveID: moveID, OwnerID: owner,
		Now: time.Now().UTC(), AttemptDeadline: jobs.RelocationUnwindAttemptDeadline,
	})
	if err != nil {
		return nil, err
	}
	// The claim committed the pending job with its payload; it is only woken
	// here. A failure after the claim never carries ErrConflict, which the
	// route reads as a refused claim.
	row, err := moveStore.GetJobForRecovery(ctx, tenant, claim.UnwindJobID)
	if err != nil {
		return nil, fmt.Errorf("%w: read the claimed unwind job: %v", ErrRelocationUnwindNotEnqueued, err)
	}
	job := &jobs.Job{ID: row.ID, Type: jobs.JobTypeWorkloadRelocationUnwind, TargetType: targetTypeStack, TargetID: row.StackID, Payload: row.Payload, MaxAttempts: 1}
	if _, queued := o.queue.Get(job.ID); queued {
		// The attempt this claim created is already queued or running here.
		return nil, controlplane.ErrUnwindRunning
	}
	if err := job.BindTenantID(tenant); err != nil {
		return nil, fmt.Errorf("%w: bind the tenant: %v", ErrRelocationUnwindNotEnqueued, err)
	}
	if err := o.enqueueReservedJob(job, tenant); err != nil {
		if _, queued := o.queue.Get(job.ID); queued {
			return nil, controlplane.ErrUnwindRunning
		}
		return nil, fmt.Errorf("%w: %v", ErrRelocationUnwindNotEnqueued, err)
	}
	return claim, nil
}

// ConfigureApplicationMoveNotices installs the product notification outbox
// the move notices are recorded in. Without it no move notice is produced.
func (o *Orchestrator) ConfigureApplicationMoveNotices(outbox notifications.ProductEventEnqueuer) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.applicationMoveNotices = outbox
}

func relocationNoticeJobType(kind jobs.JobType) bool {
	return kind == jobs.JobTypeWorkloadRelocation || kind == jobs.JobTypeWorkloadRelocationUnwind
}

// emitApplicationMoveNotice is the one emitter of section 11, called by the
// terminal observer and by the reclaimer with a terminal move or unwind job
// (payload and result included). Each event is idempotent in the outbox, so
// a second call for the same job, epoch and event records nothing new.
func (o *Orchestrator) emitApplicationMoveNotice(ctx context.Context, job jobs.JobSnapshot) error {
	if o == nil || !relocationNoticeJobType(job.Type) {
		return nil
	}
	o.mu.RLock()
	outbox := o.applicationMoveNotices
	o.mu.RUnlock()
	if outbox == nil {
		return nil
	}
	facts, ok := jobs.ApplicationMoveNoticeFor(job, time.Now().UTC())
	if !ok {
		return nil
	}
	notice := notifications.ApplicationMoveNotice{TenantID: facts.TenantID, OwnerID: facts.OwnerID, MoveID: facts.MoveID,
		SourceStackID: facts.SourceStackID, Event: facts.Event, Epoch: facts.Epoch, UseCase: facts.UseCase, Workloads: facts.Workloads}
	for _, event := range notice.Events() {
		if err := outbox.Enqueue(ctx, event); err != nil {
			return fmt.Errorf("record the move notice %s of %s: %w", facts.Event, facts.MoveID, err)
		}
	}
	return nil
}

// relocationRecoveryReader reads a job with its payload (Postgres omits the
// payload from GetJob).
type relocationRecoveryReader interface {
	GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
}

// emitReclaimedApplicationMoveNotice is the reclaimer's producer: after a
// committed reclaim of a move or an unwind job it reads the job with its
// payload and result, from the reclaim's own store when that store has the
// recovery read, and emits as the terminal observer would.
func (o *Orchestrator) emitReclaimedApplicationMoveNotice(ctx context.Context, reclaimStore any, lease controlplane.JobExecutionLease) error {
	kind := jobs.JobType(strings.ToLower(strings.TrimSpace(lease.Type)))
	if o == nil || !relocationNoticeJobType(kind) {
		return nil
	}
	o.mu.RLock()
	configured := o.applicationMoveNotices != nil
	o.mu.RUnlock()
	if !configured {
		return nil
	}
	reader, ok := reclaimStore.(relocationRecoveryReader)
	if !ok {
		reader, ok = o.jobStore.(relocationRecoveryReader)
	}
	if !ok {
		return fmt.Errorf("the move notice of reclaimed job %s needs the recovery read", lease.JobID)
	}
	row, err := reader.GetJobForRecovery(ctx, lease.TenantID, lease.JobID)
	if err != nil {
		return fmt.Errorf("read reclaimed job %s for its move notice: %w", lease.JobID, err)
	}
	return o.emitApplicationMoveNotice(ctx, jobs.JobSnapshot{
		ID: row.ID, Type: kind, TargetID: row.StackID, State: jobs.JobState(row.State),
		Payload: row.Payload, Result: row.Result,
	})
}
