package routes

import (
	"encoding/json"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	jobruntime "github.com/kombifyio/homelab/pkg/jobs"
)

func managedRuntimeInitialJobResult(identity managedRuntimeIdempotency, effective managedRuntimeEffectiveIntent) (map[string]any, error) {
	effectiveDigest, err := managedRuntimeEffectiveIntentDigest(effective)
	if err != nil {
		return nil, err
	}
	effectiveMap, err := managedRuntimeStructMap(effective)
	if err != nil {
		return nil, err
	}
	result := managedRuntimePublicJobResult(effective)
	result["idempotency_scope"] = managedRuntimeIdempotencyScope
	result["idempotency_identity_sha256"] = identity.IdentityDigest
	result["client_request_sha256"] = identity.ClientDigest
	result["effective_intent_sha256"] = effectiveDigest
	result["owner_subject_id"] = effective.OwnerSubjectID
	result["effective_intent"] = effectiveMap
	result["effective_intent_hmac_sha256"] = managedRuntimeEffectiveIntentReceipt(identity, effectiveDigest, effective)
	return result, nil
}

func managedRuntimeReplayIntent(job *controlplane.Job, identity managedRuntimeIdempotency, ownerID string) (managedRuntimeEffectiveIntent, error) {
	storedScope, _ := jobResultString(job, "idempotency_scope")
	if job == nil || job.ID != identity.JobID || job.Type != managedRuntimeJobTypeUpdate ||
		storedScope != managedRuntimeIdempotencyScope {
		return managedRuntimeEffectiveIntent{}, errManagedRuntimeIdempotencyConflict
	}
	identityDigest, _ := job.Result["idempotency_identity_sha256"].(string)
	clientDigest, _ := job.Result["client_request_sha256"].(string)
	storedOwnerID, _ := job.Result["owner_subject_id"].(string)
	if identityDigest != identity.IdentityDigest || clientDigest != identity.ClientDigest || storedOwnerID != strings.TrimSpace(ownerID) {
		return managedRuntimeEffectiveIntent{}, errManagedRuntimeIdempotencyConflict
	}
	encoded, err := json.Marshal(job.Result["effective_intent"])
	if err != nil {
		return managedRuntimeEffectiveIntent{}, errManagedRuntimeReplayCorrupt
	}
	var effective managedRuntimeEffectiveIntent
	if err = json.Unmarshal(encoded, &effective); err != nil {
		return managedRuntimeEffectiveIntent{}, errManagedRuntimeReplayCorrupt
	}
	storedEffectiveDigest, _ := job.Result["effective_intent_sha256"].(string)
	actualEffectiveDigest, err := managedRuntimeEffectiveIntentDigest(effective)
	if err != nil || storedEffectiveDigest == "" || storedEffectiveDigest != actualEffectiveDigest ||
		effective.Version != managedRuntimeEffectiveIntentVersion || effective.TenantID != job.TenantID ||
		effective.StackID != job.StackID || effective.OwnerSubjectID != strings.TrimSpace(ownerID) ||
		!managedRuntimeEffectiveIntentReceiptValid(job, identity, effective) {
		return managedRuntimeEffectiveIntent{}, errManagedRuntimeReplayCorrupt
	}
	return effective, nil
}

func jobResultString(job *controlplane.Job, key string) (string, bool) {
	if job == nil || job.Result == nil {
		return "", false
	}
	value, ok := job.Result[key].(string)
	return value, ok
}

func managedRuntimeJobMatchesIdempotency(job *controlplane.Job, identity managedRuntimeIdempotency) bool {
	if job == nil || job.ID != identity.JobID || job.Type != managedRuntimeJobTypeUpdate {
		return false
	}
	storedScope, _ := jobResultString(job, "idempotency_scope")
	storedIdentity, _ := jobResultString(job, "idempotency_identity_sha256")
	storedClient, _ := jobResultString(job, "client_request_sha256")
	return storedScope == managedRuntimeIdempotencyScope && storedIdentity == identity.IdentityDigest &&
		storedClient == identity.ClientDigest
}

func managedRuntimeEffectiveIntentReceipt(identity managedRuntimeIdempotency, effectiveDigest string, effective managedRuntimeEffectiveIntent) string {
	fields := []string{
		identity.JobID,
		identity.IdentityDigest,
		identity.ClientDigest,
		effectiveDigest,
		effective.Version,
		effective.TenantID,
		effective.OwnerSubjectID,
		effective.StackID,
		effective.StackName,
		effective.RuntimeSlotKey,
		effective.ProviderID,
		effective.ProviderRegion,
		effective.NodeRole,
		effective.RuntimeOfferingID,
		effective.StackKit,
	}
	fields = append(fields, effective.Services...)
	return managedRuntimeHMACDigest(identity.completionSealKey[:], managedRuntimeEffectiveReceiptVersion, fields...)
}

func managedRuntimeEffectiveIntentReceiptValid(job *controlplane.Job, identity managedRuntimeIdempotency, effective managedRuntimeEffectiveIntent) bool {
	if job == nil {
		return false
	}
	effectiveDigest, err := managedRuntimeEffectiveIntentDigest(effective)
	if err != nil {
		return false
	}
	stored, _ := jobResultString(job, "effective_intent_hmac_sha256")
	want := managedRuntimeEffectiveIntentReceipt(identity, effectiveDigest, effective)
	return managedRuntimeHMACEqual(stored, want)
}

func managedRuntimePublicJobResult(intent managedRuntimeEffectiveIntent) map[string]any {
	result := map[string]any{
		"creation_operation":       "add-server",
		"stack_id":                 intent.StackID,
		"runtime_slot_key":         intent.RuntimeSlotKey,
		"provider_id":              intent.ProviderID,
		"server_provisioning_mode": "kombify-cloud",
		"server_node_role":         intent.NodeRole,
		"stackkit_foundation":      intent.StackKit,
		"requested_services":       append([]string(nil), intent.Services...),
		"runtime_offering_id":      intent.RuntimeOfferingID,
	}
	if intent.ProviderRegion != "" {
		result["provider_region"] = intent.ProviderRegion
	}
	if intent.ProviderID == providercatalog.ProviderIONOS && intent.ProviderRegion != "" {
		result["ionos_datacenter"] = intent.ProviderRegion
	}
	return result
}

func managedRuntimeJobMatchesEffectiveIntent(job *controlplane.Job, identity managedRuntimeIdempotency, effective managedRuntimeEffectiveIntent) bool {
	if job == nil || effective.Version != managedRuntimeEffectiveIntentVersion ||
		job.TenantID != effective.TenantID || job.StackID != effective.StackID {
		return false
	}
	digest, err := managedRuntimeEffectiveIntentDigest(effective)
	if err != nil {
		return false
	}
	storedDigest, _ := jobResultString(job, "effective_intent_sha256")
	storedOwner, _ := jobResultString(job, "owner_subject_id")
	return storedDigest == digest && storedOwner == effective.OwnerSubjectID &&
		managedRuntimeEffectiveIntentReceiptValid(job, identity, effective)
}

func managedRuntimeCompletionReceipt(job *controlplane.Job, result map[string]any, identity managedRuntimeIdempotency) string {
	if job == nil {
		return ""
	}
	value := func(key string) string {
		text, _ := result[key].(string)
		return text
	}
	return managedRuntimeHMACDigest(
		identity.completionSealKey[:],
		managedRuntimeCompletionReceiptVersion,
		job.ID,
		job.TenantID,
		job.StackID,
		identity.IdentityDigest,
		identity.ClientDigest,
		value("effective_intent_sha256"),
		value("effective_intent_hmac_sha256"),
		value("lease_id"),
		value("runtime_slot_key"),
		value("runtime_slot_id"),
		value("runtime_server_id"),
		value("resource_generation_id"),
		value("operation_id"),
		value("provider_id"),
		value("provider_region"),
		value("ionos_datacenter"),
		value("server_node_role"),
		value("runtime_offering_id"),
		value("runtime_phase"),
		value("enrollment_status"),
		value("desired_state"),
		value("billing_mode"),
	)
}

func managedRuntimeCompletionReceiptValid(job *controlplane.Job, identity managedRuntimeIdempotency) bool {
	if job == nil || job.Result == nil {
		return false
	}
	stored, _ := jobResultString(job, "completion_receipt_hmac_sha256")
	want := managedRuntimeCompletionReceipt(job, job.Result, identity)
	return managedRuntimeHMACEqual(stored, want)
}

func managedRuntimeResponseFromAdmission(jobID string, effective managedRuntimeEffectiveIntent, admission *jobruntime.ManagedLeaseResult, replay bool) ManagedRuntimeExpansionResult {
	return ManagedRuntimeExpansionResult{
		KitDeploymentID: effective.StackID, JobID: jobID,
		RuntimeSlotKey: admission.RuntimeSlotKey, RuntimeSlotID: admission.RuntimeSlotID,
		LeaseID: admission.LeaseID, RuntimeServerID: admission.RuntimeServerID,
		ResourceGenerationID: admission.ResourceGenerationID, OperationID: admission.OperationID,
		ProviderID: admission.Provider, ProviderRegion: effective.ProviderRegion,
		IONOSDatacenter: effective.ionosDatacenter(), NodeRole: effective.NodeRole,
		RuntimeOfferingID: effective.RuntimeOfferingID,
		EnrollmentStatus:  monthlyRuntimeEnrollmentStatusPending,
		RuntimePhase:      string(admission.Phase), IdempotentReplay: replay,
		Message: "Native managed runtime admission accepted; provisioning is pending",
	}
}

func managedRuntimeResponseFromJob(job *controlplane.Job, replay bool) (ManagedRuntimeExpansionResult, error) {
	if job == nil {
		return ManagedRuntimeExpansionResult{}, errManagedRuntimeReplayCorrupt
	}
	stringValue := func(key string) string {
		value, _ := job.Result[key].(string)
		return strings.TrimSpace(value)
	}
	response := ManagedRuntimeExpansionResult{
		KitDeploymentID: stringValue("stack_id"), JobID: job.ID,
		RuntimeSlotKey: stringValue("runtime_slot_key"), RuntimeSlotID: stringValue("runtime_slot_id"),
		LeaseID: stringValue("lease_id"), RuntimeServerID: stringValue("runtime_server_id"),
		ResourceGenerationID: stringValue("resource_generation_id"), OperationID: stringValue("operation_id"),
		ProviderID: stringValue("provider_id"), ProviderRegion: stringValue("provider_region"),
		IONOSDatacenter: stringValue("ionos_datacenter"), NodeRole: stringValue("server_node_role"),
		RuntimeOfferingID: stringValue("runtime_offering_id"), EnrollmentStatus: stringValue("enrollment_status"),
		RuntimePhase: stringValue("runtime_phase"), IdempotentReplay: replay,
		Message:  "Native managed runtime admission accepted; provisioning is pending",
		Warnings: managedRuntimeResultStrings(job.Result["warnings"]),
	}
	if response.KitDeploymentID == "" || response.JobID == "" || response.RuntimeSlotKey == "" || response.RuntimeSlotID == "" ||
		response.LeaseID == "" || response.RuntimeServerID == "" ||
		response.ResourceGenerationID == "" || response.OperationID == "" || response.ProviderID == "" ||
		response.NodeRole == "" || response.RuntimeOfferingID == "" || response.EnrollmentStatus == "" || response.RuntimePhase == "" {
		return ManagedRuntimeExpansionResult{}, errManagedRuntimeReplayCorrupt
	}
	return response, nil
}

func managedRuntimeResponseMatchesEffectiveIntent(response ManagedRuntimeExpansionResult, effective managedRuntimeEffectiveIntent) bool {
	return response.KitDeploymentID == effective.StackID && response.RuntimeSlotKey == effective.RuntimeSlotKey &&
		response.ProviderID == effective.ProviderID &&
		response.ProviderRegion == effective.ProviderRegion && response.NodeRole == effective.NodeRole &&
		response.RuntimeOfferingID == effective.RuntimeOfferingID
}

func managedRuntimeResultStrings(value any) []string {
	switch values := value.(type) {
	case []string:
		return append([]string(nil), values...)
	case []any:
		result := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				result = append(result, text)
			}
		}
		return result
	default:
		return nil
	}
}
