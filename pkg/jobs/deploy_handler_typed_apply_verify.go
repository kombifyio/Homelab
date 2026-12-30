//nolint:goconst // moved unchanged from deploy_handler.go; repeated field names predate the split
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/internal/runtimeproduct/runtimeaction"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func typedStackKitPlanHash(result *agentpb.StackKitResult) (string, error) {
	planHash, _, err := typedStackKitPlanBinding(result, false)
	return planHash, err
}

//nolint:gocyclo // moved unchanged from deploy_handler.go
func typedStackKitPlanBinding(result *agentpb.StackKitResult, requireSpecHash bool) (string, string, error) {
	var commandResult struct {
		SchemaVersion string `json:"schemaVersion"`
		Command       string `json:"command"`
		Status        string `json:"status"`
		Data          struct {
			Output string `json:"output"`
		} `json:"data"`
	}
	if result == nil || len(result.CommandResultJson) == 0 || json.Unmarshal(result.CommandResultJson, &commandResult) != nil {
		return "", "", errors.New("typed StackKits plan result is not a valid command receipt")
	}
	if commandResult.SchemaVersion != "stackkit.command-result/v1" || commandResult.Command != "stackkit plan" || commandResult.Status != "success" || strings.TrimSpace(commandResult.Data.Output) == "" {
		return "", "", errors.New("typed StackKits plan command receipt identity or status is invalid")
	}
	var inspection struct {
		APIVersion      string `json:"apiVersion"`
		Kind            string `json:"kind"`
		VerifiedPhase   string `json:"verifiedPhase"`
		ExecutorInvoked bool   `json:"executorInvoked"`
		Binding         struct {
			PlanHash string `json:"planHash"`
			SpecHash string `json:"specHash"`
		} `json:"binding"`
		Readiness struct {
			Generation struct {
				Status   string   `json:"status"`
				Blockers []string `json:"blockers"`
			} `json:"generation"`
		} `json:"readiness"`
	}
	if err := json.Unmarshal([]byte(commandResult.Data.Output), &inspection); err != nil {
		return "", "", fmt.Errorf("decode typed StackKits plan inspection: %w", err)
	}
	inspection.Binding.PlanHash = strings.TrimSpace(inspection.Binding.PlanHash)
	inspection.Binding.SpecHash = strings.TrimSpace(inspection.Binding.SpecHash)
	if inspection.APIVersion != "stackkit.plan-inspection/v1" || inspection.Kind != "PlanInspection" ||
		inspection.VerifiedPhase != "generation" || inspection.ExecutorInvoked ||
		inspection.Readiness.Generation.Status != "ready" || len(inspection.Readiness.Generation.Blockers) != 0 ||
		!resolvedPlanHashPattern.MatchString(inspection.Binding.PlanHash) ||
		(requireSpecHash && !resolvedPlanHashPattern.MatchString(inspection.Binding.SpecHash)) {
		return "", "", errors.New("typed StackKits node-local plan is not a ready canonical ResolvedPlan generation")
	}
	return inspection.Binding.PlanHash, inspection.Binding.SpecHash, nil
}

func (r *deployRollout) runTypedStackKitVerify(ctx context.Context) (map[string]interface{}, error) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.actionReq.HomelabEnrollment == nil {
		return nil, fmt.Errorf("typed StackKits verify dispatcher is not configured")
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, err
	}
	if release == nil {
		return nil, fmt.Errorf("pinned published StackKits release is not configured")
	}
	nodeSpec, err := r.nodeSpecFile()
	if err != nil {
		return nil, err
	}
	return r.runTypedStackKitNodeVerify(ctx, *release, r.actionReq.HomelabEnrollment.RuntimeAgentID, PrimaryStackKitNodeRef(r.unifiedSpec.StackKit), nodeSpec, r.job.ID+"-verify")
}

// runModernVerify verifies both nodes of a Modern Homelab live, each bound to
// the plan the rollout applied (design 5.1 step 6). Success needs the full
// link evidence of both sides; it returns the Cloud member's sign-in state.
func (r *deployRollout) runModernVerify(ctx context.Context, record ModernRolloutCheckpoint) (map[string]interface{}, string, error) {
	if r == nil || r.cfg == nil || r.cfg.StackKitCommander == nil || r.modernSeam == nil || r.actionReq.HomelabEnrollment == nil {
		return nil, "", fmt.Errorf("typed StackKits Modern verify dispatcher is not configured")
	}
	release, err := TargetStackKitReleaseForStack(ctx, r.actionReq.TenantID, r.actionReq.StackID)
	if err != nil {
		return nil, "", err
	}
	if release == nil {
		return nil, "", fmt.Errorf("pinned published StackKits release is not configured")
	}
	if record.Binding == nil || strings.TrimSpace(record.Binding.FabricRef) == "" {
		return nil, "", fmt.Errorf("the Modern rollout record carries no link binding to verify against")
	}
	planHash, fabricRef := record.PlanHash, record.Binding.FabricRef
	nodeSpec, err := r.nodeSpecFile()
	if err != nil {
		return nil, "", err
	}
	home, _, err := r.runModernNodeVerify(ctx, *release, r.actionReq.HomelabEnrollment.RuntimeAgentID, PrimaryStackKitNodeRef(r.unifiedSpec.StackKit), nodeSpec, r.job.ID+"-verify", planHash, fabricRef, "home", r.modernSeam.Home)
	if err != nil {
		return home, "", err
	}
	cloud, identity, err := r.runModernNodeVerify(ctx, *release, r.modernSeam.Cloud.AgentID, modernCloudNodeRef, defaultStackKitSpecPath, r.job.ID+"-cloud-verify", planHash, fabricRef, "cloud", r.modernSeam.Cloud)
	home["modern_cloud_node_verify"] = cloud
	if err != nil {
		return home, "", err
	}
	return home, identity, nil
}

func (r *deployRollout) runModernNodeVerify(ctx context.Context, release stackkitrelease.Release, agentID, nodeRef, specPath, commandID, planHash, fabricRef, siteKind string, node modernNode) (map[string]interface{}, string, error) {
	fail := func(err error) error {
		return modernNodeFailure(err, modernLinkPhaseVerify, StackKitLifecycleVerify, node, modernFailureRecognized)
	}
	request, command, err := r.typedStackKitNodeVerifyCommand(release, agentID, nodeRef, specPath, commandID)
	if err != nil {
		return nil, "", err
	}
	command.ExpectedPlanHash = planHash
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, "", fmt.Errorf("build bound %s verify: %w", siteKind, err)
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, r.cfg.StackKitCommander, request.TenantID, request.AgentID, command)
	if err != nil {
		return nil, "", fail(fmt.Errorf("typed StackKits verify dispatch failed: %w", err))
	}
	normalized, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return nil, "", fail(err)
	}
	evidence, err := stackkitcommand.ParseModernVerify(command, result, siteKind, fabricRef)
	if err != nil {
		normalized["status"] = string(runtimeaction.StatusFailed)
		return normalized, "", fail(err)
	}
	// What the strict check proved, not a default.
	normalized["status"] = string(runtimeaction.StatusVerified)
	normalized["expected_plan_hash"] = planHash
	return normalized, evidence.MemberIdentity, nil
}

func (r *deployRollout) typedStackKitNodeVerifyCommand(release stackkitrelease.Release, agentID, nodeRef, specPath, commandID string) (StackKitLifecycleRequest, *agentpb.StackKitCommand, error) {
	request, err := NormalizeStackKitLifecycleRequest(StackKitLifecycleRequest{
		StackID:          r.job.TargetID,
		TenantID:         r.actionReq.TenantID,
		OwnerID:          r.actionReq.OwnerID,
		AgentID:          agentID,
		NodeRef:          nodeRef,
		Operation:        StackKitLifecycleVerify,
		WorkingDirectory: defaultStackKitNodeWorkspace,
		SpecPath:         specPath,
		StackKit:         r.unifiedSpec.StackKit,
	})
	if err != nil {
		return StackKitLifecycleRequest{}, nil, err
	}
	command, err := stackKitLifecycleCommand(commandID, request, release)
	if err != nil {
		return StackKitLifecycleRequest{}, nil, err
	}
	return request, command, nil
}

func (r *deployRollout) runTypedStackKitNodeVerify(ctx context.Context, release stackkitrelease.Release, agentID, nodeRef, specPath, commandID string) (map[string]interface{}, error) {
	request, command, err := r.typedStackKitNodeVerifyCommand(release, agentID, nodeRef, specPath, commandID)
	if err != nil {
		return nil, err
	}
	result, err := sendStackKitCommandBoundedForTenant(ctx, r.cfg.StackKitCommander, request.TenantID, request.AgentID, command)
	if err != nil {
		return nil, fmt.Errorf("typed StackKits verify dispatch failed: %w", err)
	}
	normalized, err := normalizeStackKitLifecycleResult(request, result)
	if err != nil {
		return nil, err
	}
	if !result.Success {
		return normalized, fmt.Errorf("StackKits verify failed with exit code %d: %s", result.ExitCode, strings.TrimSpace(result.Stderr))
	}
	return normalized, nil
}

func stackKitInitFacts(specPath string) (string, string, []byte, error) {
	file, err := os.Open(filepath.Clean(specPath))
	if err != nil {
		return "", "", nil, fmt.Errorf("open canonical StackSpec for init: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > stackkitcommand.MaxInitCandidateBytes {
		return "", "", nil, fmt.Errorf("init candidate must be a bounded regular StackSpec")
	}
	canonical, err := io.ReadAll(io.LimitReader(file, stackkitcommand.MaxInitCandidateBytes+1))
	if err != nil || len(canonical) > stackkitcommand.MaxInitCandidateBytes {
		return "", "", nil, fmt.Errorf("read canonical StackSpec within init candidate limit")
	}
	document, err := decodeStackSpecDocument(canonical)
	if err != nil {
		return "", "", nil, err
	}
	if !json.Valid(canonical) {
		canonical, err = json.Marshal(document)
		if err != nil {
			return "", "", nil, fmt.Errorf("encode approved StackSpec for typed init: %w", err)
		}
	}
	metadata := mapFromInterface(document["metadata"])
	name := strings.TrimSpace(stringFromInterface(metadata["name"]))
	network := mapFromInterface(document["network"])
	domainConfig := mapFromInterface(network["domain"])
	domain := strings.TrimSpace(stringFromInterface(domainConfig["base"]))
	if name == "" {
		return "", "", nil, fmt.Errorf("canonical StackSpec metadata.name is required for init")
	}
	return name, domain, canonical, nil
}

// nodeAnsweredStackKitCommand reports a command the node ran to an end, with
// or without success. A node that was not reached proves nothing about its
// StackSpec.
func nodeAnsweredStackKitCommand(err error) bool {
	var failed *typedStackKitOperationError
	return err == nil || (errors.As(err, &failed) && failed.ExitCode != 0)
}

// initOverEarlierSettlement repeats a settlement's INIT on a node that already
// holds another choice: an earlier rollout ended after its INIT. StackKits
// replaces a document only by its current hash, and it accepts a repeated INIT
// of exactly the document it holds. So each choice sent before is offered until
// the node recognizes its own, whose revision then lets the new one replace it. A
// node that holds none of them keeps what it has.
func initOverEarlierSettlement(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release, refused error) (*agentpb.StackKitResult, string, error) {
	for index := len(request.earlierSettlements) - 1; index >= 0; index-- {
		held := request
		held.CandidateSpecJSON = request.earlierSettlements[index]
		var err error
		if held.CandidateSpecJSON, err = withHomeSignInKey(ctx, lifecycle, held, ""); err != nil {
			return nil, jobID + "-" + StackKitLifecycleInit, err
		}
		result, _, err := dispatchTypedStackKitOperation(ctx, sender, fmt.Sprintf("%s-earlier-choice-%d", jobID, index+1), held, release, nil)
		if err != nil {
			var failed *typedStackKitOperationError
			if errors.As(err, &failed) && failed.CompareAndSwapConflict() {
				continue
			}
			return nil, jobID + "-" + StackKitLifecycleInit, err
		}
		request.ExpectedSpecHash = strings.TrimSpace(result.GetWorkspaceRevision())
		if !ValidRolloutRetryCurrentSpecHash(request.ExpectedSpecHash) {
			break
		}
		saved, err := stackkitcommand.CommittedBaselineSpec(result)
		if err == nil {
			request.CandidateSpecJSON, err = withSignInKeyOf(saved, request.CandidateSpecJSON)
		}
		if err != nil {
			return nil, jobID + "-" + StackKitLifecycleInit, fmt.Errorf("keep the home's sign-in key: %w", err)
		}
		return dispatchTypedStackKitOperation(ctx, sender, jobID+"-over-earlier-choice", request, release, nil)
	}
	return nil, jobID + "-" + StackKitLifecycleInit, refused
}

// stackKitCurrentSpecHashPattern reads the normalized hash of the document the
// node holds, which StackKits names when it refuses to replace it.
var stackKitCurrentSpecHashPattern = regexp.MustCompile(`current spec hash: (sha256:[a-f0-9]{64})`)

// initOverSavedSetup repeats an INIT over the setup an earlier rollout of this
// homelab left on the node. A rollout that stopped after its INIT, or whose
// last check failed, leaves the homelab not running; the next one may carry a
// changed setup, and StackKits replaces a document only by its current hash.
// The node names that hash. It counts only when this homelab saved exactly
// that document, or the node's own copy proves to be a saved setup bound to
// the home's address: a setup somebody else wrote stays, and the refusal with it.
func initOverSavedSetup(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release, result *agentpb.StackKitResult, commandID string, refused error) (*agentpb.StackKitResult, string, error) {
	if lifecycle.SavedSpec == nil || request.ExpectedSpecHash != "" || request.modern != nil ||
		request.privilegedRouteSettlement || request.AddressPrefix != "" || request.BoundSpecPath != "" {
		return result, commandID, refused
	}
	current := stackKitCurrentSpecHashPattern.FindStringSubmatch(refused.Error())
	if current == nil {
		return result, commandID, refused
	}
	saved, err := lifecycle.SavedSpec(ctx, request, current[1])
	if err != nil {
		return result, commandID, fmt.Errorf("%w; the saved setups of this homelab cannot be read: %w", refused, err)
	}
	if saved == nil {
		if saved, err = savedSetupAtNodeAddress(ctx, lifecycle, sender, jobID, request, release, current[1]); err != nil {
			return result, commandID, fmt.Errorf("%w; the setup on the server cannot be compared with the saved ones: %w", refused, err)
		}
	}
	if saved == nil {
		return result, commandID, refused
	}
	if request.CandidateSpecJSON, err = withSignInKeyOf(saved, request.CandidateSpecJSON); err != nil {
		return result, commandID, fmt.Errorf("%w; the home's sign-in key cannot be kept: %w", refused, err)
	}
	request.ExpectedSpecHash = current[1]
	return dispatchTypedStackKitOperation(ctx, sender, jobID+"-over-saved-setup", request, release, nil)
}

// savedSetupAtNodeAddress reads the document the node holds and returns it when
// it is a setup this homelab saved, bound to the address the candidate names
// too. A read-only PLAN reports the document; it has to be the one whose hash
// refused the INIT. Nil means the document is not known here.
func savedSetupAtNodeAddress(ctx context.Context, lifecycle StackKitLifecycleConfig, sender StackKitCommandSender, jobID string, request StackKitLifecycleRequest, release stackkitrelease.Release, specHash string) ([]byte, error) {
	if lifecycle.SavedSetupAtAddress == nil {
		return nil, nil
	}
	inspect := request
	inspect.Operation = StackKitLifecyclePlan
	// The node's own Inventory: the rollout's belongs to the replacement.
	inspect.InventoryJSON = nil
	inspect, err := NormalizeStackKitLifecycleRequest(inspect)
	if err != nil {
		return nil, err
	}
	result, _, err := dispatchTypedStackKitOperation(ctx, sender, jobID+"-saved-setup", inspect, release, nil)
	if err != nil {
		return nil, err
	}
	_, planned, err := typedStackKitPlanBinding(result, true)
	if err != nil {
		return nil, err
	}
	held, err := stackkitcommand.CommittedBaselineSpec(result)
	if err != nil || len(held) == 0 || planned != specHash {
		return nil, err
	}
	var node, candidate map[string]any
	if err := json.Unmarshal(held, &node); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(request.CandidateSpecJSON, &candidate); err != nil {
		return nil, err
	}
	if !specv2.SameDomain(candidate, node) {
		return nil, nil
	}
	known, err := lifecycle.SavedSetupAtAddress(ctx, request, held)
	if err != nil || !known {
		return nil, err
	}
	return held, nil
}

// bindRoutingAdditionalDomainsIntent enables current-intent PLAN inspection
// for exact-routing rollouts that add custom domains beside an already set-up
// single-document home (platform-do1401). Split-prefix homes keep no CAS
// replacement.
func bindRoutingAdditionalDomainsIntent(job *Job, request *StackKitLifecycleRequest) {
	if job == nil || request == nil || request.ExpectedSpecHash != "" || request.modern != nil ||
		request.privilegedRouteSettlement || request.AddressPrefix != "" || request.BoundSpecPath != "" {
		return
	}
	_, exact, err := routingBindingFromJob(job)
	if err != nil || !exact {
		return
	}
	if len(routingAdditionalDomainsFromJob(job)) == 0 && len(routingRemovedAdditionalDomainsFromJob(job)) == 0 {
		return
	}
	request.inspectCurrentIntent = true
	request.routingAdditionalDomains = true
}

func routingRemovedAdditionalDomainsFromJob(job *Job) []string {
	return routingDomainListFromJobResult(job, "routing_removed_additional_domains")
}

func routingAdditionalDomainsFromJob(job *Job) []string {
	return routingDomainListFromJobResult(job, "routing_additional_domains")
}

func routingDomainListFromJobResult(job *Job, key string) []string {
	if job == nil {
		return nil
	}
	raw, ok := job.Result[key]
	if !ok || raw == nil {
		return nil
	}
	switch typed := raw.(type) {
	case []string:
		return typed
	case []interface{}:
		out := make([]string, 0, len(typed))
		for _, item := range typed {
			if s := strings.TrimSpace(stringFromInterface(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		return splitMetadataList(typed)
	default:
		return nil
	}
}

// requireOnlyRouteAddressesChanged refuses an additional-domain replacement if
// the node's current StackSpec differs from the candidate outside
// routes.*.addresses (and identity.signInOwnerKey, which is preserved from the
// node) and StackKits CUE normalization defaults (such as
// observability.agentBudget or access.*.ownerRemoteOptIn: false). This prevents
// overwriting foreign edits on the node while still admitting unedited unbound
// custom-domain homes whose stored document was CUE-normalized on the node.
func requireOnlyRouteAddressesChanged(baseline, candidate []byte) error {
	var baseDoc, candDoc map[string]any
	if err := json.Unmarshal(baseline, &baseDoc); err != nil {
		return fmt.Errorf("decode current node StackSpec: %w", err)
	}
	if err := json.Unmarshal(candidate, &candDoc); err != nil {
		return fmt.Errorf("decode candidate StackSpec: %w", err)
	}
	if !specv2.SameSetupBesidesRouteAddresses(candDoc, baseDoc) {
		return errors.New("the node's StackSpec differs outside routes.*.addresses; refusing to overwrite unrelated changes while reconciling additional domain addresses")
	}
	return nil
}

// currentIntentAwaitsPrivilegedRouteSettlement reports a current-intent plan
// that stopped only because the stored intent keeps a privileged access
// policy reachable without the owner opt-in, while the rollout carries a
// candidate that settles every policy the node named.
func currentIntentAwaitsPrivilegedRouteSettlement(err error, candidateJSON []byte) bool {
	var failed *typedStackKitOperationError
	if !errors.As(err, &failed) || failed.Failure.ReasonCode != stackKitReasonPrivilegedRouteOwnerDecision || len(failed.Failure.AccessPolicyRefs) == 0 || len(candidateJSON) == 0 {
		return false
	}
	var candidate map[string]any
	if json.Unmarshal(candidateJSON, &candidate) != nil {
		return false
	}
	access, _ := candidate["access"].(map[string]any)
	for _, ref := range failed.Failure.AccessPolicyRefs {
		policy, _ := access[ref].(map[string]any)
		if policy == nil || (policy["exposure"] != "local-only" && policy["ownerRemoteOptIn"] != true) {
			return false
		}
	}
	return true
}
