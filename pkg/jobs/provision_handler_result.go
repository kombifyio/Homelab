package jobs

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"net"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/core"
)

// buildProvisionResult assembles the job.Result map for the prepared stack,
// including the managed-runtime billing/lane fields and server metadata flags.
func buildProvisionResult(job *Job, spec *core.KombinationSpec, persisted *provisionArtifacts, serverMode, providerID string, runtimePhase RuntimePhase) map[string]interface{} {
	// Generate a registration token for worker enrollment
	registrationToken := generateRegistrationToken(job.TargetID)
	serverProvisioningMode := strings.TrimSpace(spec.Metadata[metadataKeyServerProvisionMode])
	serverConnectionMode := strings.TrimSpace(spec.Metadata[metadataKeyServerConnectionMode])

	result := map[string]interface{}{
		metadataKeyStackID:            job.TargetID,
		"intent_path":                 persisted.intentPath,
		"intent_sha256":               persisted.intentHash,
		"stack_spec_path":             persisted.stackSpecPath,
		"stack_spec_sha256":           persisted.stackSpecHash,
		"requirements_path":           persisted.reqPath,
		"status":                      "requirements_ready",
		"runtime_phase":               string(runtimePhase),
		metadataKeyServerMode:         serverMode,
		metadataKeyDesiredState:       desiredStateRunning,
		metadataKeyStackKitCatalogRef: spec.Kit,
		metadataKeyVerificationStatus: verificationStatusPending,
		"registration_token":          registrationToken,
	}
	if payloadBool(job.Payload, "auto_deploy") {
		// Keep the orchestration intent recoverable when a provider wait is
		// rehydrated from the canonical stack projection after a local fence
		// loss. This is a control flag, never provider authority.
		result["auto_deploy"] = true
	}
	if serverMode == serverModeMonthlyRuntime {
		providerMetadata := providerRuntimeMetadata(providerID)
		result[metadataKeyRuntimeLane] = providerMetadata[metadataKeyRuntimeLane]
		result[metadataKeyRuntimeOfferingID] = firstNonEmpty(spec.Metadata[metadataKeyRuntimeOfferingID], defaultRuntimeOfferingID)
		result[metadataKeyProviderID] = providerID
		result[metadataKeySimulateLifecycle] = providerMetadata[metadataKeySimulateLifecycle]
		result[metadataKeyBillingMode] = billingModeSubscription
		result[metadataKeyBillingCadence] = providerMetadata[metadataKeyBillingCadence]
		result[metadataKeyScenarioID] = firstNonEmpty(spec.Metadata[metadataKeyScenarioID], job.TargetID+":"+providerID)
		result[metadataKeyServerProvisionMode] = firstNonEmpty(serverProvisioningMode, serverProvisionModeKombifyCloud)
		result[metadataKeyServerConnectionMode] = firstNonEmpty(serverConnectionMode, serverConnectionManagedSub)
	} else {
		if serverProvisioningMode != "" {
			result[metadataKeyServerProvisionMode] = serverProvisioningMode
		}
		if serverConnectionMode != "" {
			result[metadataKeyServerConnectionMode] = serverConnectionMode
		}
	}
	copyBoolMetadata(result, spec.Metadata, "server_remote_host_present")
	copyBoolMetadata(result, spec.Metadata, "server_remote_user_present")
	copyBoolMetadata(result, spec.Metadata, "server_remote_use_sudo")
	copyBoolMetadata(result, spec.Metadata, "server_install_command_required")
	copyStringMetadata(result, spec.Metadata, "server_remote_auth_method")
	if credentialRef := firstNonEmpty(spec.Metadata["server_remote_credential_ref"], spec.Metadata["server_remote_ssh_key_label"]); credentialRef != "" {
		result["server_remote_credential_ref"] = credentialRef
	}
	return result
}

// applyProvisionRequirements writes the RequirementsSpec summary into the job
// result (with a fallback when Analyze did not produce a requirements spec).
func applyProvisionRequirements(result map[string]interface{}, requirementsSpec *core.RequirementsSpec) {
	// Add real RequirementsSpec from Unifier.Analyze() if available
	if requirementsSpec != nil {
		result["requirements"] = map[string]interface{}{
			"stackKit":            requirementsSpec.StackKit,
			"detectedAddons":      requirementsSpec.DetectedAddons,
			"minCloudServers":     requirementsSpec.RequiredWorkers.MinCloudServers,
			"minLocalServers":     requirementsSpec.RequiredWorkers.MinLocalServers,
			"minTotalServers":     requirementsSpec.RequiredWorkers.MinCloudServers + requirementsSpec.RequiredWorkers.MinLocalServers,
			"minRAM":              requirementsSpec.RequiredWorkers.MinRAM,
			"minCPU":              requirementsSpec.RequiredWorkers.MinCPU,
			"specialRequirements": requirementsSpec.RequiredWorkers.SpecialRequirements,
			"requiredCredentials": requirementsSpec.RequiredCredentials,
			"requiredPreChecks":   requirementsSpec.RequiredPreChecks,
			"description":         requirementsSpec.Description,
			"appliedDefaults":     requirementsSpec.AppliedDefaults,
		}
	} else {
		// Fallback for when Analyze fails
		result["requirements"] = map[string]interface{}{
			"minTotalServers": 1,
			"description":     "Connect at least 1 worker to deploy this stack",
			"details": []string{
				"Run the install command on your server(s)",
				"Workers will automatically connect and receive deployment instructions",
			},
		}
	}

	// Keep backwards-compatible summary in result for the UI.
	if requirementsSpec != nil {
		result["stack_name"] = requirementsSpec.IntentName
		result["stack_kit"] = requirementsSpec.StackKit
		result["requirements"] = map[string]interface{}{
			"stackKit":            requirementsSpec.StackKit,
			"detectedAddons":      requirementsSpec.DetectedAddons,
			"minCloudServers":     requirementsSpec.RequiredWorkers.MinCloudServers,
			"minLocalServers":     requirementsSpec.RequiredWorkers.MinLocalServers,
			"minTotalServers":     requirementsSpec.RequiredWorkers.MinCloudServers + requirementsSpec.RequiredWorkers.MinLocalServers,
			"minRAM":              requirementsSpec.RequiredWorkers.MinRAM,
			"minCPU":              requirementsSpec.RequiredWorkers.MinCPU,
			"specialRequirements": requirementsSpec.RequiredWorkers.SpecialRequirements,
			"requiredCredentials": requirementsSpec.RequiredCredentials,
			"requiredPreChecks":   requirementsSpec.RequiredPreChecks,
			"description":         requirementsSpec.Description,
			"appliedDefaults":     requirementsSpec.AppliedDefaults,
		}
	}
}

func managedProviderProvisionWait(job *Job, q *Queue, cause error) error {
	recordManagedProvisionWaitCheckpoint(job, WaitReasonManagedRuntimeProvider)
	q.UpdateProgress(job.ID, 82, "Managed provider operation is still provisioning...")
	return &JobWaitError{
		Reason:      WaitReasonManagedRuntimeProvider,
		Message:     "The managed provider operation is still provisioning its durable server resources.",
		ResumeAfter: 15 * time.Second,
		Cause:       cause,
	}
}

// providerWaitSurvivesLeaseError reports whether a lease error on the replay of
// an already admitted provider operation is a transient transport or database
// failure. Only those keep the wait; every admission decision, including a
// terminal operation replay, still fails the job.
func providerWaitSurvivesLeaseError(previous map[string]interface{}, err error) bool {
	if stringFromMap(previous, "runtime_phase") != string(RuntimePhaseLeasePending) ||
		stringFromMap(previous, leaseIDField) == "" || stringFromMap(previous, operationIDField) == "" {
		return false
	}
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, sql.ErrConnDone) || errors.As(err, &netErr)
}

func preparedManagedLeaseRequest(job *Job) (*ManagedLeaseRequest, error) {
	if job == nil {
		return nil, nil
	}
	snapshot := job.Snapshot()
	if value, exists := snapshot.Result[PreparedManagedLeaseRequestResultKey]; exists {
		return managedLeaseRequestFromPayload(value)
	}
	if value, exists := snapshot.Payload[PreparedManagedLeaseRequestPayloadKey]; exists {
		return managedLeaseRequestFromPayload(value)
	}
	specData := mapFromInterface(snapshot.Payload["spec"])
	value, exists := specData[PreparedManagedLeaseRequestPayloadKey]
	if !exists {
		return nil, nil
	}
	return managedLeaseRequestFromPayload(value)
}

// restorePreparedManagedLeaseCheckpoint carries the immutable result of a
// successful managed-server allocation across a queue wait. Provision jobs are
// intentionally resumed through ProvisionHandler until Guard admission is
// fresh. Re-running the provider create after that wait is both unnecessary and
// unsafe: the exact lease already exists and is the authority for the rollout.
//
// The checkpoint is accepted only when its stack/provider/tenant/owner binding
// still matches the current job. Unknown or partial state is ignored and falls
// back to the normal idempotent provider path.
func restorePreparedManagedLeaseCheckpoint(result, previous map[string]interface{}, job *Job, providerID string) bool {
	if result == nil || previous == nil || job == nil {
		return false
	}
	snapshot := job.Snapshot()
	leaseID := strings.TrimSpace(stringFromMap(previous, leaseIDField))
	if leaseID == "" || strings.TrimSpace(stringFromMap(previous, "runtime_phase")) != string(RuntimePhaseLeaseReady) ||
		strings.TrimSpace(stringFromMap(previous, metadataKeyStackID)) != strings.TrimSpace(snapshot.TargetID) ||
		strings.TrimSpace(stringFromMap(previous, metadataKeyProviderID)) != strings.TrimSpace(providerID) {
		return false
	}
	for _, binding := range []struct {
		key      string
		expected string
	}{
		{tenantIDField, firstNonEmpty(stringFromMap(snapshot.Payload, tenantIDField), stringFromMap(result, tenantIDField))},
		{"owner_id", firstNonEmpty(stringFromMap(snapshot.Payload, "owner_id"), stringFromMap(result, "owner_id"))},
	} {
		observed := strings.TrimSpace(stringFromMap(previous, binding.key))
		if observed == "" || strings.TrimSpace(binding.expected) == "" || observed != strings.TrimSpace(binding.expected) {
			return false
		}
	}

	for _, key := range []string{
		leaseIDField,
		"runtime_phase",
		metadataKeyProviderID,
		metadataKeyDesiredState,
		metadataKeyBillingMode,
		metadataKeyScenarioID,
		metadataKeyProviderRegion,
		metadataKeyIONOSDatacenter,
		tenantIDField,
		"owner_id",
		"registration_token",
		operationIDField,
		ManagedProvisionWaitCheckpointResultKey,
		metadataKeyRuntimePublicIP,
		metadataKeyRuntimePrivateIP,
		metadataKeyRuntimeSSHHost,
		metadataKeyRuntimeSSHUser,
		metadataKeyRuntimeSSHPort,
		metadataKeyRuntimeSSHPrivateKey,
		metadataKeyRuntimeClientKey,
		metadataKeyRuntimeSSHPassword,
		metadataKeyRuntimeEnrollState,
		metadataKeyRuntimeEnrollError,
		autoDeployGuardWaitStartedAtField,
		runtimeLifecycleResultKey,
	} {
		if value, ok := previous[key]; ok {
			result[key] = value
		}
	}
	return true
}
