package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// RemoteCopyPolicy is how a home's copies are kept in the store that comes
// with its owner's plan. The plan decides it; the server only carries it out.
type RemoteCopyPolicy struct {
	KeepDaily   int
	KeepWeekly  int
	KeepMonthly int
	KeepYearly  int
	// Photos sends the photo libraries there too.
	Photos bool
	// ServerKey leaves the key with the server: on its owner's own hardware
	// kombify stores the copies and cannot open them.
	ServerKey bool
	// OwnerKey has a server that kombify operates make a new key for this store
	// and seal it to the Owner's recovery key: kombify never held it.
	OwnerKey bool
}

// RemoteCopyRun is what one backup job has to do for a home.
type RemoteCopyRun struct {
	// Included is false once the plan no longer comes with the copy.
	Included bool
	Policy   RemoteCopyPolicy
	// RunningSince is set while an earlier job's copy is still being written.
	// Then the server is only asked how that copy goes.
	RunningSince time.Time
}

// RemoteCopyResult is what one backup job brought. Exactly one of Copy,
// Failure, NothingToCopy and WaitingForRelease says it; OtherKey and OtherServer explain a Failure.
type RemoteCopyResult struct {
	JobID string
	At    time.Time
	Copy  *stackkitcommand.RemoteCopy
	// Failure is the redacted cause for operators, never customer text.
	Failure string
	// ServerUnreachable: the server never got the order. Nothing was backed up
	// or stopped, so offline retries follow their own copyPauses schedule
	// without burning the retry budget of real backup runs, and a copy that is
	// being written may still go on.
	ServerUnreachable bool
	// NeverStarted: no agent ever fetched the order, so nothing can have run.
	NeverStarted bool
	// WaitingForRelease: the StackKits release of the home cannot copy to an
	// attached store yet. That is no failure; the copy starts with the update.
	WaitingForRelease bool
	// WaitingForHome: the Cloud server of a Modern Homelab was asked before its
	// home server had a store. Nothing was backed up or stopped, and it is no
	// failure: the first copy of the home server starts the next try.
	WaitingForHome bool
	// NothingToCopy: the server runs no application with data yet, as the Cloud
	// server of a new Modern Homelab. That is no failure; the next night asks again.
	NothingToCopy bool
	// OtherKey: the server cannot open its store with the key it makes for it.
	// OtherServer: another machine answers in its place. Neither ever changes by
	// a further try, and neither touched the store.
	OtherKey, OtherServer bool
}

// RemoteCopyLedger is the durable record of each home's remote copy.
type RemoteCopyLedger interface {
	BeginRemoteCopy(ctx context.Context, tenantID, stackID, nodeRef, jobID string) (RemoteCopyRun, error)
	RecordRemoteCopy(ctx context.Context, tenantID, stackID, nodeRef string, result RemoteCopyResult) error
}

const (
	// RemoteCopyResultField is the job result's own account: "status" is what
	// the copy came to, "backup" is completed or failed when the server really
	// took a backup for it. A failed copy is not a failed backup, and the
	// backup history (ListInventoryBackupFacts) reads only "backup".
	RemoteCopyResultField = "remote_copy"
	// RemoteCopyNeverStartedField marks in it a failed job no agent ever fetched;
	// such tries follow their own copyPauses schedule without counting against
	// real backup runs.
	RemoteCopyNeverStartedField = "never_started"

	// remoteCopyFailedReason is StackKits' reason code of a finished backup
	// whose copy failed.
	remoteCopyFailedReason = "backup_offsite_copy_failed"
	// remoteCopyNothingReason is its reason code of a server without any
	// application data.
	remoteCopyNothingReason = "backup_nothing_to_protect"
	remoteCopyRecordLimit   = 15 * time.Second
	// neverFetchedLimit bounds the look at a command whose wait ended.
	neverFetchedLimit = 5 * time.Second
)

func runRemoteCopy(ctx context.Context, cfg *ProvisionConfig, job *Job, payload BackupPayload) error {
	run, err := cfg.RemoteCopies.BeginRemoteCopy(ctx, payload.TenantID, payload.StackID, payload.NodeRef, job.ID)
	if err != nil {
		return fmt.Errorf("read the plan's remote copy of stack %s: %w", payload.StackID, err)
	}
	var result RemoteCopyResult
	report := func(state, backup string) {
		account := map[string]interface{}{resultStatusField: state}
		if backup != "" {
			account["backup"] = backup
		}
		if result.NeverStarted {
			account[RemoteCopyNeverStartedField] = true
		}
		job.mutateResult(func(result map[string]interface{}) { result[RemoteCopyResultField] = account })
	}
	if !run.Included {
		report("not_included", "")
		return nil
	}
	copied, backup, copyErr := copyRemotely(ctx, cfg, job, payload, run)
	if copyErr != nil && errors.Is(ctx.Err(), context.Canceled) {
		// This process stops; the copy itself did not fail.
		return copyErr
	}
	result = RemoteCopyResult{JobID: job.ID, At: time.Now().UTC(), Copy: copied}
	switch {
	case copyErr == nil:
		report(copied.State, backup)
	case errors.Is(copyErr, backupstore.ErrHomeStoreMissing):
		result.WaitingForHome, copyErr = true, nil
		report("waiting_for_home", backup)
	case serverNeedsRelease(copyErr):
		result.WaitingForRelease, copyErr = true, nil
		report("waiting_for_release", backup)
	case serverHasNothingToCopy(copyErr):
		result.NothingToCopy, copyErr = true, nil
		report("nothing_to_copy", "")
	default:
		result.Failure = boundedFailureMessage(secrets.Redact(copyErr.Error()))
		result.ServerUnreachable = remoteCopyServerUnreachable(copyErr, backup)
		result.NeverStarted = result.ServerUnreachable && neverFetched(ctx, cfg.StackKitCommander, payload.TenantID, job.ID, copyErr)
		if run.Policy.OwnerKey {
			result.OtherKey, result.OtherServer = storeUnderOtherKey(copyErr), errors.Is(copyErr, backupstore.ErrRecipientSubstituted)
		}
		report(stackkitcommand.RemoteCopyFailed, backup)
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), remoteCopyRecordLimit)
	defer cancel()
	if err := cfg.RemoteCopies.RecordRemoteCopy(recordCtx, payload.TenantID, payload.StackID, payload.NodeRef, result); err != nil {
		return errors.Join(copyErr, fmt.Errorf("record the remote copy of stack %s: %w", payload.StackID, err))
	}
	if copyErr != nil {
		// The ledger set the next try. A retry from the queue would back up and
		// stop the applications once more right away.
		if serverNeverAsked(copyErr) {
			copyErr = &expectedServerStateError{Err: copyErr}
		}
		return NewPermanentError(copyErr)
	}
	return nil
}

// remoteCopyServerUnreachable reports whether a failed remote copy means the
// server was offline or disconnected before taking the order. Online servers
// withheld by a mutating fence or an observe-only worker identity return false
// so protection surfaces RemoteCopyFailed instead of hiding them behind
// server_unreachable.
func remoteCopyServerUnreachable(copyErr error, backup string) bool {
	if errors.Is(copyErr, ErrServerNotConnected) {
		return true
	}
	if backup != "" {
		return false
	}
	if errors.Is(copyErr, agentcontrol.ErrCommandWithheldByMutatingFence) || errors.Is(copyErr, agentcontrol.ErrAgentObserveOnly) {
		return false
	}
	var elsewhere notTheServer
	if errors.As(copyErr, &elsewhere) {
		return false
	}
	return errors.Is(copyErr, agentcontrol.ErrCommandCancelledBeforeDispatch) || errors.Is(copyErr, context.DeadlineExceeded)
}

// neverFetched reports that no agent ever took the command that failed. The
// wait for a server that is off ends with its deadline only; the durable command
// tells whether it was still queued then. A sender without a durable queue does
// not know, and the try counts.
func neverFetched(ctx context.Context, sender StackKitCommandSender, tenantID, commandID string, err error) bool {
	if errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
		return true
	}
	awaiter, ok := sender.(stackKitCommandAwaiter)
	if !ok {
		return false
	}
	var delivery *typedStackKitOperationError
	if errors.As(err, &delivery) {
		commandID = delivery.CommandID
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), neverFetchedLimit)
	defer cancel()
	_, err = awaiter.AwaitStackKitCommandForTenant(ctx, tenantID, commandID)
	return errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch)
}

// notTheServer marks an error of the control plane's own side, such as the
// store's provider not answering: it says nothing about the server.
type notTheServer struct{ error }

func (e notTheServer) Unwrap() error { return e.error }

// serverNeedsRelease reports a server whose Guard or StackKits is older than
// the remote copy. Its next update brings it.
func serverNeedsRelease(err error) bool {
	var outdated *agentcontrol.MissingCapabilityError
	return errors.As(err, &outdated) || strings.Contains(err.Error(), stackkitcommand.AttachedBackupTargetUnsupported) ||
		errors.Is(err, backupstore.ErrStoreNotYetAvailable)
}

// serverHasNothingToCopy reads the server's own answer to the backup.
func serverHasNothingToCopy(err error) bool {
	var refused *remoteCopyError
	return errors.As(err, &refused) && refused.cause == remoteCopyNothingReason
}

// storeUnderOtherKey reads the server's own answer, from the delivery of the
// store or from the copy. A server that lost its key makes another one and names
// it in the delivery already.
func storeUnderOtherKey(err error) bool {
	if errors.Is(err, backupstore.ErrNodeBindingChanged) {
		return true
	}
	var refused *typedStackKitOperationError
	if errors.As(err, &refused) && refused.Failure.ReasonCode == stackkitcommand.RemoteCopyOtherKey {
		return true
	}
	var copyFailed *remoteCopyError
	return errors.As(err, &copyFailed) && copyFailed.cause == stackkitcommand.RemoteCopyOtherKey
}

// remoteCopyError is a run or a status the server answered with a failure.
type remoteCopyError struct {
	command, cause string
	exit           int32
}

func (e *remoteCopyError) Error() string {
	return fmt.Sprintf("%s failed with exit code %d: %s", e.command, e.exit, e.cause)
}

// copyRemotely brings the store to the server and has it back up and copy
// there, or asks how a copy goes that is still being written. backup is what
// the server's own backup came to, or empty when it took none.
func copyRemotely(ctx context.Context, cfg *ProvisionConfig, job *Job, payload BackupPayload, run RemoteCopyRun) (copied *stackkitcommand.RemoteCopy, backup string, err error) {
	base, err := cfg.BackupNodeResolver(ctx, payload.TenantID, payload.OwnerID, payload.StackID, payload.NodeRef)
	if err != nil {
		return nil, "", notTheServer{fmt.Errorf("resolve the server of stack %s: %w", payload.StackID, err)}
	}
	release, err := TargetStackKitReleaseForStack(ctx, payload.TenantID, payload.StackID)
	if err == nil && release == nil {
		err = errors.New("pinned published StackKits release is not configured")
	}
	if err != nil {
		return nil, "", notTheServer{err}
	}
	runs := run.RunningSince.IsZero()
	base.Operation = StackKitLifecycleBackupStatus
	if runs {
		// A run that an earlier process sent holds its server until it ends, so
		// nothing is delivered before its answer.
		sent, _, sentErr := commandSentBefore(ctx, cfg.StackKitCommander, base.TenantID, strings.TrimSpace(job.ID), agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN)
		if sentErr != nil {
			return nil, "", notTheServer{sentErr}
		}
		// The delivery is sealed to this server and changes nothing when the
		// store and its terms are the ones it holds already. Sending it every
		// time covers a changed plan, a replaced credential and a new server.
		// A repeated job asks for a fresh recipient statement, so its commands
		// need names of their own.
		base.remoteCopy = &run.Policy
		deliveryID := fmt.Sprintf("%s-%d", job.ID, time.Now().Unix())
		if sent == nil {
			_, err = deliverManagedBackupTarget(ctx, cfg.StackKitCommander, deliveryID, base, *release,
				managedBackupDeliveryOf(cfg.ManagedStackKitInventory), StackKitLifecycleBackupTargetImport)
		}
		if err != nil {
			return nil, "", fmt.Errorf("attach the store of the remote copy (agent %s): %w", base.AgentID, err)
		}
		base.Operation, base.OwnerApproved = StackKitLifecycleBackupRun, true
	}
	request, err := NormalizeStackKitLifecycleRequest(base)
	if err != nil {
		return nil, "", err
	}
	// The job id is the idempotency key: the Guard poll is at-least-once, so a
	// redelivered command must not cost the customer a second snapshot.
	command, err := stackKitLifecycleCommand(strings.TrimSpace(job.ID), request, *release)
	if err != nil {
		return nil, "", err
	}
	if runs {
		command.TimeoutSeconds = backupCommandTimeoutSeconds
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, cfg.StackKitCommander, base.TenantID, base.AgentID, command)
	if err != nil {
		return nil, "", fmt.Errorf("%s for stack %s: %w", base.Operation, base.StackID, err)
	}
	copied, backup, err = remoteCopyOutcome(command, result, runs)
	var refused *remoteCopyError
	if !runs || !errors.As(err, &refused) || refused.cause != remoteCopyFailedReason {
		return copied, backup, err
	}
	if own := copyOfRun(ctx, cfg, job, base, *release); own != nil {
		return own, backup, nil
	}
	return nil, backup, err
}

// copyOfRun asks the server for the copy of a run that reported it as failed.
// StackKits up to v0.69.19 gives the copy 30 seconds to begin, and on a slower
// server the copy begins later and goes on by itself. Nil means that the server
// does not know better, and the run's own answer stands.
func copyOfRun(ctx context.Context, cfg *ProvisionConfig, job *Job, base StackKitLifecycleRequest, release stackkitrelease.Release) *stackkitcommand.RemoteCopy {
	base.Operation, base.OwnerApproved, base.remoteCopy = StackKitLifecycleBackupStatus, false, nil
	request, err := NormalizeStackKitLifecycleRequest(base)
	if err != nil {
		return nil
	}
	command, err := stackKitLifecycleCommand(strings.TrimSpace(job.ID)+"-copy", request, release)
	if err != nil {
		return nil
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, cfg.StackKitCommander, base.TenantID, base.AgentID, command)
	if err != nil {
		return nil
	}
	copied, _, err := remoteCopyOutcome(command, result, false)
	if err != nil || copied.OperationID != strings.TrimSpace(job.ID) {
		return nil
	}
	return copied
}

// remoteCopyOutcome reads what the server answered to the run or the status.
func remoteCopyOutcome(command *agentpb.StackKitCommand, result *agentpb.StackKitResult, runs bool) (copied *stackkitcommand.RemoteCopy, backup string, err error) {
	cause := backupFailureCause(result)
	failed := result == nil || !result.Success
	switch {
	case !runs:
	case failed && cause != remoteCopyFailedReason && cause != stackkitcommand.RemoteCopyOtherKey:
		backup = string(JobStateFailed)
	default:
		backup = string(JobStateCompleted)
	}
	if failed {
		exit := int32(-1)
		if result != nil {
			exit = result.ExitCode
		}
		return nil, backup, &remoteCopyError{command: stackkitcommand.ResultCommandName(command.Operation), cause: cause, exit: exit}
	}
	outcome, attached, err := stackkitcommand.ParseRemoteCopy(command, result)
	switch {
	case err != nil:
		return nil, backup, err
	case !attached || outcome.State == "":
		return nil, backup, errors.New("the server reports no copy in the store that was attached to it")
	case outcome.State == stackkitcommand.RemoteCopyFailed:
		return nil, backup, fmt.Errorf("the remote copy failed on the server: %s", outcome.Reason)
	}
	return &outcome, backup, nil
}

// Payload is the policy in the form `stackkit backup target import`
// reads it.
func (p *RemoteCopyPolicy) Payload() map[string]any {
	return map[string]any{
		"photos":    p.Photos,
		"retention": map[string]int{"keepDaily": p.KeepDaily, "keepWeekly": p.KeepWeekly, "keepMonthly": p.KeepMonthly, "keepYearly": p.KeepYearly},
	}
}
