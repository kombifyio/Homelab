//nolint:goconst // moved unchanged from deploy_handler.go; repeated field names predate the split
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/specv2"
)

//nolint:gocyclo // moved unchanged from deploy_handler.go
func (r *deployRollout) runTypedStackKitApply(ctx context.Context) (map[string]interface{}, error) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.actionReq.HomelabEnrollment == nil {
		return nil, fmt.Errorf("typed StackKits deploy dispatcher is not configured")
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("pinned published StackKits release is not configured")
	}
	canonical, err := canonicalStackSpecFor(r.actionReq.StackSpecPath, r.unifiedSpec.StackKit, r.actionReq.StackName)
	if err != nil {
		return nil, err
	}
	workingDirectory := defaultStackKitNodeWorkspace
	stackName, domain, candidateSpec, err := stackKitInitFacts(canonical.Path)
	if err != nil {
		return nil, err
	}
	specPath := nodeStackSpecFilename(canonical.Path)
	boundSpecPath := ""
	if r.addressPrefix != "" {
		boundSpecPath = specPath
		specPath = "stack-spec.yaml"
	}
	var candidateDocument map[string]any
	if err := json.Unmarshal(candidateSpec, &candidateDocument); err != nil {
		return nil, err
	}
	baseRequest := StackKitLifecycleRequest{
		StackID:            r.job.TargetID,
		StackKitInstanceID: specv2.StackKitInstanceID(candidateDocument),
		TenantID:           r.actionReq.TenantID,
		OwnerID:            r.actionReq.OwnerID,
		OwnerEmail:         stackOwnerEmail(r.job, r.actionReq.OwnerID),
		AgentID:            r.actionReq.HomelabEnrollment.RuntimeAgentID,
		NodeRef:            PrimaryStackKitNodeRef(r.unifiedSpec.StackKit),
		OwnerApproved:      true,
		WorkingDirectory:   workingDirectory,
		SpecPath:           specPath,
		AddressPrefix:      r.addressPrefix,
		BoundSpecPath:      boundSpecPath,
		StackKit:           r.unifiedSpec.StackKit,
		StackName:          stackName,
		Domain:             domain,
		CandidateSpecJSON:  candidateSpec,
		// A fresh managed workspace has no current intent to compare-and-swap.
		// StackKits creates it atomically without this field and treats an exact
		// retry as already applied; a differing existing intent still fails
		// closed because replacement requires its current normalized hash.
		ExpectedSpecHash: "",
	}
	baseRequest.legacySourceSpecJSON, baseRequest.legacyPreBindSpecJSON = resolveLegacySettlementSources(
		r.sourceStackSpecPath, canonical.Path, r.job.Payload,
	)
	baseRequest.WikiInstallAdmission = stringFromInterface(r.job.Payload[ManagedWikiInstallAdmissionKey])
	nodeSpec := func(request StackKitLifecycleRequest) string {
		if request.BoundSpecPath != "" {
			return request.BoundSpecPath
		}
		return request.SpecPath
	}
	if err := r.bindModernChangeHomeIntent(ctx, &baseRequest); err != nil {
		return nil, err
	}
	if err := bindRolloutRetryCurrentIntent(r.job, &baseRequest, //nolint:govet // moved unchanged from deploy_handler.go
		r.actionReq.HomelabEnrollment.LeaseID, r.actionReq.HomelabEnrollment.ServerID); err != nil {
		return nil, err
	}
	if err := bindEarlierSettlements(ctx, r.cfg.StackKitLifecycle.PrivilegedRouteSettlements, r.job.ID, &baseRequest, *release); err != nil {
		return nil, err
	}
	bindRoutingAdditionalDomainsIntent(r.job, &baseRequest)
	homeRestore, err := r.pendingHomeRestore(ctx, &baseRequest, AddressedStackKitVersion(ctx, baseRequest.TenantID, baseRequest.AgentID, *release))
	if err != nil {
		return nil, err
	}
	// The bind may rebase a retry onto the node file its failed intent lives in.
	r.recordNodeSpecName(nodeSpec(baseRequest))
	var trustAdmission advancedTrustAdmission
	if issuer := r.cfg.AdvancedIssuer; issuer != nil {
		// Every managed deployment runs Advanced Mode from its first rollout:
		// the host must trust this installation's issuer before generation.
		baseRequest.AdvancedTrustBundle = issuer.TrustBundle()
		trustAdmission = func(ctx context.Context, command *agentpb.StackKitCommand, result *agentpb.StackKitResult) error {
			binding, admitErr := admitAdvancedTrustImport(ctx, issuer, baseRequest, stackName, command, result)
			if admitErr != nil {
				return admitErr
			}
			r.job.mutateResult(func(jobResult map[string]interface{}) { jobResult["advanced_trust"] = binding })
			return nil
		}
	}
	if isModernRollout(r.unifiedSpec) {
		// P0 ran before listener admission (runPortGovernedLifecycle); it is run here only
		// when nothing ran it, and it must have judged this release.
		if err := r.admitModernRollout(ctx); err != nil {
			return nil, err
		}
		if r.modernSeam.StackKitsVersion != release.Receipt().Version {
			return nil, fmt.Errorf("the Modern preflight judged StackKits %s, not the pinned %s", r.modernSeam.StackKitsVersion, release.Receipt().Version)
		}
		change, changeErr := ModernChangeFromPayload(r.job.Snapshot().Payload)
		if changeErr != nil {
			return nil, changeErr
		}
		r.modernSeam.Change = change
		baseRequest.modern = r.modernSeam
	}
	if managedInventoryKit(r.unifiedSpec.StackKit) {
		resolvedPlan, readErr := readManagedResolvedPlan(r.actionReq.UnifiedPath)
		if readErr != nil {
			return nil, readErr
		}
		inventory, delivery, buildErr := r.buildManagedStackKitInventory(ctx, resolvedPlan)
		if buildErr != nil {
			return nil, buildErr
		}
		baseRequest.InventoryJSON = inventory
		baseRequest.managedBackupDelivery = delivery
	}
	if baseRequest.modern == nil {
		signIn, signInErr := r.joinedAppSignIn(ctx, baseRequest)
		if signInErr != nil {
			return nil, signInErr
		}
		baseRequest.joinedAppSignIn = signIn
	}
	originCertificate, originErr := r.managedOriginCertificate(*release)
	if originErr != nil {
		return nil, &typedStackKitOperationError{Operation: originCertificateStep, CommandID: r.job.ID + "-oca", Err: originErr}
	}
	baseRequest.originCertificate = originCertificate
	baseRequest.ownServer = !r.managedRuntime
	started := time.Now()
	if homeRestore != nil {
		restoredSpec, err := r.restoreHome(ctx, *homeRestore, baseRequest, *release, trustAdmission)
		if err != nil {
			return nil, err
		}
		// From here on the home has one StackSpec, the one the copy brought. INIT
		// replaces it by its hash, so the sign-in key in it stays; the candidate
		// names the bound address already.
		baseRequest.SpecPath, baseRequest.BoundSpecPath, baseRequest.AddressPrefix = restoredSpec, "", ""
		r.recordNodeSpecName(restoredSpec)
	}
	budget := managedStackKitSequenceBudget(baseRequest.modern != nil, baseRequest.originCertificate != nil)
	result, err := runTypedStackKitApplySequenceWithBudget(ctx, r.cfg.StackKitLifecycle, r.cfg.StackKitCommander, r.job.ID, baseRequest, *release, budget, trustAdmission)
	if err != nil {
		r.job.mutateResult(func(jobResult map[string]interface{}) { copyRegistryOutcomes(jobResult, result) })
		recordModernLinkFailure(r.job, err)
		reason := "typed_stackkit_rollout_failed"
		var operationErr *typedStackKitOperationError
		if errors.As(err, &operationErr) {
			reason = operationErr.reasonCode()
			r.job.mutateResult(func(jobResult map[string]interface{}) {
				jobResult[typedStackKitRolloutFailureField] = typedStackKitRolloutFailure(operationErr, reason, release.Receipt().Version, time.Since(started))
			})
		}
		r.collectRuntimeDiagnostics(ctx, nil, r.actionReq, "stackkit_rollout", reason, time.Since(started), err)
		return result, err
	}
	if homeRestore != nil {
		if err := r.cfg.StackKitLifecycle.HomeRestore.Complete(ctx, *homeRestore); err != nil {
			return result, r.homeRestoreError(fmt.Errorf("record that the home runs again: %w", err))
		}
	}
	result = specv2.WithInitialCapacityFailures(result, r.job.Snapshot().Payload)
	// Later operator operations (verify, drift, backup, ...) must address the
	// StackSpec and kit this rollout applied, not the CLI default path.
	r.job.mutateResult(func(jobResult map[string]interface{}) {
		jobResult[StackKitRolloutBindingResultField] = stackKitRolloutBindingFor(baseRequest).Map()
		if id := stringFromInterface(result[appliedCommandResultField]); id != "" {
			jobResult[appliedCommandResultField] = id
		}
		// The applied-state record names the release whose Apply it took.
		jobResult[AppliedReleaseResultField] = result[AppliedReleaseResultField]
	})
	if baseRequest.privilegedRouteSettlement {
		// The server runs the owner's choice; from here on it is the stored
		// StackSpec. A rollout that cannot write that has not finished.
		if err := r.cfg.StackKitLifecycle.PrivilegedRouteSettlements.CommitPrivilegedRouteSettlement(ctx,
			baseRequest.TenantID, baseRequest.StackID, r.job.ID, stackKitRolloutBindingFor(baseRequest)); err != nil {
			return result, fmt.Errorf("save the settings the server applied: %w", err)
		}
	}
	return result, nil
}

// joinedAppSignIn binds the deploy to the homelab's Authority on another
// server, nil when the stack is the Authority or its homelab has none.
func (r *deployRollout) joinedAppSignIn(ctx context.Context, base StackKitLifecycleRequest) (*joinedAppSignIn, error) {
	child := NormalizeStackKitRef(base.StackKit) == specv2.KitSlugBasement && specv2.IsLocalOnlyChildZone(base.Domain)
	resolve := r.cfg.StackKitLifecycle.JoinedAppSignIn
	if resolve == nil {
		if child {
			return nil, errors.New("the local child zone requires the current homelab Authority")
		}
		return nil, nil
	}
	target, err := resolve(ctx, base.TenantID, base.OwnerID, base.StackID)
	if err != nil {
		return nil, &typedStackKitOperationError{Operation: StepJoinedAppSignIn, CommandID: r.job.ID + "-app-site", Err: fmt.Errorf("resolve the homelab's Authority: %w", err)}
	}
	if target == nil || target.AuthorityStackID == "" || target.AuthorityStackID == base.StackID {
		if child {
			return nil, errors.New("the local child zone has no separate homelab Authority")
		}
		return nil, nil
	}
	tenant, authority := base.TenantID, target.AuthorityStackID
	return &joinedAppSignIn{
		target: *target,
		authorityRelease: func(ctx context.Context) (*stackkitrelease.Release, error) {
			return TargetStackKitReleaseForStack(ctx, tenant, authority)
		},
		progress: func(message string) {
			r.job.setStep(StepJoinedAppSignIn)
			r.q.UpdateProgress(r.job.ID, 60, message)
		},
		record: func(outcome map[string]interface{}) {
			r.job.mutateResult(func(result map[string]interface{}) { result[JoinedAppSignInResultField] = outcome })
		},
	}, nil
}

// typedStackKitRolloutFailureField records, on the job result, which typed
// operation ended a rollout.
const typedStackKitRolloutFailureField = "typed_stackkit_rollout"

func (e *typedStackKitOperationError) reasonCode() string {
	switch {
	case e.Stalled():
		return "typed_stackkit_" + e.Operation + "_stalled"
	case e.TimedOut():
		return "typed_stackkit_" + e.Operation + "_timeout"
	default:
		return "typed_stackkit_" + e.Operation + "_failed"
	}
}

func typedStackKitRolloutFailure(operationErr *typedStackKitOperationError, reason, release string, elapsed time.Duration) map[string]interface{} {
	failure := map[string]interface{}{
		"status":      "failed",
		"reason_code": reason,
		"operation":   operationErr.Operation,
		"command_id":  operationErr.CommandID,
		"release":     release,
		"elapsed_ms":  elapsed.Milliseconds(),
	}
	if operationErr.restartable() {
		failure["retryable"] = true
	}
	if operationErr.CompareAndSwapConflict() {
		failure["cas_conflict"] = true
	}
	if stall := operationErr.AgentStall; stall != nil {
		failure["last_owner"] = stall.Owner
		failure["last_position"] = stall.Position
		failure["last_total"] = stall.Total
		failure["idle_seconds"] = int64(stall.Idle / time.Second)
	}
	if typed := operationErr.Failure; typed.ReasonCode != "" {
		failure["stackkit_reason_code"] = typed.ReasonCode
		failure["retryable"] = typed.Retryable || operationErr.restartable()
		if !typed.RetryAfter.IsZero() {
			failure["retry_after"] = typed.RetryAfter.UTC().Format(time.RFC3339)
		}
	}
	return failure
}
