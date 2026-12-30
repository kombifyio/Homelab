package jobs

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/grpcserver"
)

const RestoreActivationCheckpointResultKey = controlplane.RestoreActivationAdmissionResultKey

const restoreActivationCheckpointKey = RestoreActivationCheckpointResultKey

func PrepareRestoreActivationIdempotency(req StackKitLifecycleRequest, key string) (StackKitLifecycleRequest, error) {
	key = strings.TrimSpace(key)
	if key == "" || len(key) > 128 {
		return req, fmt.Errorf("a bounded Idempotency-Key is required for restore activation")
	}
	req = normalizeStackKitLifecycleFields(req)
	keyDigest := sha256.Sum256([]byte(key))
	req.RestoreIdempotencyKeySHA256 = fmt.Sprintf("%x", keyDigest)
	req.DurableJobID = RestoreActivationJobIDForKeyHash(req.TenantID, req.OwnerID, req.RestoreIdempotencyKeySHA256)
	intent := struct {
		Tenant, Owner, Stack, Agent, Operation, Kit, Target, Snapshot, Result, Activation, Plan, Rollback string
		Approved, DryRun, Offline                                                                         bool
		Candidate                                                                                         json.RawMessage
		// Left out when empty, so the digest of every other activation stays.
		BackupTakenAt string `json:",omitempty"`
		UndoneRestore string `json:",omitempty"`
	}{req.TenantID, req.OwnerID, req.StackID, req.AgentID, req.Operation, NormalizeStackKitRef(req.StackKit), req.TargetRelease, req.SnapshotAnchorID, req.RestoreResultID, req.ActivationOperationID, req.RestorePlanHash, req.RollbackTargetRef, req.OwnerApproved, req.DryRun, req.Offline, json.RawMessage(req.CandidateSpecJSON), req.RestoreBackupTakenAt, req.UndoneRestoreID}
	encoded, err := json.Marshal(intent)
	if err != nil {
		return req, err
	}
	digest := sha256.Sum256(encoded)
	req.ServiceActionDigest = fmt.Sprintf("%x", digest)
	return req, nil
}

func RestoreActivationJobIDForKeyHash(tenant, owner, keyHash string) string {
	identity := sha256.Sum256([]byte(strings.Join([]string{"stackkit.restore.activate/v1", strings.TrimSpace(tenant), strings.TrimSpace(owner), keyHash}, "\x00")))
	return fmt.Sprintf("job-stackkit-restore-%x", identity)
}

func RestoreActivationRequestReceipt(req StackKitLifecycleRequest) map[string]interface{} {
	if req.Operation != StackKitLifecycleBackupRestoreActivate || req.RestoreIdempotencyKeySHA256 == "" {
		return nil
	}
	resultID := req.RestoreResultID
	if isServerRestore(req) {
		// Its job stages the copy itself. What it accepted does not change then.
		resultID = ""
	}
	return map[string]interface{}{schemaVersionField: "homelab.restore-activation-request/v1", tenantIDField: req.TenantID, ownerIDField: req.OwnerID, kitDeploymentIDField: req.StackID, agentIDField: req.AgentID, stackKitInstanceIDField: req.StackKitInstanceID, nodeIDField: req.NodeID, nodeRefField: req.NodeRef, specPathField: req.SpecPath, restoreResultIDField: resultID, "owner_approved": req.OwnerApproved, "key_sha256": req.RestoreIdempotencyKeySHA256, requestDigestField: req.ServiceActionDigest}
}

func MatchesRestoreActivationRequestReceipt(result map[string]interface{}, req StackKitLifecycleRequest) bool {
	receipt, ok := result[controlplane.RestoreActivationRequestResultKey].(map[string]interface{})
	if !ok {
		return false
	}
	want := RestoreActivationRequestReceipt(req)
	if want == nil {
		return false
	}
	for key, value := range want {
		if key == stackKitInstanceIDField || key == nodeIDField || key == nodeRefField || key == specPathField {
			continue
		}
		if stringFromInterface(receipt[key]) != stringFromInterface(value) {
			return false
		}
	}
	return true
}

func restoreActivationCheckpoint(req StackKitLifecycleRequest, release stackkitrelease.Release, planHash string) map[string]interface{} {
	pin := grpcserver.StackKitReleasePinFor(release)
	return map[string]interface{}{
		tenantIDField: req.TenantID, ownerIDField: req.OwnerID, stackIDField: req.StackID,
		stackKitInstanceIDField: req.StackKitInstanceID, agentIDField: req.AgentID,
		nodeIDField: req.NodeID, nodeRefField: req.NodeRef, "working_directory": req.WorkingDirectory, specPathField: req.SpecPath,
		restoreResultIDField: req.RestoreResultID, "activation_operation_id": req.ActivationOperationID, resultPlanHashField: planHash,
		"release_version": pin.Version, "release_archive_sha256": pin.ArchiveSha256,
		releaseIndexSHA256Field: pin.ReleaseIndexSha256, "platform_os": pin.PlatformOs, "platform_arch": pin.PlatformArch,
	}
}

func matchesRestoreActivationCheckpoint(retained map[string]interface{}, req StackKitLifecycleRequest, release stackkitrelease.Release, planHash string) bool {
	if retained == nil {
		return false
	}
	for key, expected := range restoreActivationCheckpoint(req, release, planHash) {
		if stringFromInterface(retained[key]) != stringFromInterface(expected) {
			return false
		}
	}
	return true
}

func matchesRestoreActivationCheckpointIdentity(retained map[string]interface{}, req StackKitLifecycleRequest, release stackkitrelease.Release, planHash string) bool {
	if retained == nil {
		return false
	}
	for key, expected := range restoreActivationCheckpoint(req, release, planHash) {
		switch key {
		case "release_version", "release_archive_sha256", releaseIndexSHA256Field, "platform_os", "platform_arch":
			continue
		}
		if stringFromInterface(retained[key]) != stringFromInterface(expected) {
			return false
		}
	}
	return true
}

const restoreModeUnresolved = "recovery-required"

// openRestoreActivation is the result of an activation without evidence of the
// server's own: mode says whether its end is unknown or it never began.
func openRestoreActivation(mode string, req StackKitLifecycleRequest, planHash string, checkpoint map[string]interface{}) map[string]interface{} {
	result := map[string]interface{}{
		schemaVersionField: lifecycleResultSchema, kitDeploymentIDField: req.StackID,
		stackKitInstanceIDField: req.StackKitInstanceID, agentIDField: req.AgentID,
		operationField: req.Operation, successField: false,
		"backup": map[string]interface{}{resultModeField: mode, restoreResultIDField: req.RestoreResultID, "activation_operation_id": req.ActivationOperationID, resultPlanHashField: planHash},
	}
	if checkpoint != nil {
		result[restoreActivationCheckpointKey] = checkpoint
	}
	if receipt := RestoreActivationRequestReceipt(req); receipt != nil {
		result[controlplane.RestoreActivationRequestResultKey] = receipt
	}
	return result
}
