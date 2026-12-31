package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func RegisterStackKitLifecycleHandler(q *Queue, cfg StackKitLifecycleConfig) {
	q.RegisterHandler(JobTypeStackKitLifecycle, StackKitLifecycleHandler(cfg))
}

// StackKitLifecycleHandler runs one lifecycle job. The job is admitted against
// its request and the pinned release first. An operation with a job of its own
// (applicationJobRunner, sequenceJobRunner) then goes there. Every other
// operation is one typed command: execute prepares it, sends it and records
// what the node answered.
//
// The steps of a single operation live beside each other: restore activation
// in stackkit_restore_activation_run.go, application updates in
// stackkit_application_update_run.go, StackKits upgrades in
// stackkit_upgrade_run.go and service actions in stackkit_service_action.go.
func StackKitLifecycleHandler(cfg StackKitLifecycleConfig) JobHandler {
	return func(ctx context.Context, job *Job, q *Queue) (returnErr error) {
		run := &stackKitLifecycleRun{cfg: cfg, job: job, q: q, denial: newRestoreActivationDenial(job)}
		defer func() {
			// The next process goes on with an interrupted job, so nothing is denied.
			if !InterruptedByRestart(ctx) {
				run.denial.record(job, returnErr)
			}
		}()
		defer func() { run.recordServerRestore(ctx, returnErr) }()
		defer func() { run.closeAutomaticUpdate(ctx) }()
		// On any restart replay, immediately drop any stale pre-apply proof from
		// an earlier process before any step runs.
		if job != nil {
			job.mu.RLock()
			interrupted := job.Interrupted
			job.mu.RUnlock()
			if AfterRestart(ctx) || interrupted {
				job.mutateResult(func(result map[string]interface{}) {
					delete(result, WizardExtendApplyNotDispatchedKey)
				})
			}
		}

		if err := run.admitRequest(ctx); err != nil {
			run.markAdvancedApplyNotDispatched(ctx)
			return err
		}
		if run.req.AfterUpdateRead && !run.afterUpdateReadWanted(ctx) {
			// Nothing was asked of the server, so nothing failed.
			job.setStep("after_update_read_not_needed")
			q.UpdateProgress(job.ID, 100, "Nothing was read from the server")
			return nil
		}
		if err := run.resolveRelease(ctx); err != nil {
			run.markAdvancedApplyNotDispatched(ctx)
			return run.homeReachNotStarted(ctx, err)
		}
		if runJob := applicationJobRunner(run.req.Operation); runJob != nil {
			return runJob(ctx, cfg, job, q, run.req, run.release)
		}
		if err := run.admitOperation(ctx); err != nil {
			run.markAdvancedApplyNotDispatched(ctx)
			return run.homeReachNotStarted(ctx, err)
		}
		job.setStep("stackkit_dispatch")
		q.UpdateProgress(job.ID, 10, "Dispatching typed StackKits "+run.req.Operation+" operation")
		if runJob := sequenceJobRunner(run.req.Operation); runJob != nil {
			return runJob(ctx, cfg, job, q, run.req, run.release)
		}
		return run.execute(withServerWait(ctx, job, q))
	}
}

// stackKitLifecycleRun is one lifecycle job on its way from the admitted
// request to the retained result.
type stackKitLifecycleRun struct {
	cfg StackKitLifecycleConfig
	job *Job
	q   *Queue

	// req is the admitted request. Admission adds what only the dispatch may
	// set, such as an issued capability.
	req     StackKitLifecycleRequest
	release stackkitrelease.Release
	// serviceIntent is what the owner declared for the service before a start
	// or stop changes it.
	serviceIntent []controlplane.ServiceRuntime
	// inventoryRefresh is the proof of the Inventory a managed Generate built.
	inventoryRefresh map[string]interface{}
	// planHash is the exact generation the command is bound to, if any.
	planHash string

	denial          *restoreActivationDenial
	activation      restoreActivationRun
	automaticUpdate automaticUpdateRun

	command *agentpb.StackKitCommand
	result  *agentpb.StackKitResult
	// normalized is the job result while it is put together.
	normalized map[string]interface{}
}

// lifecycleJobRunner is an operation with a job of its own.
type lifecycleJobRunner = func(context.Context, StackKitLifecycleConfig, *Job, *Queue, StackKitLifecycleRequest, stackkitrelease.Release) error

// applicationJobRunner returns the job of an operation that acts on one
// application or its monitoring, nil for every other operation.
func applicationJobRunner(operation string) lifecycleJobRunner {
	switch {
	case operation == StackKitLifecycleApplicationHomeGraphAdopt:
		return runApplicationHomeGraphAdoptionJob
	case operation == StackKitLifecycleApplicationHomeGraphSync:
		return runApplicationHomeGraphJob
	case IsApplicationConnectorLifecycleOperation(operation):
		return runApplicationConnectorJob
	case operation == StackKitLifecycleOwnApplication:
		return runOwnApplicationJob
	case operation == StackKitLifecycleMonitoringReconcile:
		return runMonitoringReconcileJob
	case IsApplicationSetupOperation(operation):
		return runApplicationSetupJob
	case IsApplicationLifecycleOperation(operation):
		return runApplicationLifecycleJob
	default:
		return nil
	}
}

// sequenceJobRunner returns the job of an operation that takes several
// commands, nil for an operation that is one command.
func sequenceJobRunner(operation string) lifecycleJobRunner {
	switch {
	case IsAdvancedStackKitLifecycleOperation(operation):
		return runAdvancedStackKitLifecycleJob
	case operation == StackKitLifecycleBackupRestoreAbandon:
		return runRestoreAbandonJob
	case operation == StackKitLifecycleAIProvider:
		return runAIProviderJob
	case operation == StackKitLifecycleHomeTakeover:
		return runHomeTakeoverJob
	case operation == StackKitLifecycleHomeReach:
		return runHomeReachJob
	case IsSSHTrustOperation(operation):
		return runSSHTrustJob
	default:
		return nil
	}
}

// approvedUpgrade reports the owner-approved governed StackKits upgrade, not
// its preview.
func (run *stackKitLifecycleRun) approvedUpgrade() bool {
	return run.req.Operation == StackKitLifecycleUpgrade && run.req.OwnerApproved && !run.req.DryRun
}

// markAdvancedApplyNotDispatched records positive proof that an Advanced
// change-set job failed during pre-dispatch admission before any node apply
// command was sent. Restart replays fail closed: an earlier process may have
// already dispatched apply before shutting down.
func (run *stackKitLifecycleRun) markAdvancedApplyNotDispatched(ctx context.Context) {
	op := run.req.Operation
	if op == "" && run.job != nil {
		op = stringFromInterface(run.job.Payload[operationField])
	}
	if op != StackKitLifecycleAdvancedChangeSet || run.job == nil {
		return
	}
	run.job.mu.RLock()
	interrupted := run.job.Interrupted
	run.job.mu.RUnlock()
	if AfterRestart(ctx) || interrupted {
		run.job.mutateResult(func(result map[string]interface{}) {
			delete(result, WizardExtendApplyNotDispatchedKey)
		})
		return
	}
	run.job.mutateResult(func(result map[string]interface{}) {
		result[WizardExtendApplyNotDispatchedKey] = true
	})
}

func (run *stackKitLifecycleRun) admitRequest(ctx context.Context) error {
	if run.cfg.Sender == nil {
		return NewConfigError(fmt.Errorf("typed StackKits dispatcher is not configured"))
	}
	req, err := stackKitLifecycleRequestFromJob(run.job)
	if err != nil {
		return NewPermanentError(err)
	}
	run.req = req
	if err := run.requireStartableUpdate(); err != nil {
		return err
	}
	switch req.Operation {
	case StackKitLifecyclePaperworkMove:
		if err := authorizePaperworkMove(contextWithJobAuthorization(ctx, run.job), run.cfg, req); err != nil {
			return NewPermanentError(err)
		}
	case StackKitLifecycleBackupRestoreActivate:
		return run.identifyRestoreActivation()
	}
	return nil
}

func (run *stackKitLifecycleRun) afterUpdateReadWanted(ctx context.Context) bool {
	if run.req.Operation != StackKitLifecycleVerify || run.cfg.AfterUpdateReadWanted == nil {
		return false
	}
	wanted, err := run.cfg.AfterUpdateReadWanted(ctx, run.req, run.job.ID)
	return err == nil && wanted
}

// requireStartableUpdate refuses a StackKits upgrade while updates are on hold
// and an automatic application update whose claim is for another job.
func (run *stackKitLifecycleRun) requireStartableUpdate() error {
	req := run.req
	if controlplane.StackKitsUpdatesOnHold && req.Operation == StackKitLifecycleUpgrade && !req.DryRun {
		return NewPermanentError(&StackKitLifecycleFailedError{Operation: req.Operation,
			Failure: typedStackKitFailure{ReasonCode: StackKitReasonUpdatesOnHold}})
	}
	ownClaim := req.DurableJobID == run.job.ID && req.AutomaticPolicyClaimID == run.job.ID
	if req.AutomaticPolicyAuthorized && !ownClaim {
		return NewPermanentError(appupdateauthority.ErrNotAuthorized)
	}
	return nil
}

func (run *stackKitLifecycleRun) resolveRelease(ctx context.Context) error {
	resolve := run.cfg.releaseResolver
	if resolve == nil {
		resolve = func() (*stackkitrelease.Release, error) {
			return TargetStackKitReleaseForStack(ctx, run.req.TenantID, run.req.StackID)
		}
	}
	release, err := resolve()
	if (err != nil || release == nil) && connectorNeedsObservation(run.req, run.job.Snapshot().Result) {
		return connectorUnconfirmed(ctx, run.cfg.Sender, run.req, run.job, true, fmt.Errorf("original connector release is unavailable"))
	}
	if err != nil {
		return NewConfigError(err)
	}
	if release == nil {
		return NewConfigError(fmt.Errorf("pinned published StackKits release is not configured"))
	}
	run.release = *release
	return run.requireWizardRelease()
}

// requireWizardRelease keeps a Wizard extension on the release it was planned
// with.
func (run *stackKitLifecycleRun) requireWizardRelease() error {
	extend := run.req.WizardExtend
	if extend == nil {
		return nil
	}
	pinned := run.release.Receipt()
	if extend.ReleaseVersion != pinned.Version || extend.ArchiveSHA256 != pinned.ArchiveSHA256 {
		return NewConfigError(fmt.Errorf("wizard extension belongs to a different pinned StackKits release"))
	}
	return nil
}

// admitOperation settles what the operation needs before the job shows that it
// dispatches anything.
func (run *stackKitLifecycleRun) admitOperation(ctx context.Context) error {
	var err error
	if run.serviceIntent, err = captureDeclaredServiceIntent(ctx, run.cfg, run.req); err != nil {
		return NewPermanentError(err)
	}
	if run.approvedUpgrade() {
		sent, _, err := commandSentBefore(ctx, run.cfg.Sender, run.req.TenantID, run.job.ID, agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE)
		if err != nil {
			return NewResourceError(err)
		}
		if sent != nil {
			// The server is on its way to this release, also when a newer one
			// was published with the process that goes on here.
			run.req.TargetRelease = sent.TargetRelease
		} else if run.req.TargetRelease, err = approvedStackKitsUpgradeTarget(run.req.TargetRelease, run.release); err != nil {
			return NewPermanentError(err)
		}
	}
	if run.req.Operation == StackKitLifecycleApplicationUpdate {
		return run.admitApplicationUpdate(ctx)
	}
	return nil
}

// execute runs an operation that is one typed command. Every step does nothing
// for an operation it does not concern.
func (run *stackKitLifecycleRun) execute(ctx context.Context) error {
	for _, prepare := range []func(context.Context) error{
		run.prepareInputs,
		run.resumeRestoreActivation,
		run.admitPlan,
		run.persistRestoreActivation,
		run.renewRegistryPull,
	} {
		if err := prepare(ctx); err != nil {
			return err
		}
	}
	if current, err := run.installUpgradeTargetCLI(ctx); current || err != nil {
		return err
	}
	if err := run.dispatch(ctx); err != nil {
		return err
	}
	return run.recordResult(ctx)
}

func (run *stackKitLifecycleRun) prepareInputs(ctx context.Context) error {
	if run.req.Operation == StackKitLifecycleAdvancedTrustImport {
		if run.cfg.AdvancedIssuer == nil {
			return NewConfigError(advancedissuer.ErrUnavailable)
		}
		run.req.AdvancedTrustBundle = run.cfg.AdvancedIssuer.TrustBundle()
	}
	var err error
	run.req, run.inventoryRefresh, err = prepareManagedGenerate(ctx, run.cfg, run.job, run.req, run.release)
	if err != nil {
		return NewPermanentError(err)
	}
	if run.inventoryRefresh != nil {
		run.job.mutateResult(func(result map[string]interface{}) {
			result[managedInventoryRefreshResultField] = run.inventoryRefresh
		})
	}
	return nil
}

// admitPlan binds the command to one exact node-local generation. Apply and a
// restore activation act on one; plan it first and bind the command to it.
// Every other backup operation reads what the last signed Apply left on the
// node, so a StackSpec the current release refuses never stops it
// (platform-7rni.10.65).
func (run *stackKitLifecycleRun) admitPlan(ctx context.Context) error {
	operation := run.req.Operation
	if operation != StackKitLifecycleApply && !run.startsRestoreActivation() {
		return nil
	}
	run.job.setStep("stackkit_plan_admission")
	run.q.UpdateProgress(run.job.ID, 10, "Planning the exact StackKits generation before "+operation)
	planHash, revision, err := planStackKitLifecycleWithRevision(ctx, run.cfg.Sender, run.job.ID, run.req, run.release, true)
	if errors.Is(err, errStackKitServerBusy) {
		run.job.setStep(StepServerStayedBusy)
	}
	if err != nil {
		return NewPermanentError(err)
	}
	run.planHash = planHash
	if err := run.stageServerRestore(ctx); err != nil {
		return err
	}
	if err := run.requireActivationDecision(ctx, revision); err != nil {
		return NewPermanentError(err)
	}
	if err := run.confirmServerRestore(ctx); err != nil {
		return err
	}
	run.job.setStep("stackkit_dispatch")
	run.q.UpdateProgress(run.job.ID, 30, "Dispatching "+operation+" against the admitted StackKits plan")
	return nil
}

// renewRegistryPull renews the customer registry access an Apply, or an update
// of an application from that registry, pulls with.
func (run *stackKitLifecycleRun) renewRegistryPull(ctx context.Context) error {
	if !run.pullsCustomerImage() {
		return nil
	}
	outcome := map[string]interface{}{}
	if err := renewCustomerRegistryPull(ctx, run.cfg, run.job.ID, run.req, run.release, outcome); err != nil {
		run.job.mutateResult(func(result map[string]interface{}) { copyRegistryOutcomes(result, outcome) })
		return NewConfigError(err)
	}
	return nil
}

func (run *stackKitLifecycleRun) pullsCustomerImage() bool {
	switch run.req.Operation {
	case StackKitLifecycleApply:
		return true
	case StackKitLifecycleApplicationUpdate:
		return run.req.UseCase == "wiki" || run.req.UseCase == paperworkUseCase
	default:
		return false
	}
}

// dispatch sends the command. It returns nil only with an answer of the node,
// which may still be a failure.
func (run *stackKitLifecycleRun) dispatch(ctx context.Context) error {
	run.automaticUpdate.nodeContacted = run.automaticUpdateRequested()
	request, commandID := run.req, run.job.ID
	if run.activation.resume {
		request, commandID = run.restoreRecoveryRequest()
	}
	run.activation.dispatched = isRestoreActivationLifecycle(run.req.Operation)
	sendCtx := ctx
	if run.startsRestoreActivation() {
		sendCtx = unchangedSince(ctx, run.activation.since)
	}
	var err error
	run.command, run.result, err = sendStackKitLifecycleCommand(sendCtx, run.cfg.Sender, commandID, request, run.release, run.planHash, run.activation.originalRelease)
	if isRestoreActivationLifecycle(run.req.Operation) {
		return run.settleRestoreActivation(ctx, err)
	}
	if err != nil {
		if settled, ok := settledUpgradeResult(commandID, run.req.TargetRelease, err.Error()); ok && run.approvedUpgrade() {
			run.result = settled
			return nil
		}
		return run.commandUnanswered(ctx, err)
	}
	return nil
}

// commandUnanswered ends the job of a command whose answer never arrived.
func (run *stackKitLifecycleRun) commandUnanswered(ctx context.Context, cause error) error {
	if InterruptedByRestart(ctx) {
		// The next process waits for the answer.
		return cause
	}
	switch {
	case run.approvedUpgrade():
		run.withdrawUpgrade(ctx)
	case run.req.Operation == StackKitLifecyclePaperworkMove:
		status, _ := normalizePaperworkMoveResult(run.req, &agentpb.StackKitResult{ExitCode: 1})
		run.job.replaceResult(status)
		return NewPermanentError(fmt.Errorf("paperwork move dispatch did not return verified evidence: %w", cause))
	case run.req.Operation == StackKitLifecycleApplicationUpdate:
		return run.applicationUpdateUnanswered(ctx, cause)
	}
	return cause
}

// recordResult admits the node's answer and retains it as the job result. The
// steps run in order: what the operation itself reports comes before the
// general failure, and evidence is read only from a success.
func (run *stackKitLifecycleRun) recordResult(ctx context.Context) error {
	run.job.setStep("stackkit_result")
	for _, record := range []func(context.Context) error{
		run.normalizeResult,
		run.refuseBusyServer,
		run.recordApplicationUpdate,
		run.recordUpgradeTarget,
		run.requireSuccess,
		run.recordAdvancedTrust,
		run.recordBackupEvidence,
		run.recordServiceAction,
	} {
		if err := record(ctx); err != nil {
			return err
		}
	}
	if run.req.Operation == StackKitLifecycleApply {
		// A successful typed Apply becomes the current node-local document
		// just as a managed rollout does. Retain it before later operations
		// replace the stack's transient runtime summary.
		run.normalized[StackKitRolloutBindingResultField] = stackKitRolloutBindingFor(run.req).Map()
	}
	run.job.replaceResult(run.normalized)
	run.q.UpdateProgress(run.job.ID, 100, "StackKits "+run.req.Operation+" completed")
	return nil
}

func (run *stackKitLifecycleRun) normalizeResult(ctx context.Context) error {
	normalized, err := normalizeStackKitLifecycleResult(run.req, run.result)
	if err != nil {
		if run.automaticUpdateRequested() {
			failure := applicationUpdateUnresolvedResult(run.req)
			run.finishAutomaticUpdate(ctx, failure, ApplicationUpdateUnresolved, "node_outcome_unknown")
			run.job.replaceResult(failure)
		}
		return NewPermanentError(err)
	}
	if run.activation.reconciliation != nil {
		normalized["reconciliation"] = run.activation.reconciliation
	}
	if run.activation.checkpoint != nil {
		normalized[restoreActivationCheckpointKey] = run.activation.checkpoint
	}
	if run.inventoryRefresh != nil {
		normalized[managedInventoryRefreshResultField] = run.inventoryRefresh
	}
	run.normalized = normalized
	return nil
}

// failWithResult retains the result as it stands and ends the job for good.
func (run *stackKitLifecycleRun) failWithResult(cause error) error {
	run.job.replaceResult(run.normalized)
	return NewPermanentError(cause)
}

// refuseBusyServer: the command was refused before it changed anything.
func (run *stackKitLifecycleRun) refuseBusyServer(context.Context) error {
	if !stackKitServerBusy(run.result) || run.req.AutomaticPolicyAuthorized {
		return nil
	}
	if run.req.Operation == StackKitLifecycleApplicationUpdate {
		run.normalized = applicationUpdateFailureResult(run.req, ApplicationUpdateRefused, StepServerBusy)
	}
	run.job.replaceResult(run.normalized)
	run.job.setStep(StepServerStayedBusy)
	return NewPermanentError(serverStayedBusy())
}

// requireSuccess ends the job of a command the node reports as failed, with
// the most exact cause it gave.
func (run *stackKitLifecycleRun) requireSuccess(ctx context.Context) error {
	if run.result.Success {
		return nil
	}
	operation := run.req.Operation
	if reason := RefusedStoredIntentReason(run.command.GetOperation(), run.result); reason != "" {
		_, _ = AdmitRefusedHomeStackKitsRelease(ctx, RefusedHomeStackKitsRequest{
			TenantID: run.req.TenantID, OwnerID: run.req.OwnerID, StackID: run.req.StackID, AgentID: run.req.AgentID,
			JobID: run.job.ID, ExecutedVersion: run.command.GetRelease().GetVersion(), Published: run.release.Receipt().Version, Reason: reason,
		})
	}
	if failure := typedStackKitFailureFromResult(run.result); failure.ReasonCode != "" {
		return run.failWithResult(&StackKitLifecycleFailedError{Operation: operation, Failure: failure})
	}
	if run.approvedUpgrade() && stackKitResultTimedOut(run.result) {
		return run.failWithResult(&StackKitLifecycleFailedError{Operation: operation,
			Failure: typedStackKitFailure{ReasonCode: StackKitReasonUpgradeUnfinished, Retryable: true}})
	}
	if cause := backupFailureCause(run.result); operation == StackKitLifecycleBackupRun && cause != "" {
		return run.failWithResult(fmt.Errorf("StackKits %s failed with exit code %d: %s", operation, run.result.ExitCode, cause))
	}
	return run.failWithResult(fmt.Errorf("StackKits %s failed with exit code %d", operation, run.result.ExitCode))
}

func (run *stackKitLifecycleRun) recordAdvancedTrust(ctx context.Context) error {
	if run.req.Operation != StackKitLifecycleAdvancedTrustImport {
		return nil
	}
	binding, err := admitAdvancedTrustImport(ctx, run.cfg.AdvancedIssuer, run.req, run.req.StackKitInstanceID, run.command, run.result)
	if err != nil {
		return run.failWithResult(err)
	}
	run.normalized["advanced_trust"] = binding
	return nil
}

func (run *stackKitLifecycleRun) recordBackupEvidence(context.Context) error {
	evidence, err := run.backupEvidence()
	if err != nil {
		if run.req.Operation == StackKitLifecycleBackupStatus {
			run.normalized[successField] = false
		}
		if stackkitcommand.IsRestoreActivationOperation(run.command.Operation) {
			run.normalized[successField] = false
			run.normalized["backup"] = openRestoreActivation(restoreModeUnresolved, run.req, run.planHash, run.activation.checkpoint)["backup"]
		}
		return run.failWithResult(err)
	}
	if evidence == nil {
		return nil
	}
	run.normalized["backup"] = evidence
	if run.req.Operation == StackKitLifecycleBackupRestoreActivate && evidence[resultModeField] == RestoreModeRecovered {
		run.normalized[successField] = false
		return run.failWithResult(fmt.Errorf("restore activation failed; verified prior application state was recovered"))
	}
	return nil
}

func (run *stackKitLifecycleRun) backupEvidence() (map[string]interface{}, error) {
	if run.req.Operation == StackKitLifecycleBackupStatus {
		commandResult, _ := run.normalized["command_result"].(map[string]interface{})
		data, _ := commandResult["data"].(map[string]interface{})
		_, hasWarning := data["warning"]
		_, hasAppliedPlan := data["appliedPlanHash"]
		if hasWarning || hasAppliedPlan {
			return retainedStackKitBackupEvidence(run.command, run.result)
		}
	}
	return stackKitBackupEvidence(run.command, run.result)
}
