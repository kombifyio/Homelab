//nolint:goconst // moved unchanged from deploy_handler.go; repeated field names predate the split
package jobs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// advancedTrustAdmission admits and records the host's trust-import evidence.
// A nil admission still requires evidence that pins the dispatched bundle.
type advancedTrustAdmission func(context.Context, *agentpb.StackKitCommand, *agentpb.StackKitResult) error

//nolint:gocyclo // moved unchanged from deploy_handler.go
func runTypedStackKitApplySequenceWithBudget(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, baseRequest StackKitLifecycleRequest, release stackkitrelease.Release, sequenceBudget time.Duration, admitTrust advancedTrustAdmission) (map[string]interface{}, error) {
	maxBudget := managedStackKitSequenceBudget(baseRequest.modern != nil, baseRequest.originCertificate != nil)
	if sequenceBudget <= 0 || sequenceBudget > maxBudget {
		sequenceBudget = maxBudget
	}
	if len(baseRequest.AdvancedTrustBundle) == 0 {
		// A managed rollout without an Advanced issuer would be a Standard-only
		// rollout. Refuse before init touches the host.
		return nil, &typedStackKitOperationError{
			Operation: StackKitLifecycleAdvancedTrustImport, CommandID: jobID + "-" + StackKitLifecycleAdvancedTrustImport,
			Err: fmt.Errorf("managed rollout requires the installation's Advanced trust bundle: %w", advancedissuer.ErrUnavailable),
		}
	}
	// Every managed deployment runs Advanced Mode: the node generates the
	// Terramate target from its first rollout so every later mutation is a
	// change set. StackKits change-set create needs a generated baseline and
	// apply needs a configured backup checkpoint, so the very first rollout
	// stays generate/plan/apply with the Terramate target. A release without
	// its Advanced operations catalog fails here before init touches the host.
	preAdvancedCandidate := baseRequest.CandidateSpecJSON
	candidate, candidateErr := advancedGenerationCandidate(baseRequest.CandidateSpecJSON, release)
	if candidateErr != nil {
		return nil, &typedStackKitOperationError{Operation: StackKitLifecycleInit, CommandID: jobID + "-" + StackKitLifecycleInit, Err: candidateErr}
	}
	baseRequest.CandidateSpecJSON = candidate
	baseRequest.legacyInitSettlementCandidates, baseRequest.legacyBoundSettlementCandidates = buildLegacySettlementCandidates(
		preAdvancedCandidate, baseRequest.legacySourceSpecJSON, baseRequest.legacyPreBindSpecJSON, baseRequest.AddressPrefix,
	)
	if err := ValidateManagedWikiExecution(ctx, lifecycle, baseRequest); err != nil {
		return nil, err
	}
	var attempt *modernAttempt
	if seam := baseRequest.modern; seam != nil {
		attempt = newModernAttempt(jobID, seam, release, candidate, baseRequest.InventoryJSON)
		seam.attempt = attempt
		// A later change retires its applications first, while every node
		// still holds the plan that applied them.
		if err := retireModernWorkloads(ctx, sender, jobID, baseRequest, release, attempt); err != nil {
			return nil, err
		}
	}
	const generationTarget = advancedGenerationTarget
	// Everything before apply, convergence waits and retries included, draws
	// from ONE shared deadline: what the sequence budget leaves after the apply
	// allowances. Apply and the Cloud node's apply run under the job context
	// with their own full budget, so no amount of pre-apply time can reduce
	// them; only a closer job deadline does.
	preApplyCtx, cancel := context.WithTimeout(ctx, sequenceBudget-managedStackKitApplyAllowances(baseRequest.modern != nil))
	defer cancel()
	if signIn := baseRequest.joinedAppSignIn; signIn != nil && baseRequest.modern == nil && signIn.localJoinRequired(baseRequest) {
		verified, err := signIn.verifySite(preApplyCtx, sender, jobID, baseRequest, release)
		if err != nil {
			return nil, err
		}
		if !verified {
			return nil, signIn.refuse(JoinedAppSignInFailed, errors.New("join the local Authority before preparing this server"))
		}
	}
	// A Modern retry that carries Home's phase skips init, trust import,
	// generation and the origin certificate when Home still plans exactly the
	// plan the failed rollout recorded; otherwise every phase runs.
	nodePlanHash, homeCarried := "", false
	var carriedRelease *agentpb.StackKitReleasePin
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseHome) {
		attempt.show(modernPhaseHome)
		if planHash, planRelease, inspectErr := inspectModernHomePlan(preApplyCtx, sender, jobID, baseRequest, release); inspectErr == nil && planHash == carried.PlanHash {
			nodePlanHash, homeCarried, carriedRelease = planHash, true, planRelease
		} else {
			attempt.refuseResume(modernResumeHomePlan)
		}
	}
	var err error
	if !homeCarried {
		attempt.begin(modernPhaseHome)
		if nodePlanHash, err = runTypedStackKitPreApplySequence(preApplyCtx, lifecycle, sender, jobID, baseRequest, release, admitTrust); err != nil {
			return nil, err
		}
	}
	// ADR-0047: the managed kombify.me origin certificate is installed before
	// apply, which verifies TLS on the node. The node holds the key; only a CSR
	// and the public certificate cross the control plane. There is no ACME
	// fallback. A certificate that cannot be issued or installed does not stop
	// the stack: apply continues, public TLS is reported as a retryable
	// degraded component and the automatic repair installs it on this node.
	var originCertificate map[string]interface{}
	var degradedComponents []interface{}
	if baseRequest.originCertificate != nil && !homeCarried {
		originCertificate, err = baseRequest.originCertificate.run(preApplyCtx, sender, jobID, baseRequest, release)
		if err != nil {
			if preApplyCtx.Err() != nil {
				return nil, &typedStackKitOperationError{Operation: originCertificateStep, CommandID: jobID + "-oca", Err: err}
			}
			degradedComponents = append(degradedComponents, publicTLSDegradedComponent(err, baseRequest.originCertificate.hosts, publicTLSRepairScheduled))
			originCertificate, err = nil, nil //nolint:ineffassign // moved unchanged from deploy_handler.go
		}
	}
	var cloudNode *modernCloudNode
	if baseRequest.modern != nil {
		// The Cloud member is certified by Home before Home applies, so Home
		// never runs the Cloud node's local owners in-process.
		if cloudNode, nodePlanHash, err = bringUpModernCloudNode(preApplyCtx, sender, jobID, baseRequest, release, nodePlanHash, attempt); err != nil {
			return nil, err
		}
	}

	registryCtx := preApplyCtx
	if signIn := baseRequest.joinedAppSignIn; signIn != nil && baseRequest.modern == nil {
		// Nothing is applied on a joined server before the Authority
		// registered the sign-in of its applications. The Owner's approval can
		// take minutes, so what follows does not draw on the pre-apply deadline.
		if err := signIn.run(ctx, sender, jobID, baseRequest, release); err != nil {
			return nil, err
		}
		registryCtx = ctx
	}
	applyHome := func() (map[string]interface{}, error) {
		request := baseRequest
		request.Operation = StackKitLifecycleApply
		request.ExpectedSpecHash = ""
		if request.managedBackupDelivery != nil || request.modern != nil {
			// The node's own Inventory governs Apply: with the backup binding it
			// issued, and on a Modern Home node with the inter-site link binding
			// it adopted.
			request.InventoryJSON = nil
		}
		if request.BoundSpecPath != "" {
			request.SpecPath = request.BoundSpecPath
		}
		request, err = NormalizeStackKitLifecycleRequest(request)
		if err != nil {
			return nil, err
		}
		registryOutcome := map[string]interface{}{}
		if err := renewCustomerRegistryPull(registryCtx, lifecycle, jobID, request, release, registryOutcome); err != nil {
			return registryOutcome, err
		}
		// A home that already holds its registration applies without a new one,
		// so a failed renewal is reported and Apply decides.
		meRegistration, meErr := deliverMeRegistration(registryCtx, lifecycle, jobID, request, release)
		var dispatched *agentpb.StackKitCommand
		result, _, err := dispatchTypedStackKitOperation(ctx, sender, jobID, request, release, func(command *agentpb.StackKitCommand) {
			command.ExpectedPlanHash = nodePlanHash
			dispatched = command
		})
		if result == nil {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("typed StackKits apply result is missing")
		}
		normalized, normErr := normalizeStackKitLifecycleResult(request, result)
		if normErr != nil {
			if err != nil {
				return nil, err
			}
			return nil, normErr
		}
		normalized[StackKitModeField] = StackKitModeAdvanced
		normalized["generation_target"] = generationTarget
		if meErr != nil {
			if meRegistration == nil {
				meRegistration = map[string]interface{}{}
			}
			meRegistration["error"] = meErr.Error()
			if err != nil {
				err = fmt.Errorf("%w; the home's kombify.me registration was not delivered: %w", err, meErr)
			}
		}
		if meRegistration != nil {
			normalized[MeRegistrationResultField] = meRegistration
		}
		if originCertificate != nil {
			normalized[OriginCertificateResultField] = originCertificate
		}
		err = baseRequest.joinedAppSignIn.applied(normalized, err)
		if err != nil && strings.TrimSpace(stringFromInterface(normalized["status"])) == string(runtimeaction.StatusCompletedDegraded) {
			// StackKits exits non-zero while a unit is incomplete, but its ledger
			// says the core applied: the stack is usable and its degraded units are
			// named and retryable, so the rollout completes degraded.
			var hosts []string
			if baseRequest.originCertificate != nil {
				hosts = baseRequest.originCertificate.hosts
			}
			degradedComponents = appendApplyDegradedComponents(degradedComponents, normalized, hosts)
			err = nil
		}
		if len(degradedComponents) > 0 {
			normalized[DegradedComponentsResultField] = degradedComponents
			if status := strings.TrimSpace(stringFromInterface(normalized["status"])); status == "" || status == string(runtimeaction.StatusApplied) {
				normalized["status"] = string(runtimeaction.StatusCompletedDegraded)
			}
		}
		if err != nil {
			if baseRequest.modern != nil {
				err = modernNodeFailure(err, modernLinkPhaseApply, StackKitLifecycleApply, baseRequest.modern.Home, modernFailureRecognized)
			}
			return normalized, err
		}
		// Sending the command addressed it to the release this server runs.
		normalized[AppliedReleaseResultField] = appliedReleaseResult(dispatched.GetRelease())
		return normalized, nil
	}
	var normalized map[string]interface{}
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseHomeApply) &&
		carried.HomeApplyStatus != string(runtimeaction.StatusCompletedDegraded) {
		// The failed rollout applied Home under this same plan hash, which
		// Home still plans: the retry resumes after it. An Apply that left a
		// part incomplete runs again, because Verify needs its finished result.
		attempt.carry(modernPhaseHomeApply)
		normalized = map[string]interface{}{
			"status": attempt.snapshot().HomeApplyStatus, "operation": StackKitLifecycleApply, "plan_hash": nodePlanHash,
			"resumed_from_job_id": carried.JobID, StackKitModeField: StackKitModeAdvanced, "generation_target": generationTarget,
			// Home still holds that Apply's plan on the release it runs.
			AppliedReleaseResultField: appliedReleaseResult(carriedRelease),
		}
	} else {
		attempt.begin(modernPhaseHomeApply)
		if normalized, err = applyHome(); err != nil {
			// The bound tunnel addresses collide with a route Home gained since
			// they were chosen: the retry runs the link phase again, where Home
			// takes the next free /30 (S2b).
			var linkErr *modernLinkError
			if errors.As(err, &linkErr) && linkErr.Reason == stackkitcommand.LinkReasonAddressCollision {
				attempt.truncate(modernPhaseLink)
			}
			return normalized, err
		}
		status := stringFromInterface(normalized["status"])
		attempt.complete(modernPhaseHomeApply, func(record *ModernRolloutCheckpoint) { record.HomeApplyStatus = status })
	}
	if cloudNode != nil {
		attempt.begin(modernPhaseCloudApply)
		cloudRegistryRequest := cloudNode.request
		cloudRegistryRequest.CandidateSpecJSON = baseRequest.CandidateSpecJSON
		cloudRegistryRequest.WikiInstallAdmission = baseRequest.WikiInstallAdmission
		registryOutcome := map[string]interface{}{}
		if err := renewCustomerRegistryPull(ctx, lifecycle, jobID+"-cloud", cloudRegistryRequest, release, registryOutcome); err != nil {
			copyRegistryOutcomes(normalized, registryOutcome)
			return normalized, err
		}
		// The record names the Cloud's Apply only now, immediately before it
		// is sent: a rollout that stopped at the registry renewal installed
		// nothing there, and deletion must not wait for its result.
		attempt.note(func(record *ModernRolloutCheckpoint) { record.CloudApplyJob = record.JobID })
		if err := persistModernRecord(baseRequest.modern, modernLinkPhaseApply); err != nil {
			return normalized, err
		}
		cloudResult, cloudErr := cloudNode.apply(ctx, sender, jobID, release)
		if cloudResult != nil {
			normalized[modernCloudNodeApplyField] = cloudResult
		}
		if cloudErr != nil {
			return normalized, cloudErr
		}
		attempt.complete(modernPhaseCloudApply, nil)
	}
	return normalized, nil
}
