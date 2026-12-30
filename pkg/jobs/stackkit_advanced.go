package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Internal step names of the Advanced lifecycle operations. They are not
// operator operations: the operator asks for advanced_change_set,
// drift_reconcile, rollback or restore_drill and Core dispatches the steps.
const (
	stackKitStepChangeSetCreate = "advanced_change_set_create"
	stackKitStepChangeSetApply  = "advanced_change_set_apply"
	stackKitStepDriftReconcile  = "advanced_drift_reconcile"
	stackKitStepRollback        = "advanced_rollback"
	stackKitStepRestoreDrill    = "advanced_restore_drill"
	// The managed kombify.me origin certificate (ADR-0047): the node returns a
	// CSR, Homelab has Cloudflare issue it, the node installs the result.
	stackKitStepOriginCertificateRequest = "origin_certificate_request"
	stackKitStepOriginCertificateInstall = "origin_certificate_install"

	// StackKitModeAdvanced is the stackkit_mode every managed deployment
	// records: Homelab dispatches Advanced Mode only.
	StackKitModeAdvanced = "advanced"
	// StackKitModeField is the deploy-result and stack-config mode key.
	StackKitModeField = "stackkit_mode"

	advancedResultField     = "advanced_result"
	advancedDenialField     = "advanced_denial"
	stackKitInstanceIDField = "stackkit_instance_id"
	resultModeField         = "mode"
	resultPlanHashField     = "plan_hash"
	resultSnapshotAnchorKey = "snapshot_anchor_id"
	resultActionField       = "action"
	driftStackRoleField     = "role"
	advancedDenialDetailKey = "detail"
	advancedOperationField  = "operation"
	advancedReasonCodeField = "reason_code"
)

// IsAdvancedStackKitLifecycleOperation reports the operator operations Core
// runs as capability-gated Advanced operations.
func IsAdvancedStackKitLifecycleOperation(operation string) bool {
	switch strings.ToLower(strings.TrimSpace(operation)) {
	case StackKitLifecycleAdvancedChangeSet, StackKitLifecycleDriftReconcile,
		StackKitLifecycleRollback, StackKitLifecycleRestoreDrill, StackKitLifecyclePublicTLSRepair:
		return true
	default:
		return false
	}
}

// AdvancedOperationDeniedError is a StackKits admission denial
// (stackkit.operation-denial/v1). The job fails with its reason code.
type AdvancedOperationDeniedError struct {
	Operation  string
	ReasonCode string
	Message    string
}

func (e *AdvancedOperationDeniedError) Error() string {
	return fmt.Sprintf("StackKits denied Advanced operation %s: %s", e.Operation, e.ReasonCode)
}

// AdvancedOperationUnavailableError reports an operation the pinned
// release's catalog does not list as available. Core refuses to dispatch it.
type AdvancedOperationUnavailableError struct {
	Operation string
	Err       error
}

func (e *AdvancedOperationUnavailableError) Error() string {
	return fmt.Sprintf("Advanced operation %s is not dispatchable: %v", e.Operation, e.Err)
}

func (e *AdvancedOperationUnavailableError) Unwrap() error { return e.Err }

// AdvancedPrerequisiteError reports a managed rollout whose Advanced
// prerequisite is missing: the pinned release's own operations catalog or the
// installation's Advanced issuer. Every Homelab-managed deployment runs
// Advanced Mode, so the rollout fails closed; there is no Standard fallback.
type AdvancedPrerequisiteError struct {
	Prerequisite string
	Err          error
}

func (e *AdvancedPrerequisiteError) Error() string {
	return fmt.Sprintf("managed rollout requires Advanced Mode, but %s is missing: %v", e.Prerequisite, e.Err)
}

func (e *AdvancedPrerequisiteError) Unwrap() error { return e.Err }

const (
	advancedPrerequisiteCatalog = "the pinned release's Advanced operations catalog"
	advancedPrerequisiteIssuer  = "the Advanced capability issuer"
)

// advancedFailureReason maps an Advanced failure to its structured reason.
func advancedFailureReason(err error) (string, string, bool) {
	var denied *AdvancedOperationDeniedError
	if errors.As(err, &denied) {
		return denied.ReasonCode, denied.Operation, true
	}
	var unavailable *AdvancedOperationUnavailableError
	if errors.As(err, &unavailable) {
		return "advanced_operation_unavailable", unavailable.Operation, true
	}
	var prerequisite *AdvancedPrerequisiteError
	if errors.As(err, &prerequisite) {
		return "advanced_prerequisite_missing", "", true
	}
	return "", "", false
}

func advancedResultMap(result stackkitcommand.AdvancedOperationResult) map[string]interface{} {
	out := map[string]interface{}{advancedOperationField: result.Operation, resultStatusField: result.Status}
	if result.ChangeSetID != "" {
		out["change_set_id"] = result.ChangeSetID
		out["change_set_sha256"] = result.ChangeSetSHA256
	}
	if len(result.Report) > 0 {
		var report interface{}
		if json.Unmarshal(result.Report, &report) == nil {
			out["report"] = report
		}
	}
	return out
}

// SavedSetupResultField is the job-result key that says what a rollback did to
// the homelab's saved setup, from which the next rollout and the next change
// start: restored, or kept with the reason.
const SavedSetupResultField = "saved_setup"

const rollbackFromSpecField = "rollback_from_spec_sha256"

// Why a rollback kept the saved setup.
const (
	SavedSetupNotVerified      = "rollback_not_verified"
	SavedSetupChangedMeanwhile = "setup_changed_meanwhile"
	SavedSetupChangeOpen       = "other_change_open"
	SavedSetupAddressChanged   = "address_changed"
	SavedSetupSeveralServers   = "several_servers"
	SavedSetupBaseUnknown      = "saved_setup_unknown"
	// SavedSetupNotRestored: the rollback's job failed while saving it.
	SavedSetupNotRestored = "saved_setup_not_restored"
)

var savedSetupMessages = map[string]string{
	"":                         "The saved setup is back at the state the server runs.",
	SavedSetupNotVerified:      "The server did not confirm the rollback. The saved setup was not changed.",
	SavedSetupChangedMeanwhile: "The server is back at the earlier state. The saved setup was changed during the rollback and was kept with the undone change. Homelab applies it only after the owner confirms it.",
	SavedSetupChangeOpen:       "The server is back at the earlier state. Another change of this homelab is still open, so the saved setup was kept with the undone change. Homelab applies it only after the owner confirms it.",
	SavedSetupAddressChanged:   "The server is back at the earlier state, from before the homelab's address changed. The saved setup was kept with the undone change. Homelab applies it only after the owner confirms it.",
	SavedSetupSeveralServers:   "This server is back at the earlier state. The saved setup covers several servers and was kept with the undone change. Homelab applies it only after the owner confirms it.",
	SavedSetupBaseUnknown:      "The server is back at the earlier state. This rollback started before an update of Homelab, so the saved setup was kept with the undone change. Homelab applies it only after the owner confirms it.",
	SavedSetupNotRestored:      "The server is back at the earlier state, but the saved setup could not be updated and still contains the undone change. Homelab applies it only after the owner confirms it, or run the rollback again.",
}

// SavedSetupMessage says why a rollback kept the saved setup.
func SavedSetupMessage(reason string) string { return savedSetupMessages[reason] }

func savedSetupOutcome(kept string) map[string]interface{} {
	if kept == "" {
		return map[string]interface{}{resultStatusField: "restored", advancedDenialDetailKey: savedSetupMessages[kept]}
	}
	return map[string]interface{}{resultStatusField: "kept", advancedReasonCodeField: kept, advancedDenialDetailKey: savedSetupMessages[kept]}
}

// driftReportMap projects a stackkit.drift-report/v1 for job results: the
// combined status, one entry per Terramate stack and, where the node has some,
// one per own application.
func driftReportMap(report stackkitcommand.DriftReport) map[string]interface{} {
	stacks := make([]interface{}, 0, len(report.Stacks))
	for _, stack := range report.Stacks {
		entry := map[string]interface{}{
			stackIDField: stack.StackID, driftStackRoleField: stack.Role, "module_ref": stack.ModuleRef,
			resultStatusField: stack.Status, "runtime_root": stack.RuntimeRoot,
		}
		if stack.PlanExit != nil {
			entry["plan_exit_code"] = *stack.PlanExit
		}
		stacks = append(stacks, entry)
	}
	projected := map[string]interface{}{
		resultStatusField: report.Status, resultModeField: report.Mode, "generation_target": report.GenerationTarget,
		"has_drift": report.HasDrift, "stacks": stacks,
	}
	if len(report.OwnApplications) > 0 {
		applications := make([]interface{}, 0, len(report.OwnApplications))
		for _, application := range report.OwnApplications {
			entry := map[string]interface{}{"name": application.Name, resultStatusField: application.Status}
			if application.Code != "" {
				entry[advancedReasonCodeField] = application.Code
			}
			applications = append(applications, entry)
		}
		projected["own_applications"] = applications
	}
	return projected
}
