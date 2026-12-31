package jobs

import (
	"encoding/json"
	"fmt"
)

func StackKitLifecyclePayload(req StackKitLifecycleRequest) map[string]interface{} {
	payload := map[string]interface{}{
		"ril_operation_binding":          req.RILOperation,
		"wizard_extend_binding":          req.WizardExtend,
		"connector_binding":              req.Connector,
		"application_binding":            req.Application,
		stackKitInstanceIDField:          req.StackKitInstanceID,
		tenantIDField:                    req.TenantID,
		ownerIDField:                     req.OwnerID,
		agentIDField:                     req.AgentID,
		nodeIDField:                      req.NodeID,
		nodeRefField:                     req.NodeRef,
		"managed_runtime_lease_id":       req.ManagedRuntimeLeaseID,
		"managed_runtime_server_id":      req.ManagedRuntimeServerID,
		"paperwork_move_server_id":       req.PaperworkMoveServerID,
		"monitoring_server_id":           req.MonitoringServerID,
		"monitoring_node_ref":            req.MonitoringNodeRef,
		operationField:                   req.Operation,
		"target_release":                 req.TargetRelease,
		"dry_run":                        req.DryRun,
		"offline":                        req.Offline,
		"owner_approved":                 req.OwnerApproved,
		"after_update_read":              req.AfterUpdateRead,
		"working_directory":              req.WorkingDirectory,
		specPathField:                    req.SpecPath,
		stackKitRecordKey:                req.StackKit,
		"stackkit_id":                    req.StackKit,
		"stack_name":                     req.StackName,
		"domain":                         req.Domain,
		"expected_spec_hash":             req.ExpectedSpecHash,
		"candidate_spec_json":            string(req.CandidateSpecJSON),
		"service_key":                    req.ServiceKey,
		"log_tail":                       req.LogTail,
		"log_cursor":                     req.LogCursor,
		"pilot_seed_id":                  req.PilotSeedID,
		"service_id":                     req.ServiceID,
		"durable_job_id":                 req.DurableJobID,
		"service_action_digest":          req.ServiceActionDigest,
		workloadRefField:                 req.WorkloadRef,
		"snapshot_anchor_id":             req.SnapshotAnchorID,
		restoreResultIDField:             req.RestoreResultID,
		"activation_operation_id":        req.ActivationOperationID,
		"restore_plan_hash":              req.RestorePlanHash,
		"restore_idempotency_key_sha256": req.RestoreIdempotencyKeySHA256,
		"rollback_target_ref":            req.RollbackTargetRef,
		"ai_provider_base_url":           req.AIProviderBaseURL,
		"wallet_item_id":                 req.WalletItemID,
		"wallet_item_rotate":             req.WalletItemRotate,
		"ai_provider_disable":            req.AIProviderDisable,
		"origin_hosts":                   append([]string(nil), req.OriginHosts...),
		"use_case":                       req.UseCase,
		"application_version":            req.ApplicationVersion,
		"application_digest":             req.ApplicationDigest,
		"accept_untested":                req.AcceptUntested,
		// SSH trust carries public material; Paperwork move carries only the
		// Wallet's ciphertext, never the opened grant.
		"recipient_challenge": sshTrustPayload(req, req.RecipientChallenge),
		"sealed_delivery":     sshTrustPayload(req, string(req.SealedDelivery)),
		"delivery_tenant_ref": sshTrustPayload(req, req.DeliveryTenantRef),
	}
	addOptionalLifecyclePayload(payload, req)
	return payload
}

// addOptionalLifecyclePayload adds the fields only some requests carry, so
// every other payload stays as it was before they existed.
func addOptionalLifecyclePayload(payload map[string]interface{}, req StackKitLifecycleRequest) {
	if req.ServiceActionAttempt > 0 {
		payload["service_action_attempt"] = req.ServiceActionAttempt
	}
	if req.OwnApplication != nil {
		// Only an own-application step carries it, so every other payload
		// is exactly as before.
		payload["own_application"] = req.OwnApplication
	}
	addApplicationUpdatePayload(payload, req)
	if req.DecisionPrincipal != "" {
		// Only a request on the decision receipt path carries it, so a
		// payload with the flag off is exactly as before.
		payload["decision_principal"] = req.DecisionPrincipal
	}
	if req.WikiInstallAdmission != "" {
		payload[ManagedWikiInstallAdmissionKey] = req.WikiInstallAdmission
	}
	if req.RollbackFromSpecSHA256 != "" {
		payload[rollbackFromSpecField] = req.RollbackFromSpecSHA256
	}
	if req.ScheduledRestoreCheck {
		// Only a restore test of Homelab's own schedule carries it, so every
		// other payload is exactly as before.
		payload[ScheduledRestoreCheckKey] = true
		if req.RestoreCheckRequestedBy != "" {
			payload[restoreCheckRequestedByField] = req.RestoreCheckRequestedBy
		}
	}
	if req.UndoneChangeID != "" {
		// Only a rollback that undoes the server's last change carries them.
		payload[undoneChangeIDField], payload[changeUndoRequestedByField] = req.UndoneChangeID, req.ChangeUndoRequestedBy
	}
	if isServerRestore(req) {
		// Only restoring a server, or undoing that, carries them.
		payload[restoreBackupTakenAtField], payload[undoneRestoreIDField] = req.RestoreBackupTakenAt, req.UndoneRestoreID
		payload[serverRestoreRequestedByField] = req.ServerRestoreRequestedBy
	}
	if req.Operation == StackKitLifecycleRestoreDrill && req.ModernHomeAgentID != "" {
		// Only the restore test of a Modern Homelab's Cloud server needs Home.
		payload[modernHomeAgentIDField] = req.ModernHomeAgentID
	}
	if req.RestoreOperationID != "" {
		// Only the job that closes an earlier restore carries it.
		payload[restoreOperationIDField] = req.RestoreOperationID
	}
	if req.HomeReach != "" {
		// Only a change of where the home's applications open carries it.
		payload["home_reach"], payload["home_reach_give_up"] = req.HomeReach, req.HomeReachGiveUp
		payload["home_reach_id"], payload["home_reach_before"] = req.HomeReachID, req.HomeReachBefore
	}
	if len(req.BackupSurvivalReceipt) > 0 {
		payload["backup_survival_receipt"] = string(req.BackupSurvivalReceipt)
	}
}

func addApplicationUpdatePayload(payload map[string]interface{}, req StackKitLifecycleRequest) {
	if req.ApplicationComponentRef != "" {
		// Only a database move carries it, so every other payload is exactly
		// as before.
		payload["application_component_ref"] = req.ApplicationComponentRef
	}
	if req.ApplicationTestFault != "" {
		// Only a fixture update carries it, so every other payload is exactly
		// as before.
		payload["application_test_fault"] = req.ApplicationTestFault
	}
	if req.ApplicationReleaseStep != "" {
		payload["application_release_step"], payload["application_operation_id"] = req.ApplicationReleaseStep, req.ApplicationOperationID
	}
	if req.AutomaticPolicyAuthorized {
		// Only an automatic update carries it, so every other payload is
		// exactly as before.
		payload["automatic_policy_authorized"] = true
		payload["automatic_policy_claim_id"] = req.AutomaticPolicyClaimID
		payload["expected_old_platform_manifest_digest"] = req.ExpectedOldPlatformManifestDigest
		payload["automatic_execute_before"] = req.AutomaticExecuteBefore
	}
}

func sshTrustPayload(req StackKitLifecycleRequest, value string) string {
	if !IsSSHTrustOperation(req.Operation) && req.Operation != StackKitLifecyclePaperworkMove {
		return ""
	}
	return value
}

// stackKitLifecycleRequestFromJob reads back the request a job was reserved
// with (StackKitLifecyclePayload) and admits it again.
func stackKitLifecycleRequestFromJob(job *Job) (StackKitLifecycleRequest, error) {
	if job == nil {
		return StackKitLifecycleRequest{}, fmt.Errorf("StackKits lifecycle job is required")
	}
	req := lifecycleRequestFromPayload(job.TargetID, job.Payload)
	if err := readLifecycleBindings(&req, job.Payload); err != nil {
		return req, err
	}
	normalized, err := NormalizeStackKitLifecycleRequest(req)
	if err != nil {
		return req, err
	}
	if normalized.RILOperation != nil && normalized.DurableJobID != job.ID {
		return req, fmt.Errorf("RIL lifecycle intent belongs to a different durable job")
	}
	if normalized.WizardExtend != nil && normalized.DurableJobID != job.ID {
		return req, fmt.Errorf("wizard extension belongs to a different durable job")
	}
	return normalized, nil
}

func lifecycleRequestFromPayload(stackID string, payload map[string]interface{}) StackKitLifecycleRequest {
	return StackKitLifecycleRequest{
		StackID:                           stackID,
		StackKitInstanceID:                stringFromInterface(payload[stackKitInstanceIDField]),
		TenantID:                          stringFromInterface(payload[tenantIDField]),
		OwnerID:                           stringFromInterface(payload[ownerIDField]),
		AgentID:                           stringFromInterface(payload[agentIDField]),
		NodeID:                            stringFromInterface(payload[nodeIDField]),
		NodeRef:                           stringFromInterface(payload[nodeRefField]),
		ManagedRuntimeLeaseID:             stringFromInterface(payload["managed_runtime_lease_id"]),
		ManagedRuntimeServerID:            stringFromInterface(payload["managed_runtime_server_id"]),
		Operation:                         stringFromInterface(payload[operationField]),
		TargetRelease:                     stringFromInterface(payload["target_release"]),
		DryRun:                            boolFromInterface(payload["dry_run"]),
		Offline:                           boolFromInterface(payload["offline"]),
		OwnerApproved:                     boolFromInterface(payload["owner_approved"]),
		AfterUpdateRead:                   boolFromInterface(payload["after_update_read"]),
		WorkingDirectory:                  stringFromInterface(payload["working_directory"]),
		SpecPath:                          stringFromInterface(payload[specPathField]),
		StackName:                         stringFromInterface(payload["stack_name"]),
		Domain:                            stringFromInterface(payload["domain"]),
		ExpectedSpecHash:                  stringFromInterface(payload["expected_spec_hash"]),
		CandidateSpecJSON:                 []byte(stringFromInterface(payload["candidate_spec_json"])),
		WikiInstallAdmission:              stringFromInterface(payload[ManagedWikiInstallAdmissionKey]),
		ServiceKey:                        stringFromInterface(payload["service_key"]),
		LogTail:                           int32FromInterface(payload["log_tail"]),
		LogCursor:                         stringFromInterface(payload["log_cursor"]),
		PilotSeedID:                       stringFromInterface(payload["pilot_seed_id"]),
		ServiceID:                         stringFromInterface(payload["service_id"]),
		DurableJobID:                      stringFromInterface(payload["durable_job_id"]),
		ServiceActionDigest:               stringFromInterface(payload["service_action_digest"]),
		ServiceActionAttempt:              int32FromInterface(payload["service_action_attempt"]),
		WorkloadRef:                       stringFromInterface(payload[workloadRefField]),
		SnapshotAnchorID:                  stringFromInterface(payload["snapshot_anchor_id"]),
		ScheduledRestoreCheck:             boolFromInterface(payload[ScheduledRestoreCheckKey]),
		RestoreCheckRequestedBy:           stringFromInterface(payload[restoreCheckRequestedByField]),
		UndoneChangeID:                    stringFromInterface(payload[undoneChangeIDField]),
		ChangeUndoRequestedBy:             stringFromInterface(payload[changeUndoRequestedByField]),
		RestoreBackupTakenAt:              stringFromInterface(payload[restoreBackupTakenAtField]),
		UndoneRestoreID:                   stringFromInterface(payload[undoneRestoreIDField]),
		ServerRestoreRequestedBy:          stringFromInterface(payload[serverRestoreRequestedByField]),
		ModernHomeAgentID:                 stringFromInterface(payload[modernHomeAgentIDField]),
		RestoreOperationID:                stringFromInterface(payload[restoreOperationIDField]),
		HomeReach:                         stringFromInterface(payload["home_reach"]),
		HomeReachGiveUp:                   boolFromInterface(payload["home_reach_give_up"]),
		HomeReachID:                       stringFromInterface(payload["home_reach_id"]),
		HomeReachBefore:                   stringFromInterface(payload["home_reach_before"]),
		BackupSurvivalReceipt:             []byte(stringFromInterface(payload["backup_survival_receipt"])),
		RestoreResultID:                   stringFromInterface(payload[restoreResultIDField]),
		ActivationOperationID:             stringFromInterface(payload["activation_operation_id"]),
		RestorePlanHash:                   stringFromInterface(payload["restore_plan_hash"]),
		RestoreIdempotencyKeySHA256:       stringFromInterface(payload["restore_idempotency_key_sha256"]),
		RollbackTargetRef:                 stringFromInterface(payload["rollback_target_ref"]),
		RollbackFromSpecSHA256:            stringFromInterface(payload[rollbackFromSpecField]),
		AIProviderBaseURL:                 stringFromInterface(payload["ai_provider_base_url"]),
		WalletItemID:                      stringFromInterface(payload["wallet_item_id"]),
		WalletItemRotate:                  boolFromInterface(payload["wallet_item_rotate"]),
		AIProviderDisable:                 boolFromInterface(payload["ai_provider_disable"]),
		DecisionPrincipal:                 stringFromInterface(payload["decision_principal"]),
		OriginHosts:                       stringListFromInterface(payload["origin_hosts"]),
		RecipientChallenge:                stringFromInterface(payload["recipient_challenge"]),
		SealedDelivery:                    []byte(stringFromInterface(payload["sealed_delivery"])),
		DeliveryTenantRef:                 stringFromInterface(payload["delivery_tenant_ref"]),
		PaperworkMoveServerID:             stringFromInterface(payload["paperwork_move_server_id"]),
		MonitoringServerID:                stringFromInterface(payload["monitoring_server_id"]),
		MonitoringNodeRef:                 stringFromInterface(payload["monitoring_node_ref"]),
		UseCase:                           stringFromInterface(payload["use_case"]),
		ApplicationVersion:                stringFromInterface(payload["application_version"]),
		ApplicationDigest:                 stringFromInterface(payload["application_digest"]),
		AcceptUntested:                    boolFromInterface(payload["accept_untested"]),
		ApplicationComponentRef:           stringFromInterface(payload["application_component_ref"]),
		ApplicationTestFault:              stringFromInterface(payload["application_test_fault"]),
		ApplicationReleaseStep:            stringFromInterface(payload["application_release_step"]),
		ApplicationOperationID:            stringFromInterface(payload["application_operation_id"]),
		AutomaticPolicyAuthorized:         boolFromInterface(payload["automatic_policy_authorized"]),
		AutomaticPolicyClaimID:            stringFromInterface(payload["automatic_policy_claim_id"]),
		AutomaticExecuteBefore:            stringFromInterface(payload["automatic_execute_before"]),
		ExpectedOldPlatformManifestDigest: stringFromInterface(payload["expected_old_platform_manifest_digest"]),
		StackKit: firstNonEmpty(
			stringFromInterface(payload[stackKitRecordKey]),
			stringFromInterface(payload["stackkit_catalog_ref"]),
			stringFromInterface(payload["catalog_ref"]),
		),
	}
}

// readLifecycleBindings reads the structured parts of the payload. A job read
// from the store holds them as plain maps, a job just enqueued as typed values.
func readLifecycleBindings(req *StackKitLifecycleRequest, payload map[string]interface{}) error {
	for _, binding := range []struct {
		field string
		into  any
		// reportsEncoding returns the error of a value that has no JSON form.
		// Without it that value leaves no data, which the decode refuses.
		reportsEncoding bool
	}{
		{field: "connector_binding", into: &req.Connector},
		{field: "application_binding", into: &req.Application},
		{field: "own_application", into: &req.OwnApplication},
		{field: "wizard_extend_binding", into: &req.WizardExtend, reportsEncoding: true},
		{field: "ril_operation_binding", into: &req.RILOperation, reportsEncoding: true},
	} {
		raw := payload[binding.field]
		if raw == nil {
			continue
		}
		data, err := json.Marshal(raw)
		if err != nil && binding.reportsEncoding {
			return err
		}
		if err := json.Unmarshal(data, binding.into); err != nil {
			return err
		}
	}
	return nil
}
