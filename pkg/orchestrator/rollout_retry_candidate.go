package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/specv2"
)

const rolloutRetryCandidateField = jobs.RolloutRetryCandidateSHA256Field

// rolloutRetrySettlementField records the digest of the candidate the owner
// approved as a privileged route settlement, so a retry after a failure before
// dispatch replays the same settlement although the committed spec moved.
const rolloutRetrySettlementField = "privileged_route_settlement_sha256"

// privilegedRouteSettlementSourcePrefix names the source of a privileged
// route settlement that runs without a failed deploy job: the settlement
// itself, by its candidate digest. It is never a job id.
const privilegedRouteSettlementSourcePrefix = "privileged-route-settlement-"

func privilegedRouteSettlementSourceRef(candidateSHA string) string {
	return privilegedRouteSettlementSourcePrefix + strings.TrimPrefix(strings.TrimSpace(candidateSHA), "sha256:")
}

func isPrivilegedRouteSettlementSourceRef(sourceJobID string) bool {
	return strings.HasPrefix(strings.TrimSpace(sourceJobID), privilegedRouteSettlementSourcePrefix)
}

// privilegedRouteSettlementIntent binds a settlement without a failed deploy
// job to the node document the stack's last applied rollout recorded: the
// rollout first plans that document, continues only when the node refuses it
// for exactly this owner decision, and INIT then replaces that same file. A
// settlement never writes a document of its own beside the node's intent.
func privilegedRouteSettlementIntent(config map[string]any, req RolloutRetryRequest, serverID string) (map[string]any, error) {
	binding, applied := jobs.DecodeStackKitRolloutBinding(config[jobs.StackKitRolloutBindingResultField])
	specBase := filepath.Base(binding.SpecPath)
	if !applied || binding.BoundSpecPath != "" || binding.InitSpecPath != "" || strings.TrimSpace(binding.StackKit) == "" ||
		(specBase != "stack-spec.yaml" && specBase != "stack-spec.v2.json") {
		return nil, fmt.Errorf("%w: a privileged route settlement needs the stack's applied single node StackSpec", ErrRolloutRetryInvalid)
	}
	agentID := runtimeidentity.LeaseRuntimeAgentID(req.TenantID, req.LeaseID)
	if agentID == "" {
		return nil, fmt.Errorf("%w: lease has no runtime agent identity", ErrRolloutRetryInvalid)
	}
	return map[string]any{
		"source_job_id": req.SourceJobID, "lease_id": req.LeaseID, "server_id": serverID,
		"agent_id": agentID, "stackkit": jobs.NormalizeStackKitRef(binding.StackKit), "spec_path": specBase,
	}, nil
}

// ApprovedPrivilegedRouteSettlement reports whether a retry would replay the
// settlement the owner already approved for this stack: its candidate, or the
// committed spec when it carries none, is the recorded settlement. The route
// asks the owner again before such a replay can start a rollout.
func ApprovedPrivilegedRouteSettlement(config map[string]any, candidate map[string]any) bool {
	if len(candidate) == 0 {
		candidate, _ = providerIdentityMap(config["stack_spec_v2"])
	}
	sha, err := rolloutCandidateDigest(candidate)
	recorded := strings.TrimSpace(stringFromAny(config[rolloutRetrySettlementField]))
	return err == nil && sha != "" && recorded == sha
}

func isPrivilegedRouteSettlementWithoutSource(opts ProvisionStackOptions) bool {
	return opts.rolloutRetrySettlement && isPrivilegedRouteSettlementSourceRef(opts.rolloutRetryJobID)
}

// privilegedRouteSettlementRetry reports whether a retry carries the owner's
// settlement of a stack saved before the owner opt-in rule: the candidate is
// exactly Homelab's settlement of the committed spec, or it is the settlement
// this stack already recorded.
func privilegedRouteSettlementRetry(config map[string]any, candidate map[string]any, candidateSHA string) bool {
	if candidateSHA != "" && stringFromAny(config[rolloutRetrySettlementField]) == candidateSHA {
		return true
	}
	committed, _ := config["stack_spec_v2"].(map[string]any)
	_, settlement := specv2.IsPrivilegedRouteSettlement(committed, candidate)
	return settlement
}

func (o *Orchestrator) repairRolloutCandidate(ctx context.Context, req RolloutRetryRequest, stack *orchestratorStack, opts ProvisionStackOptions) error {
	if len(req.CandidateSpec) == 0 {
		return nil
	}
	store := o.effectiveStackStore()
	if !req.OwnerApproved || store == nil {
		return fmt.Errorf("%w: approved canonical repair authority is required", ErrRolloutRetryInvalid)
	}
	current, err := store.GetStack(ctx, req.TenantID, req.StackID)
	if err != nil {
		return fmt.Errorf("%w: canonical repair stack is unavailable", ErrRolloutRetryUnavailable)
	}
	if current.OwnerSubjectID != req.OwnerID || current.TenantID != req.TenantID {
		return fmt.Errorf("%w: canonical repair ownership changed", ErrRolloutRetryInvalid)
	}
	if current.Status != stack.status {
		return fmt.Errorf("%w: canonical repair stack state changed", ErrRolloutRetryInvalid)
	}
	if bound := stringFromAny(current.Config[rolloutRetryCandidateField]); bound != "" && bound != opts.rolloutRetryCandidateSHA {
		return fmt.Errorf("%w: canonical repair candidate is already bound", ErrRolloutRetryInvalid)
	}
	baseline, _ := current.Config["stack_spec_v2"].(map[string]any)
	// A stack saved before the owner opt-in rule for privileged routes has no
	// change-set authority left: its stored intent plans no more. Its owner's
	// settlement of exactly those routes rolls out instead; the route admitted
	// who asked for it and StackKits admits nothing else on the node.
	if !opts.rolloutRetrySettlement {
		if _, applied := jobs.DecodeStackKitRolloutBinding(current.Config[jobs.StackKitRolloutBindingResultField]); applied {
			return fmt.Errorf("%w: applied installations require their existing change-set authority", ErrRolloutRetryInvalid)
		}
		if err := specv2.RequireRolloutRepairIntent(baseline, req.CandidateSpec); err != nil {
			return fmt.Errorf("%w: %v", ErrRolloutRetryInvalid, err)
		}
	}
	validator := o.cfg.RolloutRetrySpecValidator
	if validator == nil {
		cli, resolveErr := specv2.NewCLIValidatorFromEnv()
		if resolveErr != nil || cli == nil {
			return fmt.Errorf("%w: pinned canonical repair validator is unavailable", ErrRolloutRetryUnavailable)
		}
		validator = cli
	}
	if err := validator.ValidateSpec(ctx, req.CandidateSpec); err != nil {
		return fmt.Errorf("%w: canonical repair validation failed", ErrRolloutRetryInvalid)
	}
	if err := o.requireExactManagedRuntimeDeploy(ctx, stack, req.LeaseID, opts.RequiredServerID); err != nil {
		return err
	}
	committedWiki, err := registrySpecJSON(baseline)
	if err != nil {
		return err
	}
	candidateWiki, err := registrySpecJSON(req.CandidateSpec)
	if err != nil {
		return err
	}
	admission, err := jobs.PrepareManagedWikiChange(ctx, req.TenantID, req.OwnerID, req.StackID, committedWiki, candidateWiki, false)
	if err != nil {
		return err
	}
	config := cloneProvisionSpec(current.Config)
	config["stack_spec_v2"] = req.CandidateSpec
	config[rolloutRetryCandidateField] = opts.rolloutRetryCandidateSHA
	if opts.rolloutRetrySettlement {
		config[rolloutRetrySettlementField] = opts.rolloutRetryCandidateSHA
	}
	updated, err := store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: current.UpdatedAt, Config: config, ManagedWikiCommit: controlplane.ManagedWikiCommitProof{Admission: admission},
	})
	if err != nil {
		return fmt.Errorf("%w: canonical repair revision changed", ErrRolloutRetryInvalid)
	}
	stack.config = updated.Config
	return nil
}

func rolloutCandidateDigest(candidate map[string]any) (string, error) {
	if len(candidate) == 0 {
		return "", nil
	}
	data, err := json.Marshal(candidate)
	if err != nil {
		return "", fmt.Errorf("%w: candidate is not a canonical document", ErrRolloutRetryInvalid)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data)), nil
}
