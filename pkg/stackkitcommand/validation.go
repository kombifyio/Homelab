// Package stackkitcommand owns the transport-neutral validation contract for
// typed StackKits commands and results. Every agent transport must use this
// exact validator before dispatching a command or accepting its evidence.
package stackkitcommand

import (
	"fmt"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"regexp"
	"strings"
	"time"
)

// MaxCommandTimeout is the longest command timeout any transport, the Guard
// executor and older Guards admit; a database move has its own bound
// (DatabaseMoveCommandTimeout), and so has an Advanced change
// (AdvancedChangeCommandTimeout).
const MaxCommandTimeout = 2 * time.Hour

const (
	CommandResultVersion              = "stackkit.command-result/v1"
	RolloutEventVersion               = "stackkit.rollout-event/v1"
	ExpectedPlanHashCapability        = "stackkit.apply.expected-plan-hash.v1"
	RILPrimitiveHashCapability        = "stackkit.ril-primitive-hash.v2"
	VerifyExpectedPlanHashCapability  = "stackkit.verify.expected-plan-hash.v1"
	RILExecutionProofCapability       = "stackkit.ril-execution-proof.v2"
	RILRestartReceiptCapability       = "stackkit.ril-restart-receipt.v1"
	WorkspaceInstanceCapability       = "stackkit.workspace-instance-binding.v1"
	RestoreActivationCapability       = "stackkit.restore-activation.v1"
	OriginalRecoveryReleaseCapability = "stackkit.restore-original-release.v1"
	// Pending publication/adoption of the producer carrying exact historical
	// delegation. The currently published v0.52.5 lacks this contract.
	MinOriginalRecoveryRelease = "v0.52.6"
	// Pending supporting producer publication and adoption. Older artifacts
	// lack the pre-effect expected-plan flag; this floor alone grants no
	// availability without the exact signed release and Guard capability.
	MinRestoreActivationRelease = "v0.52.5"
	// MinCloudRestoreActivationRelease pins the StackKits release that carries
	// standalone cloud-kit restore activation (internal/restoreactivation/authority.go).
	// Live execution on IONOS Memory Cube S still requires the authorized provider test window.
	MinCloudRestoreActivationRelease     = "v0.61.11"
	SourceGenerationInspectionCapability = "stackkit.source-generation-inspection.v1"
	// Publication and signed runtime adoption must establish this supporting
	// release before the preparation transport can be used.
	MinSourceGenerationInspectionRelease       = "v0.51.3"
	SourceGenerationCachePreparationCapability = "stackkit.source-generation-cache-preparation.v1"
	// The supporting source must be published and adopted with a compatible
	// Guard before this preparation operation is admitted. Older pins retain
	// their existing strict preparation; a denial never selects another mode.
	MinSourceGenerationCachePreparationRelease = "v0.51.5"
	// AdvancedTrustImportCapability marks an agent that can run
	// ADVANCED_TRUST_IMPORT with the bundle from advanced_trust_bundle.
	AdvancedTrustImportCapability = "stackkit.advanced-trust-import.v1"
	// HostMaintenanceCapability marks an agent that can run the host
	// maintenance operations: it executes the pinned StackKits CLI as root
	// without NoNewPrivileges, and that release ships `stackkit host`.
	HostMaintenanceCapability = "stackkit.host-maintenance.v1"
	// HostSecurityCapability marks an agent whose privileged executor runs a
	// pinned StackKits release that ships `stackkit host security` and that can
	// therefore verify the host baseline and run HOST_SECURITY_REPAIR.
	HostSecurityCapability = "stackkit.host-security.v1"
	// MinHostUpdateRelease is the first release whose Plan observes active
	// update units before package work, so it can safely poll an Apply.
	MinHostUpdateRelease = "v0.48.9"
	// MinUpgradeOwnerApprovalRelease is the first release whose
	// `stackkit upgrade` takes --owner-approve, which a kit's preview upgrade
	// policy requires for a fresh upgrade; it also opens the Cloud Kit preview
	// (kombify-StackKits-1w93). Pending publication: older pins neither accept
	// nor require the flag.
	MinUpgradeOwnerApprovalRelease = "v0.55.20"
	// MaxAdvancedTrustBundleBytes is the StackKits trust-bundle size limit.
	MaxAdvancedTrustBundleBytes = 64 << 10
	commandResultStatusSuccess  = "success"
	managedCloudSiteRef         = "cloud"
	maxResultBytes              = 16 << 20
	maxEventBytes               = 16 << 20
	maxEvents                   = 10_000
	MaxInitCandidateBytes       = 2 << 20
)

var (
	commandIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
	versionPattern       = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-(?:beta|edge)\.[0-9]+)?$`)
	sha256Pattern        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	specHashPattern      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	targetPattern        = regexp.MustCompile(`^(latest|v[0-9]+\.[0-9]+\.[0-9]+(?:-(?:beta|edge)\.[0-9]+)?|channel:(?:stable|beta|edge))$`)
	serviceKeyPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	pilotSeedIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
	addressPrefixPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	householdUserPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// commandCheck is one admission step of a typed StackKits command.
type commandCheck func(*agentpb.StackKitCommand) error

// commandFieldChecks admit the fields every operation shares, in the order
// their refusals are reported. checkCommandIdentity also normalizes
// command_id, so the order is part of the contract.
var commandFieldChecks = []commandCheck{
	checkExpiredReissueScope,
	checkPasskeyResetScope,
	checkCommandIdentity,
	checkHostOperationFields,
	checkDriveAndHostRepairFields,
	checkCommandTimeout,
	checkDecisionReceipt,
	checkRILExecutionProof,
	checkReleaseAuthority,
	checkRestoreIdentityFields,
	checkSourceGenerationInspection,
	checkHouseholdIdentityFields,
	checkHouseholdProjectionAndOwnerFields,
	checkHomeAndLinkFields,
	validateOwnerRecoveryFields,
	checkHomeGraphPayloadFields,
	validateAdvancedFields,
	validateBackupTargetDeliveryFields,
	validateWalletItemDeliveryFields,
	ValidateUseCaseConfigurationFields,
	ValidateUseCaseRemovalFields,
}

// commandApplicationChecks admit the application payloads once update
// inspection and release observation have been ruled out.
var commandApplicationChecks = []commandCheck{
	validateApplicationUpdateFields,
	validateWorkloadRelocationFields,
	ValidateApplicationTransferFields,
	validateOwnApplicationFields,
	validateApplicationFields,
	checkConnectorMetadataScope,
}

func ValidateCommand(command *agentpb.StackKitCommand) error {
	if command == nil {
		return fmt.Errorf("StackKit command is required")
	}
	if err := runCommandChecks(command, commandFieldChecks); err != nil {
		return err
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE {
		return validateUpdateInspectionCommand(command)
	}
	if command.UpdateInspection != nil {
		return fmt.Errorf("update inspection fields require their own operation")
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE {
		return validateReleaseObservationCommand(command)
	}
	if command.ReleaseObservation != nil {
		return fmt.Errorf("release observation fields require their own operation")
	}
	if err := runCommandChecks(command, commandApplicationChecks); err != nil {
		return err
	}
	return validateCommandOperation(command)
}

func runCommandChecks(command *agentpb.StackKitCommand, checks []commandCheck) error {
	for _, check := range checks {
		if err := check(command); err != nil {
			return err
		}
	}
	return nil
}

func checkExpiredReissueScope(command *agentpb.StackKitCommand) error {
	if command.HouseholdApproveExpiredReissue &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE &&
		(command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT || command.HouseholdProjectionAction != "add") {
		return fmt.Errorf("StackKit expired invitation approval requires a household invite or add projection")
	}
	return nil
}

func checkPasskeyResetScope(command *agentpb.StackKitCommand) error {
	if command.HouseholdPasskeyReset != "" &&
		(command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT || command.HouseholdProjectionAction != "add" ||
			!passkeyResetPattern.MatchString(command.HouseholdPasskeyReset)) {
		return fmt.Errorf("StackKit passkey reset requires a household add projection and a request id")
	}
	return nil
}

var passkeyResetPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

func checkCommandIdentity(command *agentpb.StackKitCommand) error {
	command.CommandId = strings.TrimSpace(command.CommandId)
	if !commandIDPattern.MatchString(command.CommandId) {
		return fmt.Errorf("StackKit command_id is invalid")
	}
	if strings.TrimSpace(command.WorkingDirectory) == "" && !IsHostOperation(command.Operation) && !IsGuardHostOperation(command.Operation) && !IsDriveOperation(command.Operation) && !IsHomeAddressOperation(command.Operation) {
		return fmt.Errorf("StackKit working_directory is required")
	}
	return nil
}

func checkHostOperationFields(command *agentpb.StackKitCommand) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY && strings.TrimSpace(command.HostPlanDigest) != "" {
		return fmt.Errorf("StackKit host_plan_digest is only valid for host update apply")
	}
	if !IsGuardHostOperation(command.Operation) && (command.HostTarget != "" || command.HostAction != "" || command.HostListLimit != 0 || command.HostJournalSinceMinutes != 0 || command.HostRuntimePrepare != nil) {
		return fmt.Errorf("StackKit host_target, host_action, host_list_limit, host_journal_since_minutes and host_runtime_prepare are only valid for Guard host operations")
	}
	return nil
}

func checkDriveAndHostRepairFields(command *agentpb.StackKitCommand) error {
	if !IsDriveOperation(command.Operation) && (command.DriveId != "" || command.DrivePurpose != "" || command.DriveErase) {
		return fmt.Errorf("StackKit drive_id, drive_purpose and drive_erase are only valid for drive operations")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR && len(command.HostSecurityControls) != 0 {
		return fmt.Errorf("StackKit host_security_controls are only valid for host security repair")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED && command.PilotSeedId != "" {
		return fmt.Errorf("StackKit pilot_seed_id is only valid for service pilot log seed")
	}
	return nil
}

func checkCommandTimeout(command *agentpb.StackKitCommand) error {
	switch {
	case command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE && command.ApplicationComponentRef != "":
		if !timeoutWithin(command, DatabaseMoveCommandTimeout) {
			return fmt.Errorf("StackKit timeout_seconds of a database move must be between 0 and %d", int32(DatabaseMoveCommandTimeout/time.Second))
		}
	case IsLongAdvancedChange(command.Operation):
		if !timeoutWithin(command, AdvancedChangeCommandTimeout) {
			return fmt.Errorf("StackKit timeout_seconds of an Advanced change must be between 0 and %d", int32(AdvancedChangeCommandTimeout/time.Second))
		}
	case !timeoutWithin(command, MaxCommandTimeout):
		return fmt.Errorf("StackKit timeout_seconds must be between 0 and 7200")
	}
	return nil
}

func timeoutWithin(command *agentpb.StackKitCommand, bound time.Duration) bool {
	return command.TimeoutSeconds >= 0 && int64(command.TimeoutSeconds) <= int64(bound/time.Second)
}

func checkDecisionReceipt(command *agentpb.StackKitCommand) error {
	if command.DecisionReceipt == "" && command.DecisionPrincipal == "" {
		return nil
	}
	// A decision receipt covers only the two first-slice operations Core
	// dispatches (StackKits docs/DECISION-RECEIPTS.md), never a dry run,
	// and always travels with the principal it binds.
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY:
	default:
		return fmt.Errorf("StackKit decision_receipt is only valid for restore activation and change-set apply")
	}
	if command.DryRun || command.DecisionReceipt == "" || command.DecisionPrincipal == "" || len(command.DecisionReceipt) > 16384 || len(command.DecisionPrincipal) > 300 {
		return fmt.Errorf("StackKit decision_receipt requires its acting principal and no dry run")
	}
	return nil
}

func checkRILExecutionProof(command *agentpb.StackKitCommand) error {
	proof := command.RilExecutionProof
	if proof == nil {
		return nil
	}
	digest, digestErr := RILProofDigest(proof)
	if digestErr != nil || digest != proof.ProofDigest {
		return fmt.Errorf("RIL proof digest mismatch")
	}
	if !rilProofOperation(command) ||
		!presentWithin(len(proof.LeaseJws), 16384) || !presentWithin(len(proof.ClaimJws), 16384) ||
		!presentWithin(len(proof.ReceiptJson), 65536) || !presentWithin(len(proof.EffectJson), 65536) {
		return fmt.Errorf("invalid RIL execution proof")
	}
	return nil
}

// presentWithin reports a required value of at most limit bytes.
func presentWithin(length, limit int) bool {
	return length != 0 && length <= limit
}

func checkReleaseAuthority(command *agentpb.StackKitCommand) error {
	if err := ValidateReleasePin(command.Release); err != nil {
		return err
	}
	original := command.OriginalRecoveryRelease
	if original == nil {
		return nil
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER {
		return fmt.Errorf("original release authority is only valid for restore recovery")
	}
	if err := ValidateReleasePin(original); err != nil {
		return err
	}
	if original.PlatformOs != command.Release.PlatformOs || original.PlatformArch != command.Release.PlatformArch ||
		!ReleaseAtLeast(original.Version, MinRestoreActivationRelease) || !ReleaseAtLeast(command.Release.Version, original.Version) ||
		!ReleaseAtLeast(command.Release.Version, MinOriginalRecoveryRelease) {
		return fmt.Errorf("original recovery requires a supporting current executor and exact prior platform/release")
	}
	return nil
}

func checkRestoreIdentityFields(command *agentpb.StackKitCommand) error {
	if !IsBackupRestoreAbandon(command.Operation) && command.RestoreOperationId != "" {
		return fmt.Errorf("StackKit restore_operation_id is only valid for backup restore abandon")
	}
	if !IsRestoreActivationOperation(command.Operation) && (command.RestoreResultId != "" || command.ActivationOperationId != "") {
		return fmt.Errorf("restore activation identity requires an activation or recovery operation")
	}
	return nil
}

func checkSourceGenerationInspection(command *agentpb.StackKitCommand) error {
	if !command.SourceGenerationInspection {
		return nil
	}
	if (command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT) || !canonicalManagedCloudPreparation(command) {
		return fmt.Errorf("source generation inspection is only valid for canonical managed Cloud preparation")
	}
	if !ReleaseAtLeast(command.Release.Version, MinSourceGenerationInspectionRelease) {
		return fmt.Errorf("source generation inspection requires a supporting StackKits release")
	}
	return nil
}

// canonicalManagedCloudPreparation reports the command shape both source
// preparation steps require: the managed Cloud Kit workspace with no
// replacement input.
func canonicalManagedCloudPreparation(command *agentpb.StackKitCommand) bool {
	return command.Stackkit == "cloud-kit" && command.LocalSiteRef == managedCloudSiteRef && command.StackkitInstanceId != "" &&
		len(command.InventoryJson) == 0 && len(command.CandidateSpecJson) == 0 && !command.DryRun && !command.Offline
}

func checkHouseholdIdentityFields(command *agentpb.StackKitCommand) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT &&
		(strings.TrimSpace(command.HouseholdUsername) != "" || strings.TrimSpace(command.HouseholdEmail) != "" || strings.TrimSpace(command.HouseholdDisplayName) != "" || command.HouseholdAppsSet || len(command.HouseholdApps) != 0) {
		return fmt.Errorf("StackKit household identity fields are only valid for household operations")
	}
	return nil
}

func checkHouseholdProjectionAndOwnerFields(command *agentpb.StackKitCommand) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT &&
		(command.HouseholdProjectionKey != "" || command.HouseholdProjectionRevision != 0 || command.HouseholdProjectionAction != "") {
		return fmt.Errorf("StackKit household projection identity is only valid for a fenced projection")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_INIT && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST && strings.TrimSpace(command.OwnerEmail) != "" {
		return fmt.Errorf("StackKit owner_email is only valid for init and a home address request")
	}
	return nil
}

func checkHomeAndLinkFields(command *agentpb.StackKitCommand) error {
	if command.HomeReach != "" && !IsHomeReachOperation(command.Operation) {
		return fmt.Errorf("StackKit home_reach is only valid for a home reach step")
	}
	if (command.HomeRemoval || command.MailLanguage != "") && !IsHomeAddressOperation(command.Operation) {
		return fmt.Errorf("StackKit home_removal and mail_language are only valid for a home address step")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT && len(command.AdvancedTrustBundle) != 0 {
		return fmt.Errorf("StackKit advanced_trust_bundle is only valid for advanced trust import")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL && len(command.AgentLinkRequest) != 0 {
		return fmt.Errorf("StackKit agent_link_request is only valid for agent link install")
	}
	return nil
}

func checkHomeGraphPayloadFields(command *agentpb.StackKitCommand) error {
	if !IsHomeGraphAdoptionOperation(command.Operation) && len(command.HomeGraphAdoptionRequest) != 0 {
		return fmt.Errorf("home_graph_adoption_request requires home graph adoption")
	}
	if !IsHomeGraphSyncOperation(command.Operation) && len(command.HomeGraphSyncRequest) != 0 {
		return fmt.Errorf("StackKit home_graph_sync_request is only valid for home graph sync")
	}
	return nil
}

func checkConnectorMetadataScope(command *agentpb.StackKitCommand) error {
	if !IsApplicationConnectorOperation(command.Operation) && !IsHomeGraphSyncOperation(command.Operation) && !IsHomeGraphAdoptionOperation(command.Operation) && len(command.ApplicationConnectorRequestJson) != 0 {
		return fmt.Errorf("connector metadata requires a connector operation")
	}
	return nil
}

// validateCommandOperation applies the rules of the one requested operation.
// Operation families own their hand-off fields; every other operation is
// refused when it carries them.
func validateCommandOperation(command *agentpb.StackKitCommand) error {
	if validate := operationFamilyValidator(command.Operation); validate != nil {
		return validate(command)
	}
	if !IsHandoffOperation(command.Operation) && handoffFieldsPresent(command) && !memberRestoreDrillFields(command) {
		return fmt.Errorf("StackKit federation hand-off fields are only valid for federation hand-off")
	}
	validate, ok := operationValidators[command.Operation]
	if !ok {
		return fmt.Errorf("unsupported StackKit operation %s", command.Operation.String())
	}
	return validate(command)
}

func operationFamilyValidator(operation agentpb.StackKitOperation) commandCheck {
	switch {
	case IsHomeGraphAdoptionOperation(operation):
		return validateHomeGraphAdoptionCommand
	case IsHomeGraphSyncOperation(operation):
		return validateHomeGraphSyncCommand
	case IsApplicationConnectorOperation(operation):
		return validateApplicationConnectorCommand
	case IsApplicationOperation(operation):
		return validateApplicationCommand
	case IsApplicationStackOperation(operation):
		return validateApplicationStackCommand
	case IsOwnApplicationOperation(operation):
		return validateOwnApplicationCommand
	}
	return nil
}

// operationValidators admits each remaining operation; an operation without an
// entry is unsupported.
var operationValidators = map[agentpb.StackKitOperation]commandCheck{
	// Strict fields and typed payload were admitted by commandFieldChecks and
	// commandApplicationChecks.
	agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_CONFIGURE:   acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_REMOVE:      acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER: acceptAdmittedCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION: validatePrepareSourceGenerationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF:        validateHandoffCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:                      validateInitCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADDRESS_BIND:              validateAddressBindCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_VALIDATE:     acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_GENERATE:     acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN:         acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_DETECT: acceptAdmittedCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:           validateVerifyCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY:            validateApplyCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:          validateUpgradeCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE: validateApplicationUpdateCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_RECONCILE:  validateDriftReconcileCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START:           validateServiceMutationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP:            validateServiceMutationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:         validateServiceMutationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS:            validateServiceLogsCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED:  validateServicePilotLogSeedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_CLEAR: validateServicePilotLogClearCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE:                  validateRemoveCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:              validateBackupReadOrRunCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:           validateBackupReadOrRunCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE:        validateBackupReadOrRunCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:          validateBackupRestoreCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON:  validateBackupRestoreAbandonCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE: validateRestoreActivationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:  validateRestoreActivationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT: validateBackupTargetDeliveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_IMPORT:    validateBackupTargetDeliveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_REBIND:    validateBackupTargetDeliveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT:  validateHomeRestoreCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE:            validateHomeRestoreCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT: validateWalletItemDeliveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT:      validateWalletItemDeliveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP:       validateWalletItemDeliveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:          validateWalletItemDeliveryCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS: validateIdentityReadCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST:          validateIdentityReadCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_ISSUE:  validateOwnerActivationIssueCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE:        validateHouseholdInviteWithAppsCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE:        validateHouseholdRemoveCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS:   validateHouseholdUpdateAppsCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT:       validateHouseholdProjectionCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT:      validateAdvancedTrustImportCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL:         validateAgentLinkCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_REMOVE:          validateAgentLinkCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP:       validateOwnerRecoveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE: validateOwnerRecoveryCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE:       validateOwnerRecoveryCommand,

	// validateAdvancedFields admitted the capability and references.
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE:          acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY:           acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:            acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK:                   acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL:              acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST: acceptAdmittedCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL: acceptAdmittedCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_PLAN:     validateHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY:    validateHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT:          validateHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR: validateHostCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES:     validateGuardHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS:    validateGuardHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION:   validateGuardHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION:     validateGuardHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES: validateGuardHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:       validateGuardHostCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE:    validateGuardHostCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST:   validateDriveCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS: validateDriveCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE:    validateDriveCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC:   validateDriveCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP:   validateDriveCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST:  validateHomeAddressCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS:   validateHomeAddressCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN:     validateHomeAddressCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW: validateHomeAddressCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE:     validateHomeReachCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE:  validateMonitoringReconcileCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_REBIND:        validateNetworkCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_STATUS:        validateNetworkCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_PLAN:    validateWorkloadRelocationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_CHECK:   validateWorkloadRelocationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_DRAIN:   validateWorkloadRelocationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_UNDRAIN: validateWorkloadRelocationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_SEND:    validateWorkloadRelocationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_RECEIVE: validateWorkloadRelocationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_STATUS:  validateWorkloadRelocationCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_ABORT:   validateWorkloadRelocationCommand,

	agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR_PREVIEW: validateApplicationTailoringCommand,
	agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR:         validateApplicationTailoringCommand,
}

// acceptAdmittedCommand is the validator of an operation whose rules the
// shared checks already applied.
func acceptAdmittedCommand(*agentpb.StackKitCommand) error {
	return nil
}

func validatePrepareSourceGenerationCommand(command *agentpb.StackKitCommand) error {
	if !canonicalManagedCloudPreparation(command) || command.TargetRelease != "" || command.ExpectedPlanHash != "" {
		return fmt.Errorf("source cache preparation requires canonical managed Cloud custody without replacement intent")
	}
	if !ReleaseAtLeast(command.Release.Version, MinSourceGenerationCachePreparationRelease) {
		return fmt.Errorf("source cache preparation requires a supporting StackKits release")
	}
	return validateLocalExecutionPlacement(command, "source cache preparation")
}

func validateVerifyCommand(command *agentpb.StackKitCommand) error {
	if command.ExpectedPlanHash != "" && !specHashPattern.MatchString(command.ExpectedPlanHash) {
		return fmt.Errorf("StackKit verify expected_plan_hash must be a lowercase sha256 digest")
	}
	return nil
}

func validateIdentityReadCommand(command *agentpb.StackKitCommand) error {
	if command.OwnerApproved {
		return fmt.Errorf("StackKit identity read must not carry Owner approval")
	}
	return nil
}

func validateOwnerActivationIssueCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit owner activation requires Owner approval")
	}
	return nil
}

func validateHouseholdInviteWithAppsCommand(command *agentpb.StackKitCommand) error {
	// stackkit user add without --app grants every app and has no "none",
	// so an invitation always names its apps: never an open member by
	// omission (platform-jsnuml.1). A projection add shares the identity
	// checks but runs user project, which expresses all and none itself.
	if !command.HouseholdAppsSet || len(command.HouseholdApps) == 0 {
		return fmt.Errorf("StackKit household invite needs at least one named app")
	}
	return validateHouseholdInviteCommand(command)
}
