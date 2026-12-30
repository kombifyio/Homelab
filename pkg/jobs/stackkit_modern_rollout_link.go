package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// modernLeasePending names the nodes whose lease install reported
// `pending-apply`: the kernel link is not up, and the node's next Apply
// creates it from the installed lease.
type modernLeasePending struct {
	home, cloud bool
}

// runModernLinkPhase runs the link steps of one attempt in the order of the
// step table and checks each result against what this attempt holds. A
// failed step ends the job. With leaseOnly the keys and binds of the carried
// link stay as the failed rollout left them (same binding, same nodes) and
// only a new lease is signed and installed; otherwise the whole phase runs
// from link-key-home. Every attempt signs one new lease, which it returns.
func runModernLinkPhase(jobID string, seam *modernRolloutSeam, home, cloud StackKitLifecycleRequest, binding FederationBinding, leaseOnly bool, step modernHandoffStep) (stackkitcommand.LinkFacts, modernLeasePending, error) {
	var pending modernLeasePending
	held := stackkitcommand.LinkAttempt{FabricRef: binding.FabricRef, BindingHash: binding.BindingHash, StackID: binding.StackID,
		HomeNodeRef: binding.HomeNodeRef, CloudNodeRef: binding.CloudNodeRef}
	run := func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
		result, err := step(node, request, name, ref, ref2, document)
		if err != nil {
			return result, err
		}
		if result.Link == nil {
			err = fmt.Errorf("%s: the %s result carries no link facts", stackkitcommand.LinkReasonFabricMismatch, name)
		} else {
			err = stackkitcommand.CheckLinkStepFacts(name, *result.Link, held)
		}
		if err != nil {
			commandID := modernHandoffCommandID(jobID, seam, node, name) + "-" + StackKitLifecycleFederationHandoff
			return result, &modernLinkError{Phase: modernLinkPhaseLink, Step: name, NodeRef: node.NodeRef, ServerID: node.ServerID,
				Reason: stackkitcommand.LinkReasonFabricMismatch, Err: &typedStackKitOperationError{Operation: StackKitLifecycleFederationHandoff, CommandID: commandID, Err: err}}
		}
		return result, nil
	}
	if !leaseOnly {
		homeKey, err := run(seam.Home, home, stackkitcommand.HandoffLinkKeyHome, binding.HomeAddress, binding.CloudAddress, nil)
		if err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
		held.HomePublicKey = homeKey.Link.PublicKey
		cloudKey, err := run(seam.Cloud, cloud, stackkitcommand.HandoffLinkKeyCloud, "", "", nil)
		if err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
		held.CloudPublicKey = cloudKey.Link.PublicKey
		if _, err = run(seam.Home, home, stackkitcommand.HandoffLinkBindHome, seam.CloudAddress, "", cloudKey.Document); err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
		if _, err = run(seam.Cloud, cloud, stackkitcommand.HandoffLinkBindCloud, "", "", homeKey.Document); err != nil {
			return stackkitcommand.LinkFacts{}, pending, err
		}
	}
	lease, err := run(seam.Home, home, stackkitcommand.HandoffLinkLeaseSign, "", "", nil)
	if err != nil {
		return stackkitcommand.LinkFacts{}, pending, err
	}
	held.LeaseIssuedAt, held.LeaseNotAfter = lease.Link.IssuedAt, lease.Link.NotAfter
	homeInstall, err := run(seam.Home, home, stackkitcommand.HandoffLinkLeaseInstall, "", "", lease.Document)
	if err != nil {
		return stackkitcommand.LinkFacts{}, pending, err
	}
	cloudInstall, err := run(seam.Cloud, cloud, stackkitcommand.HandoffLinkLeaseInstall, "", "", lease.Document)
	if err != nil {
		return stackkitcommand.LinkFacts{}, pending, err
	}
	pending.home = homeInstall.Link.Kernel == stackkitcommand.LinkKernelPendingApply
	pending.cloud = cloudInstall.Link.Kernel == stackkitcommand.LinkKernelPendingApply
	return *lease.Link, pending, nil
}

// modernHandoffCommandID is the job-scoped prefix of one node's hand-off
// step; the dispatch appends the operation. A re-dispatch after "runtime
// convergence is pending" appends an attempt number.
func modernHandoffCommandID(jobID string, seam *modernRolloutSeam, node modernNode, name string) string {
	role := "home"
	if node.NodeRef == seam.Cloud.NodeRef {
		role = "cloud"
	}
	return jobID + "-" + role + "-" + name
}

// adoptModernFederationBinding issues the inter-site link binding for Home's
// own requirement and has Home adopt it, then regenerates and plans Home. It
// returns Home's new plan hash and the binding.
func adoptModernFederationBinding(
	ctx context.Context,
	sender StackKitCommandSender,
	jobID string,
	home StackKitLifecycleRequest,
	release stackkitrelease.Release,
	seam *modernRolloutSeam,
	step modernHandoffStep,
) (string, FederationBinding, error) {
	fail := func(err error) (string, FederationBinding, error) {
		return "", FederationBinding{}, &typedStackKitOperationError{Operation: StackKitLifecycleFederationHandoff, CommandID: jobID + "-binding", Err: err}
	}
	requirement, err := step(seam.Home, home, stackkitcommand.HandoffLinkRequirement, "", "", nil)
	if err != nil {
		return "", FederationBinding{}, err
	}
	specStackID, err := committedSpecStackID(home.CandidateSpecJSON)
	if err != nil {
		return fail(err)
	}
	binding, err := seam.Issuer.Issue(ctx, FederationBindingRequest{
		TenantID: home.TenantID, StackID: home.StackID, SpecStackID: specStackID, Requirement: requirement.Document,
		StackKitsVersion: seam.StackKitsVersion, CandidateDigest: seam.CandidateDigest,
	})
	if err != nil {
		return fail(fmt.Errorf("issue the inter-site link binding: %w", err))
	}
	if _, adoptErr := step(seam.Home, home, stackkitcommand.HandoffBindingAdopt, "", "", binding.JSON); adoptErr != nil {
		return "", FederationBinding{}, adoptErr
	}
	planHash := ""
	for _, operation := range []string{StackKitLifecycleGenerate, StackKitLifecyclePlan} {
		request := home
		request.Operation = operation
		request.ExpectedSpecHash = ""
		if request.BoundSpecPath != "" {
			request.SpecPath = request.BoundSpecPath
		}
		if request, err = NormalizeStackKitLifecycleRequest(request); err != nil {
			return "", FederationBinding{}, err
		}
		result, commandID, dispatchErr := dispatchTypedStackKitOperation(ctx, sender, jobID+"-home-adopted", request, release, nil)
		if dispatchErr != nil {
			return "", FederationBinding{}, modernNodeFailure(dispatchErr, modernLinkPhaseBinding, operation, seam.Home, modernFailureCapability)
		}
		if operation == StackKitLifecyclePlan {
			if planHash, err = typedStackKitPlanHash(result); err != nil {
				return "", FederationBinding{}, &typedStackKitOperationError{Operation: operation, CommandID: commandID, Err: err}
			}
		}
	}
	return planHash, binding, nil
}

// inspectModernHomePlan plans Home's current generation read-only, from the
// node's own StackSpec and Inventory (the adopted binding included), and
// returns its plan hash and the release the node made that plan with. A retry
// carries Home's phase only when the hash equals the plan the failed rollout
// recorded.
func inspectModernHomePlan(ctx context.Context, sender StackKitCommandSender, jobID string, home StackKitLifecycleRequest, release stackkitrelease.Release) (string, *agentpb.StackKitReleasePin, error) {
	request := home
	request.Operation = StackKitLifecyclePlan
	request.InventoryJSON = nil
	request.ExpectedSpecHash = ""
	request.inspectCurrentIntent = false
	if request.BoundSpecPath != "" {
		request.SpecPath = request.BoundSpecPath
	}
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return "", nil, err
	}
	var dispatched *agentpb.StackKitCommand
	result, commandID, err := dispatchTypedStackKitOperation(ctx, sender, jobID+"-home-resume", request, release, func(command *agentpb.StackKitCommand) {
		dispatched = command
	})
	if err != nil {
		return "", nil, err
	}
	planHash, err := typedStackKitPlanHash(result)
	if err != nil {
		return "", nil, &typedStackKitOperationError{Operation: StackKitLifecyclePlan, CommandID: commandID, Err: err}
	}
	return planHash, dispatched.GetRelease(), nil // sending it addressed it
}

// committedSpecStackID is the stackId of the StackSpec the rollout commits.
func committedSpecStackID(candidate []byte) (string, error) {
	var spec struct {
		Metadata struct {
			StackID string `json:"stackId"`
		} `json:"metadata"`
	}
	if len(candidate) == 0 || json.Unmarshal(candidate, &spec) != nil || strings.TrimSpace(spec.Metadata.StackID) == "" {
		return "", errors.New("the Modern rollout has no committed StackSpec stackId to bind the inter-site link to")
	}
	return spec.Metadata.StackID, nil
}

// dispatchModernHandoff sends one hand-off step and returns its verified
// result. The dispatched command is read back so the result is checked against
// the step it answers.
func dispatchModernHandoff(ctx context.Context, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release) (stackkitcommand.HandoffResult, error) {
	request, err := NormalizeStackKitLifecycleRequest(request)
	if err != nil {
		return stackkitcommand.HandoffResult{}, err
	}
	var dispatched *agentpb.StackKitCommand
	result, commandID, err := dispatchTypedStackKitOperation(ctx, sender, jobID, request, release, func(command *agentpb.StackKitCommand) { dispatched = command })
	if err != nil {
		return stackkitcommand.HandoffResult{}, err
	}
	handoff, err := stackkitcommand.ParseHandoffResult(dispatched, result)
	if err != nil {
		return stackkitcommand.HandoffResult{}, &typedStackKitOperationError{Operation: request.Operation, CommandID: commandID, Err: err}
	}
	return handoff, nil
}
