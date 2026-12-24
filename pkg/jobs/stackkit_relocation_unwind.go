package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The unwind of an interrupted native move (homelab/docs/
// APPLICATION-MOVE-UNWIND.md, sections 7 and 8): the destination signs that it
// holds the transfer stopped, then the source resumes. One state machine runs
// in two hosts: the move job after a failure past its receipt (epoch 0) and a
// workload_relocation_unwind job afterwards (epoch 1 and later). No other code
// sends transfer-abort or transfer-resume for a move.
//
// Invariant A: every abort and resume command has its id committed on the move
// row before it is enqueued, and a new id is issued only after every earlier
// command of the step provably never ran.

// Unwind states (result.workload_relocation.unwind.state).
const (
	unwindStateStopping    = "stopping_destination"
	unwindStateResuming    = "resuming_source"
	unwindStateRetryable   = "retryable"
	unwindStateUnconfirmed = "unconfirmed"
	unwindStateRefused     = "refused"
	unwindStateActivated   = "activated"
	unwindStateDone        = "done"
	// unwindStateSuperseded is only the unwind job's own result: it found a
	// newer attempt at its start. It is never written to the move row.
	unwindStateSuperseded = "superseded"
)

// Unwind reason codes (unwind.reason_code).
const (
	unwindReasonWaitingBehindCopy      = "waiting_behind_copy"
	unwindReasonAttemptDeadline        = "attempt_deadline"
	unwindReasonDestinationJournalOpen = "destination_journal_open"
	unwindReasonDestinationBusy        = "destination_busy"
	unwindReasonNodeCommandUnresolved  = "node_command_unresolved"
	unwindReasonCommandOutcomeUnknown  = "command_outcome_unknown"
	unwindReasonResumeRecordExpired    = "resume_record_expired"
	unwindReasonAbortRefused           = "abort_refused"
	unwindReasonResumeRefused          = "resume_refused"
	unwindReasonDestinationActivated   = "destination_activated"
	unwindReasonReleaseTooOld          = "stackkits_release_too_old"
)

// The two sides of a move, as the unwind's reasons and the retire scope name
// them.
const (
	unwindSideSource      = "source"
	unwindSideDestination = "destination"
)

// The steps of an attempt; a step name is part of every command id.
const (
	unwindStepAbort        = "abort"
	unwindStepAbortGranted = "abort-granted"
	unwindStepResume       = "resume"
)

const (
	// unwindPollWait is the wait before a step reads a command again.
	unwindPollWait = 15 * time.Second
	// unwindQueuedWait bounds how long one command may wait queued (behind a
	// copy) inside its 15-minute authority before the Hub withdraws it.
	unwindQueuedWait = stackKitRelocationTransferTimeout + managedStackKitResultGrace
	// unwindMaxCommandsPerStep bounds one step of one attempt.
	unwindMaxCommandsPerStep = 30
	// unwindGuardRejectedLimit consecutive guard_rejected answers refuse.
	unwindGuardRejectedLimit = 3
	// unwindAuthorityExpiredLimit executor authority_expired denials of one
	// side across all epochs of one unwind refuse it: a grant the Guard started too late
	// is reissued, a Guard that refuses every fresh command (a skewed clock)
	// ends the unwind refused instead of minting commands epoch after epoch.
	unwindAuthorityExpiredLimit = 3
	// unwindRecordLifetime is how long a missing command row still proves the
	// command never ran: a settled row lives at least 24 h 15 min.
	unwindRecordLifetime = 23 * time.Hour
	unwindLastErrorLimit = 300
	// Attempt deadline bounds (section 12) and the in-run deadline (5.3).
	unwindAttemptMinimum = 30 * time.Minute
	unwindAttemptMaximum = 4 * time.Hour
)

// unwindBackoff is the wait before the next command after a never-ran one.
var unwindBackoff = []time.Duration{15 * time.Second, 30 * time.Second, 60 * time.Second}

// Never-ran markers of a failed command row (agentcontrol hub.go, guard_bound.go).
const (
	unwindCancelledBeforeDispatch = "cancelled_before_dispatch:"
	unwindAuthorityExpired        = "authority_expired_before_start:"
	unwindGuardRejected           = "guard_rejected:"
	unwindResolvedNotApplied      = "outcome_resolved_not_applied:"
	unwindResolvedConverged       = "outcome_resolved_observed_converged:"
	// unwindExecutorAuthorityExpired is the Guard executor's admission
	// denial (guardexec CodeAuthorityExpired) of a command whose authority
	// ended before the Guard started it. It proves nothing ran only in the
	// shape of the executor's FailureResult (executorDeniedBeforeStart).
	unwindExecutorAuthorityExpired = "authority_expired:"
	// unwindAuthorityExpiredField lists, on the unwind record and per side
	// (destination, source), the ids of the commands that side's executor
	// denied for expired authority (at most unwindAuthorityExpiredLimit per
	// side; it survives epochs). The destination's denials never spend the
	// source's budget.
	unwindAuthorityExpiredField = "authority_expired_commands"
)

// Refusal texts of the pinned StackKits CLI the unwind classifies (7.3). The
// repin check searches a new release for each of them.
const (
	unwindTextActivated  = "activated destination cannot be aborted"
	unwindTextCommitted  = "committed destination activation cannot be aborted"
	unwindTextLeaseHeld  = "snapshot cannot bypass active lifecycle operation"
	unwindTextConverging = "runtime convergence is pending"
)

// unwindClock is the attempt's injected clock.
type unwindClock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type systemUnwindClock struct{}

func (systemUnwindClock) Now() time.Time { return time.Now().UTC() }

func (systemUnwindClock) Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// unwindCommandStore is the durable command view of the attempt loop. The
// Hub implements it; boundary tests use a fake.
type unwindCommandStore interface {
	InspectStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (agentcontrol.CommandInspection, error)
	WithdrawQueuedStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (agentcontrol.CommandWithdrawal, error)
	ListUnresolvedOutcomes(ctx context.Context, tenantID, agentID string) ([]agentcontrol.UnresolvedOutcome, error)
}

// RelocationUnwindAttemptDeadline is unwind.attempt_deadline for an attempt
// claimed at now (section 12): max(now + 30 min, transferring_at + push
// budget + fetch budget + 30 min), at most now + 4 h. Without transferring_at
// the presigned budgets count from now.
func RelocationUnwindAttemptDeadline(outcome map[string]any, now time.Time) time.Time {
	now = now.UTC()
	push, fetch := presignedPushBudget, presignedFetchBudget
	if transport, _ := outcome["transport"].(string); transport == "direct" || transport == "in_process" {
		push, fetch = stackKitRelocationTransferTimeout, stackKitRelocationTransferTimeout
	}
	base := now
	if raw, _ := outcome["transferring_at"].(string); raw != "" {
		if at, err := time.Parse(time.RFC3339, raw); err == nil {
			base = at.UTC()
		}
	}
	deadline := now.Add(unwindAttemptMinimum)
	if copied := base.Add(push + fetch + unwindAttemptMinimum); copied.After(deadline) {
		deadline = copied
	}
	if limit := now.Add(unwindAttemptMaximum); deadline.After(limit) {
		deadline = limit
	}
	return deadline
}

// unwindRecord is one command record on the move row (section 7.4).
type unwindRecord struct {
	ID       string                   `json:"id"`
	Seq      int                      `json:"seq"`
	IssuedAt string                   `json:"issued_at"`
	Scope    *wire.TransferRetirement `json:"scope,omitempty"`
}

// unwindStepResult is how one step ended.
type unwindStepResult struct {
	state    string // done, activated, refused, unconfirmed, retryable
	reason   string
	document json.RawMessage
	detail   string
	// keyRequest and memberPlan are what a stopped Cloud server of a Modern
	// Homelab returned to (relocate-abort with Home's admission).
	keyRequest json.RawMessage
	memberPlan string
}

// unwindAttempt runs one attempt against the move's outcome.
type unwindAttempt struct {
	cfg      StackKitLifecycleConfig
	commands unwindCommandStore
	clock    unwindClock
	req      WorkloadRelocationRequest
	release  stackkitrelease.Release
	moveID   string
	// host is the command id prefix: the move (epoch 0) or its unwind job.
	host     string
	deadline time.Time
	// outcome is result.workload_relocation of the move.
	outcome map[string]any
	touched map[string]bool
	// commit makes the touched outcome fields durable; nothing is sent
	// before it returns nil.
	commit func(ctx context.Context, patch map[string]any) error
	docs   transferDocuments
	// scope is the checked retirement scope of the grant step.
	scope      *wire.TransferRetirement
	lastDetail string
	// memberAdmission is Home's admission a Cloud destination of a Modern
	// Homelab stops under; admissions counts how often this attempt asked.
	memberAdmission []byte
	admissions      int
}

// errUnwindInterrupted marks an attempt that stopped without an ending: a
// fence, a shutdown, a failed commit. Its records stay for the next claim.
var errUnwindInterrupted = errors.New("the unwind attempt was interrupted; its records are kept")

// errUnwindNoTime marks a command the remaining attempt time cannot carry: no
// record is committed and no id is consumed; the step ends retryable.
var errUnwindNoTime = errors.New("the attempt has no time left for another command")

// errUnwindCannotProgress marks an attempt this process can never carry: its
// command store keeps no durable records (a memory Hub) or no Advanced issuer
// mints the retire capability. The attempt ends retryable at once.
var errUnwindCannotProgress = errors.New("this control plane process cannot carry the unwind attempt")

func (a *unwindAttempt) unwind() map[string]any {
	unwind, _ := a.outcome["unwind"].(map[string]any)
	if unwind == nil {
		unwind = map[string]any{}
		a.outcome["unwind"] = unwind
	}
	return unwind
}

func (a *unwindAttempt) set(key string, value any) {
	a.outcome[key] = value
	a.touched[key] = true
}

func (a *unwindAttempt) setUnwind(key string, value any) {
	if value == nil || value == "" {
		delete(a.unwind(), key)
	} else {
		a.unwind()[key] = value
	}
	a.touched["unwind"] = true
}

func (a *unwindAttempt) save(ctx context.Context) error {
	patch := make(map[string]any, len(a.touched))
	for key := range a.touched {
		patch[key] = cloneJobValue(a.outcome[key])
	}
	if err := a.commit(ctx, patch); err != nil {
		return errors.Join(errUnwindInterrupted, err)
	}
	a.touched = map[string]bool{}
	return nil
}

func (a *unwindAttempt) record(name string) *unwindRecord {
	commands, _ := a.unwind()["commands"].(map[string]any)
	raw, err := json.Marshal(commands[name])
	if err != nil || commands[name] == nil {
		return nil
	}
	var record unwindRecord
	if json.Unmarshal(raw, &record) != nil || record.ID == "" {
		return nil
	}
	return &record
}

func (a *unwindAttempt) setRecord(name string, record unwindRecord) {
	commands, _ := a.unwind()["commands"].(map[string]any)
	if commands == nil {
		commands = map[string]any{}
	}
	raw, _ := json.Marshal(record)
	var value map[string]any
	_ = json.Unmarshal(raw, &value)
	commands[name] = value
	a.setUnwind("commands", commands)
}

func (a *unwindAttempt) wait(ctx context.Context, d time.Duration) error {
	if err := a.clock.Sleep(ctx, d); err != nil {
		return errors.Join(errUnwindInterrupted, err)
	}
	return nil
}

// releaseAdmitsUnwind requires the pinned catalog to list the receive
// operation (7.1), the entry the forward move admits on. The retire
// operation is a capability operation carried by the abort step of that
// transfer command; no release lists it as a catalog entry of its own.
func (a *unwindAttempt) releaseAdmitsUnwind() error {
	catalog, err := a.release.AdvancedOperations()
	if err == nil {
		err = catalog.Dispatchable(wire.OperationApplicationTransferReceive)
	}
	if err == nil && a.req.insideModernHomelab() {
		err = admitModernRelocationRelease(catalog)
	}
	return err
}

// run runs the attempt of section 7.1 and returns the unwind state it ended
// in. An error means it was interrupted and left no ending.
func (a *unwindAttempt) run(ctx context.Context) (string, error) {
	if err := a.releaseAdmitsUnwind(); err != nil {
		return a.end(ctx, "", unwindStateRetryable, unwindReasonReleaseTooOld, err.Error(), false)
	}
	docs, err := unwindDocuments(a.outcome, a.req.Source.OwnerRef, a.moveID)
	if err != nil {
		return a.end(ctx, "", unwindStateRefused, unwindReasonAbortRefused, err.Error(), true)
	}
	a.docs = docs
	// A command store without durable records reads nothing back, so the
	// attempt could only wait for its deadline.
	if _, probeErr := a.commands.ListUnresolvedOutcomes(ctx, a.req.TenantID, a.req.Destination.AgentID); errors.Is(probeErr, agentcontrol.ErrCommandNotPending) {
		return a.end(ctx, "", unwindStateRetryable, unwindReasonReleaseTooOld, errUnwindCannotProgress.Error()+": the command store keeps no durable records", false)
	}
	if !a.destinationStopped() {
		state, ended, stopErr := a.stopDestination(ctx)
		if stopErr != nil || ended {
			return state, stopErr
		}
	}
	return a.resumeSource(ctx)
}

// destinationStopped reports a recorded stopped outcome that verifies: the
// attempt then skips to the resume.
func (a *unwindAttempt) destinationStopped() bool {
	if state, _ := a.outcome["state"].(string); state != "source_resume_required" {
		return false
	}
	stopped, _ := a.outcome["destination_outcome"].(string)
	a.docs.outcome = json.RawMessage(stopped)
	_, err := a.docs.verifyOutcome("stopped")
	return stopped != "" && err == nil
}

// stopDestination runs STOP. ended reports an attempt that ended there.
func (a *unwindAttempt) stopDestination(ctx context.Context) (state string, ended bool, err error) {
	a.setUnwind("state", unwindStateStopping)
	a.setUnwind("reason_code", nil)
	if err = a.save(ctx); err != nil {
		return "", true, err
	}
	result, err := a.step(ctx, unwindStepAbort)
	if err != nil {
		return "", true, err
	}
	switch result.state {
	case unwindStateDone:
		a.docs.outcome = result.document
		if _, verifyErr := a.docs.verifyOutcome("stopped"); verifyErr != nil {
			state, err = a.end(ctx, "destination_verification_required", unwindStateRefused, unwindReasonAbortRefused, verifyErr.Error(), true)
			return state, true, err
		}
		a.set("destination_outcome", string(result.document))
		a.set("state", "source_resume_required")
		a.recordMemberReturn(result)
		return "", false, a.save(ctx)
	case unwindStateActivated:
		state, err = a.end(ctx, "destination_activated_unconfirmed", unwindStateActivated, unwindReasonDestinationActivated, result.detail, true)
	case unwindStateRetryable:
		state, err = a.end(ctx, "destination_verification_required", unwindStateRetryable, result.reason, result.detail, false)
	default:
		state, err = a.end(ctx, "destination_verification_required", result.state, result.reason, result.detail, true)
	}
	return state, true, err
}

// resumeSource runs RESUME.
func (a *unwindAttempt) resumeSource(ctx context.Context) (string, error) {
	a.setUnwind("state", unwindStateResuming)
	a.setUnwind("reason_code", nil)
	if err := a.save(ctx); err != nil {
		return "", err
	}
	result, err := a.step(ctx, unwindStepResume)
	if err != nil {
		return "", err
	}
	switch result.state {
	case unwindStateDone:
		var source struct {
			SourceState string `json:"sourceState"`
		}
		if json.Unmarshal(result.document, &source) == nil && source.SourceState != "" {
			a.set("source_state", source.SourceState)
		}
		a.finishMemberReturn(ctx)
		return a.end(ctx, "aborted", unwindStateDone, "", "", true)
	case unwindStateRetryable:
		return a.end(ctx, "source_resume_required", unwindStateRetryable, result.reason, result.detail, false)
	default:
		return a.end(ctx, "source_resume_required", result.state, result.reason, result.detail, true)
	}
}

// end commits an attempt's ending and then releases a presigned relay slot
// for the endings that need no later attempt.
func (a *unwindAttempt) end(ctx context.Context, outcomeState, unwindState, reason, detail string, releaseSlot bool) (string, error) {
	if outcomeState != "" {
		a.set("state", outcomeState)
	}
	a.setUnwind("state", unwindState)
	a.setUnwind("reason_code", reason)
	if detail == "" {
		detail = a.lastDetail
	}
	switch {
	case unwindState == unwindStateDone:
		// A finished unwind carries no error of an earlier attempt.
		a.setUnwind("last_error", nil)
	case detail != "":
		a.setUnwind("last_error", truncateUnwindError(detail))
	}
	if err := a.save(ctx); err != nil {
		return "", err
	}
	if releaseSlot {
		a.releaseSlot()
	}
	return unwindState, nil
}

// releaseSlot deletes a presigned relay slot; an in-process slot expires in
// its own process and a direct move has none.
func (a *unwindAttempt) releaseSlot() {
	slotID, _ := a.outcome["relay_slot_id"].(string)
	if slotID == "" || a.cfg.TransferRelay == nil {
		return
	}
	a.cfg.TransferRelay.ReleaseSlot(TransferRelaySlot{SlotID: slotID, Presigned: true})
}

func truncateUnwindError(text string) string {
	text = strings.TrimSpace(text)
	if len(text) <= unwindLastErrorLimit {
		return text
	}
	return text[:unwindLastErrorLimit]
}

func (a *unwindAttempt) importDispatched() bool {
	dispatched, _ := a.outcome["import_dispatched"].(bool)
	return dispatched
}

// stepNode is the node a step addresses and the side its reasons name.
func (a *unwindAttempt) stepNode(name string) (WorkloadRelocationNode, string) {
	if name == unwindStepResume {
		return a.req.Source, unwindSideSource
	}
	return a.req.Destination, unwindSideDestination
}

// stepRequest is the transfer request of one step.
func (a *unwindAttempt) stepRequest(name string) stackkitcommand.ApplicationTransferRequest {
	if name == unwindStepResume {
		return stackkitcommand.ApplicationTransferRequest{APIVersion: stackkitcommand.ApplicationTransferRequestVersion, Step: stackkitcommand.TransferStepResume,
			SourceReceipt: a.docs.receipt, TargetOutcome: a.docs.outcome, DestinationFingerprint: a.docs.destFP}
	}
	abort := stackkitcommand.ApplicationTransferRequest{APIVersion: stackkitcommand.ApplicationTransferRequestVersion, Step: stackkitcommand.TransferStepAbort,
		SourceReceipt: a.docs.receipt, SourceOwner: a.req.Source.OwnerRef, SourceFingerprint: a.docs.sourceFP,
		TransferID: a.docs.transferID, ArchiveSHA256: a.docs.archive, ExpectedPlanHash: a.docs.plan}
	if a.req.insideModernHomelab() {
		abort.Step = stackkitcommand.TransferStepRelocateAbort
		abort.Member, abort.MemberAdmission = a.cloudReceives(), a.memberAdmission
	}
	return abort
}

// unwindStepLoop is the state of one step's loop.
type unwindStepLoop struct {
	name       string
	issued     map[string]int
	counted    map[string]bool
	rejected   int
	neverRan   int
	lastReason string
}

// step runs the bounded loop of single commands of section 7.2.
func (a *unwindAttempt) step(ctx context.Context, name string) (unwindStepResult, error) {
	loop := &unwindStepLoop{name: name, issued: map[string]int{}, counted: map[string]bool{}}
	if granted := a.record(unwindStepAbortGranted); name == unwindStepAbort && granted != nil {
		// The destination already named the retirement it awaits: the step
		// continues as the grant step from the persisted scope (7.2).
		if err := a.checkRetirementScope(granted.Scope); err != nil {
			return unwindStepResult{state: unwindStateRefused, reason: unwindReasonAbortRefused, detail: err.Error()}, nil
		}
		a.scope, loop.name = granted.Scope, unwindStepAbortGranted
	}
	for {
		if err := ctx.Err(); err != nil {
			return unwindStepResult{}, errors.Join(errUnwindInterrupted, err)
		}
		if !a.clock.Now().Before(a.deadline) {
			return a.retryable(loop.lastReason, unwindReasonAttemptDeadline), nil
		}
		record := a.record(loop.name)
		if record != nil {
			result, issue, err := a.readBack(ctx, loop, *record)
			if err != nil {
				return unwindStepResult{}, err
			}
			if result != nil {
				return *result, nil
			}
			if !issue {
				continue
			}
		}
		result, err := a.next(ctx, loop, record)
		if err != nil {
			return unwindStepResult{}, err
		}
		if result != nil {
			return *result, nil
		}
	}
}

// readBack reads the step's latest command. It returns the step's result
// when the command decides it, issue when the command provably never ran and
// was already counted, and neither to read again.
func (a *unwindAttempt) readBack(ctx context.Context, loop *unwindStepLoop, record unwindRecord) (*unwindStepResult, bool, error) {
	_, side := a.stepNode(loop.name)
	inspection, err := a.commands.InspectStackKitCommandForTenant(ctx, a.req.TenantID, record.ID)
	if err != nil {
		return nil, false, a.wait(ctx, unwindPollWait)
	}
	class := classifyUnwindCommand(loop.name, side, record, inspection, a.importDispatched(), a.clock.Now())
	if class.detail != "" {
		a.lastDetail = class.detail
	}
	switch class.kind {
	case unwindCommandDone:
		return &unwindStepResult{state: unwindStateDone, document: class.document, keyRequest: class.keyRequest, memberPlan: class.memberPlan}, false, nil
	case unwindCommandActivated:
		return &unwindStepResult{state: unwindStateActivated, reason: unwindReasonDestinationActivated, detail: class.detail}, false, nil
	case unwindCommandRefused:
		return &unwindStepResult{state: unwindStateRefused, reason: class.reason, detail: class.detail}, false, nil
	case unwindCommandUnconfirmed:
		return &unwindStepResult{state: unwindStateUnconfirmed, reason: class.reason, detail: class.detail}, false, nil
	case unwindCommandGrant:
		if err := a.checkRetirementScope(class.scope); err != nil {
			return &unwindStepResult{state: unwindStateRefused, reason: unwindReasonAbortRefused, detail: err.Error()}, false, nil
		}
		// The grant step is a new step: the abort's streak, backoff and
		// reason do not carry over.
		a.scope, loop.name = class.scope, unwindStepAbortGranted
		loop.rejected, loop.neverRan, loop.lastReason = 0, 0, ""
		return nil, false, nil
	case unwindCommandWaiting:
		return nil, false, a.wait(ctx, unwindPollWait)
	case unwindCommandExpiredQueued:
		withdrawal, err := a.commands.WithdrawQueuedStackKitCommandForTenant(ctx, a.req.TenantID, record.ID)
		if err != nil || !withdrawal.Withdrawn {
			return nil, false, a.wait(ctx, unwindPollWait)
		}
		class = unwindCommandClass{kind: unwindCommandNeverRan, reason: unwindReasonWaitingBehindCopy}
	}
	return a.neverRan(ctx, loop, record, class)
}

// neverRan handles a latest command that provably never ran: counted once,
// it backs off before the next read; already counted, the next command is
// issued.
func (a *unwindAttempt) neverRan(ctx context.Context, loop *unwindStepLoop, record unwindRecord, class unwindCommandClass) (*unwindStepResult, bool, error) {
	loop.lastReason = class.reason
	if loop.counted[record.ID] {
		return nil, true, nil
	}
	loop.counted[record.ID] = true
	if class.authorityExpired {
		_, side := a.stepNode(loop.name)
		if denials := a.countAuthorityExpired(side, record.ID); denials >= unwindAuthorityExpiredLimit {
			detail := fmt.Sprintf("the %s Guard refused %d commands of this unwind for expired authority: %s", side, denials, class.detail)
			return &unwindStepResult{state: unwindStateRefused, reason: unwindStepRefusedReason(loop.name), detail: detail}, false, nil
		}
	}
	if class.guardRejected {
		loop.rejected++
	} else {
		loop.rejected = 0
	}
	if loop.rejected >= unwindGuardRejectedLimit {
		return &unwindStepResult{state: unwindStateRefused, reason: unwindStepRefusedReason(loop.name), detail: class.detail}, false, nil
	}
	backoff := unwindBackoff[min(loop.neverRan, len(unwindBackoff)-1)]
	loop.neverRan++
	return nil, false, a.wait(ctx, backoff) // the deadline and the record are read again after it
}

// countAuthorityExpired adds a command the side's executor denied for
// expired authority to that side's list on the unwind record, once per id
// across epochs, and returns how many the side's list holds. The lists are
// saved with the next record or the ending.
func (a *unwindAttempt) countAuthorityExpired(side, id string) int {
	sides, _ := a.unwind()[unwindAuthorityExpiredField].(map[string]any)
	next := make(map[string]any, len(sides)+1)
	for key, value := range sides {
		next[key] = value
	}
	raw, _ := next[side].([]any)
	ids := make([]any, 0, len(raw)+1)
	for _, seen := range raw {
		if seen == id {
			return len(raw)
		}
		ids = append(ids, seen)
	}
	next[side] = append(ids, id)
	a.setUnwind(unwindAuthorityExpiredField, next)
	return len(ids) + 1
}

// next issues the step's next command unless the bound or a blocker ends
// the step.
func (a *unwindAttempt) next(ctx context.Context, loop *unwindStepLoop, previous *unwindRecord) (*unwindStepResult, error) {
	node, side := a.stepNode(loop.name)
	if loop.issued[loop.name] >= unwindMaxCommandsPerStep {
		result := a.retryable(loop.lastReason, side+"_unreachable")
		return &result, nil
	}
	blocked, err := a.blocker(ctx, node)
	if err != nil {
		return nil, a.wait(ctx, unwindPollWait)
	}
	if blocked != nil {
		return blocked, nil
	}
	if err := a.issue(ctx, loop.name, node, previous); err != nil {
		if errors.Is(err, errUnwindInterrupted) {
			return nil, err
		}
		if errors.Is(err, errUnwindNoTime) {
			result := a.retryable(loop.lastReason, unwindReasonAttemptDeadline)
			return &result, nil
		}
		if errors.Is(err, errUnwindCannotProgress) {
			return &unwindStepResult{state: unwindStateRetryable, reason: unwindReasonReleaseTooOld, detail: err.Error()}, nil
		}
		a.lastDetail = err.Error()
		return nil, a.wait(ctx, unwindPollWait)
	}
	loop.issued[loop.name]++
	return nil, nil
}

func (a *unwindAttempt) retryable(lastReason, fallback string) unwindStepResult {
	if lastReason == "" {
		lastReason = fallback
	}
	return unwindStepResult{state: unwindStateRetryable, reason: lastReason, detail: a.lastDetail}
}

func unwindStepRefusedReason(name string) string {
	if name == unwindStepResume {
		return unwindReasonResumeRefused
	}
	return unwindReasonAbortRefused
}

// blocker reads the target agent's unresolved outcomes: one of this move
// leaves the command unconfirmed, one of another job refuses (7.2).
func (a *unwindAttempt) blocker(ctx context.Context, node WorkloadRelocationNode) (*unwindStepResult, error) {
	outcomes, err := a.commands.ListUnresolvedOutcomes(ctx, a.req.TenantID, node.AgentID)
	if err != nil {
		return nil, err
	}
	for _, outcome := range outcomes {
		if outcome.CommandID == a.moveID || strings.HasPrefix(outcome.CommandID, a.moveID+"-") {
			return &unwindStepResult{state: unwindStateUnconfirmed, reason: unwindReasonCommandOutcomeUnknown, detail: "command " + outcome.CommandID + " has an unknown outcome"}, nil
		}
	}
	if len(outcomes) != 0 {
		return &unwindStepResult{state: unwindStateRefused, reason: unwindReasonNodeCommandUnresolved, detail: "command " + outcomes[0].CommandID + " of another job has an unknown outcome on the node"}, nil
	}
	return nil, nil
}

// issue commits the next command's record and only then sends it once,
// directly: never through the typed dispatch, whose convergence retries mint
// ids that were never committed. Its answer is read back by the next loop.
func (a *unwindAttempt) issue(ctx context.Context, name string, node WorkloadRelocationNode, previous *unwindRecord) error {
	var capability []byte
	var scope *wire.TransferRetirement
	if name == unwindStepAbortGranted {
		scope = a.scope
		if scope == nil {
			return fmt.Errorf("the destination retirement scope is not recorded")
		}
		if a.cfg.AdvancedIssuer == nil {
			return fmt.Errorf("%w: no Advanced issuer mints the retire capability", errUnwindCannotProgress)
		}
		var err error
		if capability, err = (&nativeRelocation{cfg: a.cfg, req: a.req}).issueRetirement(ctx, node, *scope); err != nil {
			return fmt.Errorf("issue the destination retirement capability: %w", err)
		}
	}
	if name == unwindStepAbort {
		if err := a.returnAdmission(ctx); err != nil {
			return err
		}
	}
	seq := 1
	if previous != nil {
		seq = previous.Seq + 1
	}
	id := fmt.Sprintf("%s-%s-%d", a.host, name, seq)
	step, err := a.req.transferStep(node, a.stepRequest(name), capability)
	if err != nil {
		return err
	}
	command, err := stackKitLifecycleCommand(id, step, a.release)
	if err != nil {
		return err
	}
	// The send's budget is decided before its record: a command the
	// remaining time cannot carry is never recorded and consumes no id.
	now := a.clock.Now()
	wait := min(a.deadline.Sub(now), unwindQueuedWait)
	if wait <= managedStackKitResultGrace {
		return errUnwindNoTime
	}
	sendCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	if err := bindManagedStackKitCommandBudget(sendCtx, command, step.Operation); err != nil {
		return errUnwindNoTime
	}
	a.setRecord(name, unwindRecord{ID: id, Seq: seq, IssuedAt: now.UTC().Format(time.RFC3339Nano), Scope: scope})
	if err := a.save(ctx); err != nil {
		return err
	}
	_, sendErr := sendStackKitCommandBoundedWithGraceForTenant(sendCtx, a.cfg.Sender, a.req.TenantID, node.AgentID, command, managedStackKitResultGrace)
	if errors.Is(sendErr, agentcontrol.ErrExecutionFenced) || errors.Is(sendErr, agentcontrol.ErrExecutionFenceUnavailable) {
		return errors.Join(errUnwindInterrupted, sendErr)
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(errUnwindInterrupted, err)
	}
	if sendErr != nil {
		a.lastDetail = sendErr.Error()
	}
	return nil
}

// checkRetirementScope admits the scope a destination awaits only for this
// transfer's abort (the check of nativeRelocation.retire).
func (a *unwindAttempt) checkRetirementScope(scope *wire.TransferRetirement) error {
	verb := "transfer-abort."
	if a.req.insideModernHomelab() {
		verb = "relocate-abort."
	}
	if scope == nil || scope.TransferID != a.docs.transferID || scope.Role != unwindSideDestination ||
		scope.OperationID != verb+strings.TrimPrefix(a.docs.transferID, "sha256:") {
		return fmt.Errorf("the destination asked to retire another transfer")
	}
	return nil
}

// unwindDocuments rebuilds the documents an unwind sends from the move row:
// the receipt, the transfer and archive, the admitted plan and destination
// signing fingerprint, and the source fingerprint from the receipt's key.
func unwindDocuments(outcome map[string]any, sourceOwner, moveID string) (transferDocuments, error) {
	text := func(key string) string {
		value, _ := outcome[key].(string)
		return value
	}
	docs := transferDocuments{operation: moveID, receipt: json.RawMessage(text("source_receipt")), transferID: text("transfer_id"),
		archive: text("archive_sha256"), plan: text("destination_plan_hash"), destFP: text("destination_fingerprint")}
	if len(docs.receipt) == 0 || docs.transferID == "" || docs.archive == "" || docs.plan == "" || docs.destFP == "" {
		return docs, fmt.Errorf("the move lacks the evidence an unwind needs")
	}
	var receipt struct {
		Signature struct {
			OwnerRef  string `json:"ownerRef"`
			PublicKey string `json:"publicKey"`
		} `json:"signature"`
	}
	if json.Unmarshal(docs.receipt, &receipt) != nil || receipt.Signature.OwnerRef != sourceOwner {
		return docs, fmt.Errorf("the move's source receipt differs from the source custody")
	}
	public, err := base64.RawStdEncoding.DecodeString(receipt.Signature.PublicKey)
	if err != nil || len(public) != 32 {
		return docs, fmt.Errorf("the move's source receipt has no signing key")
	}
	fingerprint := sha256.Sum256(public)
	docs.sourceFP = "sha256:" + hex.EncodeToString(fingerprint[:])
	return docs, nil
}

// Classes of one command read (7.3).
const (
	unwindCommandWaiting = iota
	unwindCommandExpiredQueued
	unwindCommandNeverRan
	unwindCommandDone
	unwindCommandActivated
	unwindCommandRefused
	unwindCommandUnconfirmed
	unwindCommandGrant
)

type unwindCommandClass struct {
	kind          int
	reason        string
	document      json.RawMessage
	scope         *wire.TransferRetirement
	guardRejected bool
	// authorityExpired marks the executor's admission denial; it counts
	// toward unwindAuthorityExpiredLimit across epochs.
	authorityExpired bool
	detail           string
	keyRequest       json.RawMessage
	memberPlan       string
}

// classifyUnwindCommand maps one durable command row to its unwind meaning
// (the table of section 7.3).
func classifyUnwindCommand(step, side string, record unwindRecord, in agentcontrol.CommandInspection, importDispatched bool, now time.Time) unwindCommandClass {
	abort := step != unwindStepResume
	unreachable := side + "_unreachable"
	if !in.Found {
		issued, err := time.Parse(time.RFC3339Nano, record.IssuedAt)
		if (err == nil && now.Sub(issued) < unwindRecordLifetime) || abort {
			return unwindCommandClass{kind: unwindCommandNeverRan, reason: unreachable}
		}
		return unwindCommandClass{kind: unwindCommandUnconfirmed, reason: unwindReasonResumeRecordExpired, detail: "the resume command record is gone"}
	}
	switch in.State {
	case agentcontrol.CommandStateQueued:
		if !now.Before(in.ExpiresAt) {
			return unwindCommandClass{kind: unwindCommandExpiredQueued}
		}
		return unwindCommandClass{kind: unwindCommandWaiting}
	case agentcontrol.CommandStateOutcomeUnknown:
		return unwindCommandClass{kind: unwindCommandUnconfirmed, reason: unwindReasonCommandOutcomeUnknown, detail: "command " + record.ID + " has an unknown outcome"}
	case agentcontrol.CommandStateFailed:
		return classifyFailedUnwindCommand(step, unreachable, in.Error)
	case agentcontrol.CommandStateCompleted:
		return classifyCompletedUnwindCommand(step, unreachable, in, importDispatched)
	}
	// dispatched, or a state this revision does not know: read it again.
	return unwindCommandClass{kind: unwindCommandWaiting}
}

// classifyFailedUnwindCommand reads a failed row's error marker.
func classifyFailedUnwindCommand(step, unreachable, text string) unwindCommandClass {
	detail := truncateUnwindError(text)
	switch {
	case strings.HasPrefix(text, unwindCancelledBeforeDispatch):
		return unwindCommandClass{kind: unwindCommandNeverRan, reason: unwindReasonWaitingBehindCopy, detail: detail}
	case strings.HasPrefix(text, unwindAuthorityExpired), strings.HasPrefix(text, unwindResolvedNotApplied):
		return unwindCommandClass{kind: unwindCommandNeverRan, reason: unreachable, detail: detail}
	case strings.HasPrefix(text, unwindGuardRejected):
		return unwindCommandClass{kind: unwindCommandNeverRan, reason: unreachable, guardRejected: true, detail: detail}
	case strings.HasPrefix(text, unwindResolvedConverged):
		if step != unwindStepResume {
			return unwindCommandClass{kind: unwindCommandNeverRan, reason: unreachable, detail: detail}
		}
		return unwindCommandClass{kind: unwindCommandDone}
	}
	return unwindCommandClass{kind: unwindCommandRefused, reason: unwindStepRefusedReason(step), detail: detail}
}

// classifyCompletedUnwindCommand reads a completed row: a success is done,
// a refusal is classified by the pinned CLI's error text.
func classifyCompletedUnwindCommand(step, unreachable string, in agentcontrol.CommandInspection, importDispatched bool) unwindCommandClass {
	abort := step != unwindStepResume
	refused := unwindCommandClass{kind: unwindCommandRefused, reason: unwindStepRefusedReason(step)}
	if in.Result == nil {
		refused.detail = "the command completed without a result"
		return refused
	}
	evidence, parseErr := stackkitcommand.ParseApplicationTransferEvidence(in.Command, in.Result)
	if in.Result.Success {
		if parseErr != nil {
			refused.detail = parseErr.Error()
			return refused
		}
		return unwindCommandClass{kind: unwindCommandDone, document: evidence.Document, keyRequest: evidence.MemberKeyRequest, memberPlan: memberReturnPlan(in.Command)}
	}
	text := in.Result.Stderr + "\n" + evidence.Error + "\n" + string(evidence.Document)
	detail := truncateUnwindError(strings.TrimSpace(evidence.Error + " " + in.Result.Stderr))
	if executorDeniedBeforeStart(in.Result, evidence, parseErr) {
		return unwindCommandClass{kind: unwindCommandNeverRan, reason: unreachable, guardRejected: true, authorityExpired: true,
			detail: truncateUnwindError(in.Result.Stderr)}
	}
	if class, ok := classifyUnwindRefusalText(abort, importDispatched, unreachable, text, detail); ok {
		return class
	}
	if step == unwindStepAbort {
		var denial struct {
			Status             string                   `json:"status"`
			TransferRetirement *wire.TransferRetirement `json:"transferRetirement"`
		}
		if json.Unmarshal(evidence.Document, &denial) == nil && denial.Status == "awaiting-capability" && denial.TransferRetirement != nil {
			return unwindCommandClass{kind: unwindCommandGrant, scope: denial.TransferRetirement}
		}
	}
	refused.detail = detail
	return refused
}

// executorDeniedBeforeStart reports the Guard executor's authority_expired
// admission denial in the exact shape of its FailureResult, which proves the
// CLI never started: the generic result envelope names no step and carries
// no document, no event was written, and stderr is the denial the envelope
// repeats. A row in the envelope the CLI writes names its step: it ran,
// whatever its stderr begins with, and is classified as a CLI refusal.
func executorDeniedBeforeStart(result *agentpb.StackKitResult, evidence stackkitcommand.ApplicationTransferEvidence, parseErr error) bool {
	stderr := strings.TrimSpace(result.GetStderr())
	return parseErr != nil && !result.GetSuccess() && evidence.Step == "" && len(evidence.Document) == 0 &&
		len(result.GetEventsJsonl()) == 0 && strings.HasPrefix(stderr, unwindExecutorAuthorityExpired) &&
		strings.TrimSpace(evidence.Error) == stderr
}

// classifyUnwindRefusalText maps the refusal texts of the pinned CLI (7.3).
func classifyUnwindRefusalText(abort, importDispatched bool, unreachable, text, detail string) (unwindCommandClass, bool) {
	converging := strings.Contains(strings.ToLower(text), unwindTextConverging)
	switch {
	case abort && (strings.Contains(text, unwindTextActivated) || strings.Contains(text, unwindTextCommitted)):
		return unwindCommandClass{kind: unwindCommandActivated, detail: detail}, true
	case abort && strings.Contains(text, unwindTextLeaseHeld) && importDispatched:
		return unwindCommandClass{kind: unwindCommandRefused, reason: unwindReasonDestinationJournalOpen, detail: detail}, true
	case abort && (strings.Contains(text, unwindTextLeaseHeld) || converging):
		return unwindCommandClass{kind: unwindCommandNeverRan, reason: unwindReasonDestinationBusy, detail: detail}, true
	case converging:
		return unwindCommandClass{kind: unwindCommandNeverRan, reason: unreachable, detail: detail}, true
	}
	return unwindCommandClass{}, false
}

// RelocationUnwindMoveStore is what the unwind job reads and writes of the
// move row.
type RelocationUnwindMoveStore interface {
	GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
	UpdateRelocationUnwind(ctx context.Context, tenantID, moveID string, epoch int, execution controlplane.RelocationUnwindExecution, patch map[string]any) error
}

// Fields of the unwind job's own result, copied with each record it commits
// so the terminal observer and the reclaimer read them without the move.
const (
	unwindResultRelocationJobID = "relocation_job_id"
	unwindResultEpoch           = "epoch"
	unwindResultOutcomeState    = "outcome_state"
	unwindResultReasonCode      = "unwind_reason_code"
)

// RegisterWorkloadRelocationUnwindHandler registers the unwind job with the
// lifecycle configuration of the move and the store that holds the move row.
// Without that store (a store that cannot read a move with its payload) the
// job ends with a configuration error and sends nothing; the owner's route
// refuses before it claims (section 10).
func RegisterWorkloadRelocationUnwindHandler(q *Queue, cfg StackKitLifecycleConfig, store RelocationUnwindMoveStore) {
	q.RegisterHandler(JobTypeWorkloadRelocationUnwind, WorkloadRelocationUnwindHandler(cfg, store))
}

// WorkloadRelocationUnwindHandler runs one unwind attempt (section 8).
func WorkloadRelocationUnwindHandler(cfg StackKitLifecycleConfig, store RelocationUnwindMoveStore) JobHandler {
	return func(ctx context.Context, job *Job, q *Queue) error {
		return runWorkloadRelocationUnwind(ctx, cfg, store, systemUnwindClock{}, job, q)
	}
}

// unwindStart is what an unwind job reads before its attempt.
type unwindStart struct {
	tenantID, ownerID, moveID string
	epoch                     int
	outcome                   map[string]any
	superseded                bool
	deadline                  time.Time
	req                       WorkloadRelocationRequest
}

// loadRelocationUnwind reads the move with its payload and checks that this
// job owns its current attempt.
func loadRelocationUnwind(ctx context.Context, store RelocationUnwindMoveStore, job *Job) (unwindStart, error) {
	payload := job.Snapshot().Payload
	var start unwindStart
	start.tenantID, _ = payload["tenant_id"].(string)
	start.ownerID, _ = payload["owner_id"].(string)
	start.moveID, _ = payload["relocation_job_id"].(string)
	if start.tenantID == "" || start.ownerID == "" || start.moveID == "" {
		return start, fmt.Errorf("the unwind job names no tenant, owner or move")
	}
	move, err := store.GetJobForRecovery(ctx, start.tenantID, start.moveID)
	if err != nil {
		return start, fmt.Errorf("read the move: %w", err)
	}
	if move.Type != string(JobTypeWorkloadRelocation) || move.Payload["owner_id"] != start.ownerID {
		return start, fmt.Errorf("the unwind job names another move")
	}
	start.outcome = map[string]any{}
	if stored, _ := move.Result[WorkloadRelocationResultField].(map[string]any); stored != nil {
		start.outcome = cloneJobMap(stored)
	}
	unwind, _ := start.outcome["unwind"].(map[string]any)
	start.epoch = unwindEpoch(unwind["epoch"])
	if jobID, _ := unwind["job_id"].(string); jobID != job.ID || start.epoch < 1 {
		start.superseded = true
		return start, nil
	}
	if start.deadline, err = time.Parse(time.RFC3339, fmt.Sprint(unwind["attempt_deadline"])); err != nil {
		return start, fmt.Errorf("the unwind attempt has no deadline")
	}
	raw, err := json.Marshal(move.Payload[workloadRelocationPayloadField])
	if err == nil {
		err = json.Unmarshal(raw, &start.req)
	}
	if err != nil || start.req.TenantID != start.tenantID || start.req.OwnerID != start.ownerID {
		return start, fmt.Errorf("the move request cannot be read")
	}
	return start, nil
}

func runWorkloadRelocationUnwind(ctx context.Context, cfg StackKitLifecycleConfig, store RelocationUnwindMoveStore, clock unwindClock, job *Job, q *Queue) error {
	commands, ok := cfg.Sender.(unwindCommandStore)
	if store == nil || !ok || cfg.Sender == nil {
		return NewConfigError(fmt.Errorf("the unwind requires the move store and the durable command Hub"))
	}
	cfg.Sender = newExecutionLossSender(cfg.Sender, job, q)
	start, err := loadRelocationUnwind(ctx, store, job)
	if err != nil {
		return NewPermanentError(err)
	}
	if start.superseded {
		// A newer attempt owns the move: nothing is sent and no status changes.
		result := map[string]any{unwindResultRelocationJobID: start.moveID, WorkloadRelocationUnwindStateField: unwindStateSuperseded}
		if epoch, ok := unwindJobEpoch(start.moveID, job.ID); ok {
			result[unwindResultEpoch] = epoch // this job's own epoch, not the newer one
		}
		job.replaceResult(result)
		return nil
	}
	release, err := resolveRelocationRelease(ctx, cfg, start.req)
	if err != nil {
		return NewConfigError(err)
	}
	// Invariant B: every command of this job is enqueued only while it holds
	// its execution.
	ctx = agentcontrol.WithExecutionFence(ctx, agentcontrol.ExecutionFence{TenantID: start.tenantID, JobID: job.ID, OwnerID: controlplane.ProcessExecutionOwnerID()})
	attempt := &unwindAttempt{cfg: cfg, commands: commands, clock: clock, req: start.req, release: release, moveID: start.moveID, host: job.ID,
		deadline: start.deadline, outcome: start.outcome, touched: map[string]bool{}}
	execution := controlplane.RelocationUnwindExecution{JobID: job.ID, OwnerID: controlplane.ProcessExecutionOwnerID()}
	attempt.commit = func(ctx context.Context, patch map[string]any) error {
		// A job that lost its execution writes nothing, the move row least of
		// all; the store also refuses the write unless this job still holds
		// its execution.
		if job.Snapshot().PersistenceSuppressed {
			detachLostExecution(q, job)
			return ErrExecutionSnapshotFenced
		}
		if updateErr := store.UpdateRelocationUnwind(ctx, start.tenantID, start.moveID, start.epoch, execution, patch); updateErr != nil {
			if errors.Is(updateErr, controlplane.ErrConflict) {
				// The move was terminal at the claim, and a newer attempt can
				// be claimed only once this job is terminal: a refused update
				// means this job lost its execution.
				updateErr = errors.Join(ErrExecutionSnapshotFenced, updateErr)
				detachLostExecution(q, job)
			}
			return updateErr
		}
		job.replaceResult(unwindJobResult(start.moveID, start.epoch, attempt.outcome))
		syncer := q.executionSnapshotSyncer()
		if syncer == nil {
			return fmt.Errorf("durable unwind checkpoint is unavailable")
		}
		syncErr := syncer(ctx, job.Snapshot())
		detachIfLost(q, job, syncErr)
		return syncErr
	}
	job.setStep("stackkit_transfer_unwind")
	q.UpdateProgress(job.ID, 10, "Starting the application here again")
	state, err := attempt.run(ctx)
	if err != nil {
		detachIfLost(q, job, err)
		return NewPermanentError(err)
	}
	if state == unwindStateDone {
		q.UpdateProgress(job.ID, 100, "The application runs on this server again")
		return nil
	}
	reason, _ := attempt.unwind()["reason_code"].(string)
	return NewPermanentError(fmt.Errorf("the unwind attempt ended %s (%s)", state, reason))
}

// lostExecution reports an error or job state by which a move or an unwind
// job learns that it no longer holds its execution (section 5.2, cause 1):
// the Hub's fence on a send, a fenced snapshot sync (the orchestrator maps a
// sync's ErrConflict to ErrExecutionSnapshotFenced, the unwind maps a refused
// move-row update to it), or persistence already suppressed.
func lostExecution(err error, job *Job) bool {
	return errors.Is(err, agentcontrol.ErrExecutionFenced) || errors.Is(err, ErrExecutionSnapshotFenced) || (job != nil && job.Snapshot().PersistenceSuppressed)
}

// detachLostExecution is the single path a move or an unwind job takes the
// moment it learns it lost its execution: its local run is detached, so its
// context ends (a sibling command stops waiting), and neither the progress
// sync nor the shutdown flush writes its row or renews its lease again. The
// reclaim owns the terminal write and the withdrawal of queued commands.
func detachLostExecution(q *Queue, job *Job) {
	if q != nil && job != nil {
		q.DetachFencedExecution(job.ID, "The job lost its execution; the reclaim ends it")
	}
}

// detachIfLost takes the detach path when err shows a lost execution.
func detachIfLost(q *Queue, job *Job, err error) {
	if err != nil && lostExecution(err, job) {
		detachLostExecution(q, job)
	}
}

// executionLossSender detaches its job the moment a send reports the fence.
// It passes every other answer, and the durable command reads, through.
type executionLossSender struct {
	inner StackKitCommandSender
	job   *Job
	q     *Queue
}

func newExecutionLossSender(inner StackKitCommandSender, job *Job, q *Queue) StackKitCommandSender {
	return &executionLossSender{inner: inner, job: job, q: q}
}

func (s *executionLossSender) observe(result *agentpb.StackKitResult, err error) (*agentpb.StackKitResult, error) {
	if errors.Is(err, agentcontrol.ErrExecutionFenced) {
		detachLostExecution(s.q, s.job)
	}
	return result, err
}

func (s *executionLossSender) SendStackKitCommand(ctx context.Context, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	return s.observe(s.inner.SendStackKitCommand(ctx, agentID, command))
}

func (s *executionLossSender) SendStackKitCommandForTenant(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if scoped, ok := s.inner.(tenantStackKitCommandSender); ok {
		return s.observe(scoped.SendStackKitCommandForTenant(ctx, tenantID, agentID, command))
	}
	return s.observe(s.inner.SendStackKitCommand(ctx, agentID, command))
}

func (s *executionLossSender) EnforcesExecutionFence() bool {
	fenced, ok := s.inner.(agentcontrol.FencedSender)
	return ok && fenced.EnforcesExecutionFence()
}

func (s *executionLossSender) InspectStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (agentcontrol.CommandInspection, error) {
	store, ok := s.inner.(unwindCommandStore)
	if !ok {
		return agentcontrol.CommandInspection{}, fmt.Errorf("the command channel keeps no durable records")
	}
	return store.InspectStackKitCommandForTenant(ctx, tenantID, commandID)
}

func (s *executionLossSender) WithdrawQueuedStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (agentcontrol.CommandWithdrawal, error) {
	store, ok := s.inner.(unwindCommandStore)
	if !ok {
		return agentcontrol.CommandWithdrawal{}, fmt.Errorf("the command channel keeps no durable records")
	}
	return store.WithdrawQueuedStackKitCommandForTenant(ctx, tenantID, commandID)
}

func (s *executionLossSender) ListUnresolvedOutcomes(ctx context.Context, tenantID, agentID string) ([]agentcontrol.UnresolvedOutcome, error) {
	store, ok := s.inner.(unwindCommandStore)
	if !ok {
		return nil, agentcontrol.ErrCommandNotPending
	}
	return store.ListUnresolvedOutcomes(ctx, tenantID, agentID)
}

// resolveRelocationRelease is the pinned release of a move's two nodes.
func resolveRelocationRelease(ctx context.Context, cfg StackKitLifecycleConfig, req WorkloadRelocationRequest) (stackkitrelease.Release, error) {
	resolve := cfg.releaseResolver
	if resolve == nil {
		resolve = func() (*stackkitrelease.Release, error) { return relocationCandidateRelease(ctx, req) }
	}
	release, err := resolve()
	if err == nil && release == nil {
		err = fmt.Errorf("pinned published StackKits release is not configured")
	}
	if err != nil {
		return stackkitrelease.Release{}, err
	}
	return *release, nil
}

// unwindJobEpoch is the epoch in an unwind job's id <move>-unwind-<epoch>.
func unwindJobEpoch(moveID, jobID string) (int, bool) {
	raw, ok := strings.CutPrefix(jobID, moveID+"-unwind-")
	if !ok {
		return 0, false
	}
	epoch, err := strconv.Atoi(raw)
	return epoch, err == nil && epoch >= 1
}

// unwindEpoch reads unwind.epoch: a JSON number from the database or an int
// from the memory store.
func unwindEpoch(value any) int {
	switch v := value.(type) {
	case float64:
		if v == float64(int(v)) {
			return int(v)
		}
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

// unwindJobResult is the unwind job's own result: the copies of section 8.
func unwindJobResult(moveID string, epoch int, outcome map[string]any) map[string]any {
	unwind, _ := outcome["unwind"].(map[string]any)
	return map[string]any{
		unwindResultRelocationJobID: moveID, unwindResultEpoch: epoch, unwindResultOutcomeState: outcome["state"],
		WorkloadRelocationUnwindStateField: unwind["state"], unwindResultReasonCode: unwind["reason_code"],
	}
}
