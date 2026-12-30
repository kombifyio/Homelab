package jobs

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/grpcserver"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// runVerify verifies login-protected services through the pinned StackKits
// Verify. Managed and self-hosted rollouts both require a verified result;
// a rollout without a verifier fails instead of passing silently.
func (r *deployRollout) runVerify(ctx context.Context) error {
	if r.cfg.StackKitCommander == nil {
		r.job.setStep(StepVerifyRollout)
		return wrapProvisionError(StepVerifyRollout,
			"StackKits rollout verifier is not configured",
			"Every rollout requires verified login-protected services from the pinned StackKits Verify before success is shown.")
	}
	startRuntimeLifecyclePhase(r.job, runtimePhaseVerify, "Verifying the deployed StackKit services")
	r.job.setStep(StepVerifyRollout)
	r.q.UpdateProgress(r.job.ID, 88, "Verifying login-protected services...")
	breadcrumbStep(ctx, StepVerifyRollout, "verifying login-protected services", nil)
	var attempt *modernAttempt
	var result map[string]interface{}
	var err error
	if r.modernSeam != nil {
		attempt = r.modernSeam.attempt
		attempt.begin(modernPhaseVerify)
		var identity string
		result, identity, err = r.runModernVerify(ctx, attempt.snapshot())
		if err == nil {
			attempt.complete(modernPhaseVerify, func(record *ModernRolloutCheckpoint) { record.MemberIdentity = identity })
			r.modernMemberIdentity = identity
		}
	} else {
		result, err = r.runTypedStackKitVerify(ctx)
	}
	if err != nil {
		recordModernLinkFailure(r.job, err)
		details := "Immich/Vaultwarden verification failed or auth protection is not in place."
		extra := map[string]interface{}{stackIDField: r.job.TargetID}
		components := r.job.Snapshot().Result[DegradedComponentsResultField]
		if incomplete := unsealedApplyComponents(r.runtimeProof["rollout"], components); len(incomplete) > 0 {
			err = fmt.Errorf("%w %s, so StackKits saved no Apply result to verify: %w", errRolloutIncomplete, strings.Join(incomplete, ", "), err)
			details = "Part of the homelab could not be set up; restart the rollout to continue on the same server."
			if failure := applyUnitFailures(r.runtimeProof["rollout"], components); failure != "" {
				extra[applyFailureField] = failure
			}
		}
		breadcrumbStep(ctx, StepVerifyRollout, "rollout verification failed", extra)
		return wrapProvisionCause(StepVerifyRollout, fmt.Errorf("rollout verification failed: %w", err), details)
	}
	proof := runtimeActionProof(string(runtimeaction.ActionVerifyRollout), result, string(runtimeaction.StatusVerified))
	r.runtimeProof["verification"] = proof
	r.e2eProof["verification_result"] = runtimeActionProofStatus(proof)
	r.persistRuntimeProgress()
	if !runtimeActionStatusAllowed(runtimeActionProofStatus(proof), string(runtimeaction.StatusVerified)) {
		return wrapProvisionError(StepVerifyRollout,
			fmt.Sprintf("rollout verifier returned non-verified status %q", runtimeActionProofStatus(proof)),
			"Runtime listener claims activate only after the exact StackKit rollout reports verified services.")
	}
	mergeStackKitOutputs(r.stackKitOutputs, result)
	r.persistRuntimeProgress()
	completeRuntimeLifecyclePhase(r.job, runtimePhaseVerify, "StackKit verification completed", map[string]interface{}{resultStatusField: runtimeActionProofStatus(proof)})
	r.e2eProof["auth_checks"] = []string{"login-protected-services"}
	r.e2eProof["monitoring_checks"] = []string{"otlp-health-visible"}
	r.persistRuntimeProgress()
	if err := r.activatePortClaims(ctx); err != nil {
		return wrapProvisionCause(StepPortAdmission, fmt.Errorf("activate verified runtime listeners: %w", err),
			"The StackKit rollout verified, but Homelab Runtime could not activate its exact host-listener generation. The reservation remains fail-closed for reconciliation.")
	}
	return nil
}

// errRolloutIncomplete marks a rollout whose Apply left a part of the homelab
// out. A restart on the same server continues with exactly that part.
var errRolloutIncomplete = errors.New("the rollout did not finish")

// unsealedApplyComponents names what an Apply left incomplete. StackKits saves
// no result while a unit is incomplete (ADR-0047) and Verify reads that result,
// so Verify cannot pass and its own error names only the missing file.
func unsealedApplyComponents(rollout, components interface{}) []string {
	outcomes := mapFromInterface(mapFromInterface(rollout)["outcomes"])
	if stringFromInterface(outcomes["overall"]) != string(runtimeaction.StatusCompletedDegraded) {
		return nil
	}
	var names []string
	for _, component := range appliedStateList(components) {
		entry := mapFromInterface(component)
		if name := stringFromInterface(entry["component"]); name != "" {
			names = append(names, fmt.Sprintf("%s (%s)", name, stringFromInterface(entry["reason_code"])))
		}
	}
	return names
}

// applyFailureField carries what StackKits itself said about the units an
// Apply left incomplete into the error report, as context and never as a tag.
const applyFailureField = "apply_failure"

// applyUnitFailures names each incomplete unit of the rollout's Apply that
// is one of the named degraded components with its StackKits failure code and
// message. The class alone is unknown_failure whenever StackKits recognized no
// signature, so the report keeps the message that names the cause
// (internal/applyoutcome ClassUnknown).
func applyUnitFailures(rollout, components interface{}) string {
	named := map[string]bool{}
	for _, component := range appliedStateList(components) {
		named[stringFromInterface(mapFromInterface(component)["component"])] = true
	}
	outcomes := mapFromInterface(mapFromInterface(rollout)["outcomes"])
	var parts []string
	for _, raw := range appliedStateList(outcomes["units"]) {
		unit := mapFromInterface(raw)
		if outcome := stringFromInterface(unit["outcome"]); outcome != "degraded" && outcome != "failed" {
			continue
		}
		subject, failure := mapFromInterface(unit["subject"]), mapFromInterface(unit["failure"])
		name := firstNonEmpty(stringFromInterface(subject["workloadRef"]), stringFromInterface(subject["moduleRef"]), stringFromInterface(subject["requirementId"]))
		message := strings.TrimSpace(stringFromInterface(failure["message"]))
		if name == "" || !named[name] || message == "" {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s [%s]: %s", name, firstNonEmpty(stringFromInterface(failure["code"]), stringFromInterface(failure["class"])), message))
	}
	return strings.Join(parts, "\n")
}

// runRestoreDrill runs the Advanced restore drill. Managed and self-hosted
// rollouts both require a verified drill; a rollout without a drill
// dispatcher fails instead of passing silently. A verified drill promotes the
// final runtime phase to "verified" and records runtime metrics.
func (r *deployRollout) runRestoreDrill(ctx context.Context) error {
	if r.modernSeam != nil {
		// A Modern rollout ends with its verified Verify and runs no restore test
		// of its own: the schedule tests both servers within their first nights
		// (backupjobs.RestoreChecker), the Cloud server once the person confirmed it.
		r.e2eProof["restore_result"] = "not_supported_for_modern"
		r.finalRuntimePhase = RuntimePhaseVerified
		r.recordPhase(r.finalRuntimePhase)
		r.persistRuntimeProgress()
		return nil
	}
	if r.cfg.StackKitCommander == nil {
		r.job.setStep(StepRestoreDrill)
		return wrapProvisionError(StepRestoreDrill,
			"Advanced restore drill dispatcher is not configured",
			"Every rollout requires a verified Advanced restore drill before success is shown.")
	}
	r.job.setStep(StepRestoreDrill)
	r.q.UpdateProgress(r.job.ID, 92, "Running backup restore drill...")
	breadcrumbStep(ctx, StepRestoreDrill, "running backup restore drill", nil)
	result, err := r.runTypedStackKitRestoreDrill(ctx)
	if err != nil {
		breadcrumbStep(ctx, StepRestoreDrill, "restore drill failed", map[string]interface{}{stackIDField: r.job.TargetID})
		return wrapProvisionCause(StepRestoreDrill, fmt.Errorf("restore drill failed: %w", err),
			"Backup restore verification failed.")
	}
	proof := runtimeActionProof(string(runtimeaction.ActionRestoreDrill), result, string(runtimeaction.StatusVerified))
	r.runtimeProof["restore"] = proof
	mergeStackKitOutputs(r.stackKitOutputs, result)
	restoreStatus := runtimeActionProofStatus(proof)
	r.e2eProof["restore_result"] = restoreStatus
	r.persistRuntimeProgress()
	if !runtimeActionStatusAllowed(restoreStatus, string(runtimeaction.StatusVerified)) {
		return wrapProvisionError(StepRestoreDrill,
			fmt.Sprintf("restore drill returned non-verified status %q", restoreStatus),
			"Every rollout requires a verified Advanced restore drill before success is shown.")
	}
	if runtimeActionStatusCountsAsVerified(restoreStatus) {
		r.finalRuntimePhase = RuntimePhaseVerified
		r.recordPhase(r.finalRuntimePhase)
	}
	mergeRuntimeMetrics(r.runtimeMetrics, result)
	return nil
}

// runTypedStackKitRestoreDrill configures the owner-bound backup repository
// for the node plan and runs the pinned release's Advanced restore.drill
// through the enrolled node's closed command channel. The pinned CLI remains
// the sole authority for local Owner custody, repository and the locally
// verified drill receipt. Missing Advanced prerequisites fail before the
// first command reaches the node.
//
//nolint:gocyclo // moved unchanged from deploy_handler.go
func (r *deployRollout) runTypedStackKitRestoreDrill(ctx context.Context) (map[string]interface{}, error) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.actionReq.HomelabEnrollment == nil || r.job == nil || r.unifiedSpec == nil {
		return nil, fmt.Errorf("typed StackKits restore dispatcher is not configured")
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("pinned published StackKits release is not configured")
	}
	if err := r.requireAdvancedRestoreDrill(*release); err != nil { //nolint:govet // moved unchanged from deploy_handler.go
		return nil, err
	}
	canonical, err := canonicalStackSpecFor(r.actionReq.StackSpecPath, r.unifiedSpec.StackKit, r.actionReq.StackName)
	if err != nil {
		return nil, err
	}
	stackName, _, _, err := stackKitInitFacts(canonical.Path)
	if err != nil {
		return nil, err
	}
	nodeSpec, err := r.nodeSpecFile()
	if err != nil {
		return nil, err
	}
	request, err := NormalizeStackKitLifecycleRequest(StackKitLifecycleRequest{
		StackID:            r.job.TargetID,
		StackKitInstanceID: stackName,
		TenantID:           r.actionReq.TenantID,
		OwnerID:            r.actionReq.OwnerID,
		AgentID:            r.actionReq.HomelabEnrollment.RuntimeAgentID,
		NodeRef:            PrimaryStackKitNodeRef(r.unifiedSpec.StackKit),
		Operation:          StackKitLifecyclePlan,
		WorkingDirectory:   defaultStackKitNodeWorkspace,
		SpecPath:           nodeSpec,
		StackKit:           r.unifiedSpec.StackKit,
	})
	if err != nil {
		return nil, err
	}
	planHash, err := planStackKitLifecycleApply(ctx, r.cfg.StackKitCommander, r.job.ID+"-restore", request, *release)
	if err != nil {
		return nil, fmt.Errorf("bind restore drill to node plan: %w", err)
	}
	binding, err := localExecutionBindingForNode(request.StackKit, request.NodeRef)
	if err != nil {
		return nil, err
	}
	// StackKits requires the owner-bound backup repository to be configured
	// for the applied plan before its first snapshot ("run stackkit backup
	// configure first"); Apply does not configure it. Configure is idempotent
	// for an unchanged owner, authority and policy, so every drill runs it. A
	// command is sent once: its ID names the job, or a restarted rollout of the
	// same plan would be refused with the ID of the earlier one.
	configureCommand := &agentpb.StackKitCommand{
		CommandId:        nativeRestoreDrillOperationID("configure", r.job.ID, request.StackKitInstanceID, planHash),
		Operation:        agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_CONFIGURE,
		WorkingDirectory: defaultStackKitNodeWorkspace,
		SpecPath:         request.SpecPath, TimeoutSeconds: int32((15 * time.Minute) / time.Second),
		Release:      grpcserver.StackKitReleasePinFor(*release),
		LocalSiteRef: binding.SiteRef, LocalNodeRef: binding.NodeRef,
		LocalExecutionChannelRef: binding.ExecutionChannelRef,
		Stackkit:                 request.StackKit, StackName: stackName,
		StackkitInstanceId: stackName, ExpectedPlanHash: planHash,
	}
	if err := stackkitcommand.ValidateCommand(configureCommand); err != nil { //nolint:govet // moved unchanged from deploy_handler.go
		return nil, fmt.Errorf("build restore-drill repository configuration command: %w", err)
	}
	configureResult, err := sendStackKitCommandBoundedForTenant(ctx, r.cfg.StackKitCommander, request.TenantID, request.AgentID, configureCommand)
	if err != nil {
		return nil, fmt.Errorf("restore-drill repository configuration dispatch failed: %w", err)
	}
	if err := stackkitcommand.ValidateResult(configureResult, configureCommand); err != nil {
		return nil, fmt.Errorf("admit restore-drill repository configuration: %w", err)
	}
	if err := requireSuccessfulNativeBackupStep("backup configure", configureResult); err != nil {
		return nil, err
	}
	if err := stackkitcommand.ParseBackupConfigurationEvidence(configureCommand, configureResult); err != nil {
		return nil, fmt.Errorf("admit restore-drill repository configuration: %w", err)
	}

	return r.runAdvancedRestoreDrill(ctx, request, *release, planHash)
}

// requireSuccessfulNativeBackupStep keeps the pinned CLI's own failure: a
// failed step otherwise surfaced only as missing evidence, which hid the
// node-side cause of the drill failure.
func requireSuccessfulNativeBackupStep(step string, result *agentpb.StackKitResult) error {
	if result != nil && result.Success {
		return nil
	}
	exitCode, stderr := int32(-1), ""
	if result != nil {
		exitCode, stderr = result.ExitCode, strings.TrimSpace(result.Stderr)
	}
	const maxStderr = 1024
	if len(stderr) > maxStderr {
		stderr = stderr[:maxStderr] + "..."
	}
	return fmt.Errorf("StackKits %s failed with exit code %d: %s", step, exitCode, stderr)
}

func nativeRestoreDrillOperationID(kind, jobID, stackKitInstanceID, planHash string) string {
	digest := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(jobID), strings.TrimSpace(stackKitInstanceID), strings.TrimSpace(planHash), strings.TrimSpace(kind),
	}, "\x00")))
	return fmt.Sprintf("homelab-restore-drill-%s-%x", kind, digest[:16])
}
