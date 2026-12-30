package orchestrator

import (
	"context"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

func (o *Orchestrator) EnqueueStackKitLifecycle(ctx context.Context, request jobs.StackKitLifecycleRequest) (string, error) {
	if request.AutomaticPolicyAuthorized {
		return "", fmt.Errorf("automatic application updates require a transactional policy reservation")
	}
	if o == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	if request.WizardExtend != nil && strings.TrimSpace(request.StackID) != "" {
		unlock := o.stackLocks.lock(request.StackID)
		defer unlock()
	}
	if id, replayed, err := o.replayWizardExtend(ctx, request); err != nil || replayed {
		return id, err
	}
	if strings.ToLower(strings.TrimSpace(request.Operation)) == jobs.StackKitLifecycleBackupRestoreActivate && request.RestoreIdempotencyKeySHA256 == "" {
		return "", fmt.Errorf("restore activation requires a scoped Idempotency-Key")
	}
	if id, replayed, err := o.ReplayRestoreActivationRequest(ctx, request); err != nil || replayed {
		return id, err
	}
	normalized, stack, binding, err := o.prepareStackKitLifecycle(ctx, request)
	if err != nil {
		return "", err
	}
	if err := o.commitManagedWikiLifecycleCandidate(ctx, &normalized, stack); err != nil {
		return "", err
	}
	approvedSpec, err := registrySpecJSON(stack.config["stack_spec_v2"])
	if err != nil {
		return "", err
	}
	if err := o.bindManagedWikiLifecycle(ctx, &normalized, approvedSpec); err != nil {
		return "", err
	}
	if normalized.Operation == jobs.StackKitLifecycleRollback {
		if normalized.RollbackFromSpecSHA256, err = controlplane.CommittedStackSpecDigest(approvedSpec); err != nil {
			return "", err
		}
	}
	if normalized.Operation == jobs.StackKitLifecyclePaperworkMove {
		normalized.PaperworkMoveServerID = binding.ServerID
		if binding.ServerID == "" {
			return "", ErrStackKitLifecycleUnavailable
		}
		if err := o.authorizeDeclaredServiceRuntime(ctx, normalized, binding.ServerID); err != nil {
			return "", err
		}
		if err := o.authorizeApplicationOperation(ctx, normalized.TenantID, normalized.OwnerID, binding.ServerID); err != nil {
			return "", err
		}
	}
	var restoreAdmission map[string]interface{}
	if normalized.Operation == jobs.StackKitLifecycleBackupRestoreRecover {
		normalized, restoreAdmission, err = o.originalRestoreActivationAdmission(ctx, normalized)
		if err != nil {
			return "", err
		}
	}
	if normalized.Operation == jobs.StackKitLifecycleGenerate && normalized.StackKit == "cloud-kit" {
		// Classification comes from the approved server's canonical lease, not
		// a kit spelling or transient stack summary. Unleased workers retain
		// their existing standalone generation path.
		normalized.ManagedRuntimeLeaseID = ""
		normalized.ManagedRuntimeServerID = ""
		store := o.canonicalServerRuntimeStore()
		if store != nil && binding.ServerID != "" {
			runtime, runtimeErr := store.GetServerRuntime(ctx, stack.tenantID, binding.ServerID)
			if runtimeErr != nil || runtime == nil || runtime.ID != binding.ServerID || runtime.TenantID != stack.tenantID || runtime.StackID != stack.id || runtime.OwnerSubjectID != stack.ownerID || runtime.WorkerID != binding.WorkerID {
				return "", ErrStackKitLifecycleUnavailable
			}
			normalized.ManagedRuntimeLeaseID = strings.TrimSpace(runtime.LeaseID)
			normalized.ManagedRuntimeServerID = runtime.ID
		}
		if recorded := stackStringValue(stack, runtimeFieldLeaseID); recorded != "" && recorded != normalized.ManagedRuntimeLeaseID {
			return "", ErrManagedRuntimeLeaseNotNativeActive
		}
		if normalized.ManagedRuntimeLeaseID != "" {
			normalized, err = bindStackKitLifecycleInstance(normalized, stack)
			if err != nil {
				return "", err
			}
		}
	}

	if jobs.IsApplicationConnectorLifecycleOperation(normalized.Operation) {
		originalNode := normalized.Connector.Request.Connector.Binding.Node
		normalized, err = jobs.BindApplicationConnectorNode(normalized)
		if err != nil {
			return "", err
		}
		if normalized.Connector.OriginalOperationID != "" && normalized.Connector.Request.Connector.Binding.Node != originalNode {
			return "", ErrStackKitLifecycleUnavailable
		}
		if o.workerStore == nil {
			return "", ErrStackKitLifecycleUnavailable
		}
		worker, readErr := o.workerStore.GetWorker(ctx, normalized.TenantID, binding.WorkerID)
		if readErr != nil || worker == nil {
			return "", ErrStackKitLifecycleUnavailable
		}
		if expected := normalized.Connector.Request.Connector.ExpectedGuard; expected != "" && expected != "guard:"+binding.ServerID+"/"+binding.WorkerID {
			return "", ErrStackKitLifecycleUnavailable
		}
		generation, admitted := o.commandAuthorityGeneration(ctx, normalized.TenantID, *worker)
		if !admitted {
			return "", ErrStackKitLifecycleUnavailable
		}
		if (normalized.Operation == jobs.StackKitLifecycleApplicationConnector || normalized.Connector.OriginalOperationID != "") && normalized.Connector.WorkerGeneration != generation {
			return "", ErrStackKitLifecycleUnavailable
		}
		normalized.Connector.WorkerGeneration = generation
		if err := o.authorizeApplicationConnector(ctx, normalized); err != nil {
			return "", err
		}
	}

	if normalized.Operation == jobs.StackKitLifecycleRestoreDrill && normalized.StackKit != jobs.DefaultBasementKitRef {
		rollout := stackKitRolloutBinding(stack)
		wantSpec := rollout.SpecPath
		if normalized.StackKit == modernHomelabKit && normalized.NodeRef == modernCloudNodeRef {
			wantSpec = modernCloudSpecPath
		}
		if normalized.StackKit != "cloud-kit" && normalized.StackKit != modernHomelabKit || rollout.StackKit != normalized.StackKit ||
			normalized.SpecPath != wantSpec || normalized.StackKitInstanceID == "" {
			return "", ErrStackKitLifecycleUnavailable
		}
	}
	normalized, err = jobs.FinalizeRILStackKitOperationBinding(normalized)
	if err != nil {
		return "", err
	}
	preparedID := jobs.NewID()
	if selfStarted(normalized) {
		preparedID = normalized.SelfStartedJobID
	} else if normalized.DurableJobID != "" {
		preparedID = normalized.DurableJobID
	}
	job := &jobs.Job{
		ID:         preparedID,
		Type:       jobs.JobTypeStackKitLifecycle,
		TargetType: targetTypeStack,
		TargetID:   stack.id,
		TargetName: stack.name,
		Payload:    jobs.StackKitLifecyclePayload(normalized),
		// The job history of a stack carries no payload. A job that ends before
		// it has a result of its own still names what it was.
		Result: map[string]interface{}{
			"service_action_receipt": jobs.StackKitServiceActionReceipt(normalized),
			"operation":              normalized.Operation, "dry_run": normalized.DryRun,
		},
		MaxAttempts: 1,
	}
	if normalized.Operation == jobs.StackKitLifecycleHomeReach {
		job.Result[jobs.HomeReachResultField] = jobs.HomeReachStarted(normalized)
	}
	if receipt := jobs.RILStackKitOperationReceipt(normalized); receipt != nil {
		job.Result[jobs.RILOperationReceiptKey] = receipt
	}
	if receipt := jobs.ChangeUndoReceipt(normalized); receipt != nil {
		job.Result[jobs.ChangeUndoResultField] = receipt
	}
	if receipt := jobs.ServerRestoreReceipt(normalized); receipt != nil {
		job.Result[jobs.ServerRestoreResultField] = receipt
	}
	if receipt := jobs.WizardExtendReceipt(normalized); receipt != nil {
		job.Result[jobs.WizardExtendReceiptKey] = receipt
	}
	if receipt := jobs.RestoreActivationRequestReceipt(normalized); receipt != nil {
		job.Result[controlplane.RestoreActivationRequestResultKey] = receipt
	}
	if normalized.Operation == jobs.StackKitLifecyclePublicTLSRepair {
		job.MaxAttempts = publicTLSRepairMaxAttempts
	}
	if restoreAdmission != nil {
		job.Result[jobs.RestoreActivationCheckpointResultKey] = restoreAdmission
	}
	if normalized.WizardExtend != nil {
		if err := o.admitWizardExtendDispatch(ctx, stack.tenantID, stack.ownerID, stack.id, stack.config, normalized.WizardExtend.RunID, normalized.WizardExtend.CandidateDigest, false); err != nil {
			return "", err
		}
	}
	jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)
	jobID, replay, err := o.reserveStackKitLifecycleJob(ctx, stack, normalized, job)
	if err != nil {
		return "", err
	}
	if replay {
		return jobID, nil
	}
	job.ID = jobID
	if normalized.WizardExtend != nil {
		if err := o.confirmWizardExtendNotRolledBackAfterReserve(ctx, stack, job, normalized.WizardExtend.RunID, normalized.WizardExtend.CandidateDigest, false); err != nil {
			return "", err
		}
	}
	if err := o.enqueueWithSync(job, stack.tenantID); err != nil {
		return "", err
	}
	o.log.Info(
		"stackkit_lifecycle_job_enqueued",
		"job_id", jobID,
		"stack_id", stack.id,
		"agent_id", binding.AgentID,
		"operation", normalized.Operation,
	)
	return jobID, nil
}

// WithdrawApplicationAdoption ends an approved adoption whose first command has
// not left yet. nil means the withdrawal is durable and nothing was sent.
func (o *Orchestrator) WithdrawApplicationAdoption(ctx context.Context, jobID string) error {
	if o == nil || o.queue == nil {
		return jobs.ErrApplicationConsentNotHeld
	}
	return o.queue.WithdrawApplicationConsent(ctx, jobID)
}
