package jobs

import (
	"context"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
)

// ProvisionIdempotencyReceiptResultField preserves the durable retry receipt
// across provision result updates without persisting the caller's raw key.
const ProvisionIdempotencyReceiptResultField = "provision_idempotency"

// ProvisionHandler creates a job handler for preparing StackKits rollouts.
// It structurally parses the incoming proposal, persists Homelab's internal
// intent, and stores the reviewable stack-spec.yaml handoff for StackKits.
//
// Important: This handler works WITHOUT requiring servers to be connected first.
// kombifyHomelab can run as SaaS - servers/workers are added later.
// The Unifier prepares a review proposal. The pinned StackKits CLI remains the
// only final validation, resolution, and generation authority.
//
// The closure orchestrates these phases (each in its own helper below):
// validate spec -> resolve StackKit -> persist artifacts -> build result ->
// (optional) create managed lease -> (optional) auto-deploy.
//
//nolint:goconst // Job result keys are persisted API/UI wire fields.
func ProvisionHandler(cfg *ProvisionConfig) JobHandler {
	cfg = normalizeProvisionConfig(cfg)

	return func(ctx context.Context, job *Job, q *Queue) (handlerErr error) {
		defer func() {
			clearFailedNativeHostPreparation(ctx, job, handlerErr)
			if handlerErr != nil && !isJobWaitError(handlerErr) && ctx.Err() != context.Canceled {
				failCurrentRuntimeLifecyclePhase(job)
			}
		}()
		preparedLeaseRequest, err := preparedManagedLeaseRequest(job)
		if err != nil {
			return wrapProvisionCause(StepValidate, err, "The admitted managed server request could not be restored.")
		}
		followManagedProviderMove(job, preparedLeaseRequest)
		customerGuest, err := customerGuestCheckpoint(job)
		if err != nil {
			return wrapProvisionCause(StepValidate, err, "The admitted customer guest could not be restored.")
		}
		syncResolvedPendingHomeAddress(ctx, cfg, job, customerGuest)
		specData, spec, err := provisionValidateSpec(job, q)
		if err != nil {
			return err
		}
		if err := validateFreshManagedProviderSpec(mapFromInterface(specData), spec); err != nil {
			return wrapProvisionCause(StepValidate, err,
				"Select a supported managed provider again. Fresh requests require a canonical provider_id ("+strings.Join(providercatalog.ManagedProviderIDs(), ", ")+"); composite provider aliases are not executable.")
		}

		requirementsSpec, err := provisionResolveStackKit(cfg, job, q, spec)
		if err != nil {
			return err
		}

		persisted, err := provisionPersistArtifacts(cfg, job, q, spec, specData, requirementsSpec)
		if err != nil {
			return err
		}

		runtimePhase := RuntimePhasePrepared
		serverMode := serverModeForSpec(spec)
		providerID := ""
		if serverMode == serverModeMonthlyRuntime {
			providerID = providerIDForSpec(spec)
		}

		previousResult := cloneJobResult(job.Snapshot().Result)
		result := buildProvisionResult(job, spec, persisted, serverMode, providerID, runtimePhase)
		if receipt, ok := previousResult[ProvisionIdempotencyReceiptResultField]; ok {
			result[ProvisionIdempotencyReceiptResultField] = receipt
		}
		applyProvisionRequirements(result, requirementsSpec)
		if preparedLeaseRequest != nil {
			// The control-plane job projection persists Result, not the in-memory
			// Payload. Keep the exact request that crossed native admission there so
			// a provider wait can be resumed by another process without rebuilding a
			// different request from the mutable StackKit spec.
			result[PreparedManagedLeaseRequestResultKey] = ManagedLeaseRequestPayload(*preparedLeaseRequest)
		}
		for _, key := range []string{managedProviderMoveResultKey, managedServerGenerationResultKey, managedMoveUndecidedSinceResultKey} {
			if value, ok := previousResult[key]; ok {
				result[key] = value
			}
		}
		if admission := stringFromMap(job.Snapshot().Payload, ManagedWikiInstallAdmissionKey); admission != "" {
			result[ManagedWikiInstallAdmissionKey] = admission
		}
		if token := stringFromMap(previousResult, "registration_token"); token != "" {
			// A replay must not rotate the enrollment token issued by the
			// first pass; only a new job mints a new one.
			result["registration_token"] = token
		}
		preparedManagedLease := restorePreparedManagedLeaseCheckpoint(result, previousResult, job, providerID)
		if preparedManagedLease || customerGuest != nil {
			for _, key := range []string{
				"auto_deploy_guard_verified_at", "managed_runtime_target_verified_at",
				"guard_admission_reason", "guard_admission_elapsed_ms", "guard_admission_phase", "guard_admission_deadline_at",
				nativeHostPreparationStartedKey, "target_bootstrap",
				homeAddressRequestedResultKey, "home_address_email",
				homeAddressWaitStartedAtResultKey, homeAddressWaitDeadlineAtResultKey, homeAddressWaitPollsResultKey,
			} {
				if value, exists := previousResult[key]; exists {
					result[key] = value
				}
			}
		}
		job.replaceResult(result)
		if customerGuest != nil {
			job.mutateResult(func(result map[string]interface{}) {
				result[CustomerGuestResultKey] = customerGuest
				result[leaseIDField] = customerGuest.LeaseID
				result["runtime_server_id"] = customerGuest.ServerID
				result["operation_id"] = customerGuest.OperationID
				result["auto_deploy"] = true
				if prevPhase := stringFromMap(previousResult, "runtime_phase"); prevPhase == RuntimePhaseAwaitingHomeAddress || prevPhase == string(RuntimePhaseLeaseReady) {
					result["runtime_phase"] = prevPhase
				}
				if started, ok := previousResult[autoDeployGuardWaitStartedAtField]; ok {
					result[autoDeployGuardWaitStartedAtField] = started
				}
			})
		}

		restoreManagedProvisionWaitCheckpoint(job, previousResult)

		if isManagedCloudSpec(spec) && !isInstallCommandSpec(spec) {
			startRuntimeLifecyclePhase(job, runtimePhaseServerAllocate, "Allocating or binding the managed server")
			// A resumed job replays the Unifier steps; restore the lease step so
			// the reported position never falls back behind the existing lease.
			job.setStep(StepCreateLease)
			if !preparedManagedLease {
				if err := provisionCreateManagedLease(ctx, cfg, job, q, spec, providerID, runtimePhase, preparedLeaseRequest); err != nil {
					if !providerWaitSurvivesLeaseError(previousResult, err) {
						return err
					}
					// This failed replay becomes a wait. The queue receives no
					// terminal failure to report, so retain this separate fault.
					captureJobError(ctx, err, map[string]interface{}{
						stepField: StepCreateLease, stackIDField: job.TargetID, providerField: providerID,
						leaseIDField: previousResult[leaseIDField],
					})
					job.mutateResult(func(result map[string]interface{}) {
						result["runtime_phase"] = string(RuntimePhaseLeasePending)
						result[leaseIDField] = previousResult[leaseIDField]
						result[operationIDField] = previousResult[operationIDField]
					})
					return managedProviderProvisionWait(job, q, err)
				}
			}
			if stringFromMap(job.Snapshot().Result, "runtime_phase") == string(RuntimePhaseLeasePending) {
				return managedProviderProvisionWait(job, q, nil)
			}
			completeRuntimeLifecyclePhase(job, runtimePhaseServerAllocate, "Managed server allocation is persisted", map[string]interface{}{
				leaseIDField: stringFromMap(job.Result, leaseIDField),
			})
		} else {
			completeRuntimeLifecyclePhase(job, runtimePhaseServerAllocate, "Existing server intent is persisted", nil)
		}
		if isInstallCommandSpec(spec) {
			if err := provisionRunOneLinerSimulationPreview(ctx, cfg, job, q, spec, persisted); err != nil {
				return err
			}
		}

		if handled, err := provisionMaybeAutoDeploy(ctx, cfg, job, q); handled {
			return err
		}

		q.UpdateProgress(job.ID, 90, "Requirements ready")
		q.UpdateProgress(job.ID, 100, "Requirements generated - ready for rollout")

		return nil
	}
}
