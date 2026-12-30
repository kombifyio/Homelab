package stackkitcommand

import (
	"fmt"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"strings"
)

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
	if IsOwnerRecoveryOperation(command.Operation) || IsApplicationOperation(command.Operation) || IsApplicationStackOperation(command.Operation) || IsApplicationConnectorOperation(command.Operation) || IsHomeGraphSyncOperation(command.Operation) || IsHomeGraphAdoptionOperation(command.Operation) || IsOwnApplicationOperation(command.Operation) || IsApplicationTailoringOperation(command.Operation) {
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
