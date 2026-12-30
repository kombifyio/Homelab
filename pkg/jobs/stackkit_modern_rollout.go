package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	modernHomeNodeRef  = "home-main"
	modernCloudNodeRef = "cloud-edge"

	// modernCloudBringUpTimeout is the extra pre-apply budget the Cloud node
	// needs on top of the Home sequence: thirteen binding, custody and link
	// hand-off steps and the Cloud node's own generate and plan. Its Apply is
	// not part of it: it keeps its own apply allowance.
	modernCloudBringUpTimeout = 13*managedStackKitPlanTimeout + managedStackKitGenerateTimeout + managedStackKitPlanTimeout + 4*managedStackKitResultGrace
	// modernStackKitSequenceTimeout bounds the whole managed Modern rollout:
	// the Home sequence, the Cloud node's bring-up and the Cloud node's apply.
	modernStackKitSequenceTimeout = typedStackKitSequenceTimeout + modernCloudBringUpTimeout + managedStackKitApplyAllowance

	// Phases of a Modern rollout a modern_link failure names.
	modernLinkPhasePreflight = "preflight"
	modernLinkPhaseBinding   = "binding"
	modernLinkPhaseMember    = "member"
	modernLinkPhaseLink      = "link"
	modernLinkPhaseCloudPlan = "cloud_plan"
	modernLinkPhaseApply     = "apply"
	modernLinkPhaseVerify    = "verify"
)

// persistModernRecord writes the job and its rollout record to the job store
// before phase changes a node; without it the rollout changes nothing.
func persistModernRecord(seam *modernRolloutSeam, phase string) error {
	var err error
	if seam == nil || seam.Persist == nil {
		err = errors.New("the durable job record is not configured")
	} else {
		err = seam.Persist()
	}
	if err != nil {
		return &modernLinkError{Phase: phase, Reason: ModernReasonRecordUnavailable, Retryable: true,
			Err: fmt.Errorf("%s: write the rollout record before the %s phase: %w", ModernReasonRecordUnavailable, phase, err)}
	}
	return nil
}

// bringUpModernCloudNode drives both nodes through the pinned StackKits CLI,
// one phase after another (docs/plans/modern-homelab-fabric-end-to-end.md 5.1
// and 6.6), and records each phase in the deploy job result:
//
//  3. home: Home's own link requirement, the binding the issuer authors for
//     it, its adoption on Home, then a new Home generate and plan. Adoption
//     changes the Inventory, so it comes before the admission that binds the
//     Inventory hash.
//  4. member, issued by Home: admit-member, then the Cloud host joins, Home
//     certifies its evidence key, the Cloud host imports it. A certified
//     member must exist before Home applies; otherwise Home would run the
//     Cloud node's local owners in-process on Home. A Cloud host that joined
//     in an earlier rollout holds that rollout's plan: its join is refused
//     before it changes anything, and Home's fresh admission moves it to this
//     rollout's plan with member-update-plan instead (design 4.3 "Plan
//     update"). After a plan update Home renews the member's identity bundle
//     for the hostnames its plan now routes from the member.
//  5. link: each node makes its link key and signed statement, binds the
//     peer's statement, Home signs one lease and it is installed on Home,
//     then on the Cloud. Every statement and lease is the exact document the
//     producing step returned in this attempt; none is cached or sent twice.
//  6. The Cloud node generates and plans from the admitted StackSpec and
//     Inventory and must compute Home's plan hash.
//
// A retry carries the phases the failed rollout completed (the attempt checked
// Home's plan before): it skips them and still signs and installs a new lease.
// Every document that crosses a node is public. The Home key id the member
// compares comes from Home's own result, not from the admission document.
func bringUpModernCloudNode(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	home StackKitLifecycleRequest,
	release stackkitrelease.Release,
	homePlanHash string,
	attempt *modernAttempt,
) (*modernCloudNode, string, error) {
	seam := home.modern
	if seam == nil || seam.Cloud.AgentID == "" || seam.Issuer == nil {
		return nil, "", errors.New("the Modern Cloud node has no enrolled agent or the binding issuer is missing")
	}
	cloud := home
	cloud.AgentID, cloud.NodeRef = seam.Cloud.AgentID, modernCloudNodeRef
	cloud.modern = nil
	cloud.CandidateSpecJSON, cloud.InventoryJSON = nil, nil
	cloud.AdvancedTrustBundle = nil
	cloud.ExpectedSpecHash = ""
	// `fleet join` persists the admitted StackSpec at the conventional path.
	cloud.SpecPath, cloud.BoundSpecPath = defaultStackKitSpecPath, ""
	// Home adopts the binding into its own Inventory below. No later Home
	// request carries the rollout's Inventory, which would replace the
	// node's and drop the adopted binding.
	home.InventoryJSON = nil

	phase := modernLinkPhaseBinding
	step := func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
		request.Operation = StackKitLifecycleFederationHandoff
		request.HandoffStep, request.HandoffRef, request.HandoffRef2, request.HandoffDocument = name, ref, ref2, document
		request.OwnerApproved = true
		mode := modernFailureCapability
		if stackkitcommand.IsFederationLinkStep(name) || stackkitcommand.IsMemberRenewalStep(name) {
			mode = modernFailureLinkStep
		}
		result, err := dispatchModernHandoff(ctx, sender, modernHandoffCommandID(jobID, seam, node, name), request, release)
		return result, modernNodeFailure(err, phase, name, node, mode)
	}

	var binding FederationBinding
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseHome) {
		binding = carried.Binding.federationBinding()
		attempt.carry(modernPhaseHome)
	} else {
		attempt.begin(modernPhaseHome)
		var err error
		if homePlanHash, binding, err = adoptModernFederationBinding(ctx, sender, jobID, home, release, seam, step); err != nil {
			return nil, "", err
		}
		attempt.complete(modernPhaseHome, func(record *ModernRolloutCheckpoint) {
			record.PlanHash, record.Binding = homePlanHash, modernBindingRecord(binding)
		})
	}

	phase = modernLinkPhaseMember
	member := ""
	if carried := attempt.carriedRecord(); carried != nil && attempt.carries(modernPhaseMember) {
		member = carried.Member
		attempt.carry(modernPhaseMember)
	} else {
		attempt.begin(modernPhaseMember)
		if err := persistModernRecord(seam, modernLinkPhaseMember); err != nil {
			return nil, "", err
		}
		var err error
		var certificateValidUntil string
		if member, certificateValidUntil, err = runModernMemberPhase(jobID, seam, home, cloud, homePlanHash, binding, step); err != nil {
			return nil, "", err
		}
		attempt.complete(modernPhaseMember, func(record *ModernRolloutCheckpoint) {
			record.Member, record.CertificateValidUntil = member, certificateValidUntil
		})
	}
	if attempt.carries(modernPhaseRenewal) {
		attempt.carry(modernPhaseRenewal)
	} else {
		attempt.begin(modernPhaseRenewal)
		// Only a host that joined in this rollout has no identity bundle to
		// renew; every member admitted before is renewed (design 4.3).
		renewal, bundleExpiresAt := modernRenewalNotNeeded, ""
		if member != modernMemberJoined {
			var err error
			if renewal, bundleExpiresAt, err = renewModernMemberIdentity(jobID, seam, home, cloud, binding, step); err != nil {
				return nil, "", err
			}
		}
		attempt.complete(modernPhaseRenewal, func(record *ModernRolloutCheckpoint) {
			record.IdentityRenewal, record.BundleExpiresAt = renewal, bundleExpiresAt
		})
	}

	phase = modernLinkPhaseLink
	leaseOnly := attempt.carries(modernPhaseLink)
	if leaseOnly {
		attempt.show(modernPhaseLink)
	} else {
		attempt.begin(modernPhaseLink)
	}
	if err := persistModernRecord(seam, modernLinkPhaseLink); err != nil {
		return nil, "", err
	}
	lease, pending, err := runModernLinkPhase(jobID, seam, home, cloud, binding, leaseOnly, step)
	if err != nil {
		return nil, "", err
	}
	// A Home whose kernel link is gone (after a reboot) installed the lease for
	// its next Apply, which therefore runs again; the Cloud's always does.
	if pending.home {
		attempt.reopen(modernPhaseHomeApply)
	}
	attempt.complete(modernPhaseLink, func(record *ModernRolloutCheckpoint) {
		record.LeaseIssuedAt, record.LeaseNotAfter = lease.IssuedAt, lease.NotAfter
	})

	attempt.begin(modernPhaseCloudPlan)
	cloudPlanHash := ""
	for _, operation := range []string{StackKitLifecycleGenerate, StackKitLifecyclePlan} {
		request := cloud
		request.Operation = operation
		request, err = NormalizeStackKitLifecycleRequest(request)
		if err != nil {
			return nil, "", err
		}
		result, commandID, dispatchErr := dispatchTypedStackKitOperation(ctx, sender, jobID+"-cloud", request, release, nil)
		if dispatchErr != nil {
			return nil, "", modernNodeFailure(dispatchErr, modernLinkPhaseCloudPlan, operation, seam.Cloud, modernFailureCapability)
		}
		if operation == StackKitLifecyclePlan {
			if cloudPlanHash, err = typedStackKitPlanHash(result); err != nil {
				return nil, "", &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
			}
			if blockers := typedStackKitApplyBlockers(result); len(blockers) != 0 {
				return nil, "", &typedStackKitOperationError{Operation: StackKitLifecycleApply, CommandID: commandID, Err: modernApplyBlockedError(blockers)}
			}
		}
	}
	if cloudPlanHash != homePlanHash {
		// The member holds another plan than Home's: the next retry admits it
		// again from Home's plan.
		attempt.truncate(modernPhaseMember)
		return nil, "", &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: jobID + "-cloud-" + StackKitLifecyclePlan,
			Err: fmt.Errorf("the Cloud member computed plan %s, not the Home plan %s it was admitted under", cloudPlanHash, homePlanHash)}
	}
	attempt.complete(modernPhaseCloudPlan, nil)
	cloud.AdvancedTrustBundle = nil
	return &modernCloudNode{request: cloud, node: seam.Cloud, planHash: cloudPlanHash}, homePlanHash, nil
}

// apply runs the Cloud member's Apply under the plan hash it computed.
func (node *modernCloudNode) apply(ctx context.Context, sender StackKitCommandSender, jobID string, release stackkitrelease.Release) (map[string]interface{}, error) {
	request := node.request
	request.Operation = StackKitLifecycleApply
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return nil, err
	}
	result, _, err := dispatchTypedStackKitOperation(ctx, sender, jobID+"-cloud", request, release, func(command *agentpb.StackKitCommand) {
		command.ExpectedPlanHash = node.planHash
	})
	err = modernNodeFailure(err, modernLinkPhaseApply, StackKitLifecycleApply, node.node, modernFailureRecognized)
	if result == nil {
		return nil, err
	}
	normalized, normErr := normalizeStackKitLifecycleResult(request, result)
	if normErr != nil {
		if err != nil {
			return nil, err
		}
		return nil, normErr
	}
	return normalized, err
}
