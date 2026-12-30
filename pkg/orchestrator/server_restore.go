package orchestrator

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// A server is restored from its newest backup, and its last restore is undone
// from the snapshot StackKits made of the data that restore replaced. One
// judgment serves the read, the request and the start of the job. Everything the
// records do not prove is a refusal: which backup is the newest, how the last
// restore ended, and that nothing changed the server since it when it is undone.

// ServerRestoreTarget names one server of its owner.
type ServerRestoreTarget struct{ TenantID, OwnerID, StackID, ServerID string }

// ServerRestoreRequest restores a server from the backup taken at BackupTakenAt,
// or undoes the restore of the job RestoreID. The caller has admitted RequestedBy
// for this server.
type ServerRestoreRequest struct {
	ServerRestoreTarget
	BackupTakenAt               time.Time
	RestoreID                   string
	IdempotencyKey, RequestedBy string
	// DecisionPrincipal is set when the owner's restores wait for a signed answer
	// (flag stackkit_decision_receipt).
	DecisionPrincipal string
}

// How a restore stands.
const (
	ServerRestoreStatePending   = persistentStatePending
	ServerRestoreStateRunning   = "running"
	ServerRestoreStateRestored  = "restored"
	ServerRestoreStateUnchanged = "unchanged"
	ServerRestoreStateBack      = "rolled_back"
	ServerRestoreStateUnknown   = "unresolved"
)

// ServerRestoreRun is one restore of a server.
type ServerRestoreRun struct {
	JobID string
	// State is one of ServerRestoreState*. Reason says why nothing was restored.
	State, Reason string
	// UndoneRestoreID is the restore this one undid.
	UndoneRestoreID    string
	BackupTakenAt      *time.Time
	StartedAt, EndedAt *time.Time
}

// ServerRestoreStatus is the last restore of a server and why it cannot be
// restored or that restore undone now; both are empty when they can.
type ServerRestoreStatus struct {
	Last                        *ServerRestoreRun
	RestoreBlocker, UndoBlocker string
	// UndoRestoreID is the restore an undo would take back. It is not always
	// Last: a later one can have ended before it touched live data.
	UndoRestoreID string
}

// recordedRestores is how many jobs of a homelab are read for its last restore.
const recordedRestores = 500

// serverRestoreRecord is one restore with what an undo needs of it.
type serverRestoreRecord struct {
	run ServerRestoreRun
	// admitted: the server may have been sent the restore, and may have made the
	// snapshot of its live data.
	admitted                       bool
	safetySnapshotID, planHash     string
	activationID, observedCommand  string
	open, live, neverTouchedServer bool
}

// serverRestoreFacts are the records one judgment reads.
type serverRestoreFacts struct {
	stack    *orchestratorStack
	binding  stackKitLifecycleAgentBinding
	restores []serverRestoreRecord
	// otherOpen: another job of the homelab that can change it is open.
	otherOpen bool
}

func refuseRestore(reason string) error { return &jobs.ServerRestoreRefusedError{Reason: reason} }

// restoreRefusal turns the shared judgments of a change undo into the same
// reasons of a restore.
func restoreRefusal(err error) error {
	var refused *jobs.ChangeUndoRefusedError
	if errors.As(err, &refused) {
		return refuseRestore(refused.Reason)
	}
	return err
}

// CanRestoreServers reports whether this installation can restore a server at
// all: it needs the recorded jobs, the server's reports about its disk and the
// durable command queue.
func (o *Orchestrator) CanRestoreServers() bool {
	if o == nil || o.jobStore == nil || o.cfg.RestoreChecks == nil {
		return false
	}
	_, activity := o.StackKitCommander().(hostActivityReader)
	return activity
}

// ServerRestoreStatus says how the last restore of the server stands and whether
// the backup taken at takenAt can be restored now. takenAt is nil when the server
// reported none.
func (o *Orchestrator) ServerRestoreStatus(ctx context.Context, target ServerRestoreTarget, takenAt *time.Time) (ServerRestoreStatus, error) {
	var out ServerRestoreStatus
	reason := func(judged error) (string, error) {
		var refused *jobs.ServerRestoreRefusedError
		if errors.As(judged, &refused) {
			return refused.Reason, nil
		}
		return "", judged
	}
	facts, err := o.serverRestoreFacts(ctx, target, "")
	if err != nil {
		out.RestoreBlocker, err = reason(err)
		out.UndoBlocker = out.RestoreBlocker
		return out, err
	}
	if len(facts.restores) > 0 {
		out.Last = &facts.restores[0].run
	}
	if out.RestoreBlocker, err = reason(o.admitsNewRestore(ctx, target, facts, takenAt)); err != nil {
		return out, err
	}
	if last := facts.last(); last != nil {
		out.UndoRestoreID = last.run.JobID
	}
	out.UndoBlocker, err = reason(o.admitsRestoreUndo(ctx, target, facts, out.UndoRestoreID))
	return out, err
}

// StartedServerRestore is the restore an earlier request with the same key
// started, nil when there is none: a repeated request gets that job, whatever
// the server did since. A key that started another restore is a refusal.
func (o *Orchestrator) StartedServerRestore(ctx context.Context, request ServerRestoreRequest) (*ServerRestoreRun, error) {
	prepared, err := o.serverRestoreJob(ctx, request)
	if err != nil {
		return nil, err
	}
	id, replayed, err := o.ReplayRestoreActivationRequest(ctx, prepared)
	var conflict *RestoreActivationRequestConflict
	switch {
	case errors.As(err, &conflict):
		return nil, refuseRestore(jobs.ServerRestoreKeyReused)
	case err != nil || !replayed:
		return nil, err
	}
	row, err := o.jobStore.GetJob(ctx, request.TenantID, id)
	if err != nil {
		return nil, fmt.Errorf("read the restore %s: %w", id, err)
	}
	run := restoreRecordOf(*row).run
	return &run, nil
}

// StartServerRestore starts the restore or its undo as one job. A refusal is a
// *jobs.ServerRestoreRefusedError.
func (o *Orchestrator) StartServerRestore(ctx context.Context, request ServerRestoreRequest) (*ServerRestoreRun, error) {
	if !o.CanRestoreServers() || request.RequestedBy == "" {
		return nil, fmt.Errorf("%w: restoring a server needs its records and who asked", ErrStackKitLifecycleUnavailable)
	}
	if started, err := o.StartedServerRestore(ctx, request); err != nil || started != nil {
		return started, err
	}
	facts, err := o.serverRestoreFacts(ctx, request.ServerRestoreTarget, "")
	if err != nil {
		return nil, err
	}
	if request.RestoreID != "" {
		err = o.admitsRestoreUndo(ctx, request.ServerRestoreTarget, facts, request.RestoreID)
	} else {
		err = o.admitsNewRestore(ctx, request.ServerRestoreTarget, facts, &request.BackupTakenAt)
	}
	if err != nil {
		return nil, err
	}
	prepared, err := o.serverRestoreJob(ctx, request)
	if err != nil {
		return nil, err
	}
	id, err := o.EnqueueStackKitLifecycle(ctx, prepared)
	var conflict *RestoreActivationRequestConflict
	if errors.As(err, &conflict) {
		return nil, refuseRestore(jobs.ServerRestoreKeyReused)
	}
	if err != nil {
		return nil, err
	}
	return &ServerRestoreRun{JobID: id, State: ServerRestoreStatePending}, nil
}

// serverRestoreJob is the one job of a request. Its id comes from the server and
// the key.
func (o *Orchestrator) serverRestoreJob(ctx context.Context, request ServerRestoreRequest) (jobs.StackKitLifecycleRequest, error) {
	var none jobs.StackKitLifecycleRequest
	stack, err := o.restoreStack(ctx, request.ServerRestoreTarget)
	if err != nil {
		return none, err
	}
	binding, err := o.serverBinding(ctx, stack, request.ServerID)
	if err != nil {
		return none, restoreRefusal(err)
	}
	prepared := jobs.StackKitLifecycleRequest{
		TenantID: request.TenantID, OwnerID: request.OwnerID, StackID: request.StackID, AgentID: binding.AgentID,
		Operation: jobs.StackKitLifecycleBackupRestoreActivate, OwnerApproved: true, StackKit: jobs.DefaultBasementKitRef,
		UndoneRestoreID: request.RestoreID, ServerRestoreRequestedBy: request.RequestedBy, DecisionPrincipal: request.DecisionPrincipal,
	}
	kind := "undo"
	if request.RestoreID == "" {
		kind, prepared.RestoreBackupTakenAt = "restore", jobs.FormatBackupTime(request.BackupTakenAt)
	}
	key := sha256.Sum256([]byte(strings.Join([]string{"server-restore/v1", request.ServerID, kind, request.IdempotencyKey}, "\x00")))
	return jobs.PrepareRestoreActivationIdempotency(prepared, fmt.Sprintf("%x", key))
}

func (o *Orchestrator) restoreStack(ctx context.Context, target ServerRestoreTarget) (*orchestratorStack, error) {
	if target.StackID == "" || target.ServerID == "" {
		return nil, refuseRestore(jobs.ServerRestoreKitUnsupported)
	}
	stack, err := o.findStackForJob(ctx, target.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: target.TenantID, OwnerID: target.OwnerID})
	if err != nil {
		return nil, err
	}
	if stack.tenantID != target.TenantID || stack.ownerID != target.OwnerID {
		return nil, controlplane.ErrNotFound
	}
	kit := jobs.NormalizeStackKitRef(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)))
	if kit != jobs.DefaultBasementKitRef {
		return nil, refuseRestore(jobs.ServerRestoreKitUnsupported)
	}
	return stack, nil
}

// admitServerRestore judges the restore again for its job: it can have waited.
func (o *Orchestrator) admitServerRestore(ctx context.Context, req jobs.StackKitLifecycleRequest, jobID string) (jobs.ServerRestoreSource, error) {
	var none jobs.ServerRestoreSource
	serverID, err := o.serverOfAgent(ctx, req)
	if err != nil {
		return none, err
	}
	target := ServerRestoreTarget{TenantID: req.TenantID, OwnerID: req.OwnerID, StackID: req.StackID, ServerID: serverID}
	facts, err := o.serverRestoreFacts(ctx, target, jobID)
	if err != nil {
		return none, err
	}
	if facts.binding.AgentID != req.AgentID {
		return none, refuseRestore(jobs.ServerRestoreServerUnknown)
	}
	if req.UndoneRestoreID != "" {
		return o.judgeRestoreUndo(ctx, target, facts, req.UndoneRestoreID, jobID)
	}
	takenAt, err := time.Parse(time.RFC3339Nano, req.RestoreBackupTakenAt)
	if err != nil {
		return none, refuseRestore(jobs.ServerRestoreBackupChanged)
	}
	if err := o.judgeNewRestore(ctx, target, facts, &takenAt); err != nil {
		return none, err
	}
	var source jobs.ServerRestoreSource
	if last := facts.last(); last != nil {
		source.LastSafetySnapshotID = last.safetySnapshotID
	}
	return source, nil
}

// admitsNewRestore judges a restore that was not started yet.
func (o *Orchestrator) admitsNewRestore(ctx context.Context, target ServerRestoreTarget, facts serverRestoreFacts, takenAt *time.Time) error {
	if err := o.nothingRuns(ctx, target, facts); err != nil {
		return err
	}
	if err := o.judgeNewRestore(ctx, target, facts, takenAt); err != nil {
		return err
	}
	return o.serverTakesRestore(ctx, target, facts)
}

// admitsRestoreUndo judges an undo that was not started yet.
func (o *Orchestrator) admitsRestoreUndo(ctx context.Context, target ServerRestoreTarget, facts serverRestoreFacts, restoreID string) error {
	if err := o.nothingRuns(ctx, target, facts); err != nil {
		return err
	}
	if _, err := o.judgeRestoreUndo(ctx, target, facts, restoreID, ""); err != nil {
		return err
	}
	return o.serverTakesRestore(ctx, target, facts)
}

func (o *Orchestrator) judgeNewRestore(ctx context.Context, target ServerRestoreTarget, facts serverRestoreFacts, takenAt *time.Time) error {
	if takenAt == nil || takenAt.IsZero() {
		return refuseRestore(jobs.RestoreCheckNoBackup)
	}
	for _, restore := range facts.restores {
		started, ended := restore.run.StartedAt, restore.run.EndedAt
		// The copy a restore made that changed nothing in the end holds the live
		// data, as any backup does.
		changed := restore.live || restore.run.State == ServerRestoreStateUnknown
		if changed && started != nil && ended != nil && !takenAt.Before(*started) && !takenAt.After(*ended) {
			// Taken while that restore ran, so by the restore itself. The job
			// compares the snapshots as well.
			return refuseRestore(jobs.ServerRestoreSafetyCopy)
		}
	}
	return o.judgeRestoreHome(ctx, target, facts)
}

// judgeRestoreUndo decides whether the restore is the last one, replaced the live
// data and is still the last thing that changed the server.
func (o *Orchestrator) judgeRestoreUndo(ctx context.Context, target ServerRestoreTarget, facts serverRestoreFacts, restoreID, undoJobID string) (jobs.ServerRestoreSource, error) {
	var none jobs.ServerRestoreSource
	last := facts.last()
	switch {
	case last == nil:
		return none, refuseRestore(jobs.ServerRestoreNone)
	case last.run.JobID != restoreID:
		return none, refuseRestore(jobs.ServerRestoreNotLast)
	}
	if err := o.judgeRestoreHome(ctx, target, facts); err != nil {
		return none, err
	}
	if !last.live || last.safetySnapshotID == "" || last.planHash == "" {
		return none, refuseRestore(jobs.ServerRestoreNone)
	}
	queue, ok := o.StackKitCommander().(hostActivityReader)
	if !ok {
		return none, refuseRestore(jobs.ServerRestoreServerUnknown)
	}
	since := jobs.SinceRestore(last.observedCommand, append(facts.withoutEffectSince(last), restoreID, undoJobID)...)
	activity, err := queue.HostActivitySinceForTenant(ctx, target.TenantID, facts.binding.AgentID, *since)
	switch {
	case errors.Is(err, agentcontrol.ErrObservationUnavailable):
		return none, refuseRestore(jobs.ServerRestoreTooOld)
	case err != nil:
		return none, fmt.Errorf("read what happened on the server of agent %s: %w", facts.binding.AgentID, err)
	case activity.Changing:
		return none, refuseRestore(jobs.ServerRestoreServerChanged)
	}
	return jobs.ServerRestoreSource{LastSafetySnapshotID: last.safetySnapshotID, PlanHash: last.planHash, Since: since}, nil
}

// judgeRestoreHome refuses what stands in the way of a restore and of its undo
// alike: a restore without a confirmed end, an open change and a locked service.
func (o *Orchestrator) judgeRestoreHome(ctx context.Context, target ServerRestoreTarget, facts serverRestoreFacts) error {
	if last := facts.last(); last != nil && last.run.State == ServerRestoreStateUnknown {
		return refuseRestore(jobs.ServerRestoreUnresolved)
	}
	if err := controlplane.RequireNoUnfinishedChange(facts.stack.config); err != nil {
		if errors.Is(err, controlplane.ErrSettlementPending) || errors.Is(err, controlplane.ErrHomeReachOpen) {
			return refuseRestore(jobs.ServerRestoreChangeRunning)
		}
		return err
	}
	return restoreRefusal(o.judgeServiceLocks(ctx, LastChange{TenantID: target.TenantID, OwnerID: target.OwnerID, StackID: target.StackID, ServerID: target.ServerID}))
}

// nothingRuns refuses while another operation of the homelab or of this server is
// open. The job itself does not ask it: a home runs one job at a time.
func (o *Orchestrator) nothingRuns(ctx context.Context, target ServerRestoreTarget, facts serverRestoreFacts) error {
	if slices.ContainsFunc(facts.restores, func(restore serverRestoreRecord) bool { return restore.open }) {
		return refuseRestore(jobs.ServerRestoreRunning)
	}
	if facts.otherOpen {
		return refuseRestore(jobs.ServerRestoreChangeRunning)
	}
	queue, ok := o.StackKitCommander().(hostActivityReader)
	if !ok {
		return refuseRestore(jobs.ServerRestoreServerUnknown)
	}
	activity, err := queue.HostActivitySinceForTenant(ctx, target.TenantID, facts.binding.AgentID, agentcontrol.HostObservation{})
	if err != nil {
		return fmt.Errorf("read what runs on the server of agent %s: %w", facts.binding.AgentID, err)
	}
	if activity.Changing {
		return refuseRestore(jobs.RestoreCheckServerBusy)
	}
	return nil
}

// serverTakesRestore asks what a restore test asks: whether the server is on, not
// under maintenance and has told how full its disk is, and whether its StackKits
// says how much a restore writes.
func (o *Orchestrator) serverTakesRestore(ctx context.Context, target ServerRestoreTarget, facts serverRestoreFacts) error {
	if o.cfg.RestoreChecks == nil {
		return refuseRestore(jobs.RestoreCheckRoomUnknown)
	}
	blocker, err := o.cfg.RestoreChecks.RestoreCheckBlocker(ctx, target.TenantID, target.StackID, facts.binding.AgentID, jobs.RestoreSize{})
	if err != nil {
		return err
	}
	if blocker != "" {
		return refuseRestore(blocker)
	}
	version, err := jobs.DecisionReceiptNodeRelease(ctx, target.TenantID, target.StackID, facts.binding.AgentID, nil)
	if err != nil {
		return fmt.Errorf("read the StackKits version of the server: %w", err)
	}
	if !stackkitcommand.ReleaseAtLeast(version, stackkitcommand.MinRestoreTestRelease) {
		return refuseRestore(jobs.RestoreCheckNeedsUpdate)
	}
	return nil
}

// serverRestoreFacts reads the records of the server. ownJobID is the job that
// asks, which is no restore to judge.
func (o *Orchestrator) serverRestoreFacts(ctx context.Context, target ServerRestoreTarget, ownJobID string) (serverRestoreFacts, error) {
	var facts serverRestoreFacts
	stack, err := o.restoreStack(ctx, target)
	if err != nil {
		return facts, err
	}
	if o.jobStore == nil {
		return facts, fmt.Errorf("%w: the recorded jobs cannot be read", ErrStackKitLifecycleUnavailable)
	}
	facts.stack = stack
	if facts.binding, err = o.serverBinding(ctx, stack, target.ServerID); err != nil {
		return facts, restoreRefusal(err)
	}
	rows, err := o.jobStore.ListJobsByStack(ctx, target.TenantID, target.StackID, recordedRestores)
	if err != nil {
		return facts, fmt.Errorf("read the jobs of stack %s: %w", target.StackID, err)
	}
	// Newest first, whatever the store's order is.
	slices.SortStableFunc(rows, func(a, b controlplane.Job) int { return b.CreatedAt.Compare(a.CreatedAt) })
	settled := map[string]controlplane.Job{}
	for _, row := range rows {
		if row.ID != ownJobID {
			facts.read(row, settled)
		}
	}
	for i := range facts.restores {
		restore := &facts.restores[i]
		recovery, found := settled[restore.activationID]
		if restore.run.State != ServerRestoreStateUnknown || restore.activationID == "" || !found {
			continue
		}
		// The owner had the server finish or take back what this restore left.
		restore.readOutcome(mapFromAny(recovery.Result["backup"]))
		restore.observedCommand = recovery.ID
	}
	return facts, nil
}

// read takes one job of the homelab in: a restore of this server, a recovery
// that settled one, or another operation.
func (facts *serverRestoreFacts) read(row controlplane.Job, settled map[string]controlplane.Job) {
	operation := firstNonEmptyString(stringFromAny(row.Result["operation"]), stringFromAny(row.Payload["operation"]))
	if operation == "" && row.Result[controlplane.RestoreActivationRequestResultKey] != nil {
		// The list carries no operation of the request, and a restore that never
		// ended has none in its result.
		operation = jobs.StackKitLifecycleBackupRestoreActivate
	}
	open := openJobState(row.State)
	if operation == jobs.StackKitLifecycleBackupRestoreActivate && row.Type == string(jobs.JobTypeStackKitLifecycle) {
		if stringFromAny(row.Payload["agent_id"]) == facts.binding.AgentID {
			facts.restores = append(facts.restores, restoreRecordOf(row))
		} else {
			facts.otherOpen = facts.otherOpen || open
		}
		return
	}
	reads := jobs.ChangesNothingOnHome(jobs.JobType(row.Type), map[string]any{"operation": operation, "dry_run": row.Result["dry_run"]}, row.Result)
	facts.otherOpen = facts.otherOpen || open && !reads
	if operation != jobs.StackKitLifecycleBackupRestoreRecover {
		return
	}
	evidence := mapFromAny(row.Result["backup"])
	id, mode := stringFromAny(evidence["activation_operation_id"]), stringFromAny(evidence["mode"])
	if _, known := settled[id]; !known && (mode == jobs.RestoreModeActivated || mode == jobs.RestoreModeRecovered || mode == jobs.RestoreModeNotStarted) {
		settled[id] = row
	}
}

// withoutEffect: the live data is what it was before this restore. The server
// never took it, or proved that it put everything back.
func (restore *serverRestoreRecord) withoutEffect() bool {
	return !restore.open && (restore.neverTouchedServer || restore.run.State == ServerRestoreStateBack)
}

// last is the newest restore whose data may be live. One without an effect leaves
// the restore before it live, with the snapshot that undoes it.
func (facts serverRestoreFacts) last() *serverRestoreRecord {
	for i := range facts.restores {
		if restore := &facts.restores[i]; restore.admitted && !restore.withoutEffect() {
			return restore
		}
	}
	return nil
}

// withoutEffectSince names the restores after last, all of them without an effect.
func (facts serverRestoreFacts) withoutEffectSince(last *serverRestoreRecord) []string {
	var ids []string
	for i := range facts.restores {
		if restore := &facts.restores[i]; restore == last {
			break
		} else if restore.withoutEffect() {
			ids = append(ids, restore.run.JobID)
		}
	}
	return ids
}

func openJobState(state string) bool {
	switch jobs.JobState(strings.ToLower(strings.TrimSpace(state))) {
	case jobs.JobStateCompleted, jobs.JobStateFailed, jobs.JobStateCancelled, "cancelled":
		return false
	default:
		return true
	}
}

func mapFromAny(value any) map[string]any {
	out, _ := value.(map[string]any)
	return out
}

// restoreRecordOf reads a restore from its job: one Homelab started for the
// server, or a staged restore the owner took live themselves.
func restoreRecordOf(row controlplane.Job) serverRestoreRecord {
	account := mapFromAny(row.Result[jobs.ServerRestoreResultField])
	checkpoint := mapFromAny(row.Result[jobs.RestoreActivationCheckpointResultKey])
	restore := serverRestoreRecord{
		run:      ServerRestoreRun{JobID: row.ID, UndoneRestoreID: stringFromAny(account[jobs.ServerRestoreUndoneIDField]), StartedAt: row.StartedAt, EndedAt: row.CompletedAt},
		admitted: len(checkpoint) > 0, open: openJobState(row.State), activationID: stringFromAny(checkpoint["activation_operation_id"]),
		observedCommand: firstNonEmptyString(stringFromAny(account[jobs.ServerRestoreCommandIDField]), row.ID),
	}
	if at, err := time.Parse(time.RFC3339Nano, stringFromAny(account[jobs.ServerRestoreBackupTakenAtField])); err == nil {
		restore.run.BackupTakenAt = &at
	}
	reason := stringFromAny(account["reason_code"])
	switch {
	case restore.open:
		restore.run.State = ServerRestoreStateRunning
		if strings.EqualFold(row.State, persistentStatePending) {
			restore.run.State = ServerRestoreStatePending
		}
		return restore
	case !restore.admitted, reason == jobs.ServerRestoreNotStarted:
		restore.neverTouchedServer = true
		restore.run.State, restore.run.Reason = ServerRestoreStateUnchanged, firstNonEmptyString(reason, jobs.ServerRestoreNotStarted)
		return restore
	}
	restore.readOutcome(mapFromAny(row.Result["backup"]))
	if restore.neverTouchedServer && reason != "" {
		restore.run.Reason = reason // says why the activation was never sent
	}
	return restore
}

// readOutcome reads what the server proved about a restore it was sent. Without
// a proof nobody knows whether the live data was replaced.
func (restore *serverRestoreRecord) readOutcome(backup map[string]any) {
	restore.safetySnapshotID, restore.planHash = stringFromAny(backup["safety_snapshot_id"]), stringFromAny(backup["plan_hash"])
	switch stringFromAny(backup["mode"]) {
	case jobs.RestoreModeActivated:
		restore.live, restore.run.State, restore.run.Reason = true, ServerRestoreStateRestored, ""
	case jobs.RestoreModeRecovered:
		restore.run.State, restore.run.Reason = ServerRestoreStateBack, jobs.ServerRestoreRolledBack
	case jobs.RestoreModeNotStarted:
		restore.neverTouchedServer = true
		restore.run.State, restore.run.Reason = ServerRestoreStateUnchanged, jobs.ServerRestoreNotStarted
	default:
		restore.run.State, restore.run.Reason = ServerRestoreStateUnknown, jobs.ServerRestoreUnresolved
	}
}
