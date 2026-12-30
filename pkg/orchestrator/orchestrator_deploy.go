package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// DeployStackWithOptions creates and enqueues a deploy job with explicit
// request identity context for Postgres-backed control-plane stacks.
func (o *Orchestrator) DeployStackWithOptions(stackID string, opts ProvisionStackOptions) (string, error) {
	if err := requireStackLifecycleIdentity(opts); err != nil {
		return "", err
	}
	ctx := o.deployRequestContext(opts)

	unlockStack := o.stackLocks.lock(stackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.deployStackWithOptionsLocked(ctx, stackID, opts)
}

func (o *Orchestrator) deployStackWithOptionsLocked(ctx context.Context, stackID string, opts ProvisionStackOptions) (string, error) {
	stack, stackErr := o.findStackForJob(ctx, stackID, opts)
	if stackErr != nil {
		return "", fmt.Errorf("stack not found: %w", stackErr)
	}
	if err := refuseInstallOverOwnHome(stack); err != nil {
		return "", err
	}
	if err := o.refuseUnjoinedLocalSecondServerDeploy(ctx, stack); err != nil {
		return "", err
	}
	if err := o.keyRestoreSetUp(ctx, stack, &opts); err != nil {
		return "", err
	}
	idempotency, idempotencyErr := newDeployIdempotency(stack, opts.IdempotencyKey)
	if idempotencyErr != nil {
		return "", idempotencyErr
	}
	if replayID, replay, replayErr := o.findStackLifecycleIdempotencyReplay(ctx, stack, idempotency); replayErr != nil || replay {
		return replayID, replayErr
	}
	if replayID, found, replayErr := o.findRoutingDispatchReplay(ctx, stack, opts); replayErr != nil {
		return "", replayErr
	} else if found {
		return replayID, nil
	}
	if err := controlplane.RequireDecidedRollback(stack.config); err != nil {
		return "", err
	}
	if !opts.rolloutRetrySettlement {
		if _, err := o.settleBeforeRollout(ctx, stack); err != nil {
			return "", err
		}
	}

	if refusal := o.refuseOtherDeployDuringModernChange(ctx, stack, opts); refusal != nil {
		return "", refusal
	}
	if opts.modernChange != nil && !isRolloutRetry(opts) {
		if err := o.admitWizardExtendDispatch(ctx, stack.tenantID, stack.ownerID, stack.id, stack.config, opts.modernChange.RunID, opts.modernChange.CandidateDigest, true); err != nil {
			return "", err
		}
	}
	if statusErr := validateDeployStackStatus(stack.status, opts); statusErr != nil {
		return "", statusErr
	}

	payload, payloadErr := o.deployJobPayload(ctx, stackID, stack, opts)
	if payloadErr != nil {
		return "", payloadErr
	}
	wikiInstallAdmission, err := o.prepareManagedWikiRollout(ctx, stack, payload["stack_spec_v2"])
	if err != nil {
		return "", err
	}
	if wikiInstallAdmission != "" {
		payload[jobs.ManagedWikiInstallAdmissionKey] = wikiInstallAdmission
	}
	if opts.modernChange != nil {
		payload[jobs.ModernChangeField] = opts.modernChange.PayloadValue()
	}
	if err := o.offerFirstSetup(ctx, stack, payload, opts.FirstSetupApproval); err != nil {
		return "", err
	}
	jobs.CaptureStackOwnerEmail(ctx, payload, stack.ownerID)
	jobs.ChooseStackOwnerEmail(payload, stack.config)

	dispatchResult := deployDispatchResult(opts)
	if idempotency != nil {
		if dispatchResult == nil {
			dispatchResult = map[string]any{}
		}
		dispatchResult[idempotency.resultField] = idempotency.receipt
	}
	if opts.modernChange != nil {
		// The change's first job names the group, also on a retry.
		group, groupErr := newDeployIdempotency(stack, modernChangeIdempotencyKey(opts.modernChange.RunID))
		if groupErr != nil {
			return "", groupErr
		}
		if dispatchResult == nil {
			dispatchResult = map[string]any{}
		}
		dispatchResult[jobs.WizardExtendReceiptKey] = jobs.ModernChangeReceipt(*opts.modernChange, stack.tenantID, stack.ownerID, stack.id, group.jobID)
	}
	if isDeterministicExactRecovery(opts) {
		jobID := deterministicRecoveryJobID(opts)
		job := buildDeployQueueJob(stackID, stack, payload, dispatchResult, jobID)
		jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)
		if receiptErr := o.persistDeployDispatchReceipt(ctx, stack, jobID, job.Payload, dispatchResult, opts); errors.Is(receiptErr, controlplane.ErrFirstSetupApprovalTaken) {
			return "", o.firstSetupApprovalTakenRefusal(ctx, stack, payload)
		} else if receiptErr != nil {
			return "", receiptErr
		}
		o.updateStackStatusForJob(ctx, stack, persistentStateProvisioning)
		if enqueueErr := o.enqueueWithSync(job, stack.tenantID); enqueueErr != nil {
			return "", enqueueErr
		}
		o.log.Info("deploy_job_enqueued", "job_id", job.ID, "stack_id", stackID)
		return job.ID, nil
	}

	jobID := jobs.NewID()
	if idempotency != nil {
		jobID = idempotency.jobID
	}
	if len(dispatchResult) > 0 && !deployDispatchReceiptReady(o, stack, jobID) {
		dispatchName, unavailable := deployDispatchAuthority(opts)
		return "", fmt.Errorf("%w: durable job store is required for %s dispatch receipts", unavailable, dispatchName)
	}
	job := buildDeployQueueJob(stackID, stack, payload, dispatchResult, jobID)
	jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)

	var createErr error
	if idempotency != nil {
		var replay bool
		jobID, replay, createErr = o.createStackLifecycleIdempotencyJob(ctx, stack, idempotency, job.Payload, dispatchResult)
		if createErr == nil && replay {
			return jobID, nil
		}
	} else {
		jobID, createErr = o.createJobRecordForStack(ctx, stack, jobID, persistentJobTypeDeploy, "Queued for deployment", job.Payload, dispatchResult)
	}
	if errors.Is(createErr, controlplane.ErrFirstSetupApprovalTaken) {
		return "", o.firstSetupApprovalTakenRefusal(ctx, stack, payload)
	}
	if createErr != nil {
		return "", createErr
	}
	job.ID = jobID
	if opts.modernChange != nil && !isRolloutRetry(opts) {
		if err := o.confirmWizardExtendNotRolledBackAfterReserve(ctx, stack, job, opts.modernChange.RunID, opts.modernChange.CandidateDigest, true); err != nil {
			return "", err
		}
	}
	o.updateStackStatusForJob(ctx, stack, persistentStateProvisioning)

	if enqueueErr := o.enqueueWithSync(job, stack.tenantID); enqueueErr != nil {
		return "", enqueueErr
	}

	o.log.Info("deploy_job_enqueued", "job_id", job.ID, "stack_id", stackID)
	return job.ID, nil
}

func buildDeployQueueJob(stackID string, stack *orchestratorStack, payload, result map[string]any, jobID string) *jobs.Job {
	return &jobs.Job{
		ID: jobID, Type: jobs.JobTypeDeploy, TargetType: targetTypeStack,
		TargetID: stackID, TargetName: stack.name, Payload: payload, Result: result, MaxAttempts: 1,
	}
}

func (o *Orchestrator) deployRequestContext(opts ProvisionStackOptions) context.Context {
	if opts.RequestContext != nil {
		return opts.RequestContext
	}
	return o.ctx
}

func validateDeployStackStatus(status string, opts ProvisionStackOptions) error {
	if (status == persistentStateProvisioning && !isEnrollmentResume(opts) && !isRolloutRetry(opts)) ||
		(status == persistentStateRunning && !isExactRoutingReconciliation(opts) && !opts.rolloutRetrySettlement && opts.modernChange == nil) {
		return fmt.Errorf("stack is already %s", status)
	}
	return nil
}

func isExactRoutingReconciliation(opts ProvisionStackOptions) bool {
	return strings.TrimSpace(opts.RoutingIdempotencyKey) != "" && opts.RoutingRevision > 0 &&
		strings.TrimSpace(opts.RequiredServerID) != "" && strings.TrimSpace(opts.RequiredLeaseID) != ""
}

func (o *Orchestrator) deployJobPayload(
	ctx context.Context,
	stackID string,
	stack *orchestratorStack,
	opts ProvisionStackOptions,
) (map[string]any, error) {
	if bound := stringFromAny(stack.config[rolloutRetryCandidateField]); isRolloutRetry(opts) && bound != "" && bound != opts.rolloutRetryCandidateSHA && !opts.rolloutRetrySettlement {
		return nil, fmt.Errorf("%w: repaired canonical dispatch candidate is required", ErrRolloutRetryInvalid)
	}
	if opts.rolloutRetryCandidateSHA != "" {
		projection, _ := providerIdentityMap(stack.config["stack_spec_v2"])
		if opts.rolloutRetrySettlement {
			// The owner's choice waits beside the stored StackSpec, bound to
			// this one rollout.
			pending, err := controlplane.PendingSettlementOf(stack.config)
			if err != nil {
				return nil, err
			}
			if pending == nil || pending.JobID != opts.rolloutRetryNewID {
				return nil, fmt.Errorf("%w: another choice replaced this one", ErrRolloutRetryInvalid)
			}
			projection = pending.Candidate
		}
		digest, err := rolloutCandidateDigest(projection)
		if err != nil || digest != opts.rolloutRetryCandidateSHA {
			return nil, fmt.Errorf("%w: repaired canonical dispatch revision changed", ErrRolloutRetryInvalid)
		}
	}
	managedPayload, err := o.managedRuntimePayloadForStackWithRequirements(ctx, stack, opts)
	if err != nil {
		return nil, err
	}
	runtimes, observedAt, err := o.canonicalDeployRuntimeEvidence(ctx, stackID, stack)
	if err != nil {
		return nil, err
	}
	approvedWorkers, err := o.approvedDeployWorkers(ctx, stackID, stack, runtimes, observedAt)
	if err != nil {
		return nil, err
	}
	if opts.ExistingServerID != "" {
		selected := approvedWorkers[:0]
		for _, worker := range approvedWorkers {
			if stringFromAny(worker["server_id"]) == opts.ExistingServerID {
				selected = append(selected, worker)
			}
		}
		approvedWorkers = selected
		if len(approvedWorkers) != 1 {
			return nil, ErrNoAssignedWorkers
		}
	}
	managedRuntime, managedRuntimeOK := managedRuntimeDeployEligibleRuntime(stack, managedPayload, opts, runtimes, observedAt)
	approvedWorkers, managedPayload, skipLeaseNarrowing, pinErr := o.pinModernHomeCommandChannel(ctx, stack, approvedWorkers, managedPayload, managedRuntimeOK)
	if pinErr != nil {
		return nil, pinErr
	}
	if !skipLeaseNarrowing && payloadHasManagedRuntimeLease(managedPayload) && !managedRuntimeOK {
		return nil, ErrNoAssignedWorkers
	}
	if len(approvedWorkers) == 0 && !managedRuntimeOK {
		return nil, ErrNoAssignedWorkers
	}
	if !skipLeaseNarrowing && managedRuntimeOK {
		allowedServerBindings, err := o.activeManagedRuntimeDeployServerBindings(ctx, stack, managedPayload, opts)
		if err != nil {
			return nil, err
		}
		if leaseID, ok := allowedServerBindings[managedRuntime.ID]; !ok || leaseID != managedRuntime.LeaseID {
			return nil, ErrManagedRuntimeLeaseNotNativeActive
		}
		approvedWorkers = deployWorkersForLeaseServerBindings(approvedWorkers, runtimes, allowedServerBindings)
		// Bind the command channel to the same canonical lease/server aggregate
		// that admitted the rollout. Falling back to approvedWorkers[0] here can
		// dispatch typed StackKits commands to a different node than the managed
		// SSH target when a stack has multiple healthy Guards.
		managedPayload["server_id"] = managedRuntime.ID
		managedPayload["runtime_agent_id"] = managedRuntime.WorkerID
	}
	return buildDeployJobPayload(stack, approvedWorkers, managedPayload, opts), nil
}

// refuseUnjoinedLocalSecondServerDeploy refuses a second independent Basement
// apply in a homelab whose identity Authority lives on another stack when the
// Authority is departed or the second server still uses lab.home (or another
// non-child domain) instead of an isolated child zone below lab.home.
func (o *Orchestrator) refuseUnjoinedLocalSecondServerDeploy(ctx context.Context, stack *orchestratorStack) error {
	if stack == nil || jobs.NormalizeStackKitRef(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack))) != specv2.KitSlugBasement {
		return nil
	}
	spec, _ := stack.config["stack_spec_v2"].(map[string]any)
	domain := specv2.StackDomainBase(spec)
	child := specv2.IsLocalOnlyChildZone(domain)
	if !specv2.IsLocalOnlyDomain(domain) {
		return nil
	}
	target, err := o.joinedAppSignInTarget(ctx, stack.tenantID, stack.ownerID, stack.id)
	if err != nil {
		return err
	}
	if target == nil {
		if child {
			return fmt.Errorf("%w: a local child zone needs the homelab's current Authority", controlplane.ErrConflict)
		}
		return nil
	}
	if child && (!target.AuthorityLocalOnly || specv2.NormalizeLocalOnlyName(target.AuthorityOrigin) != specv2.LocalOnlyCanonicalDomain) ||
		target.AuthorityLocalOnly && (!child || target.AuthorityDeparted) {
		return fmt.Errorf("%w: join this server on an isolated child zone of the current local Authority before applying", controlplane.ErrConflict)
	}
	return nil
}
