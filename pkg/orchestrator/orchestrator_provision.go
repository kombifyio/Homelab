package orchestrator

import (
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const importCandidateValidationField = "import_candidate_validation"

// verifyAndAttachImportCandidateValidation copies the persisted import receipt
// onto dispatch. Only create retry may refresh the persisted compiler evidence.
func verifyAndAttachImportCandidateValidation(spec, stackConfig map[string]any) (map[string]any, error) {
	stored, ok := stackConfig[importCandidateValidationField].(map[string]any)
	if !ok || len(stored) == 0 {
		return spec, nil
	}
	if supplied, hasSupplied := spec[importCandidateValidationField].(map[string]any); hasSupplied {
		if err := specv2.CompareImportCandidateEvidence(stored, supplied, false); err != nil {
			return nil, err
		}
	}
	cloned := cloneProvisionSpec(spec)
	cloned[importCandidateValidationField] = cloneProvisionSpec(stored)
	return cloned, nil
}

// ProvisionStackWithOptions creates and enqueues a provisioning job with flow
// controls for wizard-owned paths such as managed runtime auto-rollout.
func (o *Orchestrator) ProvisionStackWithOptions(stackID string, spec map[string]interface{}, opts ProvisionStackOptions) (string, error) {
	if err := requireStackLifecycleIdentity(opts); err != nil {
		return "", err
	}
	ctx := opts.RequestContext
	if ctx == nil {
		ctx = o.ctx
	}
	// The synchronous create boundary may already have admitted the managed
	// provider operation. Keep that sealed request outside the mutable StackKit
	// spec so spec canonicalization/persistence cannot reinterpret or discard it.
	preparedManagedLeaseRequest := spec[jobs.PreparedManagedLeaseRequestPayloadKey]
	if opts.PreparedManagedLease != nil {
		preparedManagedLeaseRequest = jobs.ManagedLeaseRequestPayload(*opts.PreparedManagedLease)
	}
	if preparedManagedLeaseRequest != nil {
		spec = cloneProvisionSpec(spec)
		delete(spec, jobs.PreparedManagedLeaseRequestPayloadKey)
	}

	unlockStack := o.stackLocks.lock(stackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()

	stack, stackErr := o.findStackForJob(ctx, stackID, opts)
	if stackErr != nil {
		return "", fmt.Errorf("stack not found: %w", stackErr)
	}
	if err := refuseInstallOverOwnHome(stack); err != nil {
		return "", err
	}

	canonicalSpec, providerErr := canonicalizeProvisionProviderIdentity(spec, stack.config)
	if providerErr != nil {
		return "", fmt.Errorf("invalid provider selection: %w", providerErr)
	}
	spec = canonicalSpec
	if _, supplied := spec["stack_spec_v2"]; !supplied && stack.config["stack_spec_v2"] != nil {
		spec = cloneProvisionSpec(spec)
		spec["stack_spec_v2"] = stack.config["stack_spec_v2"]
	}
	spec, validationErr := verifyAndAttachImportCandidateValidation(spec, stack.config)
	if validationErr != nil {
		return "", validationErr
	}
	settled, settleErr := false, controlplane.RequireDecidedRollback(stack.config)
	if settleErr == nil {
		settled, settleErr = o.settleBeforeRollout(ctx, stack)
	}
	if settled {
		spec = cloneProvisionSpec(spec)
		spec["stack_spec_v2"] = stack.config["stack_spec_v2"]
	}
	idempotency, idempotencyErr := newProvisionIdempotency(stack, spec, opts.IdempotencyKey)
	if opts.CustomerGuest != nil {
		if err := o.requireCustomerGuestLease(ctx, stack, *opts.CustomerGuest); err != nil {
			return "", err
		}
		idempotency, idempotencyErr = newStackLifecycleIdempotency(stack, map[string]any{"spec": spec, jobs.CustomerGuestResultKey: *opts.CustomerGuest}, opts.IdempotencyKey, provisionIdempotencySchema, "provision", persistentJobTypeProvision, jobs.ProvisionIdempotencyReceiptResultField, "Queued for provisioning", ErrProvisionIdempotencyConflict)
		if idempotency != nil {
			idempotency.initialResult = map[string]any{jobs.CustomerGuestResultKey: *opts.CustomerGuest, "operation_id": opts.CustomerGuest.OperationID, "lease_id": opts.CustomerGuest.LeaseID, "auto_deploy": true}
		}
	}
	if idempotencyErr != nil {
		return "", idempotencyErr
	}
	if replayID, replay, replayErr := o.findStackLifecycleIdempotencyReplay(ctx, stack, idempotency); replayErr != nil || replay {
		return replayID, replayErr
	}
	if settleErr != nil {
		return "", settleErr
	}
	// Keep the receipt in the idempotency request so existing provisions
	// can replay. A new job on an installed home uses its saved setup.
	if _, installed := jobs.DecodeStackKitRolloutBinding(stack.config[jobs.StackKitRolloutBindingResultField]); installed {
		if _, hasReceipt := spec[importCandidateValidationField]; hasReceipt {
			spec = cloneProvisionSpec(spec)
			delete(spec, importCandidateValidationField)
		}
	}
	wikiInstallAdmission, err := o.prepareManagedWikiRollout(ctx, stack, spec["stack_spec_v2"])
	if err != nil {
		return "", err
	}

	// Validate stack status
	status := stack.status
	if (status == persistentStateRunning || status == persistentStateProvisioning) && opts.CustomerGuest == nil {
		return "", fmt.Errorf("stack is already %s", status)
	}
	var existingServerPayload map[string]any
	if opts.ExistingServerID != "" {
		if !opts.AutoDeploy || opts.PreparedManagedLease != nil || opts.CustomerGuest != nil {
			return "", fmt.Errorf("existing server installation requires preparation and guarded rollout without provider admission")
		}
		var err error
		existingServerPayload, err = o.deployJobPayload(ctx, stackID, stack, opts)
		if err != nil {
			return "", err
		}
	}
	if opts.CustomerGuest != nil {
		if idempotency == nil {
			return "", fmt.Errorf("customer guest rollout requires durable idempotency")
		}
		if err := o.requireNoActiveCustomerGuestRollout(ctx, stack); err != nil {
			return "", err
		}
	}

	jobID := jobs.NewID()
	receipt := map[string]any(nil)
	if idempotency != nil {
		jobID = idempotency.jobID
		receipt = map[string]any{jobs.ProvisionIdempotencyReceiptResultField: idempotency.receipt}
	}

	// Build the in-memory job before creating the durable row so ID, result,
	// and redacted recovery payload are written in a single insert.
	job := &jobs.Job{
		ID:         jobID,
		Type:       jobs.JobTypeProvision,
		TargetType: targetTypeStack,
		TargetID:   stackID,
		TargetName: stack.name,
		Payload: map[string]interface{}{
			"spec":                 spec,
			stackOwnerIDField:      stack.ownerID,
			stackTenantIDField:     stack.tenantID,
			"auto_deploy":          opts.AutoDeploy,
			"owner_spec_bootstrap": opts.OwnerSpecBootstrap,
		},
		Result:      receipt,
		MaxAttempts: 3,
	}
	if preparedManagedLeaseRequest != nil {
		job.Payload[jobs.PreparedManagedLeaseRequestPayloadKey] = preparedManagedLeaseRequest
	}
	if wikiInstallAdmission != "" {
		job.Payload[jobs.ManagedWikiInstallAdmissionKey] = wikiInstallAdmission
	}
	for key, value := range existingServerPayload {
		job.Payload[key] = value
	}
	if opts.ExistingServerID != "" {
		job.Payload["existing_server_id"] = opts.ExistingServerID
	}
	if opts.CustomerGuest != nil {
		job.Payload[jobs.CustomerGuestResultKey] = opts.CustomerGuest
		if job.Result == nil {
			job.Result = map[string]interface{}{}
		}
		job.Result[jobs.CustomerGuestResultKey] = opts.CustomerGuest
		job.Result["operation_id"] = opts.CustomerGuest.OperationID
		job.Result["lease_id"] = opts.CustomerGuest.LeaseID
		job.Result["auto_deploy"] = opts.AutoDeploy
	}
	if id := identity.FromContext(ctx); id != nil {
		job.Payload["actor"] = jobs.ActorPayloadFromIdentity(id)
	}
	jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)

	// If we have a stored raw user config (imported YAML), pass it through so
	// the provision job can persist it byte-exact as kombination.yaml.
	if raw := strings.TrimSpace(stringFromAny(stack.config["user_config_raw"])); raw != "" {
		job.Payload["intent_raw"] = raw
	}

	var createErr error
	if idempotency != nil {
		var replay bool
		jobID, replay, createErr = o.createStackLifecycleIdempotencyJob(ctx, stack, idempotency, job.Payload, job.Result)
		if createErr == nil && replay {
			return jobID, nil
		}
	} else {
		jobID, createErr = o.createJobRecordForStack(ctx, stack, jobID, persistentJobTypeProvision, "Queued for provisioning", job.Payload, job.Result)
	}
	if createErr != nil {
		return "", createErr
	}
	job.ID = jobID

	o.updateStackStatusForJob(ctx, stack, persistentStateProvisioning)

	// Enqueue with progress sync
	if enqueueErr := o.enqueueWithSync(job, stack.tenantID); enqueueErr != nil {
		return "", enqueueErr
	}

	o.log.Info("provision_job_enqueued", "job_id", job.ID, "stack_id", stackID)

	return job.ID, nil
}
