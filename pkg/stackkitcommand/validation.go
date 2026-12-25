// Package stackkitcommand owns the transport-neutral validation contract for
// typed StackKits commands and results. Every agent transport must use this
// exact validator before dispatching a command or accepting its evidence.
package stackkitcommand

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// MaxCommandTimeout is the longest command timeout any transport, the Guard
// executor and older Guards admit; a database move has its own bound
// (DatabaseMoveCommandTimeout), and so has an Advanced change
// (AdvancedChangeCommandTimeout).
const MaxCommandTimeout = 2 * time.Hour

// ObservedStackKitCapabilities lists every StackKit capability a Guard may report
// in its heartbeat. The Guard reports only these and the control plane keeps only
// these, so both sides read this one list. It holds all ReleaseCapabilities.
var ObservedStackKitCapabilities = append([]string{
	"stackkit",
	ExpectedPlanHashCapability,
	VerifyExpectedPlanHashCapability,
	RILPrimitiveHashCapability,
	RILExecutionProofCapability,
	RILRestartReceiptCapability,
	WorkspaceInstanceCapability,
	RestoreActivationCapability,
	OriginalRecoveryReleaseCapability,
	AdvancedOperationsCapability,
	HostInspectCapability,
	HostOperateCapability,
	HostContainerPackagesCapability,
	HostUnitJournalCapability,
	HostUnitNamesCapability,
	ApplicationTransferPresignedRelayCapability,
	GuardTerminalCapability,
	DrivesCapability,
	HomeAddressCapability,
	HomeReachCapability,
	// The Modern Homelab preflight reads the hand-off, link and member join
	// capabilities from the stored heartbeat list before a rollout touches a host.
	FederationHandoffCapability,
	OwnerRecoveryCapability,
}, releaseCapabilityNames()...)

// GuardTerminalCapability is reported by a Guard whose daemon runs the
// terminal relay v2 (docs/APPLICATION-TERMINAL-GUARD-EXECUTOR.md): only while
// its privileged executor can open a container terminal session. It travels
// with the other reported capabilities so the control plane stores it; no
// earlier Guard reports it.
const GuardTerminalCapability = "guard.terminal.v2"

// InstalledReleaseRestartCapability is reported by a Guard that measured, in
// the signed executable of the release installed on its server, the plan check,
// the contract of the restart and the respect for a recorded stop. A governed
// restart may then run with that release although Homelab itself runs a newer
// one. The Guard measures it again before every such restart.
const InstalledReleaseRestartCapability = "stackkit.restart.installed-release.v1"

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

func ValidateCommand(command *agentpb.StackKitCommand) error {
	if command == nil {
		return fmt.Errorf("StackKit command is required")
	}
	command.CommandId = strings.TrimSpace(command.CommandId)
	if !commandIDPattern.MatchString(command.CommandId) {
		return fmt.Errorf("StackKit command_id is invalid")
	}
	if strings.TrimSpace(command.WorkingDirectory) == "" && !IsHostOperation(command.Operation) && !IsGuardHostOperation(command.Operation) && !IsDriveOperation(command.Operation) && !IsHomeAddressOperation(command.Operation) {
		return fmt.Errorf("StackKit working_directory is required")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY && strings.TrimSpace(command.HostPlanDigest) != "" {
		return fmt.Errorf("StackKit host_plan_digest is only valid for host update apply")
	}
	if !IsGuardHostOperation(command.Operation) && (command.HostTarget != "" || command.HostAction != "" || command.HostListLimit != 0 || command.HostJournalSinceMinutes != 0) {
		return fmt.Errorf("StackKit host_target, host_action, host_list_limit and host_journal_since_minutes are only valid for Guard host operations")
	}
	if !IsDriveOperation(command.Operation) && (command.DriveId != "" || command.DrivePurpose != "" || command.DriveErase) {
		return fmt.Errorf("StackKit drive_id, drive_purpose and drive_erase are only valid for drive operations")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR && len(command.HostSecurityControls) != 0 {
		return fmt.Errorf("StackKit host_security_controls are only valid for host security repair")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED && command.PilotSeedId != "" {
		return fmt.Errorf("StackKit pilot_seed_id is only valid for service pilot log seed")
	}
	if databaseMove := command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE && command.ApplicationComponentRef != ""; databaseMove {
		if command.TimeoutSeconds < 0 || command.TimeoutSeconds > int32(DatabaseMoveCommandTimeout/time.Second) {
			return fmt.Errorf("StackKit timeout_seconds of a database move must be between 0 and %d", int32(DatabaseMoveCommandTimeout/time.Second))
		}
	} else if IsLongAdvancedChange(command.Operation) {
		if command.TimeoutSeconds < 0 || command.TimeoutSeconds > int32(AdvancedChangeCommandTimeout/time.Second) {
			return fmt.Errorf("StackKit timeout_seconds of an Advanced change must be between 0 and %d", int32(AdvancedChangeCommandTimeout/time.Second))
		}
	} else if command.TimeoutSeconds < 0 || command.TimeoutSeconds > int32(MaxCommandTimeout/time.Second) {
		return fmt.Errorf("StackKit timeout_seconds must be between 0 and 7200")
	}
	if command.DecisionReceipt != "" || command.DecisionPrincipal != "" {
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
	}
	if proof := command.RilExecutionProof; proof != nil {
		digest, digestErr := RILProofDigest(proof)
		if digestErr != nil || digest != proof.ProofDigest {
			return fmt.Errorf("RIL proof digest mismatch")
		}
		if !rilProofOperation(command) || len(proof.LeaseJws) == 0 || len(proof.LeaseJws) > 16384 || len(proof.ClaimJws) == 0 || len(proof.ClaimJws) > 16384 || len(proof.ReceiptJson) == 0 || len(proof.ReceiptJson) > 65536 || len(proof.EffectJson) == 0 || len(proof.EffectJson) > 65536 {
			return fmt.Errorf("invalid RIL execution proof")
		}
	}
	if err := ValidateReleasePin(command.Release); err != nil {
		return err
	}
	if original := command.OriginalRecoveryRelease; original != nil {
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
	}
	if !IsBackupRestoreAbandon(command.Operation) && command.RestoreOperationId != "" {
		return fmt.Errorf("StackKit restore_operation_id is only valid for backup restore abandon")
	}
	if !IsRestoreActivationOperation(command.Operation) && (command.RestoreResultId != "" || command.ActivationOperationId != "") {
		return fmt.Errorf("restore activation identity requires an activation or recovery operation")
	}
	if command.SourceGenerationInspection {
		if (command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT) || command.Stackkit != "cloud-kit" || command.LocalSiteRef != "cloud" || command.StackkitInstanceId == "" || len(command.InventoryJson) != 0 || len(command.CandidateSpecJson) != 0 || command.DryRun || command.Offline {
			return fmt.Errorf("source generation inspection is only valid for canonical managed Cloud preparation")
		}
		if !ReleaseAtLeast(command.Release.Version, MinSourceGenerationInspectionRelease) {
			return fmt.Errorf("source generation inspection requires a supporting StackKits release")
		}
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT &&
		(strings.TrimSpace(command.HouseholdUsername) != "" || strings.TrimSpace(command.HouseholdEmail) != "" || strings.TrimSpace(command.HouseholdDisplayName) != "" || command.HouseholdAppsSet || len(command.HouseholdApps) != 0) {
		return fmt.Errorf("StackKit household identity fields are only valid for household operations")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT &&
		(command.HouseholdProjectionKey != "" || command.HouseholdProjectionRevision != 0 || command.HouseholdProjectionAction != "") {
		return fmt.Errorf("StackKit household projection identity is only valid for a fenced projection")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_INIT && command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST && strings.TrimSpace(command.OwnerEmail) != "" {
		return fmt.Errorf("StackKit owner_email is only valid for init and a home address request")
	}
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
	if err := validateOwnerRecoveryFields(command); err != nil {
		return err
	}
	if !IsHomeGraphAdoptionOperation(command.Operation) && len(command.HomeGraphAdoptionRequest) != 0 {
		return fmt.Errorf("home_graph_adoption_request requires home graph adoption")
	}
	if !IsHomeGraphSyncOperation(command.Operation) && len(command.HomeGraphSyncRequest) != 0 {
		return fmt.Errorf("StackKit home_graph_sync_request is only valid for home graph sync")
	}
	if !IsHomeGraphLoxoneImportOperation(command.Operation) && len(command.HomeGraphDocument) != 0 {
		return fmt.Errorf("StackKit home_graph_document is only valid for the Loxone import")
	}
	if err := validateAdvancedFields(command); err != nil {
		return err
	}
	if err := validateBackupTargetDeliveryFields(command); err != nil {
		return err
	}
	if err := validateWalletItemDeliveryFields(command); err != nil {
		return err
	}
	if err := ValidateUseCaseConfigurationFields(command); err != nil {
		return err
	}
	if err := ValidateUseCaseRemovalFields(command); err != nil {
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
	if err := validateApplicationUpdateFields(command); err != nil {
		return err
	}
	if err := validateWorkloadRelocationFields(command); err != nil {
		return err
	}
	if err := ValidateApplicationTransferFields(command); err != nil {
		return err
	}
	if err := validateOwnApplicationFields(command); err != nil {
		return err
	}
	if err := validateApplicationFields(command); err != nil {
		return err
	}
	if !IsApplicationConnectorOperation(command.Operation) && !IsHomeGraphSyncOperation(command.Operation) && !IsHomeGraphLoxoneImportOperation(command.Operation) && !IsHomeGraphAdoptionOperation(command.Operation) && len(command.ApplicationConnectorRequestJson) != 0 {
		return fmt.Errorf("connector metadata requires a connector operation")
	}
	if IsHomeGraphAdoptionOperation(command.Operation) {
		return validateHomeGraphAdoptionCommand(command)
	}
	if IsHomeGraphSyncOperation(command.Operation) {
		return validateHomeGraphSyncCommand(command)
	}
	if IsHomeGraphLoxoneImportOperation(command.Operation) {
		return validateHomeGraphLoxoneImportCommand(command)
	}
	if IsApplicationConnectorOperation(command.Operation) {
		return validateApplicationConnectorCommand(command)
	}
	if IsApplicationOperation(command.Operation) {
		return validateApplicationCommand(command)
	}
	if IsApplicationStackOperation(command.Operation) {
		return validateApplicationStackCommand(command)
	}
	if IsOwnApplicationOperation(command.Operation) {
		return validateOwnApplicationCommand(command)
	}
	if !IsHandoffOperation(command.Operation) && handoffFieldsPresent(command) && !memberRestoreDrillFields(command) {
		return fmt.Errorf("StackKit federation hand-off fields are only valid for federation hand-off")
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_CONFIGURE, agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_REMOVE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER:
		return nil // Strict fields and typed payload were admitted above.
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION:
		if command.Stackkit != "cloud-kit" || command.LocalSiteRef != "cloud" || command.StackkitInstanceId == "" || len(command.InventoryJson) != 0 || len(command.CandidateSpecJson) != 0 || command.DryRun || command.Offline || command.TargetRelease != "" || command.ExpectedPlanHash != "" {
			return fmt.Errorf("source cache preparation requires canonical managed Cloud custody without replacement intent")
		}
		if !ReleaseAtLeast(command.Release.Version, MinSourceGenerationCachePreparationRelease) {
			return fmt.Errorf("source cache preparation requires a supporting StackKits release")
		}
		return validateLocalExecutionPlacement(command, "source cache preparation")
	case agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF:
		return validateHandoffCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:
		return validateInitCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADDRESS_BIND:
		return validateAddressBindCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VALIDATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_GENERATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_DETECT:
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		if command.ExpectedPlanHash != "" && !specHashPattern.MatchString(command.ExpectedPlanHash) {
			return fmt.Errorf("StackKit verify expected_plan_hash must be a lowercase sha256 digest")
		}
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY:
		return validateApplyCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return validateUpgradeCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE:
		return validateApplicationUpdateCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_RECONCILE:
		return validateDriftReconcileCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		return validateServiceMutationCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS:
		return validateServiceLogsCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED:
		return validateServicePilotLogSeedCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_CLEAR:
		return validateServicePilotLogClearCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE:
		return validateRemoveCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE:
		return validateBackupReadOrRunCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		return validateBackupRestoreCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON:
		return validateBackupRestoreAbandonCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		return validateRestoreActivationCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_REBIND:
		return validateBackupTargetDeliveryCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE:
		return validateHomeRestoreCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
		return validateWalletItemDeliveryCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST:
		if command.OwnerApproved {
			return fmt.Errorf("StackKit identity read must not carry Owner approval")
		}
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_ISSUE:
		if !command.OwnerApproved {
			return fmt.Errorf("StackKit owner activation requires Owner approval")
		}
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE:
		// stackkit user add without --app grants every app and has no "none",
		// so an invitation always names its apps: never an open member by
		// omission (platform-jsnuml.1). A projection add shares the identity
		// checks but runs user project, which expresses all and none itself.
		if !command.HouseholdAppsSet || len(command.HouseholdApps) == 0 {
			return fmt.Errorf("StackKit household invite needs at least one named app")
		}
		return validateHouseholdInviteCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE:
		return validateHouseholdRemoveCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS:
		return validateHouseholdUpdateAppsCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT:
		return validateHouseholdProjectionCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT:
		return validateAdvancedTrustImportCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL,
		agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_REMOVE:
		return validateAgentLinkCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE:
		return validateOwnerRecoveryCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL:
		// validateAdvancedFields admitted the capability and references.
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR:
		return validateHostCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:
		return validateGuardHostCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_USE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_SYNC,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STOP:
		return validateDriveCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_REQUEST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW:
		return validateHomeAddressCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE:
		return validateHomeReachCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE:
		return validateMonitoringReconcileCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_REBIND,
		agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_STATUS:
		return validateNetworkCommand(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_CHECK,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_DRAIN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_UNDRAIN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_SEND,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_RECEIVE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_STATUS, agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_ABORT:
		return validateWorkloadRelocationCommand(command)
	default:
		return fmt.Errorf("unsupported StackKit operation %s", command.Operation.String())
	}
}

// validateAdvancedTrustImportCommand bounds the public bundle transport. The
// pinned StackKits CLI alone decides whether the bundle is canonical.
func validateAdvancedTrustImportCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit advanced trust import requires Owner approval")
	}
	if len(command.AdvancedTrustBundle) == 0 || len(command.AdvancedTrustBundle) > MaxAdvancedTrustBundleBytes {
		return fmt.Errorf("StackKit advanced trust import requires a trust bundle within %d bytes", MaxAdvancedTrustBundleBytes)
	}
	return nil
}

// AdvancedTrustImportEvidence is the host's record of an imported bundle.
type AdvancedTrustImportEvidence struct {
	OwnerRef     string
	BundleSHA256 string
}

// ParseAdvancedTrustImportEvidence accepts a successful import only when the
// host pinned the exact bundle bytes this command carried.
func ParseAdvancedTrustImportEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (AdvancedTrustImportEvidence, error) {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT {
		return AdvancedTrustImportEvidence{}, fmt.Errorf("successful StackKit advanced trust import evidence is required")
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			SchemaVersion string `json:"schemaVersion"`
			BundleSHA256  string `json:"bundleSHA256"`
			OwnerRef      string `json:"ownerRef"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return AdvancedTrustImportEvidence{}, fmt.Errorf("decode StackKit advanced trust import evidence: %w", err)
	}
	digest := sha256.Sum256(command.AdvancedTrustBundle)
	evidence := AdvancedTrustImportEvidence{
		OwnerRef:     strings.TrimSpace(envelope.Data.OwnerRef),
		BundleSHA256: strings.TrimSpace(envelope.Data.BundleSHA256),
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != commandResultStatusSuccess ||
		envelope.Data.SchemaVersion != "stackkit.local-advanced-trust/v1" || evidence.OwnerRef == "" ||
		evidence.BundleSHA256 != "sha256:"+hex.EncodeToString(digest[:]) {
		return AdvancedTrustImportEvidence{}, fmt.Errorf("StackKit advanced trust import evidence does not pin the dispatched bundle")
	}
	return evidence, nil
}

func validateHouseholdProjectionCommand(command *agentpb.StackKitCommand) error {
	if !sha256Pattern.MatchString(command.HouseholdProjectionKey) || command.HouseholdProjectionRevision == 0 {
		return fmt.Errorf("StackKit household projection requires the owner/person digest and a positive generation")
	}
	switch command.HouseholdProjectionAction {
	case "add":
		return validateHouseholdInviteCommand(command)
	case "remove":
		return validateHouseholdRemoveCommand(command)
	default:
		return fmt.Errorf("StackKit household projection action must be add or remove")
	}
}

func validateHouseholdInviteCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit household invite requires Owner approval")
	}
	command.HouseholdUsername = strings.TrimSpace(command.HouseholdUsername)
	command.HouseholdEmail = strings.TrimSpace(command.HouseholdEmail)
	command.HouseholdDisplayName = strings.TrimSpace(command.HouseholdDisplayName)
	if !householdUserPattern.MatchString(command.HouseholdUsername) {
		return fmt.Errorf("StackKit household username is invalid")
	}
	if len(command.HouseholdEmail) > 254 || !strings.Contains(command.HouseholdEmail, "@") || strings.ContainsAny(command.HouseholdEmail, "\r\n") {
		return fmt.Errorf("StackKit household email is invalid")
	}
	if len(command.HouseholdDisplayName) > 128 || strings.ContainsAny(command.HouseholdDisplayName, "\r\n") {
		return fmt.Errorf("StackKit household display name is invalid")
	}
	return validateHouseholdApps(command)
}

// HouseholdGrantableApps are the node app ids an owner may grant a household
// member (StackKits per-app household access groups). Vault, admin tiers and
// the kombify account link are never grantable.
var HouseholdGrantableApps = []string{
	"ai", "automation", "dev", "documents", "files", "game", "mail",
	"marketplace", "media", "network", "photos", "remote", "smart-home",
}

func validateHouseholdApps(command *agentpb.StackKitCommand) error {
	if !command.HouseholdAppsSet && len(command.HouseholdApps) != 0 {
		return fmt.Errorf("StackKit household apps need household_apps_set")
	}
	seen := map[string]bool{}
	for _, app := range command.HouseholdApps {
		if !slices.Contains(HouseholdGrantableApps, app) || seen[app] {
			return fmt.Errorf("StackKit household app %q is not grantable or repeated", app)
		}
		seen[app] = true
	}
	return nil
}

// validateHouseholdUpdateAppsCommand admits one Owner approved username and the
// app list (empty = none; unset = all apps).
func validateHouseholdUpdateAppsCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit household app update requires Owner approval")
	}
	command.HouseholdUsername = strings.TrimSpace(command.HouseholdUsername)
	if !householdUserPattern.MatchString(command.HouseholdUsername) {
		return fmt.Errorf("StackKit household username is invalid")
	}
	if strings.TrimSpace(command.HouseholdEmail) != "" || strings.TrimSpace(command.HouseholdDisplayName) != "" {
		return fmt.Errorf("StackKit household app update carries only the username and apps")
	}
	return validateHouseholdApps(command)
}

// validateHouseholdRemoveCommand admits only the closed removal: one Owner
// approved username. StackKits refuses owner and admin identities itself.
func validateHouseholdRemoveCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit household removal requires Owner approval")
	}
	command.HouseholdUsername = strings.TrimSpace(command.HouseholdUsername)
	if !householdUserPattern.MatchString(command.HouseholdUsername) {
		return fmt.Errorf("StackKit household username is invalid")
	}
	if strings.TrimSpace(command.HouseholdEmail) != "" || strings.TrimSpace(command.HouseholdDisplayName) != "" {
		return fmt.Errorf("StackKit household removal carries only the username")
	}
	if command.HouseholdAppsSet || len(command.HouseholdApps) != 0 {
		return fmt.Errorf("StackKit household removal carries no apps")
	}
	return nil
}

func validateBackupReadOrRunCommand(command *agentpb.StackKitCommand) error {
	instanceID := strings.TrimSpace(command.StackkitInstanceId)
	planHash := strings.TrimSpace(command.ExpectedPlanHash)
	if instanceID == "" && planHash != "" {
		return fmt.Errorf("StackKit backup expected_plan_hash requires stackkit_instance_id")
	}
	if planHash != "" && !specHashPattern.MatchString(planHash) {
		return fmt.Errorf("StackKit backup expected_plan_hash is invalid")
	}
	return nil
}

func validateBackupRestoreCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit backup restore requires Owner approval")
	}
	if strings.TrimSpace(command.StackkitInstanceId) == "" {
		return fmt.Errorf("StackKit backup restore requires stackkit_instance_id")
	}
	if planHash := strings.TrimSpace(command.ExpectedPlanHash); planHash != "" && !specHashPattern.MatchString(planHash) {
		return fmt.Errorf("StackKit backup restore expected_plan_hash is invalid")
	}
	if !specHashPattern.MatchString(strings.TrimSpace(command.SnapshotAnchorId)) {
		return fmt.Errorf("StackKit backup restore requires a snapshot_anchor_id")
	}
	return nil
}

func IsRestoreActivationOperation(operation agentpb.StackKitOperation) bool {
	return operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE || operation == agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER
}

var restoreActivationIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{7,127}$`)

func ValidRestoreActivationID(id string) bool { return restoreActivationIDPattern.MatchString(id) }

func validateRestoreActivationCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved || command.StackkitInstanceId == "" ||
		!specHashPattern.MatchString(command.ExpectedPlanHash) || !specHashPattern.MatchString(command.RestoreResultId) ||
		!restoreActivationIDPattern.MatchString(command.ActivationOperationId) ||
		command.DryRun || command.Offline || command.SnapshotAnchorId != "" {
		return fmt.Errorf("restore activation requires approved workspace, exact result/plan/original operation")
	}
	switch command.Stackkit {
	case "basement-kit":
		if !ReleaseAtLeast(command.Release.Version, MinRestoreActivationRelease) {
			return fmt.Errorf("basement-kit restore activation requires supporting release %s or newer", MinRestoreActivationRelease)
		}
	case "cloud-kit":
		if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE ||
			command.LocalSiteRef != "cloud" || command.LocalNodeRef != "cloud-main" ||
			!ReleaseAtLeast(command.Release.Version, MinCloudRestoreActivationRelease) {
			return fmt.Errorf("cloud-kit restore activation is restricted to BACKUP_RESTORE_ACTIVATE on cloud/cloud-main at %s or newer", MinCloudRestoreActivationRelease)
		}
	default:
		return fmt.Errorf("restore activation requires basement-kit or scoped cloud-kit (got %q)", command.Stackkit)
	}
	return validateLocalExecutionPlacement(command, "restore activation")
}

func validateInitCommand(command *agentpb.StackKitCommand) error {
	if strings.TrimSpace(command.Stackkit) == "" || strings.TrimSpace(command.StackName) == "" {
		return fmt.Errorf("StackKit init requires StackKit and stack name")
	}
	// A fresh owner-local workspace has no current StackSpec to compare and
	// swap, so create intentionally carries no expected hash. Replacing an
	// existing spec remains bound to its exact normalized hash.
	if expected := strings.TrimSpace(command.ExpectedSpecHash); expected != "" && !specHashPattern.MatchString(expected) {
		return fmt.Errorf("StackKit init expected spec hash is invalid")
	}
	if email := command.OwnerEmail; email != "" && !ValidOwnerEmail(email) {
		return fmt.Errorf("StackKit init owner_email is invalid")
	}
	return ValidateInitCandidate(command.CandidateSpecJson, command.Stackkit, command.StackName)
}

// ownerEmailPattern admits one plain address: no whitespace, no leading dash
// (it becomes a CLI flag value), exactly one @ and a dotted domain.
var ownerEmailPattern = regexp.MustCompile(`^[A-Za-z0-9._%+'-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)

// ValidOwnerEmail reports whether email can be handed to the pinned CLI as the
// local Owner identity for init.
func ValidOwnerEmail(email string) bool {
	return len(email) <= 254 && !strings.HasPrefix(email, "-") && ownerEmailPattern.MatchString(email)
}

// ValidateInitCandidate bounds the transport and binds its identity. The pinned
// StackKits CLI alone validates complete intent against its CUE authority.
func ValidateInitCandidate(raw []byte, kit, name string) error {
	kit, name = strings.TrimSpace(kit), strings.TrimSpace(name)
	if len(raw) == 0 || len(raw) > MaxInitCandidateBytes {
		return fmt.Errorf("StackKit init requires complete approved intent within %d bytes", MaxInitCandidateBytes)
	}
	var identity struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Kit struct {
			Slug string `json:"slug"`
		} `json:"kit"`
	}
	if err := json.Unmarshal(raw, &identity); err != nil {
		return fmt.Errorf("decode StackKit init candidate: %w", err)
	}
	if identity.Metadata.Name != strings.TrimSpace(name) || identity.Kit.Slug != strings.TrimSpace(kit) || name == "" || kit == "" {
		return fmt.Errorf("StackKit init candidate does not match the approved stack name and kit")
	}
	return nil
}

func validateAddressBindCommand(command *agentpb.StackKitCommand) error {
	if !addressPrefixPattern.MatchString(strings.TrimSpace(command.AddressPrefix)) || strings.TrimSpace(command.BoundSpecPath) == "" {
		return fmt.Errorf("StackKit address bind requires a DNS-safe prefix and bound StackSpec path")
	}
	return nil
}

func validateApplyCommand(command *agentpb.StackKitCommand) error {
	if err := validateLocalExecutionPlacement(command, "apply"); err != nil {
		return err
	}
	if !specHashPattern.MatchString(strings.TrimSpace(command.ExpectedPlanHash)) {
		return fmt.Errorf("StackKit apply expected_plan_hash is required and must be a lowercase sha256:<64-hex> digest")
	}
	return nil
}

// rilProofOperation reports whether a proof-carrying command runs one
// executor-bound primitive's Guard operation in its required shape. The node
// binds the proof to the exact operation, service, release, plan or stack.
func rilProofOperation(command *agentpb.StackKitCommand) bool {
	for _, profile := range primitives.All() {
		if !profile.AdmitsGuardOperation(command.Operation) {
			continue
		}
		switch command.Operation {
		case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
			return specHashPattern.MatchString(command.ExpectedPlanHash)
		case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START, agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
			agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
			return serviceKeyPattern.MatchString(command.ServiceKey)
		case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL:
			// The power action and exact container are validated with the
			// application command and bound to the effect by the node.
			return command.ApplicationAction != ""
		case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
			return !command.DryRun && versionPattern.MatchString(command.TargetRelease)
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS, agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
			return true
		case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION:
			return ValidHostAction(command.HostAction) && ValidHostContainerRef(command.HostTarget)
		case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION:
			return ValidHostAction(command.HostAction) && ValidHostUnit(command.HostTarget)
		}
	}
	return false
}

func validateUpgradeCommand(command *agentpb.StackKitCommand) error {
	// A RIL proof is the approval of a governed update (validated above).
	if !command.DryRun && !command.OwnerApproved && command.RilExecutionProof == nil {
		return fmt.Errorf("StackKit upgrade requires Owner approval")
	}
	target := strings.TrimSpace(command.TargetRelease)
	if target != "" && !targetPattern.MatchString(target) {
		return fmt.Errorf("StackKit upgrade target_release is invalid")
	}
	return nil
}

// validateDriftReconcileCommand refuses the deprecated DRIFT_RECONCILE: a
// Homelab-managed deployment runs Advanced Mode and reconciles only through
// ADVANCED_DRIFT_RECONCILE with a capability and a change set.
func validateDriftReconcileCommand(*agentpb.StackKitCommand) error {
	return fmt.Errorf("StackKit DRIFT_RECONCILE is not dispatched for a Homelab-managed deployment; use ADVANCED_DRIFT_RECONCILE")
}

func validateServiceMutationCommand(command *agentpb.StackKitCommand) error {
	// A RIL proof is the approval of a governed start, stop or restart
	// (validated above).
	if !command.OwnerApproved && command.RilExecutionProof == nil {
		return fmt.Errorf("StackKit service mutation requires Owner approval")
	}
	if command.ExpectedPlanHash != "" {
		if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART {
			return fmt.Errorf("StackKit service expected_plan_hash is only valid for restart")
		}
		if !specHashPattern.MatchString(command.ExpectedPlanHash) {
			return fmt.Errorf("StackKit service restart expected_plan_hash must be a lowercase sha256 digest")
		}
		if command.Release == nil || !ReleaseAtLeast(command.Release.Version, MinRestartExpectedPlanRelease) {
			return fmt.Errorf("StackKit service restart expected_plan_hash requires StackKits %s or newer", MinRestartExpectedPlanRelease)
		}
	}
	if err := validateServiceKey(command); err != nil {
		return err
	}
	return validateServiceInstance(command)
}

func validateServiceLogsCommand(command *agentpb.StackKitCommand) error {
	if err := validateServiceKey(command); err != nil {
		return err
	}
	if command.LogTail < 1 || command.LogTail > 200 {
		return fmt.Errorf("StackKit service log_tail must be between 1 and 200")
	}
	return validateServiceInstance(command)
}

func validateServicePilotLogSeedCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit service pilot log seed requires Owner approval")
	}
	if err := validateServiceKey(command); err != nil {
		return err
	}
	if !ValidPilotSeedID(command.PilotSeedId) {
		return fmt.Errorf("StackKit service pilot_seed_id must be 8..64 characters of A-Z, a-z, 0-9, _ or -")
	}
	return validateServiceInstance(command)
}

func validateServicePilotLogClearCommand(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit service pilot log clear requires Owner approval")
	}
	if err := validateServiceKey(command); err != nil {
		return err
	}
	return validateServiceInstance(command)
}

// ValidPilotSeedID reports whether value is a canonical short token admitted
// for the pilot-seed=<id> suffix.
func ValidPilotSeedID(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && pilotSeedIDPattern.MatchString(value)
}

func validateServiceKey(command *agentpb.StackKitCommand) error {
	if !serviceKeyPattern.MatchString(strings.TrimSpace(command.ServiceKey)) {
		return fmt.Errorf("StackKit service_key is invalid")
	}
	return nil
}

func validateServiceInstance(command *agentpb.StackKitCommand) error {
	if strings.TrimSpace(command.StackkitInstanceId) == "" {
		return fmt.Errorf("StackKit service operation requires stackkit_instance_id")
	}
	return nil
}

func validateRemoveCommand(command *agentpb.StackKitCommand) error {
	workloadRef := strings.TrimSpace(command.WorkloadRef)
	if !command.OwnerApproved || workloadRef == "" || workloadRef != strings.ToLower(workloadRef) ||
		strings.TrimSpace(command.StackkitInstanceId) == "" {
		return fmt.Errorf("StackKit remove requires Owner approval, stackkit_instance_id, and one canonical workload_ref")
	}
	return validateLocalExecutionPlacement(command, "remove")
}

// IsHostOperation reports the operations that act on the node's OS rather
// than a stack.
func IsHostOperation(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR:
		return true
	default:
		return false
	}
}

// HostSecurityControlIDs is the closed control set of
// stackkit.host-security-evidence/v1. It is the only vocabulary a repair may
// name, so a typed command can never carry a free-form argument. The last four
// judge the SSH certificate access delivered to the node and appear in the
// evidence only once node custody records SSH access (or StackKits SSH access
// files exist without such a record); they must stay known here, or the whole
// evidence of such a node is rejected.
var HostSecurityControlIDs = []string{
	"firewall.default_inbound", "ssh.password_authentication", "ssh.root_login", "ssh.port",
	"bruteforce.fail2ban", "updates.unattended_upgrades", "updates.pending_security", "updates.reboot_required",
	"kernel.sysctl", "exposure.listeners", "exposure.published_ports", "tls.certificate_expiry",
	"ssh.user_ca_trust", "ssh.host_certificate", "ssh.observe_isolation", "ssh.operate_fence",
}

// MaxHostSecurityRepairControls bounds the controls one repair may name. It is
// the ceiling of the repair journal (guard_posture_repairs.controls, migration
// 135), not the size of HostSecurityControlIDs: a repair is admitted only for
// drifted, automatically repairable controls, which are fewer than that.
const MaxHostSecurityRepairControls = 12

// ValidHostSecurityControl reports whether id is a known control id.
func ValidHostSecurityControl(id string) bool {
	for _, known := range HostSecurityControlIDs {
		if known == id {
			return true
		}
	}
	return false
}

// ValidHostPlanDigest reports a StackKits host update plan digest.
func ValidHostPlanDigest(digest string) bool {
	return specHashPattern.MatchString(digest)
}

// validateHostCommand admits the only caller input of a host operation (the
// plan digest of an apply) and refuses every stack-scoped field, so a host
// command can never smuggle workspace, spec or capability inputs.
func validateHostCommand(command *agentpb.StackKitCommand) error {
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT &&
		command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR &&
		!ReleaseAtLeast(command.Release.Version, MinHostUpdateRelease) {
		return fmt.Errorf("host updates require StackKits %s or newer; upgrade the configured release pin or Linux runtime bundle", MinHostUpdateRelease)
	}
	if len(command.CandidateSpecJson) != 0 || len(command.InventoryJson) != 0 || len(command.AdvancedCapability) != 0 ||
		strings.TrimSpace(command.SpecPath) != "" || strings.TrimSpace(command.StackkitInstanceId) != "" ||
		strings.TrimSpace(command.ServiceKey) != "" || strings.TrimSpace(command.ExpectedPlanHash) != "" {
		return fmt.Errorf("StackKit host operations take no stack inputs")
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_PLAN:
		return nil
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR:
		return validateHostSecurityRepair(command)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY:
		if !command.OwnerApproved {
			return fmt.Errorf("StackKit host update apply requires Owner approval")
		}
		if !ValidHostPlanDigest(command.HostPlanDigest) {
			return fmt.Errorf("StackKit host update apply requires a sha256 plan digest")
		}
		return nil
	default:
		if !command.OwnerApproved {
			return fmt.Errorf("StackKit host reboot requires Owner approval")
		}
		return nil
	}
}

// validateHostSecurityRepair admits only named controls from the closed set and
// requires the approval the admission flow recorded.
func validateHostSecurityRepair(command *agentpb.StackKitCommand) error {
	if !command.OwnerApproved {
		return fmt.Errorf("StackKit host security repair requires Owner approval")
	}
	controls := command.HostSecurityControls
	if len(controls) == 0 || len(controls) > MaxHostSecurityRepairControls {
		return fmt.Errorf("StackKit host security repair needs between one and %d controls", MaxHostSecurityRepairControls)
	}
	seen := map[string]bool{}
	for _, control := range controls {
		if !ValidHostSecurityControl(control) || seen[control] {
			return fmt.Errorf("StackKit host security repair control %q is unknown or repeated", control)
		}
		seen[control] = true
	}
	return nil
}

func validateLocalExecutionPlacement(command *agentpb.StackKitCommand, operation string) error {
	if strings.TrimSpace(command.LocalSiteRef) == "" || strings.TrimSpace(command.LocalNodeRef) == "" ||
		strings.TrimSpace(command.LocalExecutionChannelRef) == "" {
		return fmt.Errorf("StackKit %s requires local Site, node, and execution-channel references", operation)
	}
	return nil
}

func RequiresWorkspaceInstanceBinding(command *agentpb.StackKitCommand) bool {
	if command == nil {
		return false
	}
	if IsOwnerRecoveryOperation(command.Operation) || IsApplicationOperation(command.Operation) || IsApplicationStackOperation(command.Operation) || IsApplicationConnectorOperation(command.Operation) || IsHomeGraphSyncOperation(command.Operation) || IsHomeGraphLoxoneImportOperation(command.Operation) || IsHomeGraphAdoptionOperation(command.Operation) || IsOwnApplicationOperation(command.Operation) {
		return true
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_CONFIGURE, agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_REMOVE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER, agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE, agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE, agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE:
		return true
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION:
		return true
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_CLEAR,
		agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER,
		agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_REBIND,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_REACH_CHANGE:
		return true
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE:
		return strings.TrimSpace(command.StackkitInstanceId) != ""
	default:
		return false
	}
}

func RequiredAgentCapabilities(command *agentpb.StackKitCommand) []string {
	required := make([]string, 0, 2)
	if command != nil && IsRestoreActivationOperation(command.Operation) {
		required = append(required, RestoreActivationCapability)
	}
	if command != nil && command.OriginalRecoveryRelease != nil {
		required = append(required, OriginalRecoveryReleaseCapability)
	}
	if command != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION {
		required = append(required, SourceGenerationCachePreparationCapability)
	}
	if command != nil && command.SourceGenerationInspection {
		required = append(required, SourceGenerationInspectionCapability)
	}
	if command != nil && IsApplicationOperation(command.Operation) {
		required = append(required, ApplicationAdoptionCapability)
	}
	if command != nil && IsApplicationStackOperation(command.Operation) {
		required = append(required, ApplicationStackCapability)
	}
	if command != nil && IsOwnApplicationOperation(command.Operation) {
		required = append(required, OwnApplicationCapability)
	}
	if command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER && len(command.ApplicationTransferJson) != 0 {
		// An undecodable request is refused by its own validation; only an
		// admitted presigned-relay step or a step inside one Modern Homelab
		// needs its capability.
		if request, err := DecodeApplicationTransferRequest(command.ApplicationTransferJson); err == nil {
			if request.PresignedRelay {
				required = append(required, ApplicationTransferPresignedRelayCapability)
			}
			if request.Relocation() {
				required = append(required, ApplicationRelocationCapability)
			}
		}
	}
	if command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE {
		required = append(required, UpdateInspectionCapability)
	}
	if command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE {
		required = append(required, ReleaseObservationCapability)
	}
	if command.GetApplicationComponentRef() != "" {
		required = append(required, ApplicationDatabaseMoveCapability)
	}
	if IsLongAdvancedChange(command.GetOperation()) && command.GetTimeoutSeconds() > int32(MaxCommandTimeout/time.Second) {
		required = append(required, LongAdvancedChangeCapability)
	}
	if command.GetAutomaticPolicyAuthorized() {
		required = append(required, AutomaticApplicationUpdateCapability)
	}
	if command != nil && (IsApplicationConnectorOperation(command.Operation) || IsHomeGraphSyncOperation(command.Operation) || IsHomeGraphLoxoneImportOperation(command.Operation) || IsHomeGraphAdoptionOperation(command.Operation)) {
		required = append(required, ApplicationConnectorCapability)
		if IsApplicationConnectorOperation(command.Operation) {
			required = append(required, ReviewedConnectorCapability)
		}
	}
	if command != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY {
		required = append(required, ExpectedPlanHashCapability)
	}
	if command != nil && command.RilExecutionProof != nil {
		required = append(required, RILExecutionProofCapability)
		// An older Guard can execute a restart but cannot attest its receipt.
		// Refuse delivery before it has a chance to change the service.
		// The same holds for a Guard that does not measure the installed release
		// before the restart. Its last heartbeat does not count: it can have been
		// moved back to an older version since.
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART {
			required = append(required, RILRestartReceiptCapability, InstalledReleaseRestartCapability)
		}
		// A Guard host action runs in the Guard itself, not in a StackKits
		// executable that compares a primitive hash.
		if !IsGuardHostOperation(command.Operation) {
			required = append(required, RILPrimitiveHashCapability)
		}
	}
	if command != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY && command.ExpectedPlanHash != "" {
		required = append(required, VerifyExpectedPlanHashCapability)
	}
	if RequiresWorkspaceInstanceBinding(command) {
		required = append(required, WorkspaceInstanceCapability)
	}
	if command != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT {
		required = append(required, AdvancedTrustImportCapability)
	}
	if command != nil && IsAgentLinkOperation(command.Operation) {
		required = append(required, AgentLinkCapability)
	}
	if command != nil && IsBackupRestoreAbandon(command.Operation) {
		required = append(required, BackupRestoreAbandonCapability)
	}
	if command != nil && IsOwnerRecoveryOperation(command.Operation) {
		required = append(required, OwnerRecoveryCapability)
	}
	if command != nil && IsAdvancedOperation(command.Operation) {
		required = append(required, AdvancedOperationsCapability)
	}
	if IsMemberRestoreDrill(command) {
		required = append(required, MemberRestoreDrillCapability)
	}
	if command != nil && IsHandoffOperation(command.Operation) {
		required = append(required, FederationHandoffCapability)
		if IsIdentityJoinStep(command.HandoffStep) {
			required = append(required, IdentityJoinCapability)
		}
		if IsIdentityAppStep(command.HandoffStep) {
			required = append(required, IdentityJoinAppsCapability)
		}
		if IsFederationLinkStep(command.HandoffStep) || IsMemberRenewalStep(command.HandoffStep) || IsIdentityMemberJoinStep(command.HandoffStep) || IsMemberWorkloadRemovalStep(command.HandoffStep) {
			required = append(required, FederationLinkCapability)
		}
		if IsIdentityMemberJoinStep(command.HandoffStep) {
			required = append(required, IdentityMemberJoinCapability)
		}
		if IsMemberWorkloadRemovalStep(command.HandoffStep) {
			required = append(required, MemberWorkloadRemovalCapability)
		}
		if IsMemberRestoreDrillStep(command.HandoffStep) {
			required = append(required, MemberRestoreDrillCapability)
		}
	}
	if command != nil && IsNetworkOperation(command.Operation) {
		required = append(required, NetworkCapability)
	}
	if command != nil && IsGuardHostOperation(command.Operation) {
		if IsGuardHostMutation(command.Operation) {
			required = append(required, HostActionCapabilities(command.HostTarget, command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION)...)
		} else if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES {
			required = append(required, HostContainerPackagesCapability)
		} else if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL {
			required = append(required, HostUnitJournalCapability)
			if strings.Contains(command.HostTarget, `\`) {
				required = append(required, HostUnitNamesCapability)
			}
		} else {
			required = append(required, HostInspectCapability)
		}
	}
	if command != nil && IsDriveOperation(command.Operation) {
		required = append(required, DrivesCapability)
	}
	if command != nil && IsHomeAddressOperation(command.Operation) {
		required = append(required, HomeAddressCapability)
	}
	if command != nil && IsHomeReachOperation(command.Operation) {
		required = append(required, HomeReachCapability)
	}
	if command != nil && IsHostOperation(command.Operation) {
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR {
			required = append(required, HostSecurityCapability)
		} else {
			required = append(required, HostMaintenanceCapability)
		}
	}
	return required
}

func ValidateReleasePin(pin *agentpb.StackKitReleasePin) error {
	if pin == nil {
		return fmt.Errorf("StackKit release pin is required")
	}
	if !versionPattern.MatchString(strings.TrimSpace(pin.Version)) {
		return fmt.Errorf("StackKit release version is invalid")
	}
	if strings.TrimSpace(pin.PlatformOs) == "" || strings.TrimSpace(pin.PlatformArch) == "" {
		return fmt.Errorf("StackKit release platform is required")
	}
	if !sha256Pattern.MatchString(strings.TrimSpace(pin.ArchiveSha256)) || !sha256Pattern.MatchString(strings.TrimSpace(pin.ReleaseIndexSha256)) {
		return fmt.Errorf("StackKit release digests must be lowercase SHA-256")
	}
	return nil
}

func ValidateResult(result *agentpb.StackKitResult, command *agentpb.StackKitCommand) error {
	return validateResult(result, command, true, time.Now())
}

// ValidateDurableResult validates a stored result. The durable form never
// carries the sensitive identity part (the Hub drops it before persistence),
// so a successful identity issuance is checked without it; a stored sensitive
// part is refused.
func ValidateDurableResult(result *agentpb.StackKitResult, command *agentpb.StackKitCommand) error {
	if result != nil && len(result.SensitiveResultJson) != 0 {
		return fmt.Errorf("durable StackKit result must not carry a sensitive part")
	}
	return validateResult(result, command, false, time.Now())
}

func validateResult(result *agentpb.StackKitResult, command *agentpb.StackKitCommand, sensitive bool, connectorAsOf time.Time) error {
	if result == nil || command == nil {
		return fmt.Errorf("StackKit result and pending command are required")
	}
	if result.CommandId != command.CommandId {
		return fmt.Errorf("StackKit result command_id does not match pending command")
	}
	if result.CommandResultSchemaVersion != CommandResultVersion {
		return fmt.Errorf("StackKit result has unsupported command-result schema")
	}
	if len(result.CommandResultJson) == 0 || len(result.CommandResultJson) > maxResultBytes {
		return fmt.Errorf("StackKit result command-result payload size is invalid")
	}
	if err := requireMatchingRelease(result.Release, command.Release); err != nil {
		return err
	}
	if err := validateCommandResultEnvelope(result, command); err != nil {
		return err
	}
	if sensitive {
		if err := validateSensitiveIdentityResult(result, command); err != nil {
			return err
		}
	}
	if result.Success {
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE {
			if _, err := ParseUpdateInspection(result.CommandResultJson, command); err != nil {
				return err
			}
		}
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE {
			if _, err := ParseReleaseObservation(result.CommandResultJson, command); err != nil {
				return err
			}
		}
		if IsApplicationConnectorOperation(command.Operation) {
			if _, _, err := parseApplicationConnectorEvidenceAt(command, result, connectorAsOf); err != nil {
				return err
			}
		}
		if IsHomeGraphAdoptionOperation(command.Operation) {
			if _, err := ParseHomeGraphAdoptionResult(command, result); err != nil {
				return err
			}
		}
		if IsHomeGraphSyncOperation(command.Operation) {
			if _, err := ParseHomeGraphSyncResult(command, result); err != nil {
				return err
			}
		}
		if IsHomeGraphLoxoneImportOperation(command.Operation) {
			if _, err := ParseHomeGraphLoxoneImportResult(command, result); err != nil {
				return err
			}
		}
		if IsApplicationOperation(command.Operation) {
			if _, err := ParseApplicationEvidence(command, result); err != nil {
				return err
			}
		}
		if IsApplicationStackOperation(command.Operation) {
			if _, err := ParseApplicationStackResult(command, result); err != nil {
				return err
			}
		}
		if IsOwnApplicationOperation(command.Operation) {
			if _, err := ParseOwnApplicationResult(command, result); err != nil {
				return err
			}
		}
		if IsAgentLinkOperation(command.Operation) {
			if _, err := ParseAgentLinkEvidence(command, result); err != nil {
				return err
			}
		}
		if IsDriveOperation(command.Operation) {
			if err := validateDriveResult(command, result); err != nil {
				return err
			}
		}
		if IsHomeAddressOperation(command.Operation) {
			if _, err := ParseHomeAddress(command, result); err != nil {
				return err
			}
		}
		if IsHomeReachOperation(command.Operation) {
			if _, err := ParseHomeReach(command, result); err != nil {
				return err
			}
		}
		switch command.Operation {
		case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES,
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS,
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION,
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SYSTEMD_ACTION,
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES,
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL:
			if _, err := decodeHostOperationData(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_REMOVE:
			if _, err := ParseUseCaseRemovalEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_CONFIGURE:
			if _, err := ParseUseCaseConfigurationEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER:
			if _, err := ParseApplicationTransferEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
			if _, err := ParseBackupRunEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
			if _, err := ParseBackupRestoreEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON:
			if err := ParseBackupRestoreAbandonment(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE,
			agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
			if _, err := ParseRestoreActivationEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE:
			if err := ParseBackupConfigurationEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT:
			if _, err := ParseAdvancedTrustImportEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT:
			if _, err := ParseBackupTargetRecipientEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_IMPORT,
			agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_REBIND:
			if _, err := ParseBackupTargetImportEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT:
			if _, err := ParseHomeRestoreRecipient(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE:
			if _, err := ParseHomeRestoreEvidence(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_DELIVERY_RECIPIENT,
			agentpb.StackKitOperation_STACKKIT_OPERATION_WALLET_ITEM_IMPORT,
			agentpb.StackKitOperation_STACKKIT_OPERATION_AI_PROVIDER_SETUP,
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SSH_APPLY:
			if err := validateWalletItemDeliveryResult(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF:
			if _, err := ParseHandoffResult(command, result); err != nil {
				return err
			}
		case agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_PLAN,
			agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_CHECK,
			agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_DRAIN,
			agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_UNDRAIN,
			agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_SEND,
			agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_RECEIVE,
			agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_STATUS, agentpb.StackKitOperation_STACKKIT_OPERATION_RELOCATE_ABORT:
			if err := validateWorkloadRelocationResult(command, result); err != nil {
				return err
			}
		default:
			if IsAdvancedOperation(command.Operation) {
				if _, err := ParseAdvancedOperationResult(command, result); err != nil {
					return err
				}
			}
		}
	}
	if !IsHandoffOperation(command.Operation) && len(result.HandoffDocument) != 0 {
		return fmt.Errorf("StackKit handoff_document is only valid for federation hand-off")
	}
	// Only a successful step's document is checked against its evidence.
	if !result.Success && len(result.HandoffDocument) != 0 {
		return fmt.Errorf("failed StackKit federation hand-off must not carry a document")
	}
	if command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE && result.AdvancedChangeSetSha256 != "" {
		return fmt.Errorf("StackKit advanced_change_set_sha256 is only valid for change-set create")
	}
	if result.EventsSchemaVersion != RolloutEventVersion {
		return fmt.Errorf("StackKit result has unsupported rollout-event schema")
	}
	return validateRolloutEvents(result.EventsJsonl)
}

func validateSensitiveIdentityResult(result *agentpb.StackKitResult, command *agentpb.StackKitCommand) error {
	wantsSensitive := result.Success && CarriesTransientIdentityResult(command)
	if !wantsSensitive {
		if len(result.SensitiveResultJson) != 0 {
			return fmt.Errorf("StackKit sensitive result is not allowed for this operation")
		}
		return nil
	}
	if len(result.SensitiveResultJson) == 0 || len(result.SensitiveResultJson) > 64<<10 || !json.Valid(result.SensitiveResultJson) {
		return fmt.Errorf("StackKit sensitive identity result is invalid")
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
	}
	if json.Unmarshal(result.SensitiveResultJson, &envelope) != nil || envelope.SchemaVersion != CommandResultVersion ||
		envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" {
		return fmt.Errorf("StackKit sensitive identity result is not bound to the pending command")
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP {
		if _, err := ParseOwnerRecoveryEnvelope(result.SensitiveResultJson); err != nil {
			return err
		}
	}
	return nil
}

func validateCommandResultEnvelope(result *agentpb.StackKitResult, command *agentpb.StackKitCommand) error {
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return fmt.Errorf("decode StackKit command-result: %w", err)
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) {
		return fmt.Errorf("StackKit command-result identity is invalid")
	}
	switch envelope.Status {
	case "success":
		if !result.Success || result.ExitCode != 0 {
			return fmt.Errorf("StackKit successful command-result conflicts with transport status")
		}
	case "failed", "denied":
		if result.Success || result.ExitCode == 0 {
			return fmt.Errorf("StackKit failed command-result conflicts with transport status")
		}
	default:
		return fmt.Errorf("StackKit command-result status is invalid")
	}
	return nil
}

func validateRolloutEvents(events [][]byte) error {
	if len(events) > maxEvents {
		return fmt.Errorf("StackKit result has too many rollout events")
	}
	total := 0
	for _, event := range events {
		total += len(event) + 1
		if total > maxEventBytes {
			return fmt.Errorf("StackKit rollout events exceed the transport limit")
		}
		var identity struct {
			Time   time.Time `json:"time"`
			Phase  string    `json:"phase"`
			Status string    `json:"status"`
		}
		if !json.Valid(event) || json.Unmarshal(event, &identity) != nil || identity.Time.IsZero() || strings.TrimSpace(identity.Phase) == "" || !validRolloutStatus(identity.Status) {
			return fmt.Errorf("StackKit result contains a malformed rollout event")
		}
	}
	return nil
}

// ResultCommandName binds a typed operation to the command identity carried by
// stackkit.command-result/v1. The Agent and every accepting transport share
// this mapping so evidence for one operation cannot satisfy another.
func ResultCommandName(operation agentpb.StackKitOperation) string {
	if name := driveCommandName(operation); name != "" {
		return name
	}
	if name := guardHostCommandName(operation); name != "" {
		return name
	}
	if IsApplicationConnectorOperation(operation) {
		return "stackkit setup connector"
	}
	if IsHomeGraphAdoptionOperation(operation) {
		return "stackkit setup home-graph-adopt"
	}
	if IsHomeGraphSyncOperation(operation) {
		return "stackkit setup home-graph"
	}
	if IsHomeGraphLoxoneImportOperation(operation) {
		return "stackkit setup loxone-import"
	}
	if name := applicationCommandName(operation); name != "" {
		return name
	}
	if IsApplicationStackOperation(operation) || operation == agentpb.StackKitOperation_STACKKIT_OPERATION_OWN_APPLICATION {
		return "stackkit app own"
	}
	if operation == agentpb.StackKitOperation_STACKKIT_OPERATION_OWN_APPLICATION_BACKUP {
		return "stackkit backup run"
	}
	if operation == agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE {
		return "stackkit monitoring reconcile"
	}
	if name := walletItemDeliveryCommandName(operation); name != "" {
		return name
	}
	if name := workloadRelocationCommandName(operation); name != "" {
		return name
	}
	if IsHomeAddressOperation(operation) {
		return homeAddressCommandName
	}
	if IsHomeReachOperation(operation) {
		return homeReachCommandName
	}
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_CONFIGURE:
		return "stackkit use-cases configure"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER:
		// Guard wraps every transfer step in this one envelope; the step's own
		// JSON document travels unredacted inside it.
		return "stackkit backup application-transfer"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_REMOVE:
		return "stackkit remove"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE:
		return "stackkit use-cases upgrade"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE:
		return "stackkit use-cases inspect-update"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE:
		return "stackkit use-cases observe-release"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_INIT:
		return "stackkit init"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VALIDATE:
		return "stackkit validate"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_GENERATE:
		return "stackkit generate"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN:
		return "stackkit plan"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PREPARE_SOURCE_GENERATION:
		return "stackkit kit prepare-source-generation"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY:
		return "stackkit apply"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY:
		return "stackkit verify"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_UPGRADE:
		return "stackkit upgrade"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_DETECT:
		return "stackkit drift detect"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_RECONCILE:
		return "stackkit drift reconcile"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_CLEAR:
		return serviceResultCommandName(operation)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_REMOVE:
		return "stackkit remove"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADDRESS_BIND:
		return "stackkit address bind"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN:
		return "stackkit backup run"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:
		return "stackkit backup status"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE:
		return "stackkit backup configure"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		return "stackkit backup restore"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON:
		return "stackkit backup restore abandon"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE:
		return "stackkit backup restore activate"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		return "stackkit backup restore recover"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_RECIPIENT:
		return "stackkit backup target recipient"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_TARGET_REBIND:
		return "stackkit backup target import"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE_RECIPIENT:
		return "homelab home restore recipient"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_RESTORE:
		return "stackkit backup target restore"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS:
		return "stackkit user owner status"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_ISSUE:
		return "stackkit user owner activate"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST:
		return "stackkit user list"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE:
		return "stackkit user add"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_REMOVE:
		return "stackkit user remove"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_UPDATE_APPS:
		return "stackkit user apps"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT:
		return "stackkit user project"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT:
		return "stackkit advanced trust import"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_FEDERATION_HANDOFF:
		return "stackkit federation handoff"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_CREATE:
		return "stackkit advanced change-set create"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_CHANGE_SET_APPLY:
		return "stackkit advanced change-set apply"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_DRIFT_RECONCILE:
		return "stackkit drift reconcile"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ROLLBACK:
		return "stackkit advanced rollback run"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_RESTORE_DRILL:
		return "stackkit advanced restore-drill run"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST:
		return "stackkit advanced origin-certificate request"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL:
		return "stackkit advanced origin-certificate install"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_PLAN:
		return "stackkit host updates plan"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_APPLY:
		return "stackkit host updates apply"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT:
		return "stackkit host reboot"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_SECURITY_REPAIR:
		return "stackkit host security repair"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_REBIND:
		return "stackkit network rebind"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_STATUS:
		return "stackkit network status"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_INSTALL:
		return "stackkit identity agent-link install"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_AGENT_LINK_REMOVE:
		return "stackkit identity agent-link remove"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP:
		return "stackkit break-glass setup"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE:
		return "stackkit break-glass acknowledge"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE:
		return "stackkit break-glass write"
	default:
		return ""
	}
}

// BackupRunEvidence is the minimum native-v2 snapshot identity the control
// plane admits after the Agent attests the pinned CLI's locally verified bytes.
type BackupRunEvidence struct {
	SnapshotAnchorID string
	OperationID      string
	OwnerRef         string
	PlanHash         string
	// WarningReason names what a backup made from the last finished Apply leaves
	// open (RetainedBackupWarning).
	WarningReason string
}

// BackupRestoreEvidence is the staged-restore identity admitted for managed
// rollout promotion after the authenticated Agent binds the locally verified
// pinned-CLI evidence. Activation is intentionally absent: the drill proves
// recoverability in isolated staging without replacing live volumes.
type BackupRestoreEvidence struct {
	RestoreResultID  string
	SnapshotAnchorID string
	OperationID      string
	OwnerRef         string
	PlanHash         string
	VerifiedAt       time.Time
}

type backupAuthorityLineage struct {
	Binding struct {
		PlanHash string `json:"planHash"`
	} `json:"binding"`
}

// requirePinnedCLIEvidenceAttestation verifies only the authority Homelab
// actually owns: an authenticated Agent attestation bound to the exact result
// bytes. StackKits verifies the local Owner signature before its pinned CLI
// returns; the Owner public key never leaves that local custody boundary.
func requirePinnedCLIEvidenceAttestation(result *agentpb.StackKitResult) error {
	if result == nil || !result.PinnedCliEvidenceVerified {
		return fmt.Errorf("StackKits result lacks pinned-CLI local evidence attestation")
	}
	digest := sha256.Sum256(result.CommandResultJson)
	want := "sha256:" + hex.EncodeToString(digest[:])
	if strings.TrimSpace(result.PinnedCliEvidenceSha256) != want {
		return fmt.Errorf("StackKits pinned-CLI evidence attestation does not bind the exact result")
	}
	return nil
}

// ParseBackupConfigurationEvidence accepts only a successful owner-bound
// repository configuration for the dispatched configure command.
func ParseBackupConfigurationEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE {
		return fmt.Errorf("successful StackKit backup configuration evidence is required")
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion string `json:"apiVersion"`
			OwnerRef   string `json:"ownerRef"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return fmt.Errorf("decode StackKit backup configuration evidence: %w", err)
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		envelope.Data.APIVersion != "stackkit.local-backup-configuration/v1" || strings.TrimSpace(envelope.Data.OwnerRef) == "" {
		return fmt.Errorf("StackKit backup configuration evidence identity is invalid")
	}
	return nil
}

// ParseBackupRunEvidence rejects a successful-looking snapshot result unless
// its operation and current plan match the dispatched typed command.
func ParseBackupRunEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (BackupRunEvidence, error) {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RUN {
		return BackupRunEvidence{}, fmt.Errorf("successful StackKit backup run evidence is required")
	}
	if err := requirePinnedCLIEvidenceAttestation(result); err != nil {
		return BackupRunEvidence{}, err
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion  string                 `json:"apiVersion"`
			ID          string                 `json:"id"`
			OwnerRef    string                 `json:"ownerRef"`
			OperationID string                 `json:"operationId"`
			Lineage     backupAuthorityLineage `json:"lineage"`
			Warning     struct {
				ReasonCode string `json:"reasonCode"`
			} `json:"warning"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return BackupRunEvidence{}, fmt.Errorf("decode StackKit backup run evidence: %w", err)
	}
	evidence := BackupRunEvidence{
		SnapshotAnchorID: strings.TrimSpace(envelope.Data.ID),
		OperationID:      strings.TrimSpace(envelope.Data.OperationID),
		OwnerRef:         strings.TrimSpace(envelope.Data.OwnerRef),
		PlanHash:         strings.TrimSpace(envelope.Data.Lineage.Binding.PlanHash),
		WarningReason:    envelope.Data.Warning.ReasonCode,
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		envelope.Data.APIVersion != "stackkit.local-backup-snapshot-anchor/v1" ||
		!specHashPattern.MatchString(evidence.SnapshotAnchorID) || !specHashPattern.MatchString(evidence.PlanHash) || evidence.OwnerRef == "" ||
		evidence.OperationID != strings.TrimSpace(command.CommandId) ||
		(evidence.WarningReason != "" && !RetainedBackupWarning(evidence.WarningReason)) {
		return BackupRunEvidence{}, fmt.Errorf("StackKit backup run evidence identity is invalid")
	}
	if expected := strings.TrimSpace(command.ExpectedPlanHash); expected != "" && evidence.PlanHash != expected {
		return BackupRunEvidence{}, fmt.Errorf("StackKit backup run evidence does not match expected plan")
	}
	return evidence, nil
}

// ParseBackupRestoreEvidence rejects cross-snapshot, cross-operation, or stale
// plan evidence before it can promote a managed rollout to verified.
func ParseBackupRestoreEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (BackupRestoreEvidence, error) {
	if command == nil || result == nil || !result.Success || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE {
		return BackupRestoreEvidence{}, fmt.Errorf("successful StackKit backup restore evidence is required")
	}
	if err := requirePinnedCLIEvidenceAttestation(result); err != nil {
		return BackupRestoreEvidence{}, err
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion           string                 `json:"apiVersion"`
			ID                   string                 `json:"id"`
			OwnerRef             string                 `json:"ownerRef"`
			SnapshotAnchorID     string                 `json:"snapshotAnchorId"`
			OperationID          string                 `json:"operationId"`
			AuthorizationLineage backupAuthorityLineage `json:"authorizationLineage"`
			SnapshotLineage      backupAuthorityLineage `json:"snapshotLineage"`
			RecoveryAnchor       struct {
				SnapshotAnchorID string `json:"snapshotAnchorId"`
				OperationID      string `json:"operationId"`
			} `json:"recoveryAnchor"`
			Request struct {
				SnapshotAnchorID string `json:"snapshotAnchorId"`
				OperationID      string `json:"operationId"`
			} `json:"request"`
			Receipt struct {
				OperationID               string `json:"operationId"`
				RepositoryContentVerified bool   `json:"repositoryContentVerified"`
			} `json:"receipt"`
			Verification struct {
				PlanHash         string    `json:"planHash"`
				ServicesVerified bool      `json:"servicesVerified"`
				VerifiedAt       time.Time `json:"verifiedAt"`
			} `json:"verification"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return BackupRestoreEvidence{}, fmt.Errorf("decode StackKit backup restore evidence: %w", err)
	}
	evidence := BackupRestoreEvidence{
		RestoreResultID:  strings.TrimSpace(envelope.Data.ID),
		SnapshotAnchorID: strings.TrimSpace(envelope.Data.SnapshotAnchorID),
		OperationID:      strings.TrimSpace(envelope.Data.OperationID),
		OwnerRef:         strings.TrimSpace(envelope.Data.OwnerRef),
		PlanHash:         strings.TrimSpace(envelope.Data.AuthorizationLineage.Binding.PlanHash),
		VerifiedAt:       envelope.Data.Verification.VerifiedAt,
	}
	expectedSnapshot := strings.TrimSpace(command.SnapshotAnchorId)
	expectedOperation := strings.TrimSpace(command.CommandId)
	expectedPlan := strings.TrimSpace(command.ExpectedPlanHash)
	snapshotPlan := strings.TrimSpace(envelope.Data.SnapshotLineage.Binding.PlanHash)
	planBound := evidence.PlanHash == expectedPlan && snapshotPlan == expectedPlan
	if expectedPlan == "" {
		// The content-addressed snapshot anchor names what is restored. The
		// node authorizes it from its last signed Apply, whose plan can be
		// newer than the one the snapshot was taken under.
		planBound = specHashPattern.MatchString(evidence.PlanHash) && specHashPattern.MatchString(snapshotPlan)
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		envelope.Data.APIVersion != "stackkit.local-backup-restore-result/v1" ||
		!specHashPattern.MatchString(evidence.RestoreResultID) || evidence.OwnerRef == "" ||
		evidence.SnapshotAnchorID != expectedSnapshot || evidence.OperationID != expectedOperation ||
		!planBound || envelope.Data.Verification.PlanHash != evidence.PlanHash ||
		envelope.Data.RecoveryAnchor.SnapshotAnchorID != expectedSnapshot || envelope.Data.RecoveryAnchor.OperationID != expectedOperation ||
		envelope.Data.Request.SnapshotAnchorID != expectedSnapshot || envelope.Data.Request.OperationID != expectedOperation ||
		envelope.Data.Receipt.OperationID != expectedOperation || !envelope.Data.Receipt.RepositoryContentVerified ||
		!envelope.Data.Verification.ServicesVerified || evidence.VerifiedAt.IsZero() {
		return BackupRestoreEvidence{}, fmt.Errorf("StackKit backup restore evidence does not match dispatched plan, snapshot, and operation authority")
	}
	return evidence, nil
}

// RestoreActivationEvidence projects only a terminal result verified by the
// pinned node CLI. Owner custody and its signature stay on the node.
type RestoreActivationEvidence struct {
	OperationID          string
	RestoreResultID      string
	SafetySnapshotID     string
	PlanHash             string
	ManagedVolumeSetHash string
	OwnerRef             string
	Status               string
	VerifiedAt           time.Time
}

func ParseRestoreActivationEvidence(command *agentpb.StackKitCommand, result *agentpb.StackKitResult) (RestoreActivationEvidence, error) {
	if command == nil || result == nil || !result.Success || !IsRestoreActivationOperation(command.Operation) {
		return RestoreActivationEvidence{}, fmt.Errorf("successful restore activation evidence is required")
	}
	if result.CommandId != command.CommandId || result.ExitCode != 0 {
		return RestoreActivationEvidence{}, fmt.Errorf("restore activation receipt differs from dispatched command")
	}
	if err := requireMatchingRelease(result.Release, command.Release); err != nil {
		return RestoreActivationEvidence{}, err
	}
	if err := requirePinnedCLIEvidenceAttestation(result); err != nil {
		return RestoreActivationEvidence{}, err
	}
	var envelope struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			APIVersion              string `json:"apiVersion"`
			OriginalRecoveryRelease *struct {
				Version  string `json:"version"`
				Platform struct {
					OS   string `json:"os"`
					Arch string `json:"arch"`
				} `json:"platform"`
				ArchiveSHA256      string `json:"archiveSha256"`
				ReleaseIndexSHA256 string `json:"releaseIndexSha256"`
			} `json:"originalRecoveryRelease"`
			OperationID          string `json:"operationId"`
			RestoreResultID      string `json:"restoreResultId"`
			SafetySnapshotID     string `json:"safetySnapshotId"`
			PlanHash             string `json:"planHash"`
			ManagedVolumeSetHash string `json:"managedVolumeSetHash"`
			Status               string `json:"status"`
			Verification         struct {
				APIVersion         string    `json:"apiVersion"`
				OwnerRef           string    `json:"ownerRef"`
				OwnerBindingDigest string    `json:"ownerBindingDigest"`
				PocketIDSubject    string    `json:"pocketIdSubject"`
				PlanHash           string    `json:"planHash"`
				ServicesVerified   bool      `json:"servicesVerified"`
				VerifiedAt         time.Time `json:"verifiedAt"`
			} `json:"verification"`
			Signature struct {
				OwnerRef string `json:"ownerRef"`
				KeyID    string `json:"keyId"`
				Value    string `json:"value"`
			} `json:"signature"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.CommandResultJson, &envelope); err != nil {
		return RestoreActivationEvidence{}, err
	}
	d := envelope.Data
	if original := command.OriginalRecoveryRelease; original != nil {
		proof := d.OriginalRecoveryRelease
		if proof == nil || proof.Version != original.Version || proof.Platform.OS != original.PlatformOs || proof.Platform.Arch != original.PlatformArch ||
			proof.ArchiveSHA256 != original.ArchiveSha256 || proof.ReleaseIndexSHA256 != original.ReleaseIndexSha256 {
			return RestoreActivationEvidence{}, fmt.Errorf("recovery evidence differs from the original verified release")
		}
	} else if d.OriginalRecoveryRelease != nil {
		return RestoreActivationEvidence{}, fmt.Errorf("unexpected historical release recovery evidence")
	}
	if envelope.SchemaVersion != CommandResultVersion || envelope.Command != ResultCommandName(command.Operation) || envelope.Status != "success" ||
		d.APIVersion != "stackkit.restore-activation-result/v1" || d.OperationID != command.ActivationOperationId ||
		d.RestoreResultID != command.RestoreResultId || !specHashPattern.MatchString(d.RestoreResultID) ||
		d.PlanHash != command.ExpectedPlanHash || !specHashPattern.MatchString(d.PlanHash) ||
		!specHashPattern.MatchString(d.SafetySnapshotID) || !specHashPattern.MatchString(d.ManagedVolumeSetHash) ||
		(d.Status != "activated" && d.Status != "recovered") ||
		d.Verification.APIVersion != "stackkit.local-backup-restore-verification/v1" || d.Verification.OwnerRef == "" ||
		d.Signature.OwnerRef != d.Verification.OwnerRef || d.Signature.KeyID == "" || d.Signature.Value == "" ||
		!specHashPattern.MatchString(d.Verification.OwnerBindingDigest) || d.Verification.PocketIDSubject == "" ||
		d.Verification.PlanHash != d.PlanHash || !d.Verification.ServicesVerified || d.Verification.VerifiedAt.IsZero() {
		return RestoreActivationEvidence{}, fmt.Errorf("restore activation evidence differs from original operation, result, plan or verified owner")
	}
	return RestoreActivationEvidence{OperationID: d.OperationID, RestoreResultID: d.RestoreResultID, SafetySnapshotID: d.SafetySnapshotID, PlanHash: d.PlanHash, ManagedVolumeSetHash: d.ManagedVolumeSetHash, OwnerRef: d.Verification.OwnerRef, Status: d.Status, VerifiedAt: d.Verification.VerifiedAt}, nil
}

func serviceResultCommandName(operation agentpb.StackKitOperation) string {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_START:
		return "service_start"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_STOP:
		return "service_stop"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_RESTART:
		return "service_restart"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS:
		return "service_logs"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_SEED:
		return "service_pilot_log_seed"
	case agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_PILOT_LOG_CLEAR:
		return "service_pilot_log_clear"
	default:
		return ""
	}
}

func requireMatchingRelease(actual, expected *agentpb.StackKitReleasePin) error {
	if actual == nil || expected == nil || actual.Version != expected.Version || actual.PlatformOs != expected.PlatformOs || actual.PlatformArch != expected.PlatformArch || actual.ArchiveSha256 != expected.ArchiveSha256 || actual.ReleaseIndexSha256 != expected.ReleaseIndexSha256 {
		return fmt.Errorf("StackKit result release does not match dispatched release")
	}
	return nil
}

// ValidRolloutStatus admits the stackkit.rollout-event/v1 statuses: the
// lifecycle statuses plus the per-stack statuses of the Advanced phases.
func ValidRolloutStatus(status string) bool {
	return validRolloutStatus(status)
}

func validRolloutStatus(status string) bool {
	switch status {
	case "started", "running", "succeeded", "completed", "failed", "skipped",
		"converged", "drifted", "pending_root", "other_host":
		return true
	default:
		return false
	}
}

// IsMutatingCommand distinguishes receipt recovery from a scheduled check
// that may renew an existing generation. Only a signed observation of the
// original enrollment can proceed while a host change is still unresolved.
func IsMutatingCommand(command *agentpb.StackKitCommand) bool {
	if command == nil {
		return true
	}
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY && command.DryRun {
		return false
	}
	return IsMutatingOperation(command.Operation)
}

// IsMutatingOperation reports whether an operation can change the host, its
// workloads or StackKits state. Only operations that observe are read-only;
// every other value, including one added later, is treated as mutating so a
// new operation fails closed under the Guard execution fence.
func IsMutatingOperation(operation agentpb.StackKitOperation) bool {
	switch operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE, agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE:
		return false
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VALIDATE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_HOME_GRAPH_LOXONE_IMPORT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_VERIFY,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIFT_DETECT,
		agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_SERVICE_LOGS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_NETWORK_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UPDATE_PLAN,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_PROCESSES,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_LIST_CONTAINERS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_PACKAGES,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_LIST,
		agentpb.StackKitOperation_STACKKIT_OPERATION_DRIVE_STATUS,
		agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_STATUS:
		return false
	default:
		return true
	}
}
