package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitLifecycleApplicationUpdate moves one StackKits-managed application to
// a newer upstream release (owner decision D-2026-11-12-06): the node runs
// `stackkit use-cases upgrade <use case> --to <version> --digest <digest>
// --capability <file> [--accept-untested] --apply --owner-approve --json` under
// the exact application-release.update capability, which checkpoints the
// application's data, moves only that application and rolls it back to the
// prior release and data when generate, apply or verify fails.
const StackKitLifecycleApplicationUpdate = "application_update"

// ApplicationUpdateResultField is the job result field that states what the
// node did: updated, rolled_back, rollback_failed or refused, with the CLI's
// reason code and the prior and target release.
const ApplicationUpdateResultField = "application_update_outcome"

// Application update outcomes as the StackKits CLI names them.
const (
	ApplicationUpdateUpdated        = "updated"
	ApplicationUpdateRolledBack     = "rolled_back"
	ApplicationUpdateRollbackFailed = "rollback_failed"
	ApplicationUpdateRefused        = "refused"
)

// Stages of a forced application update failure (StackKits
// applicationRelease.testFault.stage): verify fails the update after its live
// verify passed, so the real rollback runs; rollback also fails that rollback
// after the prior data is restored, so the node reports rollback_failed.
const (
	ApplicationTestFaultVerify   = "verify"
	ApplicationTestFaultRollback = "rollback"
)

// ValidApplicationTestFault reports whether stage names a forced failure.
func ValidApplicationTestFault(stage string) bool {
	return stage == ApplicationTestFaultVerify || stage == ApplicationTestFaultRollback
}

// Outcomes of a finalize (application-release.finalize): the retained data is
// removed, or the node refused or did not finish (nothing is inferred; the
// call can be repeated).
const (
	ApplicationUpdateFinalized      = "finalized"
	ApplicationUpdateFinalizeFailed = "finalize_failed"
)

// applicationReleaseStepSucceeded is the outcome a successful release step
// reports: the update updated, a requested rollback rolled_back, a finalize
// finalized.
func applicationReleaseStepSucceeded(step string) string {
	switch step {
	case stackkitcommand.ApplicationReleaseStepRollback:
		return ApplicationUpdateRolledBack
	case stackkitcommand.ApplicationReleaseStepFinalize:
		return ApplicationUpdateFinalized
	}
	return ApplicationUpdateUpdated
}

// ApplicationUpdateUnresolved is Homelab's own outcome when the node's
// answer is missing: the update may have run, rolled back or failed there.
const ApplicationUpdateUnresolved = "unresolved"

func applicationUpdateUnresolvedResult(req StackKitLifecycleRequest) map[string]interface{} {
	return map[string]interface{}{
		"schema_version": "homelab.stackkit-lifecycle-result/v1", "kit_deployment_id": req.StackID, "operation": req.Operation,
		"agent_id": req.AgentID, "success": false, "service_action_receipt": StackKitServiceActionReceipt(req),
		ApplicationUpdateResultField: map[string]interface{}{"result": ApplicationUpdateUnresolved, "reason_code": "node_outcome_unknown"},
	}
}

// applicationUpdateCommandTimeout bounds the node command: the CLI bounds the
// whole update, rollback included, at 30 minutes.
const applicationUpdateCommandTimeout = 35 * time.Minute

func validateApplicationUpdateRequest(req *StackKitLifecycleRequest) error {
	if !req.OwnerApproved || req.DryRun || req.Offline {
		return fmt.Errorf("application_update requires explicit Owner approval and runs for real")
	}
	if req.ServiceID == "" || req.DurableJobID == "" {
		return fmt.Errorf("application_update requires its durable service action identity")
	}
	if !stackkitcommand.ValidApplicationReleaseStep(req.ApplicationReleaseStep) {
		return fmt.Errorf("application_update release step must be empty, rollback or finalize")
	}
	if req.ApplicationReleaseStep != "" {
		// Closing a release operation names the use case and the operation
		// the update returned, nothing of a new release.
		if req.ApplicationVersion != "" || req.ApplicationDigest != "" || req.AcceptUntested || req.ApplicationTestFault != "" ||
			!stackkitcommand.ValidApplicationReleaseOperationID(req.ApplicationOperationID) || !stackkitcommand.ValidApplicationUseCase(req.UseCase) {
			return fmt.Errorf("application_update %s requires a use case slug and a release operation ID only", req.ApplicationReleaseStep)
		}
		return nil
	}
	if req.ApplicationOperationID != "" {
		return fmt.Errorf("application_update names no release operation")
	}
	if !stackkitcommand.ValidApplicationUpdateTarget(req.UseCase, req.ApplicationVersion, req.ApplicationDigest) {
		return fmt.Errorf("application_update requires a use case slug, a release tag and a sha256 digest")
	}
	if err := admitApplicationTestFault(*req); err != nil {
		return err
	}
	return nil
}

// admitApplicationTestFault repeats the route's boundary where the capability
// is signed: a forced failure is issued only for a named test identity in its
// test tenant, whichever path enqueued the job.
func admitApplicationTestFault(req StackKitLifecycleRequest) error {
	if req.ApplicationTestFault == "" {
		return nil
	}
	if !ValidApplicationTestFault(req.ApplicationTestFault) {
		return fmt.Errorf("application_update test fault must be %s or %s", ApplicationTestFaultVerify, ApplicationTestFaultRollback)
	}
	if !testidentity.IsFixtureCaller(req.OwnerID, req.TenantID) {
		return fmt.Errorf("application_update test fault is only issued for a test identity in a test tenant")
	}
	return nil
}

func applicationUpdateFieldsPresent(req StackKitLifecycleRequest) bool {
	return req.UseCase != "" || req.ApplicationVersion != "" || req.ApplicationDigest != "" || req.AcceptUntested || req.ApplicationTestFault != "" ||
		req.ApplicationReleaseStep != "" || req.ApplicationOperationID != ""
}

// requireApplicationUpdateRelease refuses the update, rollback or finalize
// before dispatch on a pinned StackKits release whose catalog does not
// dispatch its operation (application-release.update, .rollback, .finalize).
func requireApplicationUpdateRelease(release stackkitrelease.Release, step string) error {
	operation := stackkitcommand.ApplicationReleaseCatalogOperation(step)
	catalog, err := release.AdvancedOperations()
	if err == nil {
		err = catalog.Dispatchable(operation)
	}
	if err != nil {
		return fmt.Errorf("this application release step needs a StackKits release that dispatches %s; this installation pins %s: %w", operation, release.Receipt().Version, err)
	}
	return nil
}

// issueApplicationUpdateCapability mints the one application-release.update
// capability of this update: the deployment's StackKit stack and local Owner
// from its trust binding, and exactly the admitted use case, release tag,
// digest and tested or untested kind, valid for at most 15 minutes.
func issueApplicationUpdateCapability(ctx context.Context, issuer AdvancedIssuer, req StackKitLifecycleRequest) (advancedissuer.Capability, error) {
	if req.ApplicationReleaseStep != "" {
		// A rollback or finalize acts only inside the owner-signed record of
		// its operation and takes the Owner's approval, no capability.
		return advancedissuer.Capability{}, nil
	}
	if issuer == nil {
		return advancedissuer.Capability{}, advancedissuer.ErrUnavailable
	}
	binding, err := issuer.TrustBindingFor(ctx, req.TenantID, req.StackID)
	if err != nil {
		return advancedissuer.Capability{}, fmt.Errorf("managed deployment has no Advanced trust binding; run advanced_trust_import: %w", err)
	}
	stackID := firstNonEmpty(binding.StackID, req.StackKitInstanceID)
	if stackID == "" {
		return advancedissuer.Capability{}, fmt.Errorf("managed deployment has no StackKit stack id for its application update capability")
	}
	if err := admitApplicationTestFault(req); err != nil {
		return advancedissuer.Capability{}, err
	}
	scope := &wire.ApplicationRelease{
		ReleaseKind: stackkitcommand.ApplicationUpdateReleaseKind(req.AcceptUntested), TargetDigest: req.ApplicationDigest,
		TargetRelease: req.ApplicationVersion, UseCaseRef: req.UseCase,
	}
	if req.ApplicationTestFault != "" {
		// Signed into the capability: the node reads the stage only from the
		// verified grant and refuses one its local caller names.
		scope.TestFault = &wire.ApplicationReleaseTestFault{Stage: req.ApplicationTestFault}
	}
	return issuer.Issue(ctx, advancedissuer.Request{
		TenantID: req.TenantID, DeploymentID: req.StackID, StackID: stackID, OwnerRef: binding.OwnerRef,
		Operations: []string{advancedissuer.OperationApplicationReleaseUpdate}, TTL: advancedissuer.DefaultTTL,
		ApplicationRelease: scope,
	})
}

// applicationUpdateOutcome projects the CLI's
// stackkit.application-update-result/v1 (inside the command result envelope)
// into the compact outcome the job reports, and for a finalize its
// stackkit.application-release-result/v1. It never infers an outcome from
// stderr: without that document it returns nil, except for a finalize the
// node reported as failed, which is finalize_failed (nothing to repeat
// differently: the call is repeated).
func applicationUpdateOutcome(step string, commandResult map[string]interface{}, success bool) map[string]interface{} {
	if step == stackkitcommand.ApplicationReleaseStepFinalize {
		return applicationFinalizeOutcome(commandResult, success)
	}
	document := findApplicationUpdateResult(commandResult, stackkitcommand.ApplicationUpdateResultAPIVersion, 0)
	if document == nil {
		return nil
	}
	outcome := strings.TrimSpace(stringFromInterface(document["update_outcome"]))
	switch outcome {
	case ApplicationUpdateUpdated, ApplicationUpdateRolledBack, ApplicationUpdateRollbackFailed, ApplicationUpdateRefused:
	default:
		return nil
	}
	projected := map[string]interface{}{"result": outcome}
	for _, key := range []string{"reason_code", "operation_id", "workload_ref", "operation_state", "open_operation_id", "open_operation_state"} {
		if value := strings.TrimSpace(stringFromInterface(document[key])); value != "" {
			projected[key] = value
		}
	}
	if tested, ok := document["target_tested"].(bool); ok {
		projected["target_tested"] = tested
	}
	for _, key := range []string{"prior", "target"} {
		release, _ := document[key].(map[string]interface{})
		if version := strings.TrimSpace(stringFromInterface(release["version"])); version != "" {
			projected[key] = map[string]interface{}{"version": version, "digest": strings.TrimSpace(stringFromInterface(release["digest"]))}
		}
	}
	if next := applicationReleaseNextActions(projected); len(next) != 0 {
		projected["next_actions"] = next
	}
	return projected
}

// applicationReleaseNextActions names the service actions that close the
// release operation an outcome leaves open, with the operation_id they take:
// an updated application can be accepted or rolled back, a failed rollback
// repeated, and an update refused by an open operation names that one.
func applicationReleaseNextActions(projected map[string]interface{}) []interface{} {
	state := stringFromInterface(projected["operation_state"])
	switch {
	case projected["result"] == ApplicationUpdateUpdated && state == "checkpointed":
		return []interface{}{"accept_update", "rollback_update"}
	case projected["result"] == ApplicationUpdateRollbackFailed && stringFromInterface(projected["operation_id"]) != "" && state != "finalized" && state != "abandoned":
		return []interface{}{"rollback_update"}
	case stringFromInterface(projected["open_operation_id"]) != "":
		if stringFromInterface(projected["open_operation_state"]) == "checkpointed" {
			return []interface{}{"accept_update", "rollback_update"}
		}
		return []interface{}{"rollback_update"}
	}
	return nil
}

// applicationFinalizeOutcome projects a finalize: finalized only when the
// node's release result names the record finalized.
func applicationFinalizeOutcome(commandResult map[string]interface{}, success bool) map[string]interface{} {
	document := findApplicationUpdateResult(commandResult, stackkitcommand.ApplicationReleaseResultAPIVersion, 0)
	if document == nil {
		if success {
			return nil
		}
		return map[string]interface{}{"result": ApplicationUpdateFinalizeFailed}
	}
	projected := map[string]interface{}{"result": ApplicationUpdateFinalizeFailed}
	if success && strings.TrimSpace(stringFromInterface(document["state"])) == stackkitcommand.ApplicationReleaseFinalizedState {
		projected["result"] = ApplicationUpdateFinalized
	}
	for wire, key := range map[string]string{"operationId": "operation_id", "workloadRef": "workload_ref", "state": "operation_state"} {
		if value := strings.TrimSpace(stringFromInterface(document[wire])); value != "" {
			projected[key] = value
		}
	}
	for wire, key := range map[string]string{"priorRelease": "prior", "targetRelease": "target"} {
		if version := strings.TrimSpace(stringFromInterface(document[wire])); version != "" {
			projected[key] = map[string]interface{}{"version": version}
		}
	}
	return projected
}

func findApplicationUpdateResult(value interface{}, apiVersion string, depth int) map[string]interface{} {
	if depth > 4 {
		return nil
	}
	typed, ok := value.(map[string]interface{})
	if !ok {
		return nil
	}
	if stringFromInterface(typed["apiVersion"]) == apiVersion {
		return typed
	}
	for _, key := range []string{"data", "result"} {
		if found := findApplicationUpdateResult(typed[key], apiVersion, depth+1); found != nil {
			return found
		}
	}
	if output := strings.TrimSpace(stringFromInterface(typed["output"])); strings.HasPrefix(output, "{") && len(output) <= 1<<20 {
		var parsed map[string]interface{}
		if json.Unmarshal([]byte(output), &parsed) == nil {
			return findApplicationUpdateResult(parsed, apiVersion, depth+1)
		}
	}
	return nil
}
