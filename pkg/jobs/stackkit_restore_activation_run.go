package jobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/auth/stackkitdecision"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// restoreActivationRun is what binds the commands of one restore activation or
// recovery to the attempt that was first admitted.
type restoreActivationRun struct {
	// checkpoint is the durable admission of the activation, written before
	// the first mutating command.
	checkpoint map[string]interface{}
	// originalRelease is the release that admission was made with, when the
	// pinned one changed since.
	originalRelease *agentpb.StackKitReleasePin
	// resume is set for a redelivered activation. It may have run already, so
	// it only reads the node's original journal.
	resume bool
	// reconciliation is the journal's answer when it settled the activation.
	reconciliation map[string]interface{}
	// dispatched is set right before the activation or its recovery leaves, and
	// notStarted when the server answered that it changed nothing.
	dispatched, notStarted bool
	// neverSent is why the activation never left Homelab.
	neverSent error
	// since is what the activation of an undo is bound to: it leaves only while
	// nothing else changed the server.
	since *agentcontrol.HostObservation
	// stageOperationID is the restore operation of a copy that failed or whose
	// answer never came, until it is closed.
	stageOperationID string
}

// restoreActivationNeverJournaled is StackKits' positive answer that this home
// has no journal for exactly this activation and that it can no longer begin. A
// StackKits without this answer leaves the activation unresolved.
const restoreActivationNeverJournaled = "restore_activation_never_journaled"

func restoreActivationID(jobID string) string { return "restore-" + jobID }

// restoreActivationDenial records that a failed restore activation never
// started, as long as that is certain.
type restoreActivationDenial struct {
	before    JobSnapshot
	req       StackKitLifecycleRequest
	malformed bool
	// mutationPossible is set right before anything is admitted that a node
	// may act on, and stays set for a job that was admitted earlier.
	mutationPossible bool
}

func newRestoreActivationDenial(job *Job) *restoreActivationDenial {
	before := job.Snapshot()
	req, err := stackKitLifecycleRequestFromJob(job)
	return &restoreActivationDenial{before: before, req: req, malformed: err != nil,
		mutationPossible: before.Result[restoreActivationCheckpointKey] != nil}
}

// certain reports that this job is a restore activation the client asked for
// and that it never attempted admission or a mutating command.
func (denial *restoreActivationDenial) certain() bool {
	if denial.mutationPossible || denial.malformed || denial.req.Operation != StackKitLifecycleBackupRestoreActivate {
		return false
	}
	started := denial.before.StartedAt != nil && denial.before.ID != ""
	return started && MatchesRestoreActivationRequestReceipt(denial.before.Result, denial.req)
}

// record keeps a positive, request-bound denial rather than asking a client to
// infer safety from a missing field or an HTTP error.
func (denial *restoreActivationDenial) record(job *Job, failure error) {
	if failure == nil || !denial.certain() {
		return
	}
	before, req := denial.before, denial.req
	job.mutateResult(func(result map[string]interface{}) {
		if result[restoreActivationCheckpointKey] != nil {
			return
		}
		result[schemaVersionField] = lifecycleResultSchema
		result[kitDeploymentIDField] = req.StackID
		result[agentIDField] = req.AgentID
		result[operationField] = req.Operation
		result[successField] = false
		result[controlplane.RestoreActivationRequestResultKey] = before.Result[controlplane.RestoreActivationRequestResultKey]
		result["backup"] = map[string]interface{}{
			resultModeField: "not-admitted", jobIDField: before.ID,
			"attempt_started_at": before.StartedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano),
			restoreResultIDField: req.RestoreResultID, "key_sha256": req.RestoreIdempotencyKeySHA256, requestDigestField: req.ServiceActionDigest,
		}
	})
}

// identifyRestoreActivation: job identity survives redelivery; command IDs may
// change while a newly paired Guard converges. Never activate under the retry
// ID.
func (run *stackKitLifecycleRun) identifyRestoreActivation() error {
	run.req.ActivationOperationID = restoreActivationID(run.job.ID)
	if !stackkitcommand.ValidRestoreActivationID(run.req.ActivationOperationID) {
		return NewPermanentError(fmt.Errorf("durable activation job identity is invalid"))
	}
	return nil
}

// startsRestoreActivation reports an activation that was not admitted before.
func (run *stackKitLifecycleRun) startsRestoreActivation() bool {
	return run.req.Operation == StackKitLifecycleBackupRestoreActivate && !run.activation.resume
}

// resumeRestoreActivation reads the retained admission of an activation. A
// recovery needs one; an activation that finds one was redelivered and only
// asks for its outcome.
func (run *stackKitLifecycleRun) resumeRestoreActivation(context.Context) error {
	run.planHash = run.req.RestorePlanHash
	if !isRestoreActivationLifecycle(run.req.Operation) {
		return nil
	}
	activates := run.req.Operation == StackKitLifecycleBackupRestoreActivate
	retained, found := run.job.Snapshot().Result[restoreActivationCheckpointKey]
	if !found {
		if activates {
			return nil
		}
		return NewPermanentError(fmt.Errorf("recovery requires the original durable activation admission"))
	}
	checkpoint, _ := retained.(map[string]interface{})
	run.activation.checkpoint = checkpoint
	if isServerRestore(run.req) {
		// The copy this job staged before it was admitted.
		run.req.RestoreResultID = stringFromInterface(checkpoint[restoreResultIDField])
	}
	if activates {
		run.planHash = stringFromInterface(checkpoint[resultPlanHashField])
	}
	if !stackKitSnapshotAnchorPattern.MatchString(run.planHash) || !matchesRestoreActivationCheckpointIdentity(checkpoint, run.req, run.release, run.planHash) {
		return NewPermanentError(fmt.Errorf("restore activation checkpoint differs from original node, owner, result or pinned release authority"))
	}
	if !matchesRestoreActivationCheckpoint(checkpoint, run.req, run.release, run.planHash) {
		original := checkpointReleasePin(checkpoint)
		if err := stackkitcommand.ValidateReleasePin(original); err != nil {
			return NewPermanentError(fmt.Errorf("original restore release authority is invalid: %w", err))
		}
		run.activation.originalRelease = original
	}
	run.activation.resume = activates
	return nil
}

func checkpointReleasePin(checkpoint map[string]interface{}) *agentpb.StackKitReleasePin {
	return &agentpb.StackKitReleasePin{
		Version: stringFromInterface(checkpoint["release_version"]), PlatformOs: stringFromInterface(checkpoint["platform_os"]),
		PlatformArch: stringFromInterface(checkpoint["platform_arch"]), ArchiveSha256: stringFromInterface(checkpoint["release_archive_sha256"]),
		ReleaseIndexSha256: stringFromInterface(checkpoint[releaseIndexSHA256Field]),
	}
}

// requireActivationDecision: nothing reaches the activation before a checked
// allowed receipt for exactly this result, plan, revision, node and principal
// is in hand.
func (run *stackKitLifecycleRun) requireActivationDecision(ctx context.Context, revision string) error {
	if run.req.Operation != StackKitLifecycleBackupRestoreActivate || !decisionReceiptRequired(run.req) {
		return nil
	}
	run.job.setStep("stackkit_decision_receipt")
	req, planHash := run.req, run.planHash
	admitted, err := requireDecisionReceipt(ctx, run.cfg, jobDecisionTracker(run.job, run.q), req, run.release, func(serverID string, principal stackkitdecision.Principal) (stackkitdecision.Facts, error) {
		return restoreActivationDecisionFacts(serverID, req, planHash, revision, principal)
	})
	if err != nil {
		return err
	}
	run.req.decisionReceipt = admitted.Compact
	return nil
}

// persistRestoreActivation makes the admission durable before the command that
// it admits leaves.
func (run *stackKitLifecycleRun) persistRestoreActivation(ctx context.Context) error {
	if !isRestoreActivationLifecycle(run.req.Operation) {
		return nil
	}
	run.denial.mutationPossible = true
	if run.startsRestoreActivation() {
		checkpoint := restoreActivationCheckpoint(run.req, run.release, run.planHash)
		run.activation.checkpoint = checkpoint
		run.job.mutateResult(func(result map[string]interface{}) { result[restoreActivationCheckpointKey] = checkpoint })
	}
	if run.q == nil || run.q.executionSnapshotSyncer() == nil {
		return NewConfigError(fmt.Errorf("restore activation requires durable job checkpoint acknowledgement"))
	}
	if err := run.q.executionSnapshotSyncer()(ctx, run.job.Snapshot()); err != nil {
		return NewPermanentError(fmt.Errorf("persist original restore activation authority before dispatch: %w", err))
	}
	return nil
}

// restoreRecoveryRequest reads the outcome of this activation from the node's
// original journal. It carries no decision receipt.
func (run *stackKitLifecycleRun) restoreRecoveryRequest() (StackKitLifecycleRequest, string) {
	request := run.req
	request.decisionReceipt = ""
	request.Operation = StackKitLifecycleBackupRestoreRecover
	request.RestorePlanHash = run.planHash
	return request, run.job.ID + "-recover"
}

// settleRestoreActivation ends the dispatch of an activation or recovery with
// a verified outcome of the node, or keeps it unresolved.
func (run *stackKitLifecycleRun) settleRestoreActivation(ctx context.Context, dispatchErr error) error {
	unverified := dispatchErr != nil || run.result == nil || !run.result.Success
	if run.startsRestoreActivation() {
		if !unverified {
			return nil
		}
		if errors.Is(dispatchErr, agentcontrol.ErrCommandCancelledBeforeDispatch) {
			if InterruptedByRestart(ctx) {
				return dispatchErr // the next process goes on with the job
			}
			// No agent ever received it: there is no journal to ask.
			run.activation.neverSent = dispatchErr
			return run.settleNotStarted(dispatchErr)
		}
		run.activation.notStarted = restoreActivationNotStarted(run.result, dispatchErr)
		return run.reconcileRestoreActivation(ctx)
	}
	if unverified {
		if dispatchErr == nil && run.activationNeverBegan(ctx, run.result) {
			return run.settleNotStarted(errRestoreNeverBegan)
		}
		if dispatchErr == nil {
			dispatchErr = fmt.Errorf("original node journal returned no verified terminal outcome")
		}
		run.job.replaceResult(openRestoreActivation(restoreModeUnresolved, run.req, run.planHash, run.activation.checkpoint))
		return NewPermanentError(dispatchErr)
	}
	if run.activation.resume {
		request, _ := run.restoreRecoveryRequest()
		return run.normalizeReconciliation(request)
	}
	return nil
}

// reconcileRestoreActivation: the effect may have committed before its ACK, or
// the CLI may have persisted an automatic rollback despite returning nonzero.
// Resolve only this original node journal, never infer outcome from stderr.
func (run *stackKitLifecycleRun) reconcileRestoreActivation(ctx context.Context) error {
	request, commandID := run.restoreRecoveryRequest()
	command, recovered, err := sendStackKitLifecycleCommand(ctx, run.cfg.Sender, commandID, request, run.release, run.planHash)
	if err == nil && run.activationNeverBegan(ctx, recovered) {
		return run.settleNotStarted(errRestoreNeverBegan)
	}
	if err == nil {
		_, err = stackkitcommand.ParseRestoreActivationEvidence(command, recovered)
	}
	if err != nil {
		run.job.replaceResult(openRestoreActivation(restoreModeUnresolved, run.req, run.planHash, run.activation.checkpoint))
		return NewPermanentError(fmt.Errorf("restore activation outcome requires original-journal recovery: %w", err))
	}
	run.command, run.result = command, recovered
	return run.normalizeReconciliation(request)
}

var errRestoreNeverBegan = errors.New("the server proved that this restore activation never began; its live data is unchanged")

// hostActivityQueue is the durable command queue of a server.
type hostActivityQueue interface {
	HostActivitySinceForTenant(ctx context.Context, tenantID, agentID string, observation agentcontrol.HostObservation) (agentcontrol.HostActivity, error)
}

// activationNeverBegan reports the server's proof that the activation did not
// begin and cannot begin any more. The answer comes from under the lock the
// activation holds from before its journal to its end, and it retires the
// operation ID, so an activation that arrives later is refused. The queue is asked
// as well: while it still holds an activation that waits or runs, or cannot say,
// the outcome stays open.
func (run *stackKitLifecycleRun) activationNeverBegan(ctx context.Context, answer *agentpb.StackKitResult) bool {
	if answer == nil || answer.Success || typedStackKitFailureFromResult(answer).ReasonCode != restoreActivationNeverJournaled {
		return false
	}
	queue, ok := run.cfg.Sender.(hostActivityQueue)
	if !ok {
		return false
	}
	activity, err := queue.HostActivitySinceForTenant(ctx, run.req.TenantID, run.req.AgentID, agentcontrol.HostObservation{Ignore: func(command *agentpb.StackKitCommand) bool {
		return command.GetOperation() != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE
	}})
	return err == nil && !activity.Changing
}

// settleNotStarted ends an activation, or the owner's recovery of one, that left
// the live data alone.
func (run *stackKitLifecycleRun) settleNotStarted(cause error) error {
	run.activation.notStarted = true
	run.job.replaceResult(openRestoreActivation(RestoreModeNotStarted, run.req, run.planHash, run.activation.checkpoint))
	return NewPermanentError(cause)
}

func (run *stackKitLifecycleRun) normalizeReconciliation(request StackKitLifecycleRequest) error {
	reconciliation, err := normalizeStackKitLifecycleResult(request, run.result)
	if err != nil {
		return NewPermanentError(err)
	}
	run.activation.reconciliation = reconciliation
	return nil
}
