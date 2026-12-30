package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"strings"
	"time"
)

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
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_UNIT_JOURNAL,
			agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE:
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
	if IsApplicationTailoringOperation(operation) {
		return applicationTailoringCommandName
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
