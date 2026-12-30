package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

const rolloutRetryCandidateField = jobs.RolloutRetryCandidateSHA256Field

// importCandidateSuccessorField records the exact committed successor when
// the owner's settlement goes forward after the original server is given up.
const importCandidateSuccessorField = "import_candidate_successor_sha256"

// maxPrivilegedRouteSettlementAttempts bounds the walk over one choice's failed
// rollouts.
const maxPrivilegedRouteSettlementAttempts = 100

// nextPrivilegedRouteSettlementSource returns the source of the owner's next
// attempt at a settlement. A choice sent once keeps its source, so a repeated
// request finds the same job. After that rollout ended while the choice is still
// open, the next attempt gets a source of its own.
func (o *Orchestrator) nextPrivilegedRouteSettlementSource(ctx context.Context, req RolloutRetryRequest, candidateSHA string) (string, error) {
	base := privilegedRouteSettlementSourceRef(candidateSHA)
	source := base
	now := time.Now().UTC()
	if o.now != nil {
		now = o.now()
	}
	for range maxPrivilegedRouteSettlementAttempts {
		attempt, err := o.jobStore.GetJob(ctx, req.TenantID, exactRolloutRetryJobID(exactRolloutRetryKey(req.StackID, source, req.LeaseID)))
		if errors.Is(err, controlplane.ErrNotFound) {
			return source, nil
		}
		if err != nil {
			return "", fmt.Errorf("%w: load the earlier attempt of a privileged route settlement: %v", ErrRolloutRetryUnavailable, err)
		}
		switch canonicalEnrollmentJobState(attempt.State) {
		case string(jobs.JobStateFailed), string(jobs.JobStateCancelled):
			if retryAfter, limited := jobs.JobResultRetryAfter(attempt.Result); limited && now.Before(retryAfter) {
				return "", &RolloutRetryNotYetError{RetryAfter: retryAfter}
			}
		case string(jobs.JobStateCompleted):
		default:
			return source, nil
		}
		source = base + "-after-" + attempt.ID
	}
	return "", fmt.Errorf("%w: too many attempts at this privileged route settlement", ErrRolloutRetryInvalid)
}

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
// job to the node document the stack's last applied rollout recorded (or, for
// an older running single-node home set up before rollout bindings were saved,
// its single stack-spec.yaml): the rollout first plans that document, continues
// only when the node refuses it for exactly this owner decision, and INIT then
// replaces that same file. A settlement never writes a document of its own
// beside the node's intent.
func privilegedRouteSettlementIntent(status string, config map[string]any, req RolloutRetryRequest, serverID string) (map[string]any, error) {
	binding, applied := settlementSingleNodeStackSpec(status, config)
	if !applied {
		return nil, fmt.Errorf("%w: a privileged route settlement needs the stack's applied single node StackSpec", ErrRolloutRetryInvalid)
	}
	agentID := runtimeidentity.LeaseRuntimeAgentID(req.TenantID, req.LeaseID)
	if agentID == "" {
		return nil, fmt.Errorf("%w: lease has no runtime agent identity", ErrRolloutRetryInvalid)
	}
	return map[string]any{
		"source_job_id": req.SourceJobID, "lease_id": req.LeaseID, "server_id": serverID,
		"agent_id": agentID, "stackkit": jobs.NormalizeStackKitRef(binding.StackKit), "spec_path": filepath.Base(binding.SpecPath),
	}, nil
}

// HasAppliedStackSpec reports whether the stack records the single node
// StackSpec its last applied rollout wrote, which a settlement replaces.
func HasAppliedStackSpec(config map[string]any) bool {
	_, ok := appliedSingleNodeStackSpec(config)
	return ok
}

// CanSettlePrivilegedRoutes reports whether a stack can run an in-place
// privileged-route settlement through retry-rollout: either it records an
// applied single-node StackSpec, or it is an older running single-node home
// (basement-kit or cloud-kit) set up before rollout bindings were recorded.
// Stacks that recorded a bound-spec or split-prefix binding stay excluded.
func CanSettlePrivilegedRoutes(status string, config map[string]any) bool {
	_, ok := settlementSingleNodeStackSpec(status, config)
	return ok
}

func settlementSingleNodeStackSpec(status string, config map[string]any) (jobs.StackKitRolloutBinding, bool) {
	if binding, ok := appliedSingleNodeStackSpec(config); ok {
		return binding, true
	}
	// If a rollout binding was recorded and rejected above (e.g. bound-spec /
	// split-prefix), never fall back to a default single-node spec.
	if _, recorded := jobs.DecodeStackKitRolloutBinding(config[jobs.StackKitRolloutBindingResultField]); recorded {
		return jobs.StackKitRolloutBinding{}, false
	}
	// An older running home has no rollout binding until its first settlement
	// completes. Once submitted, the rollout transitions the stack to
	// provisioning and (if a transient error occurs) error; keep it eligible
	// only when its PendingSettlement was explicitly recorded for that older
	// running home, so a never-applied stack with a failed-source-job retry is
	// never diverted onto a synthetic stack-spec.yaml binding.
	pending, pendingErr := controlplane.PendingSettlementOf(config)
	hasLegacyPending := pendingErr == nil && pending != nil && pending.LegacyRunningHome
	if strings.TrimSpace(status) != persistentStateRunning && !hasLegacyPending {
		return jobs.StackKitRolloutBinding{}, false
	}
	committed, _ := providerIdentityMap(config["stack_spec_v2"])
	kit, _ := committed["kit"].(map[string]any)
	slug := jobs.NormalizeStackKitRef(strings.TrimSpace(stringFromAny(kit["slug"])))
	if slug != "basement-kit" && slug != "cloud-kit" {
		return jobs.StackKitRolloutBinding{}, false
	}
	if hasLegacySplitPrefixBinding(config, committed) {
		return jobs.StackKitRolloutBinding{}, false
	}
	return jobs.StackKitRolloutBinding{StackKit: slug, SpecPath: "stack-spec.yaml"}, true
}

func hasLegacySplitPrefixBinding(config map[string]any, committed map[string]any) bool {
	if netMap, ok := providerIdentityMap(committed["network"]); ok {
		if domMap, ok := providerIdentityMap(netMap["domain"]); ok {
			base := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(stringFromAny(domMap["base"]))), ".")
			if base == "kombify.me" || strings.HasSuffix(base, ".kombify.me") {
				return true
			}
		}
	}
	if meta, ok := providerIdentityMap(committed["metadata"]); ok {
		if strings.EqualFold(strings.TrimSpace(stringFromAny(meta["address_mode"])), "kombify-me") ||
			strings.EqualFold(strings.TrimSpace(stringFromAny(meta["requested_address_mode"])), "kombify-me") ||
			strings.TrimSpace(stringFromAny(meta["kombify_me_address_prefix"])) != "" {
			return true
		}
	}
	if strings.TrimSpace(stringFromAny(config["kombify_me_address_prefix"])) != "" ||
		strings.TrimSpace(stringFromAny(config["bound_spec_path"])) != "" {
		return true
	}
	if userCfg, ok := providerIdentityMap(config["user_config"]); ok {
		if strings.TrimSpace(stringFromAny(userCfg["kombify_me_address_prefix"])) != "" ||
			strings.TrimSpace(stringFromAny(userCfg["bound_spec_path"])) != "" {
			return true
		}
	}
	return false
}

func appliedSingleNodeStackSpec(config map[string]any) (jobs.StackKitRolloutBinding, bool) {
	binding, applied := jobs.DecodeStackKitRolloutBinding(config[jobs.StackKitRolloutBindingResultField])
	specBase := filepath.Base(binding.SpecPath)
	return binding, applied && binding.BoundSpecPath == "" && binding.InitSpecPath == "" && strings.TrimSpace(binding.StackKit) != "" &&
		(specBase == "stack-spec.yaml" || specBase == "stack-spec.v2.json")
}

// privilegedRouteSettlementRetry reports whether a retry carries the owner's
// settlement of a stack saved before the owner opt-in rule: the candidate is
// the choice this stack still waits for, exactly Homelab's settlement of the
// stored spec, or the settlement the pinned CLI completed for its other retired
// settings. With the pinned release at hand only a prepared settlement it
// confirmed in place of the stored document passes. While a choice waits,
// nothing else rolls out.
func (o *Orchestrator) privilegedRouteSettlementRetry(ctx context.Context, config map[string]any, candidate map[string]any, candidateSHA string) (bool, error) {
	pending, err := controlplane.PendingSettlementOf(config)
	if err != nil {
		return false, err
	}
	if pending != nil {
		if sha, digestErr := rolloutCandidateDigest(pending.Candidate); digestErr == nil && sha == candidateSHA {
			return true, nil
		}
	}
	committed, _ := providerIdentityMap(config["stack_spec_v2"])
	if len(specv2.LegacyPrivilegedPolicies(committed)) == 0 || len(specv2.ClassifyPrivilegedRouteSettlement(committed, candidate)) == 0 {
		if pending != nil {
			return false, controlplane.ErrSettlementPending
		}
		return false, nil
	}
	_, settlement := specv2.IsPrivilegedRouteSettlement(committed, candidate)
	corrector := o.privilegedRouteCorrector()
	if corrector == nil {
		if !settlement && pending != nil {
			return false, controlplane.ErrSettlementPending
		}
		return settlement, nil
	}
	option, prepared := corrector.CorrectPrivilegedRoutes(ctx, committed).PreparedOption(candidate)
	switch {
	case prepared && option.Correction == specv2.CorrectionReady:
		return true, nil
	case prepared && option.Correction == specv2.CorrectionNotSupported:
		return false, fmt.Errorf("%w: the installed StackKits release does not replace this server's stored StackSpec with the correction", ErrRolloutRetryInvalid)
	case prepared:
		return false, fmt.Errorf("%w: the installed StackKits release could not confirm the correction of this server's stored StackSpec", ErrRolloutRetryUnavailable)
	case settlement:
		return false, fmt.Errorf("%w: the candidate is not a prepared correction of this server's stored StackSpec", ErrRolloutRetryInvalid)
	case pending != nil:
		return false, controlplane.ErrSettlementPending
	}
	return false, nil
}

func (o *Orchestrator) privilegedRouteCorrector() specv2.PrivilegedRouteCorrector {
	if configured := o.cfg.RolloutRetrySpecValidator; configured != nil {
		corrector, _ := configured.(specv2.PrivilegedRouteCorrector)
		return corrector
	}
	cli, err := specv2.NewCLIValidatorFromEnv()
	if err != nil || cli == nil {
		return nil
	}
	return cli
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
	if bound := stringFromAny(current.Config[rolloutRetryCandidateField]); bound != "" && bound != opts.rolloutRetryCandidateSHA && !opts.rolloutRetrySettlement {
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
	if opts.rolloutRetrySettlement {
		return o.submitPrivilegedRouteSettlement(ctx, stack, current, opts)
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
	delete(config, importCandidateSuccessorField)
	updated, err := store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: req.TenantID, StackID: req.StackID, ExpectedUpdatedAt: current.UpdatedAt, Config: config, ManagedWikiCommit: controlplane.ManagedWikiCommitProof{Admission: admission},
	})
	if err != nil {
		return fmt.Errorf("%w: canonical repair revision changed", ErrRolloutRetryInvalid)
	}
	stack.config = updated.Config
	return nil
}

// submitPrivilegedRouteSettlement records the owner's choice beside the stored
// StackSpec, bound to the one rollout that may apply it. The stored StackSpec
// changes only once that rollout applied the choice on the server.
func (o *Orchestrator) submitPrivilegedRouteSettlement(ctx context.Context, stack *orchestratorStack, current *controlplane.Stack, opts ProvisionStackOptions) error {
	// The deploy that follows refuses this too; recorded first, the choice and
	// the unfinished change would block each other.
	if err := o.refuseOtherDeployDuringModernChange(ctx, stack, opts); err != nil {
		return fmt.Errorf("%w: %w", ErrRolloutRetryInvalid, err)
	}
	pending, err := controlplane.PendingSettlementOf(current.Config)
	if err != nil {
		return err
	}
	legacyRunningHome := !HasAppliedStackSpec(current.Config) &&
		(CanSettlePrivilegedRoutes(current.Status, current.Config) || (pending != nil && pending.LegacyRunningHome))
	record := &controlplane.PendingSettlement{
		JobID: opts.rolloutRetryNewID, Candidate: opts.rolloutRetryCandidate,
		LeaseID: opts.RequiredLeaseID, ServerID: firstNonEmptyString(opts.RequiredServerID, opts.rolloutRetryHomeServer),
		LegacyRunningHome: legacyRunningHome,
	}
	if pending != nil {
		if pending.JobID == record.JobID {
			stack.config = current.Config
			return nil
		}
		// Another process may have sent the choice on record a moment ago.
		inFlight, jobErr := o.settlementInFlight(ctx, current.TenantID, pending)
		if jobErr != nil {
			return fmt.Errorf("%w: load the choice already sent: %v", ErrRolloutRetryUnavailable, jobErr)
		}
		if inFlight {
			return fmt.Errorf("%w: another choice for this stack is already in flight", ErrRolloutRetryInvalid)
		}
	}
	updated, err := o.effectiveStackStore().CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: current.TenantID, StackID: current.ID, ExpectedUpdatedAt: current.UpdatedAt, Config: current.Config, SubmitSettlement: record,
	})
	if errors.Is(err, controlplane.ErrConflict) {
		return fmt.Errorf("%w: the stack changed while the choice was sent; repeat it", ErrRolloutRetryInvalid)
	}
	if err != nil {
		return fmt.Errorf("%w: record the owner's choice: %v", ErrRolloutRetryUnavailable, err)
	}
	stack.config = updated.Config
	return nil
}

func (o *Orchestrator) settlementInFlight(ctx context.Context, tenantID string, pending *controlplane.PendingSettlement) (bool, error) {
	sent, err := o.jobStore.GetJob(ctx, tenantID, pending.JobID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	return err == nil && JobStateInFlight(sent.State), err
}

// settleBeforeRollout stands before every provision and deploy. While the
// server of the owner's choice is there, only the rollout of that choice may
// change it. Once that server was given up nothing is left to settle on it: the
// choice becomes the stored StackSpec, and the next server starts with it; that
// is reported.
func (o *Orchestrator) settleBeforeRollout(ctx context.Context, stack *orchestratorStack) (bool, error) {
	if err := o.homeReachBeforeRollout(ctx, stack); err != nil {
		return false, err
	}
	pending, err := controlplane.PendingSettlementOf(stack.config)
	if err != nil || pending == nil {
		return false, err
	}
	inFlight, err := o.settlementInFlight(ctx, stack.tenantID, pending)
	if err != nil {
		return false, err
	}
	if inFlight {
		return false, controlplane.ErrSettlementPending
	}
	there, err := o.settlementServerThere(ctx, stack, pending)
	if err != nil {
		return false, err
	}
	if there {
		return false, controlplane.ErrSettlementPending
	}
	store := o.effectiveStackStore()
	current, err := store.GetStack(ctx, stack.tenantID, stack.id)
	if err != nil {
		return false, err
	}
	config := cloneProvisionSpec(current.Config)
	delete(config, rolloutRetryCandidateField)
	if _, imported := config[importCandidateValidationField]; imported {
		digest, err := rolloutCandidateDigest(pending.Candidate)
		if err != nil {
			return false, err
		}
		config[importCandidateSuccessorField] = digest
	}

	updated, err := store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
		TenantID: stack.tenantID, StackID: stack.id, ExpectedUpdatedAt: current.UpdatedAt, Config: config, ApplySettlementJobID: pending.JobID,
	})
	if err != nil {
		return false, err
	}
	stack.config = updated.Config
	return true, nil
}

// settlementServerThere reports whether the choice can still reach the server it
// was sent to: the server belongs to the stack and its lease is active.
func (o *Orchestrator) settlementServerThere(ctx context.Context, stack *orchestratorStack, pending *controlplane.PendingSettlement) (bool, error) {
	if pending.ServerID == "" {
		return true, nil
	}
	runtimes, _, err := o.canonicalDeployRuntimeEvidence(ctx, stack.id, stack)
	if err != nil {
		return false, err
	}
	if !slices.ContainsFunc(runtimes, func(runtime controlplane.ServerRuntime) bool {
		return runtime.ID == pending.ServerID && runtime.DecommissionedAt == nil
	}) {
		return false, nil
	}
	if pending.LeaseID == "" {
		return true, nil
	}
	lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, pending.LeaseID)
	if errors.Is(err, stackrouting.ErrInvalid) {
		return false, nil
	}
	return lease != nil, err
}

// EarlierPrivilegedRouteSettlements returns the choices sent before the one the
// given rollout carries. It refuses a rollout whose choice is not the recorded
// one.
func (o *Orchestrator) EarlierPrivilegedRouteSettlements(ctx context.Context, tenantID, stackID, jobID string) ([]map[string]any, error) {
	stack, err := o.effectiveStackStore().GetStack(ctx, tenantID, stackID)
	if err != nil {
		return nil, err
	}
	pending, err := controlplane.PendingSettlementOf(stack.Config)
	if err != nil {
		return nil, err
	}
	if pending == nil || pending.JobID != jobID {
		return nil, controlplane.ErrSettlementPending
	}
	return pending.Earlier, nil
}

// settlementCommitTimeout bounds the write that closes an applied choice. The
// server already runs it, so a shutdown does not cut this write off.
const settlementCommitTimeout = 15 * time.Second

// CommitPrivilegedRouteSettlement closes the owner's choice after its rollout
// applied it on the server: one write makes it the stored StackSpec, records the
// rollout and removes the pending record. Without that write the choice stays
// open and the rollout failed.
func (o *Orchestrator) CommitPrivilegedRouteSettlement(ctx context.Context, tenantID, stackID, jobID string, binding jobs.StackKitRolloutBinding) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), settlementCommitTimeout)
	defer cancel()
	store := o.effectiveStackStore()
	for range 3 {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return err
		}
		config := stackConfigWithRolloutBinding(stack.Config, binding)
		delete(config, rolloutRetryCandidateField)
		_, err = store.CompareAndSwapStackConfig(ctx, controlplane.StackConfigCAS{
			TenantID: tenantID, StackID: stackID, ExpectedUpdatedAt: stack.UpdatedAt, Config: config, ApplySettlementJobID: jobID,
		})
		if !errors.Is(err, controlplane.ErrConflict) {
			return err
		}
	}
	return controlplane.ErrConflict
}

// admitJobBesideSettlement is asked when a job starts on this process. Between
// its enqueue and now the owner may have sent a choice, from another process
// too: then only the rollout of that choice may change the home. A job that
// changes several homes, as a move does, waits for the choice on each of them.
//
// An open change of the home's address holds the same jobs back, and a job from
// before that change ends here: it carries the address from before. A rollback
// that kept the saved setup ends the jobs that would bring that setup back,
// even the rollout of a choice.
func (o *Orchestrator) admitJobBesideSettlement(ctx context.Context, job jobs.JobSnapshot) error {
	settlement := job.Type == jobs.JobTypeDeploy && job.Payload[jobs.RolloutRetryPrivilegedRouteSettlementField] == true
	if !settlement && !settlementHoldsJob(job) && !jobAppliesSavedSetup(job) {
		return nil
	}
	tenantID, store := firstNonEmptyJobString(job, "tenant_id"), o.effectiveStackStore()
	if store == nil || tenantID == "" || job.TargetID == "" {
		return o.admitImportedCandidate(ctx, job, nil)
	}
	if jobAppliesSavedSetup(job) {
		for _, stackID := range controlplane.JobStackIDs(controlplane.Job{Type: string(job.Type), StackID: job.TargetID, Payload: job.Payload}) {
			stack, err := store.GetStack(ctx, tenantID, stackID)
			if errors.Is(err, controlplane.ErrNotFound) {
				if err := o.admitImportedCandidate(ctx, job, nil); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if err := o.admitImportedCandidate(ctx, job, stack.Config); err != nil {
				return err
			}
			if err := controlplane.RequireDecidedRollback(stack.Config); err != nil {
				return jobs.NewPermanentError(err)
			}
		}
	}
	if settlement {
		_, err := o.EarlierPrivilegedRouteSettlements(ctx, tenantID, job.TargetID, job.ID)
		if errors.Is(err, controlplane.ErrSettlementPending) {
			return jobs.NewPermanentError(fmt.Errorf("%w: another choice replaced this one", err))
		}
		return err
	}
	for _, stackID := range controlplane.JobStackIDs(controlplane.Job{Type: string(job.Type), StackID: job.TargetID, Payload: job.Payload}) {
		stack, err := store.GetStack(ctx, tenantID, stackID)
		if errors.Is(err, controlplane.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := controlplane.RequireNoPendingSettlement(stack.Config); err != nil {
			return jobs.NewPermanentError(err)
		}
		if err := o.admitJobBesideHomeReach(ctx, stack, job); err != nil {
			return err
		}
	}
	return nil
}

// settlementHoldsJob reports the jobs that change what a home runs or how it is
// set up. Reading it, backing it up and removing it stay possible.
func settlementHoldsJob(job jobs.JobSnapshot) bool {
	switch job.Type {
	case jobs.JobTypeProvision, jobs.JobTypeDeploy, jobs.JobTypeDriftResolve, jobs.JobTypeWorkloadRelocation, jobs.JobTypeSupportIONOSMemoryReplacement:
		return true
	case jobs.JobTypeStackKitLifecycle:
		return settlementHoldsOperation(stringResult(job.Payload["operation"]), boolResult(job.Payload["dry_run"]))
	default:
		return false
	}
}

// jobAppliesSavedSetup reports the jobs that bring the saved setup, or one made
// from it, to a server. After a rollback that left it undecided they would redo
// what was undone.
func jobAppliesSavedSetup(job jobs.JobSnapshot) bool {
	if job.Type != jobs.JobTypeStackKitLifecycle {
		return settlementHoldsJob(job)
	}
	return operationAppliesSavedSetup(stringResult(job.Payload["operation"]), stringResult(job.Payload["candidate_spec_json"]) != "")
}

// operationAppliesSavedSetup asks for no trial run: none of these has one.
func operationAppliesSavedSetup(operation string, candidate bool) bool {
	switch operation {
	case jobs.StackKitLifecycleInit, jobs.StackKitLifecycleAdvancedChangeSet, jobs.StackKitLifecycleDriftReconcile:
		return true
	default:
		return candidate && !jobs.IsStackKitObservationOperation(operation)
	}
}

func settlementHoldsOperation(operation string, dryRun bool) bool {
	switch operation {
	case jobs.StackKitLifecycleBackupRun, jobs.StackKitLifecycleApplicationInspect, jobs.StackKitLifecycleApplicationVerify,
		jobs.StackKitLifecycleApplicationConnectorVerify, jobs.StackKitLifecycleApplicationHomeGraphSync,
		jobs.StackKitLifecycleApplicationStackPlan, jobs.StackKitLifecycleApplicationStackVerify:
		return false
	default:
		return !dryRun && !jobs.IsStackKitObservationOperation(operation)
	}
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
