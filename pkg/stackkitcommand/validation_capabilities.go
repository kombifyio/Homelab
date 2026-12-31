package stackkitcommand

import (
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"strings"
	"time"
)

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
	HostRuntimePrepareCapability,
	ApplicationTransferPresignedRelayCapability,
	GuardTerminalCapability,
	DrivesCapability,
	HomeAddressCapability,
	HomeAddressAppHostsCapability,
	HomeReachCapability,
	// The Modern Homelab preflight reads the hand-off, link and member join
	// capabilities from the stored heartbeat list before a rollout touches a host.
	FederationHandoffCapability,
	OwnerRecoveryCapability,
	// Homelab reads it before it numbers a confirmation of the assistant link.
	AgentLinkAttemptCapability,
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

// ConfirmAccessCapability is reported by a Guard that measured, in the signed
// executable of the release installed on its server, the command with which the
// owner proves a login of their own (`stackkit host security confirm-access`).
const ConfirmAccessCapability = "stackkit.host.confirm-access.v1"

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
		switch step := ownApplicationStep(command); {
		case step == OwnApplicationTrial:
			required = append(required, OwnApplicationTrialCapability)
		case OwnApplicationStepCreates(step):
			required = append(required, OwnApplicationCreateCapability)
		default:
			required = append(required, OwnApplicationCapability)
		}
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
	if IsApplicationTailoringOperation(command.GetOperation()) {
		required = append(required, ApplicationTailoringCapability)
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
	if command != nil && (IsApplicationConnectorOperation(command.Operation) || IsHomeGraphSyncOperation(command.Operation) || IsHomeGraphAdoptionOperation(command.Operation)) {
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
		if AgentLinkRequestAttempt(command.AgentLinkRequest) != 0 {
			required = append(required, AgentLinkAttemptCapability)
		}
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
		} else if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_RUNTIME_PREPARE {
			required = append(required, HostRuntimePrepareCapability)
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
	if command != nil && (IsHomeGraphSyncOperation(command.Operation) || IsHomeGraphAdoptionOperation(command.Operation)) {
		required = append(required, HomeGraphInstallationCapability)
	}
	if command != nil && IsHomeGraphSyncOperation(command.Operation) && HomeGraphSyncNeedsAreaRemoval(command.HomeGraphSyncRequest) {
		required = append(required, HomeGraphAreaRemovalCapability)
	}
	if command != nil && IsDriveOperation(command.Operation) {
		required = append(required, DrivesCapability)
	}
	if command != nil && IsHomeAddressOperation(command.Operation) {
		required = append(required, HomeAddressCapability)
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_OPEN &&
			ReleaseAtLeast(command.GetRelease().GetVersion(), MinHomeAddressAppHostsRelease) {
			required = append(required, HomeAddressAppHostsCapability)
		}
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
	case agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE, agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE,
		agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TAILOR_PREVIEW:
		return false
	case agentpb.StackKitOperation_STACKKIT_OPERATION_VALIDATE,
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
