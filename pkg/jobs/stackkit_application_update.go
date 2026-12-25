package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitLifecycleApplicationUpdate moves one StackKits-managed application to
// a newer upstream release (owner decision D-2026-11-12-06). The signed
// application-release.update scope and typed command distinguish Owner
// approval from a tested policy update. The node checkpoints the data and
// rolls back the release and data when generate, apply or verify fails.
//
// With ApplicationComponentRef it moves the data of that application's database
// or cache to another version instead (application-release.database-move), on
// the Owner's approval only and under the same outcomes and closing steps.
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

// ApplicationUpdateDataNotSaved is the reason of an update that did not start
// because the node could not save the application's data first.
const ApplicationUpdateDataNotSaved = "checkpoint_failed"

// The node released an incomplete checkpoint and restarted the unchanged
// application, so the new version never ran.
const applicationReleaseAbandoned = "abandoned"

// ApplicationUpdateUnresolved is Homelab's own outcome when the node's
// answer is missing: the update may have run, rolled back or failed there.
const ApplicationUpdateUnresolved = "unresolved"

func applicationUpdateUnresolvedResult(req StackKitLifecycleRequest) map[string]interface{} {
	return applicationUpdateFailureResult(req, ApplicationUpdateUnresolved, "node_outcome_unknown")
}

// applicationUpdateInterruptedResult is the outcome of an update that was cut off
// on the server. The Guard says afterwards whether it took the update back, and
// names the release operation the owner can act on. An automatic update keeps
// its claim until the server's own observation settles it.
func applicationUpdateInterruptedResult(req StackKitLifecycleRequest, cause error) map[string]interface{} {
	result := applicationUpdateUnresolvedResult(req)
	returned, ok := stackkitcommand.ParseReleaseReturn(cause.Error())
	if !ok {
		return result
	}
	outcome := map[string]interface{}{
		"result": ApplicationUpdateRolledBack, "reason_code": "application_update_interrupted", operationIDField: returned.OperationID,
		"prior": map[string]interface{}{"version": returned.PriorRelease},
	}
	if returned.Failure != "" {
		outcome["result"], outcome["reason_code"] = ApplicationUpdateRollbackFailed, returned.Failure
	}
	if req.AutomaticPolicyAuthorized {
		outcome["result"], outcome["reason_code"] = ApplicationUpdateUnresolved, "node_outcome_unknown"
	}
	if req.ApplicationVersion != "" {
		outcome["target"] = map[string]interface{}{"version": req.ApplicationVersion}
	}
	if next := applicationReleaseNextActions(outcome); len(next) != 0 {
		outcome["next_actions"] = next
	}
	result[ApplicationUpdateResultField] = outcome
	return result
}

func applicationUpdateFailureResult(req StackKitLifecycleRequest, result, reason string) map[string]interface{} {
	return map[string]interface{}{
		"schema_version": "homelab.stackkit-lifecycle-result/v1", "kit_deployment_id": req.StackID, "operation": req.Operation,
		"agent_id": req.AgentID, "success": false, "service_action_receipt": StackKitServiceActionReceipt(req),
		ApplicationUpdateResultField: map[string]interface{}{"result": result, "reason_code": reason},
	}
}

// A pre-checkpoint refusal has no operation. After admission the node must
// identify this signed grant, workload and tested release, even on rollback.
// A contradictory or unrelated result cannot release the workload fence.
func verifiedAutomaticUpdateOutcome(req StackKitLifecycleRequest, normalized map[string]interface{}, success bool, startedUnix, finishedUnix int64) (string, string) {
	raw, _ := normalized["command_result"].(map[string]interface{})
	doc := findApplicationUpdateResult(raw, stackkitcommand.ApplicationUpdateResultAPIVersion, 0)
	outcome, _ := doc["update_outcome"].(string)
	reason, _ := doc["reason_code"].(string)
	if !success && outcome == ApplicationUpdateRefused && strings.TrimSpace(reason) != "" &&
		doc["operation_id"] == nil && doc["capability_id"] == nil {
		return outcome, reason
	}
	target, _ := doc["target"].(map[string]interface{})
	op, _ := doc["operation_id"].(string)
	// Automatic recovery preserves the failed update's exit status, even
	// when the previous image is healthy again. Only a forward update
	// succeeds as a command. An owner-requested rollback follows another path.
	validCommandOutcome := success && outcome == ApplicationUpdateUpdated
	abandoned := !success && doc["operation_state"] == applicationReleaseAbandoned
	if !success {
		validCommandOutcome = outcome == ApplicationUpdateRolledBack || outcome == ApplicationUpdateRollbackFailed ||
			abandoned && outcome == ApplicationUpdateRefused
	}
	grant, err := wire.DecodeCapability(req.applicationReleaseCapability)
	if !validCommandOutcome || err != nil || doc["capability_id"] != grant.CapabilityID || doc["workload_ref"] != req.WorkloadRef ||
		!stackkitcommand.ValidApplicationReleaseOperationID(op) || doc["target_tested"] != true ||
		target["digest"] != req.ApplicationDigest || target["version"] != req.ApplicationVersion {
		return ApplicationUpdateUnresolved, "node_outcome_unknown"
	}
	// The signed operation ended before the new version started. Releases differ
	// in what they call it (rolled_back or refused); the state decides.
	if abandoned {
		return ApplicationUpdateRefused, ApplicationUpdateDataNotSaved
	}
	if outcome == ApplicationUpdateUpdated || outcome == ApplicationUpdateRolledBack {
		claim := req.automaticClaim
		runtime, _ := doc["verified_runtime"].(map[string]interface{})
		observedText, _ := runtime["observed_at"].(string)
		observed, timeErr := time.Parse(time.RFC3339Nano, observedText)
		prior, _ := doc["prior"].(map[string]interface{})
		image, _ := runtime["image_digest"].(string)
		platform, _ := runtime["platform_manifest_digest"].(string)
		wantImage, wantPlatform, wantState := req.ApplicationDigest, "", "checkpointed"
		if claim != nil {
			wantPlatform = claim.TargetPlatformManifestDigest
		}
		if outcome == ApplicationUpdateRolledBack && claim != nil {
			wantImage, _ = prior["digest"].(string)
			wantPlatform = claim.ExpectedOldPlatformManifestDigest
			wantState = stackkitcommand.ApplicationReleaseFinalizedState
		}
		// Result timestamps delimit the effect, not the admission deadline: a
		// valid operation can finish after the grant has expired. Unix seconds
		// truncate the end of the observation's final second.
		if claim == nil || doc["operation_state"] != wantState || claim.ID != req.AutomaticPolicyClaimID || claim.WorkloadRef != req.WorkloadRef ||
			claim.TargetIndexDigest != req.ApplicationDigest || claim.ExpectedOldPlatformManifestDigest != req.ExpectedOldPlatformManifestDigest ||
			runtime["apiVersion"] != "stackkit.application-update-runtime/v1" || runtime["capability_id"] != grant.CapabilityID ||
			runtime["operation_id"] != op || runtime["workload_ref"] != req.WorkloadRef || runtime["health"] != "healthy" ||
			!automaticManifestDigestPattern.MatchString(wantImage) || image != wantImage ||
			!automaticManifestDigestPattern.MatchString(wantPlatform) || platform != wantPlatform ||
			timeErr != nil || !strings.HasSuffix(observedText, "Z") || startedUnix <= 0 || finishedUnix < startedUnix ||
			observed.Before(time.Unix(startedUnix, 0)) || !observed.Before(time.Unix(finishedUnix+1, 0)) || observed.After(time.Now().UTC()) ||
			observed.Before(grant.IssuedAtTime()) {
			return ApplicationUpdateUnresolved, "node_outcome_unknown"
		}
		if projected, ok := normalized[ApplicationUpdateResultField].(map[string]interface{}); ok {
			projected["verified_runtime"] = map[string]interface{}{
				"apiVersion": "stackkit.application-update-runtime/v1", "operation_id": op, "workload_ref": req.WorkloadRef,
				"image_digest": image, "platform_manifest_digest": platform, "health": "healthy", "observed_at": observed.UTC().Format(time.RFC3339Nano),
			}
		}
	}
	return outcome, reason
}

// applicationUpdateCommandTimeout bounds the node command: the CLI bounds the
// whole update, rollback included, at 30 minutes. A database move has its own
// bound (stackkitcommand.DatabaseMoveCommandTimeout).
const applicationUpdateCommandTimeout = 35 * time.Minute

var automaticManifestDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func validateApplicationUpdateRequest(req *StackKitLifecycleRequest) error {
	// Exactly one authority admits the update: the Owner's explicit approval
	// or the tenant's automatic update policy. An automatic update never
	// carries OwnerApproved, and neither flag alone is no authority.
	if req.OwnerApproved == req.AutomaticPolicyAuthorized || req.DryRun || req.Offline {
		return fmt.Errorf("application_update requires either explicit Owner approval or automatic policy authorization, never both, and runs for real")
	}
	if req.AutomaticPolicyAuthorized {
		if err := validateAutomaticApplicationUpdate(*req); err != nil {
			return err
		}
	} else if req.AutomaticPolicyClaimID != "" || req.ExpectedOldPlatformManifestDigest != "" || req.AutomaticExecuteBefore != "" {
		return fmt.Errorf("automatic policy fields require automatic policy authorization")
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
		if req.ApplicationVersion != "" || req.ApplicationDigest != "" || req.AcceptUntested || req.ApplicationTestFault != "" || req.ApplicationComponentRef != "" ||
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
	if req.ApplicationComponentRef != "" && (!stackkitcommand.ValidApplicationComponentRef(req.ApplicationComponentRef) || !req.AcceptUntested) {
		return fmt.Errorf("application_update of a database requires its component ID and the acknowledgement of an untested version")
	}
	return admitApplicationTestFault(*req)
}

// validateAutomaticApplicationUpdate holds an automatic update to the plain
// forward update the policy qualified: no untested release, no forced test
// failure, no database move, no rollback or finalize step, and a fully named
// claim fence.
func validateAutomaticApplicationUpdate(req StackKitLifecycleRequest) error {
	if req.ApplicationComponentRef != "" {
		return fmt.Errorf("a database move requires explicit Owner approval")
	}
	if req.AcceptUntested || req.ApplicationTestFault != "" || req.ApplicationReleaseStep != "" {
		return fmt.Errorf("an automatic application_update is a tested forward update only")
	}
	if req.AutomaticPolicyClaimID == "" || req.ManagedRuntimeServerID == "" || req.WorkloadRef == "" {
		return fmt.Errorf("an automatic application_update names its policy claim, server and workload")
	}
	if !automaticManifestDigestPattern.MatchString(req.ExpectedOldPlatformManifestDigest) {
		return fmt.Errorf("an automatic application_update names the expected old platform manifest digest as sha256:<64 hex>")
	}
	if _, err := time.Parse(time.RFC3339, req.AutomaticExecuteBefore); err != nil {
		return fmt.Errorf("an automatic application_update names its execute-before instant as RFC 3339: %w", err)
	}
	return nil
}

// automaticPolicyReasonCode is the refusal reason of an automatic update that
// was not dispatched.
func automaticPolicyReasonCode(err error) string {
	if errors.Is(err, ErrAutomaticPolicyReleaseTooOld) {
		return "stackkits_release_too_old"
	}
	return "automatic_policy_claim_invalid"
}

// ErrAutomaticPolicyReleaseTooOld means the pinned StackKits release does not
// dispatch an automatic policy update.
var ErrAutomaticPolicyReleaseTooOld = errors.New("the pinned StackKits release does not dispatch automatic policy application updates")

// dispatchAutomaticApplicationUpdateClaim gates and consumes the policy claim
// of an automatic update before any capability is issued. The pinned release
// must dispatch the automatic operation, the authority store must exist, and
// the claim must still match this exact update, its old manifest digest and
// its unexpired window, with no per-application release hold.
func dispatchAutomaticApplicationUpdateClaim(ctx context.Context, cfg StackKitLifecycleConfig, release stackkitrelease.Release, req StackKitLifecycleRequest) (appupdateauthority.PolicyClaim, error) {
	if !req.AutomaticPolicyAuthorized || validateApplicationUpdateRequest(&req) != nil {
		return appupdateauthority.PolicyClaim{}, fmt.Errorf("invalid automatic application update: %w", appupdateauthority.ErrNotAuthorized)
	}
	catalog, err := release.AdvancedOperations()
	if err == nil {
		err = stackkitcommand.RequireAutomaticApplicationUpdate(catalog)
	}
	if err != nil {
		return appupdateauthority.PolicyClaim{}, fmt.Errorf("%w: this installation pins %s: %v", ErrAutomaticPolicyReleaseTooOld, release.Receipt().Version, err)
	}
	if cfg.AppUpdateAuthority == nil {
		return appupdateauthority.PolicyClaim{}, fmt.Errorf("automatic application update authority is not configured: %w", appupdateauthority.ErrNotAuthorized)
	}
	deadline, err := time.Parse(time.RFC3339, req.AutomaticExecuteBefore)
	if err != nil || req.AutomaticPolicyClaimID != req.DurableJobID {
		return appupdateauthority.PolicyClaim{}, appupdateauthority.ErrNotAuthorized
	}
	claim, err := cfg.AppUpdateAuthority.VerifyAndDispatchClaim(ctx, appupdateauthority.Dispatch{
		Target: appupdateauthority.Target{TenantID: req.TenantID, StackID: req.StackID, ServerID: req.ManagedRuntimeServerID, ServiceID: req.ServiceID},
		ID:     req.DurableJobID, OwnerID: req.OwnerID, AgentID: req.AgentID, InstanceID: req.StackKitInstanceID, ServiceKey: req.ServiceKey,
		NodeID: req.NodeID, NodeRef: req.NodeRef,
		WorkloadRef: req.WorkloadRef, UseCase: req.UseCase, Kit: req.StackKit, Version: req.ApplicationVersion,
		IndexDigest: req.ApplicationDigest, OldManifest: req.ExpectedOldPlatformManifestDigest, ExecuteBefore: deadline.UTC(),
	})
	if err != nil {
		return appupdateauthority.PolicyClaim{}, fmt.Errorf("automatic application update claim: %w", err)
	}
	if !matchesAutomaticUpdateClaim(req, claim) {
		if claim.ID == req.AutomaticPolicyClaimID && claim.TenantID == req.TenantID {
			_ = cfg.AppUpdateAuthority.RecordOutcome(context.WithoutCancel(ctx), claim.ID, ApplicationUpdateRefused, "automatic_policy_claim_invalid")
		}
		return appupdateauthority.PolicyClaim{}, fmt.Errorf("automatic application update does not match its claim: %w", appupdateauthority.ErrNotAuthorized)
	}
	return claim, nil
}

// automaticAuthorityOutcome maps the node's reported result onto the claim
// outcomes; a missing or unverified result is outcome_unknown, which keeps
// the workload fenced by its own claim, never a tenant-wide breaker.
func automaticAuthorityOutcome(result string) string {
	switch result {
	case ApplicationUpdateUpdated, ApplicationUpdateRolledBack, ApplicationUpdateRollbackFailed, ApplicationUpdateRefused:
		return result
	}
	return "outcome_unknown"
}

// recordAutomaticApplicationUpdateOutcome closes the claim of an automatic
// update with the node's outcome. It reports whether the outcome was stored;
// on failure the claim stays dispatched, which keeps its fence.
func recordAutomaticApplicationUpdateOutcome(ctx context.Context, cfg StackKitLifecycleConfig, req StackKitLifecycleRequest, result, reason string, normalized map[string]interface{}) bool {
	if !req.AutomaticPolicyAuthorized || req.automaticClaim == nil || cfg.AppUpdateAuthority == nil {
		return !req.AutomaticPolicyAuthorized
	}
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if result == ApplicationUpdateUpdated || result == ApplicationUpdateRolledBack {
		// Record only the public projection enriched by verifiedAutomaticUpdateOutcome.
		// A later queue snapshot may never arrive after this transaction commits.
		projection, _ := normalized[ApplicationUpdateResultField].(map[string]any)
		grant, err := wire.DecodeCapability(req.applicationReleaseCapability)
		if err != nil || projection["result"] != result || !matchesAutomaticUpdateClaim(req, *req.automaticClaim) {
			return false
		}
		return cfg.AppUpdateAuthority.RecordVerifiedOutcome(recordCtx, appupdateauthority.VerifiedReceipt{
			Claim: *req.automaticClaim, StackID: req.StackID, ServiceID: req.ServiceID, AgentID: req.AgentID,
			Version: req.ApplicationVersion, CapabilityID: grant.CapabilityID,
			CapabilitySHA256: fmt.Sprintf("sha256:%x", sha256.Sum256(req.applicationReleaseCapability)), Projection: projection,
		}) == nil
	}
	return cfg.AppUpdateAuthority.RecordOutcome(recordCtx, req.automaticClaim.ID, automaticAuthorityOutcome(result), reason) == nil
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
		req.ApplicationComponentRef != "" || req.ApplicationReleaseStep != "" || req.ApplicationOperationID != "" ||
		req.AutomaticPolicyAuthorized || req.AutomaticPolicyClaimID != "" || req.ExpectedOldPlatformManifestDigest != "" || req.AutomaticExecuteBefore != ""
}

// requireApplicationUpdateRelease refuses the update, database move, rollback or
// finalize before dispatch on a pinned StackKits release whose catalog does not
// dispatch its operation (application-release.update, .database-move, .rollback,
// .finalize).
func requireApplicationUpdateRelease(release stackkitrelease.Release, operation string) error {
	catalog, err := release.AdvancedOperations()
	if err == nil {
		err = catalog.Dispatchable(operation)
	}
	if err != nil {
		return fmt.Errorf("this application release step needs a StackKits release that dispatches %s; this installation pins %s: %w", operation, release.Receipt().Version, err)
	}
	return nil
}

// ErrHomeCannotUpdateApplications refuses an application update or database
// move on a home whose installed StackKits release cannot carry it out.
var ErrHomeCannotUpdateApplications = errors.New("this update needs a newer version of your home's software; update the home first; nothing was changed")

// HomeRunsApplicationUpdates reports whether the StackKits release installed on
// the agent's node carries out application updates and database moves. A node
// without a reported or recorded release, or with an unfinished upgrade, does not.
func HomeRunsApplicationUpdates(ctx context.Context, tenantID, agentID string) bool {
	node, _ := ReadNodeStackKitRelease(ctx, tenantID, agentID)
	return node.RunsApplicationUpdates()
}

// RunsApplicationUpdates reports whether the installed release carries out
// application updates and database moves. A Guard that failed to check its
// installation reports no release and keeps the installed one, so the recorded
// release answers then.
func (n NodeStackKitRelease) RunsApplicationUpdates() bool {
	return stackkitcommand.ReleaseAtLeast(n.applicationUpdateRelease(), stackkitcommand.MinApplicationUpdateRelease)
}

// NamesApplications reports whether the installed release updates an added
// application of a use case by its own name.
func (n NodeStackKitRelease) NamesApplications() bool {
	return stackkitcommand.ReleaseAtLeast(n.applicationUpdateRelease(), stackkitcommand.MinApplicationNameRelease)
}

func (n NodeStackKitRelease) applicationUpdateRelease() string {
	if n.Observed == nil && n.Unfinished == "" {
		return stackKitReleaseTagOrEmpty(n.Recorded)
	}
	return n.InstalledVersion()
}

// issueApplicationUpdateCapability mints the one application-release.update
// capability of this update: the deployment's StackKit stack and local Owner
// from its trust binding, and exactly the admitted use case, release tag,
// digest and tested or untested kind, for a database move also its component,
// valid for at most 15 minutes.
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
	ttl := advancedissuer.DefaultTTL
	if req.AutomaticPolicyAuthorized {
		// The capability never outlives the claim's window: it is capped to the
		// time left until the verified claim's execute-before, failing closed
		// when none is left, and carries the claim's fence.
		if req.automaticClaim == nil || !matchesAutomaticUpdateClaim(req, *req.automaticClaim) {
			return advancedissuer.Capability{}, fmt.Errorf("an automatic application update needs its verified policy claim")
		}
		// The central wire uses whole UTC seconds. Round down, never into
		// the next window, and bind only values returned by the authority.
		deadline := req.automaticClaim.ExecuteBefore.UTC().Truncate(time.Second)
		if left := time.Until(deadline); left < time.Second {
			return advancedissuer.Capability{}, fmt.Errorf("the automatic update claim window has passed")
		} else if left < ttl {
			ttl = left
		}
		scope.ExpectedOldPlatformManifestDigest = req.automaticClaim.ExpectedOldPlatformManifestDigest
		scope.ExecuteBefore = deadline.Format(time.RFC3339)
	}
	if req.ApplicationTestFault != "" {
		// Signed into the capability: the node reads the stage only from the
		// verified grant and refuses one its local caller names.
		scope.TestFault = &wire.ApplicationReleaseTestFault{Stage: req.ApplicationTestFault}
	}
	return issuer.Issue(ctx, advancedissuer.Request{
		TenantID: req.TenantID, DeploymentID: req.StackID, StackID: stackID, OwnerRef: binding.OwnerRef,
		Operations: []string{advancedissuer.OperationApplicationReleaseUpdate}, TTL: ttl,
		ApplicationRelease: scope, ApplicationComponentRef: req.ApplicationComponentRef,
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
	// A forward update whose checkpoint was released never started. A requested
	// rollback of such a checkpoint did what was asked, and a database move
	// keeps the outcome its own page explains.
	if step == "" && outcome == ApplicationUpdateRolledBack && stringFromInterface(document["component_ref"]) == "" &&
		stringFromInterface(document["operation_state"]) == applicationReleaseAbandoned {
		outcome = ApplicationUpdateRefused
	}
	projected := map[string]interface{}{"result": outcome}
	for _, key := range []string{"reason_code", "operation_id", "workload_ref", "operation_state", "open_operation_id", "open_operation_state", "component_ref", "database_product"} {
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
	if verification := databaseVerification(document["database_verification"]); verification != nil {
		projected["database_verification"] = verification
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
	for wire, key := range map[string]string{"operationId": "operation_id", "workloadRef": "workload_ref", "state": "operation_state", "componentRef": "component_ref", "databaseProduct": "database_product"} {
		if value := strings.TrimSpace(stringFromInterface(document[wire])); value != "" {
			projected[key] = value
		}
	}
	for wire, key := range map[string]string{"priorRelease": "prior", "targetRelease": "target"} {
		if version := strings.TrimSpace(stringFromInterface(document[wire])); version != "" {
			projected[key] = map[string]interface{}{"version": version}
		}
	}
	if verification := databaseVerification(document["databaseVerification"]); verification != nil {
		projected["database_verification"] = verification
	}
	return projected
}

// databaseVerification projects what the node compared after a database move:
// the counts and its one-line summary, nothing of the data.
func databaseVerification(value interface{}) map[string]interface{} {
	document, _ := value.(map[string]interface{})
	projected := map[string]interface{}{}
	for _, key := range []string{"databases", "tables", "rows"} {
		if count, ok := document[key].(float64); ok && count >= 0 {
			projected[key] = count
		}
	}
	if summary := strings.TrimSpace(stringFromInterface(document["summary"])); summary != "" && len(summary) <= 500 {
		projected["summary"] = summary
	}
	if len(projected) == 0 {
		return nil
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

// The job payload selects the claim. It cannot supply an alternative scope.
func matchesAutomaticUpdateClaim(req StackKitLifecycleRequest, claim appupdateauthority.PolicyClaim) bool {
	requested, err := time.Parse(time.RFC3339, req.AutomaticExecuteBefore)
	return err == nil && requested.Equal(claim.ExecuteBefore) &&
		req.AutomaticPolicyAuthorized && !req.OwnerApproved && validateAutomaticApplicationUpdate(req) == nil &&
		claim.ID == req.AutomaticPolicyClaimID && claim.TenantID == req.TenantID && claim.ServerID == req.ManagedRuntimeServerID &&
		claim.WorkloadRef == req.WorkloadRef && claim.ExpectedOldPlatformManifestDigest == req.ExpectedOldPlatformManifestDigest &&
		claim.TargetIndexDigest == req.ApplicationDigest && automaticManifestDigestPattern.MatchString(claim.TargetPlatformManifestDigest) &&
		claim.QualificationReceiptSHA256 != ""
}
