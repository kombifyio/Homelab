package stackkitcommand

import (
	"encoding/json"
	"fmt"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"regexp"
	"strings"
)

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

// ValidServiceLogCursor accepts the first page or a cursor emitted by servicecontrol.
func ValidServiceLogCursor(cursor string) bool {
	return cursor == "" || specHashPattern.MatchString(cursor)
}

func validateServiceLogsCommand(command *agentpb.StackKitCommand) error {
	if err := validateServiceKey(command); err != nil {
		return err
	}
	if command.LogTail < 1 || command.LogTail > 200 {
		return fmt.Errorf("StackKit service log_tail must be between 1 and 200")
	}
	if !ValidServiceLogCursor(command.LogCursor) {
		return fmt.Errorf("StackKit service log cursor is invalid")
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
