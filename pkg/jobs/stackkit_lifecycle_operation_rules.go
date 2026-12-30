package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/originca"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type lifecycleOperationRule = func(*StackKitLifecycleRequest) error

// lifecycleOperationRules names every operation outside the input families
// with the rule its own inputs follow. An operation without an entry does not
// exist.
var lifecycleOperationRules = map[string]lifecycleOperationRule{
	StackKitLifecycleInit:                 validateInitRequest,
	StackKitLifecycleGenerate:             noOperationInputs,
	StackKitLifecyclePlan:                 noOperationInputs,
	StackKitLifecycleApply:                noOperationInputs,
	StackKitLifecycleVerify:               noOperationInputs,
	StackKitLifecycleDriftDetect:          noOperationInputs,
	StackKitLifecycleAddressBind:          validateAddressBindRequest,
	StackKitLifecycleUpgrade:              validateUpgradeRequest,
	StackKitLifecycleRemove:               validateRemoveRequest,
	StackKitLifecycleHomeTakeover:         validateHomeTakeoverRequest,
	StackKitLifecycleHomeReach:            validateHomeReachRequest,
	StackKitLifecycleMonitoringReconcile:  validateMonitoringReconcileRequest,
	StackKitLifecyclePaperworkMove:        validatePaperworkMoveRequest,
	StackKitLifecyclePublicTLSRepair:      validatePublicTLSRepairRequest,
	StackKitLifecycleNetworkStatus:        noOperationInputs,
	StackKitLifecycleNetworkRebind:        requireOwnerApproval,
	StackKitLifecycleAdvancedTrustImport:  requireOwnerApproval,
	StackKitLifecycleFederationHandoff:    validateFederationHandoffRequest,
	StackKitLifecycleAdvancedChangeSet:    validateAdvancedChangeRequest,
	StackKitLifecycleDriftReconcile:       validateAdvancedChangeRequest,
	StackKitLifecycleRollback:             validateRollbackRequest,
	StackKitLifecycleRestoreDrill:         validateRestoreDrillRequest,
	StackKitLifecycleServiceStart:         validateServiceMutationRequest,
	StackKitLifecycleServiceStop:          validateServiceMutationRequest,
	StackKitLifecycleServiceRestart:       validateServiceMutationRequest,
	StackKitLifecycleServiceLogs:          validateServiceLogsRequest,
	StackKitLifecycleServicePilotLogSeed:  validatePilotLogSeedRequest,
	StackKitLifecycleServicePilotLogClear: validateServiceMutationRequest,

	StackKitLifecycleBackupStatus:          noOperationInputs,
	StackKitLifecycleBackupRun:             requireOwnerApproval,
	StackKitLifecycleBackupConfigure:       requireOwnerApproval,
	StackKitLifecycleBackupRestore:         validateBackupRestoreRequest,
	StackKitLifecycleBackupRestoreAbandon:  validateRestoreAbandonRequest,
	StackKitLifecycleBackupRestoreActivate: validateRestoreActivationRequest,
	StackKitLifecycleBackupRestoreRecover:  validateRestoreActivationRequest,
	StackKitLifecycleBackupTargetRecipient: requireOwnerApproval,
	StackKitLifecycleBackupTargetImport:    requireOwnerApproval,
	StackKitLifecycleBackupTargetRebind:    requireOwnerApproval,

	StackKitLifecycleAIProvider:        validateAIProviderRequest,
	stackKitStepAIProviderSetup:        validateAIProviderRequest,
	StackKitLifecycleSSHTrustRecipient: validateSSHTrustRequest,
	StackKitLifecycleSSHTrustApply:     validateSSHTrustRequest,
	stackKitStepHostDeliveryRecipient:  requireOwnerApproval,
	stackKitStepWalletItemImport:       requireOwnerApproval,
	stackKitStepHostSSHApply:           requireOwnerApproval,
	stackKitStepHomeRestoreRecipient:   requireOwnerApproval,
	stackKitStepHomeRestore:            requireOwnerApproval,

	StackKitLifecycleApplicationSetup:        validateApplicationSetupRequest,
	StackKitLifecycleApplicationSetupPreview: validateApplicationSetupRequest,
}

func noOperationInputs(*StackKitLifecycleRequest) error { return nil }

func requireOwnerApproval(req *StackKitLifecycleRequest) error {
	if !req.OwnerApproved {
		return fmt.Errorf("%s requires explicit Owner approval", req.Operation)
	}
	return nil
}

func validateInitRequest(req *StackKitLifecycleRequest) error {
	if req.StackKit == "" || req.StackName == "" {
		return fmt.Errorf("init requires StackKit and stack name")
	}
	return stackkitcommand.ValidateInitCandidate(req.CandidateSpecJSON, req.StackKit, req.StackName)
}

func validateAddressBindRequest(req *StackKitLifecycleRequest) error {
	if req.AddressPrefix == "" || req.BoundSpecPath == "" {
		return fmt.Errorf("address bind requires prefix and bound StackSpec path")
	}
	return nil
}

func validateUpgradeRequest(req *StackKitLifecycleRequest) error {
	if req.DryRun {
		return nil
	}
	return requireOwnerApproval(req)
}

func validateRemoveRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	if req.WorkloadRef == "" || req.WorkloadRef != strings.ToLower(req.WorkloadRef) {
		return fmt.Errorf("remove requires one canonical workload ref")
	}
	return nil
}

func validateHomeTakeoverRequest(req *StackKitLifecycleRequest) error {
	confirmed := req.OwnerApproved && req.StackKitInstanceID != ""
	otherInput := req.DryRun || req.Offline || len(req.CandidateSpecJSON) != 0
	if !confirmed || otherInput {
		return fmt.Errorf("home_takeover requires the owner's confirmation of one identified home and no other input")
	}
	return nil
}

func validateMonitoringReconcileRequest(req *StackKitLifecycleRequest) error {
	addressed := strings.TrimSpace(req.MonitoringServerID) != "" && strings.TrimSpace(req.MonitoringNodeRef) != ""
	otherInput := req.OwnerApproved || req.DryRun || req.ServiceKey != ""
	if !addressed || otherInput {
		return fmt.Errorf("monitoring_reconcile takes only its server and node and no approval")
	}
	return nil
}

func validatePaperworkMoveRequest(req *StackKitLifecycleRequest) error {
	if !req.OwnerApproved || !carriesSealedWalletItem(*req) || carriesInputBesidesSealedItem(*req) {
		return errors.New("paperwork_move requires one owner-admitted sealed move item")
	}
	return nil
}

// carriesSealedWalletItem reports one Wallet item sealed to the request's own
// tenant.
func carriesSealedWalletItem(req StackKitLifecycleRequest) bool {
	sealed := len(req.SealedDelivery) != 0 && len(req.SealedDelivery) <= stackkitcommand.MaxSealedDeliveryBytes && json.Valid(req.SealedDelivery)
	return sealed && stackkitcommand.ValidWalletItemRef(req.WalletItemID) && req.DeliveryTenantRef == stackkitcommand.DeliveryTenantRef(req.TenantID)
}

func carriesInputBesidesSealedItem(req StackKitLifecycleRequest) bool {
	return req.RecipientChallenge != "" || req.DryRun || req.Offline || len(req.CandidateSpecJSON) != 0 ||
		req.WalletItemRotate || carriesAIProviderSetting(req)
}

func validatePublicTLSRepairRequest(req *StackKitLifecycleRequest) error {
	hosts, err := originca.NormalizeHosts(req.OriginHosts)
	if err != nil || len(hosts) == 0 {
		return fmt.Errorf("public_tls_repair requires the degraded rollout's certificate hostnames")
	}
	req.OriginHosts = hosts
	return nil
}

func validateFederationHandoffRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	if _, ok := stackkitcommand.LookupHandoffStep(req.HandoffStep); !ok {
		return fmt.Errorf("federation_handoff step %q is not recognized", req.HandoffStep)
	}
	return nil
}

func validateAdvancedChangeRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	size := len(req.CandidateSpecJSON)
	if req.Operation == StackKitLifecycleAdvancedChangeSet && size == 0 {
		return fmt.Errorf("advanced_change_set requires the candidate StackSpec")
	}
	if size > stackkitcommand.MaxInitCandidateBytes || (size > 0 && !json.Valid(req.CandidateSpecJSON)) {
		return fmt.Errorf("%s candidate must be one JSON StackSpec within %d bytes", req.Operation, stackkitcommand.MaxInitCandidateBytes)
	}
	return nil
}

func validateRollbackRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	if !stackKitSnapshotAnchorPattern.MatchString(req.RollbackTargetRef) {
		return fmt.Errorf("rollback requires a sha256 rollback_target_ref (snapshot or change-set id)")
	}
	return nil
}

func validateRestoreDrillRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	if req.SnapshotAnchorID != "" && !stackKitSnapshotAnchorPattern.MatchString(req.SnapshotAnchorID) {
		return fmt.Errorf("restore_drill snapshot_anchor_id must be a sha256 anchor")
	}
	return nil
}

func requireServiceKey(req *StackKitLifecycleRequest) error {
	if req.ServiceKey == "" {
		return fmt.Errorf("%s requires service key", req.Operation)
	}
	return nil
}

func validateServiceMutationRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	return requireServiceKey(req)
}

func validatePilotLogSeedRequest(req *StackKitLifecycleRequest) error {
	if err := validateServiceMutationRequest(req); err != nil {
		return err
	}
	if !stackkitcommand.ValidPilotSeedID(req.PilotSeedID) {
		return fmt.Errorf("service_pilot_log_seed requires a valid pilot_seed_id")
	}
	return nil
}

func validateServiceLogsRequest(req *StackKitLifecycleRequest) error {
	if err := requireServiceKey(req); err != nil {
		return err
	}
	if req.LogTail == 0 {
		req.LogTail = 100
	}
	if req.LogTail < 1 || req.LogTail > 200 {
		return fmt.Errorf("service_logs tail must be between 1 and 200")
	}
	if !stackkitcommand.ValidServiceLogCursor(req.LogCursor) {
		return fmt.Errorf("service_logs requires a cursor from a previous log page")
	}
	return nil
}

func validateBackupRestoreRequest(req *StackKitLifecycleRequest) error {
	if err := requireOwnerApproval(req); err != nil {
		return err
	}
	if !stackKitSnapshotAnchorPattern.MatchString(req.SnapshotAnchorID) {
		return fmt.Errorf("backup_restore requires a sha256 snapshot_anchor_id")
	}
	return nil
}

func validateRestoreActivationRequest(req *StackKitLifecycleRequest) error {
	if !admitsRestoreActivation(*req) {
		return fmt.Errorf("customer restore activation lifecycle is restricted to %s and the cloud server of a Modern Homelab", DefaultBasementKitRef)
	}
	if !req.OwnerApproved || !namesStagedRestoreOnly(*req) {
		return fmt.Errorf("restore activation requires approval and an exact staged result")
	}
	if req.Operation == StackKitLifecycleBackupRestoreRecover {
		return validateRestoreRecoveryIdentity(*req)
	}
	if req.ActivationOperationID != "" || req.RestorePlanHash != "" {
		return fmt.Errorf("activation identity and plan are derived from the durable job and current node")
	}
	return nil
}

// namesStagedRestoreOnly reports a request for the real activation of one exact
// staged result. Restoring a server names its backup instead and stages it
// itself.
func namesStagedRestoreOnly(req StackKitLifecycleRequest) bool {
	staged := stackKitSnapshotAnchorPattern.MatchString(req.RestoreResultID) || req.RestoreResultID == "" && isServerRestore(req)
	return staged && req.SnapshotAnchorID == "" && !req.DryRun && !req.Offline
}

// admitsRestoreActivation: Basement admits activation on its one node; a
// Modern Homelab admits it on its Cloud server only (the node the admitted
// agent owns). Every other kit, and Modern's home-main, stays refused here. A
// request names no node before its agent is resolved; the orchestrator refuses
// any Modern node but the Cloud server then.
func admitsRestoreActivation(req StackKitLifecycleRequest) bool {
	if strings.TrimSpace(req.StackKit) == "" {
		return true
	}
	switch NormalizeStackKitRef(req.StackKit) {
	case DefaultBasementKitRef:
		return true
	case ModernHomelabStackKit:
		node := strings.TrimSpace(req.NodeRef)
		return node == "" || node == modernCloudNodeRef
	default:
		return false
	}
}

func validateRestoreRecoveryIdentity(req StackKitLifecycleRequest) error {
	if !stackkitcommand.ValidRestoreActivationID(req.ActivationOperationID) || !stackKitSnapshotAnchorPattern.MatchString(req.RestorePlanHash) {
		return fmt.Errorf("recovery requires original activation_operation_id and restore_plan_hash")
	}
	return nil
}
