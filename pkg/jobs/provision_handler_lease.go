package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// provisionCreateManagedLease creates or binds the managed VM lease for managed
// cloud stacks and copies the resulting runtime target onto the job result.
func provisionCreateManagedLease(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, spec *core.KombinationSpec, providerID string, runtimePhase RuntimePhase, prepared *ManagedLeaseRequest) error {
	job.setStep(StepCreateLease)
	q.UpdateProgress(job.ID, 82, "Creating managed VM lease...")
	breadcrumbStep(ctx, StepCreateLease, "creating managed VM lease", map[string]interface{}{
		providerField: providerID,
		"stack_kit":   spec.Kit,
	})
	if cfg.RuntimeActions.LeaseManager == nil {
		return wrapProvisionError(StepCreateLease,
			"managed VM lease manager is not configured",
			"Managed cloud stacks require a VM lease manager before rollout preparation can finish.")
	}
	canonicalProviderID, err := providercatalog.ResolveCanonicalProviderID(providerID, spec.Metadata[metadataKeyProviderID])
	if err != nil {
		return wrapProvisionCause(StepCreateLease, fmt.Errorf("invalid managed provider identity: %w", err),
			"Select a supported provider_id ("+strings.Join(providercatalog.ManagedProviderIDs(), ", ")+") before creating a managed server.")
	}
	if err := providercatalog.ValidateNoLegacyProviderFields(
		spec.Metadata[metadataKeyLeaseProvider],
		spec.Metadata[metadataKeySimulateProviderID],
	); err != nil {
		return wrapProvisionCause(StepCreateLease, fmt.Errorf("invalid managed provider identity: %w", err),
			"Remove legacy provider fields and select a canonical provider_id.")
	}
	leaseOwnerID := managedRuntimeOwnerID(job, spec)
	leaseTenantID := managedRuntimeTenantID(job, spec)
	leaseRequest := primaryManagedLeaseRequest(spec, job.TargetID, leaseTenantID, leaseOwnerID, canonicalProviderID)
	if prepared != nil {
		if strings.TrimSpace(prepared.StackID) != strings.TrimSpace(job.TargetID) ||
			strings.TrimSpace(prepared.TenantID) != strings.TrimSpace(leaseTenantID) ||
			strings.TrimSpace(prepared.OwnerID) != strings.TrimSpace(leaseOwnerID) ||
			strings.TrimSpace(prepared.Provider) != canonicalProviderID ||
			strings.TrimSpace(prepared.OperationKey) != PrimaryManagedLeaseOperationKey ||
			strings.TrimSpace(prepared.RuntimeSlotKey) != PrimaryManagedRuntimeSlotKey ||
			prepared.RuntimeSlotGeneration < 1 {
			return wrapProvisionError(StepCreateLease, "prepared managed lease request does not match the provision job", "The admitted managed server identity is inconsistent.")
		}
		leaseRequest = *prepared
	} else if err := bindCurrentManagedGeneration(ctx, cfg, job, &leaseRequest); err != nil {
		return err
	}
	move := managedProviderMoveFromResult(job.Snapshot().Result)
	if move.open(leaseRequest) {
		return releaseMovedProvider(ctx, cfg, job, q, leaseRequest, move)
	}
	if prepared != nil && prepared.RuntimeSlotGeneration > 1 {
		if err := confirmManagedProviderMove(ctx, cfg, job, leaseRequest, move); err != nil {
			return err
		}
	}
	leaseRequest.OwnOrder, leaseRequest.Replaces = ownManagedOrder(job, leaseRequest, move), ""
	leaseResult, leaseErr := cfg.RuntimeActions.LeaseManager.CreateOrBindLease(ctx, leaseRequest)
	if leaseErr != nil {
		if leaseRequest.OwnOrder && !RefusedByPlan(leaseErr) &&
			errors.Is(leaseErr, providercontrol.ErrManagedRuntimeCapacityPolicyUnavailable) {
			if wait := waitForUndecidedMove(job, q, move, leaseErr); wait != nil {
				return wait
			}
		}
		next, ok, moveErr := planManagedProviderMove(ctx, cfg, job, q, leaseRequest, leaseErr)
		switch {
		case ok:
			return beginManagedProviderMove(job, q, next)
		case isJobWaitError(moveErr):
			return moveErr
		case moveErr != nil:
			leaseErr = fmt.Errorf("%w; no other provider takes the order: %w", leaseErr, moveErr)
		}
		var refused *ManagedProvisionRefusedError
		if moveErr == nil && errors.As(leaseErr, &refused) && cfg.RuntimeActions.NotifyOrderRefused != nil {
			cfg.RuntimeActions.NotifyOrderRefused(ctx, leaseRequest, refused)
		}
		breadcrumbStep(ctx, StepCreateLease, "managed lease creation failed", map[string]interface{}{
			providerField: canonicalProviderID,
			stackIDField:  job.TargetID,
			tenantIDField: leaseTenantID,
		})
		return wrapProvisionCause(StepCreateLease, leaseErr, managedLeaseFailureDetails(leaseErr))
	}
	if leaseResult != nil {
		leaseMetadata, normalizeErr := monthlyruntime.NormalizeFreshMetadata(spec.Metadata, monthlyruntime.OfferingIDFromMetadata(spec.Metadata))
		if normalizeErr != nil {
			return wrapProvisionCause(StepCreateLease, normalizeErr, "Managed provider metadata is not canonical.")
		}
		runtimePhase = leaseResult.Phase
		if runtimePhase == "" {
			runtimePhase = RuntimePhaseLeaseReady
		}
		job.mutateResult(func(result map[string]interface{}) {
			result["runtime_phase"] = string(runtimePhase)
			result[leaseIDField] = leaseResult.LeaseID
			if operationID := strings.TrimSpace(leaseResult.OperationID); operationID != "" {
				// The durable operation identity is the only provider-neutral
				// correlation needed to rehydrate this wait after a local fence
				// loss. It never authorizes a new provider create.
				result["operation_id"] = operationID
			}
			result[metadataKeyProviderID] = firstNonEmpty(leaseResult.Provider, canonicalProviderID)
			result[metadataKeyDesiredState] = firstNonEmpty(leaseResult.DesiredState, desiredStateRunning)
			result[metadataKeyBillingMode] = firstNonEmpty(leaseResult.BillingMode, billingModeSubscription)
			result[metadataKeyScenarioID] = firstNonEmpty(spec.Metadata[metadataKeyScenarioID], job.TargetID+":"+firstNonEmpty(leaseResult.Provider, canonicalProviderID))
			if providerRegion := firstNonEmpty(leaseMetadata[metadataKeyProviderRegion], leaseMetadata[metadataKeyIONOSDatacenter]); providerRegion != "" {
				result[metadataKeyProviderRegion] = providerRegion
			}
			if ionosDatacenter := strings.TrimSpace(leaseMetadata[metadataKeyIONOSDatacenter]); ionosDatacenter != "" {
				result[metadataKeyIONOSDatacenter] = ionosDatacenter
			}
			if leaseTenantID != "" {
				result[tenantIDField] = leaseTenantID
			}
			if leaseOwnerID != "" {
				result["owner_id"] = leaseOwnerID
			}
		})
		if runtimePhase == RuntimePhaseLeaseReady {
			startedAt := leaseResult.ProviderReadyAt
			if startedAt.IsZero() || startedAt.After(time.Now().UTC()) {
				return wrapProvisionCause(StepCreateLease, fmt.Errorf("%w: provider_ready_at_invalid", ErrAutoDeployAdmissionPrerequisite), "The native provider-ready receipt has no valid timestamp; enrollment cannot start a replacement window.")
			}
			setAutoDeployGuardWaitStart(job, startedAt)
		}
		copyManagedRuntimeTargetToJob(job, leaseResult.Target)
	}
	return nil
}

func managedLeaseFailureDetails(err error) string {
	if errors.Is(err, providercontrol.ErrNativeAdmissionConflict) {
		return "This managed server slot is already bound to a different admitted request. Retrying this job cannot change that binding. Open the existing server in the Homelab and decommission it before adding a replacement; contact kombify support if no server is visible."
	}
	if RefusedByPlan(err) {
		return "No server was ordered, because the plan or a limit of this account does not carry it now. Check the plan, then start the set-up again. If it is refused once more, start a new one."
	}
	if errors.Is(err, providercontrol.ErrManagedRuntimeCapacityPolicyUnavailable) {
		return "No server was ordered, because the plan of this account could not be read. Start the set-up again later. If it is refused once more, start a new one."
	}
	return "Could not create or bind the managed cloud VM lease."
}

// PrimaryManagedLeaseRequestFromUIConfig builds the exact native admission
// request used by the provision worker from the same UI-to-KombinationSpec
// conversion. HTTP admission can therefore reserve the primary server before
// a provider-capable job becomes claimable without maintaining a second
// interpretation of StackKit, services, offering, or provider metadata.
func PrimaryManagedLeaseRequestFromUIConfig(
	data map[string]interface{}, stackID, stackName, tenantID, ownerID string,
) (ManagedLeaseRequest, error) {
	spec, err := convertUIConfigToSpec(data)
	if err != nil {
		return ManagedLeaseRequest{}, err
	}
	if strings.TrimSpace(stackName) != "" {
		spec.Name = strings.TrimSpace(stackName)
	}
	providerID, err := providercatalog.CanonicalProviderID(providerIDForSpec(spec))
	if err != nil || !isManagedCloudSpec(spec) {
		return ManagedLeaseRequest{}, fmt.Errorf("managed runtime provider spec is required")
	}
	return primaryManagedLeaseRequest(spec, stackID, tenantID, ownerID, providerID), nil
}

func primaryManagedLeaseRequest(
	spec *core.KombinationSpec, stackID, tenantID, ownerID, providerID string,
) ManagedLeaseRequest {
	requestedServices := make([]string, 0, len(spec.Services))
	for _, service := range spec.Services {
		requestedServices = append(requestedServices, service.Name)
	}
	metadata := make(map[string]string, len(spec.Metadata))
	for key, value := range spec.Metadata {
		if key != "provider_package" && key != "provider_execution_offering_id" {
			metadata[key] = value
		}
	}
	return ManagedLeaseRequest{
		StackID: stackID, StackName: spec.Name, StackKit: spec.Kit,
		TenantID: tenantID, OwnerID: ownerID, Provider: providerID,
		OperationKey:   PrimaryManagedLeaseOperationKey,
		RuntimeSlotKey: PrimaryManagedRuntimeSlotKey, RuntimeSlotGeneration: 1,
		NodeRole: "foundation", Services: requestedServices, Metadata: metadata,
	}
}
