package orchestrator

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

// rolloutRetryJobScanLimit bounds the in-flight admission scan. A stack that
// has accumulated more jobs than this has far older history than any live
// rollout, and the newest rows are the ones that can still be in flight.
const rolloutRetryJobScanLimit = 50

var (
	ErrRolloutRetryInvalid     = errors.New("invalid exact rollout retry")
	ErrRolloutRetryUnavailable = errors.New("exact rollout retry unavailable")
	// ErrRolloutRetryNotYet refuses a retry that an external authority already
	// declared cannot succeed before its retry-after time.
	ErrRolloutRetryNotYet = errors.New("exact rollout retry is refused before the authority retry-after")
)

// RolloutRetryNotYetError carries the authority's retry-after time so the
// route can answer with a structured, retryable denial.
type RolloutRetryNotYetError struct {
	RetryAfter time.Time
}

func (e *RolloutRetryNotYetError) Error() string {
	return fmt.Sprintf("%v: retry after %s", ErrRolloutRetryNotYet, e.RetryAfter.UTC().Format(time.RFC3339))
}

func (e *RolloutRetryNotYetError) Unwrap() error { return ErrRolloutRetryNotYet }

const (
	rolloutRetryKindField        = "rollout_retry_kind"
	rolloutRetryKindExact        = "exact-existing-runtime"
	rolloutRetryKeyField         = "rollout_retry_key"
	rolloutRetrySourceField      = "rollout_retry_source_job_id"
	rolloutRetryLeaseField       = "rollout_retry_lease_id"
	rolloutRetryServerField      = "rollout_retry_server_id"
	rolloutRetryReplacementField = "rollout_retry_replacement_job_id"
)

type RolloutRetryRequest struct {
	RequestContext          context.Context
	StackID                 string
	TenantID                string
	OwnerID                 string
	StackName               string
	SourceJobID             string
	LeaseID                 string
	CandidateSpec           map[string]any
	OwnerApproved           bool
	CurrentSpecHash         string
	IssueOwnerSpecBootstrap func() (*jobs.OwnerSpecBootstrap, error)
}

type RolloutRetryResult struct {
	JobID            string
	LeaseID          string
	ServerID         string
	IdempotentReplay bool
}

// RetryRollout starts only the rollout phase on an already active exact lease.
// It never enters provider provisioning and every repeat maps to the same
// deterministic durable job.
func (o *Orchestrator) RetryRollout(req RolloutRetryRequest) (*RolloutRetryResult, error) {
	if o == nil || o.jobStore == nil {
		return nil, fmt.Errorf("%w: job authority is required", ErrRolloutRetryUnavailable)
	}
	if normalizeErr := normalizeRolloutRetryRequest(&req); normalizeErr != nil {
		return nil, normalizeErr
	}
	if strings.TrimSpace(req.LeaseID) != "" && o.leaseLister == nil {
		return nil, fmt.Errorf("%w: job and lease authorities are required", ErrRolloutRetryUnavailable)
	}
	ctx := req.RequestContext
	if ctx == nil {
		ctx = o.ctx
	}

	unlockStack := o.stackLocks.lock(req.StackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()
	stack, opts, serverID, prepareErr := o.prepareRolloutRetry(ctx, &req)
	if prepareErr != nil {
		return nil, prepareErr
	}
	receipt := rolloutRetryDispatchResult(opts)

	replayID, found, rehydrate, replayErr := o.findRolloutRetryReplay(ctx, req.TenantID, req.StackID, opts, receipt)
	if replayErr != nil {
		return nil, replayErr
	}
	if found && !rehydrate {
		o.recordRolloutRetrySupersession(ctx, req.TenantID, req.SourceJobID, replayID)
		return &RolloutRetryResult{
			JobID: replayID, LeaseID: opts.RequiredLeaseID, ServerID: serverID, IdempotentReplay: true,
		}, nil
	}
	if rehydrate {
		return o.dispatchRolloutRetry(ctx, stack, req, opts, serverID, true)
	}
	// A new retry must not fan a second rollout out beside one that is already
	// in flight. That invariant used to be enforced by requiring the stack
	// status to be exactly "error", but the status is a projection written only
	// while an orchestrator observes the job transition in-process: a job that
	// dies with its process leaves the stack in "provisioning" forever, so the
	// documented recovery path became unreachable for precisely the failures it
	// exists to recover. Ask the authoritative question instead -- is any job
	// for this stack still in flight?
	inFlight, inFlightErr := o.stackHasJobInFlight(ctx, req.TenantID, req.StackID)
	if inFlightErr != nil {
		return nil, fmt.Errorf("%w: load stack jobs for retry admission: %v", ErrRolloutRetryUnavailable, inFlightErr)
	}
	if inFlight {
		return nil, fmt.Errorf("%w: a rollout for this stack is already in flight", ErrRolloutRetryInvalid)
	}
	return o.dispatchRolloutRetry(ctx, stack, req, opts, serverID, false)
}

// stackHasJobInFlight reports whether any job for the stack is still pending,
// waiting or running. Terminal jobs -- however they reached a terminal state --
// do not block a fresh recovery dispatch.
func (o *Orchestrator) stackHasJobInFlight(ctx context.Context, tenantID, stackID string) (bool, error) {
	stackJobs, err := o.jobStore.ListJobsByStack(ctx, tenantID, stackID, rolloutRetryJobScanLimit)
	if err != nil {
		return false, err
	}
	for _, job := range stackJobs {
		if JobStateInFlight(job.State) {
			return true, nil
		}
	}
	return false, nil
}

// JobStateInFlight reports a stored job state that can still finish.
func JobStateInFlight(state string) bool {
	switch canonicalEnrollmentJobState(state) {
	case string(jobs.JobStatePending), string(jobs.JobStateWaiting), string(jobs.JobStateRunning):
		return true
	default:
		return false
	}
}

func normalizeRolloutRetryRequest(req *RolloutRetryRequest) error {
	req.StackID = strings.TrimSpace(req.StackID)
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.SourceJobID = strings.TrimSpace(req.SourceJobID)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	// A Modern rollout may omit the lease and bind to its recorded nodes.
	// Every other retry still names its lease; prepareRolloutRetry refuses
	// an empty lease that is not that Modern case. Only the owner's settlement
	// needs no failed deploy job; prepareRolloutRetry then names its source.
	if req.StackID == "" || req.TenantID == "" || req.OwnerID == "" || (req.SourceJobID == "" && len(req.CandidateSpec) == 0) {
		return fmt.Errorf("%w: stack, tenant, owner, and source job are required", ErrRolloutRetryInvalid)
	}
	if len(req.CandidateSpec) > 0 && !req.OwnerApproved {
		return fmt.Errorf("%w: canonical repair requires owner approval", ErrRolloutRetryInvalid)
	}
	if req.CurrentSpecHash != "" && !jobs.ValidRolloutRetryCurrentSpecHash(req.CurrentSpecHash) {
		return fmt.Errorf("%w: current spec hash must be a normalized SHA-256 binding", ErrRolloutRetryInvalid)
	}
	return nil
}

func (o *Orchestrator) prepareRolloutRetry(
	ctx context.Context,
	req *RolloutRetryRequest,
) (*orchestratorStack, ProvisionStackOptions, string, error) {
	opts := ProvisionStackOptions{
		RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerID, StackName: req.StackName,
	}
	stack, stackErr := o.findStackForJob(ctx, req.StackID, opts)
	if stackErr != nil {
		return nil, opts, "", fmt.Errorf("%w: stack not found", ErrRolloutRetryInvalid)
	}
	if strings.TrimSpace(stack.tenantID) != req.TenantID || strings.TrimSpace(stack.ownerID) != req.OwnerID {
		return nil, opts, "", fmt.Errorf("%w: stack ownership does not match request identity", ErrRolloutRetryInvalid)
	}
	candidate := req.CandidateSpec
	if len(candidate) == 0 {
		// Even an unchanged native retry snapshots its current durable intent.
		// A cached preparation handoff is not that dispatch's authority. A bound
		// repair candidate is the committed spec itself after its admitted CAS
		// write, so a retry of it needs no copy of the same document.
		committed, _ := providerIdentityMap(stack.config["stack_spec_v2"])
		bound := strings.TrimSpace(stringFromAny(stack.config[rolloutRetryCandidateField]))
		if committedSHA, _ := rolloutCandidateDigest(committed); bound == "" || committedSHA == bound {
			candidate = committed
		}
	}
	var digestErr error
	opts.rolloutRetryCandidateSHA, digestErr = rolloutCandidateDigest(candidate)
	if digestErr != nil {
		return nil, opts, "", digestErr
	}
	opts.rolloutRetryCandidate = cloneProvisionSpec(candidate)
	var settlementErr error
	opts.rolloutRetrySettlement, settlementErr = o.privilegedRouteSettlementRetry(ctx, stack.config, candidate, opts.rolloutRetryCandidateSHA)
	if settlementErr != nil {
		return nil, opts, "", settlementErr
	}
	if bound := strings.TrimSpace(stringFromAny(stack.config[rolloutRetryCandidateField])); bound != "" && bound != opts.rolloutRetryCandidateSHA && !opts.rolloutRetrySettlement {
		return nil, opts, "", fmt.Errorf("%w: canonical repair candidate is already bound", ErrRolloutRetryInvalid)
	}
	// A stack whose saved intent predates the owner opt-in rule may have no
	// failed deploy job at all: its plans fail before any rollout starts. The
	// owner's settlement of an applied stack is therefore its own source. There
	// is no node intent lineage to bind, so INIT runs without a CAS hash and
	// StackKits replaces the stored intent only with exactly this settlement.
	settlementSource := opts.rolloutRetrySettlement && (req.SourceJobID == "" || HasAppliedStackSpec(stack.config))
	if settlementSource {
		var sourceErr error
		if req.SourceJobID, sourceErr = o.nextPrivilegedRouteSettlementSource(ctx, *req, opts.rolloutRetryCandidateSHA); sourceErr != nil {
			return nil, opts, "", sourceErr
		}
	} else if req.SourceJobID == "" {
		return nil, opts, "", fmt.Errorf("%w: a rollout without a failed deploy job carries only the owner's privileged route settlement", ErrRolloutRetryInvalid)
	}
	var source *controlplane.Job
	if !settlementSource {
		var sourceErr error
		// The payload carries the Modern change; GetJob leaves it out.
		source, sourceErr = o.jobWithPayload(ctx, req.TenantID, req.SourceJobID)
		if sourceErr != nil {
			return nil, opts, "", fmt.Errorf("%w: source job is not available", ErrRolloutRetryInvalid)
		}
	}
	takeNode := false
	var nodeBinding modernNodeBinding
	if !settlementSource {
		var decideErr error
		var discoveredLease string
		takeNode, nodeBinding, discoveredLease, decideErr = o.modernNodeRetryDecision(ctx, stack, *req, source)
		if decideErr != nil {
			return nil, opts, "", decideErr
		}
		if !takeNode && discoveredLease != "" {
			req.LeaseID = discoveredLease
		}
	}
	serverID := ""
	if takeNode {
		if o.workerStore == nil {
			return nil, opts, "", fmt.Errorf("%w: the enrolled modern nodes cannot be read", ErrRolloutRetryUnavailable)
		}
		if validationErr := validateModernNodeRetrySource(*source, req.StackID); validationErr != nil {
			return nil, opts, "", validationErr
		}
		if retryErr := rolloutRetryNotYet(o, source); retryErr != nil {
			return nil, opts, "", retryErr
		}
		if bindErr := o.requireModernNodesStillBound(ctx, stack, nodeBinding); bindErr != nil {
			return nil, opts, "", bindErr
		}
		serverID = nodeBinding.HomeServerID
		opts.rolloutRetryNodeBound = true
		opts.rolloutRetryHomeServer = nodeBinding.HomeServerID
		opts.rolloutRetryHomeAgent = nodeBinding.HomeAgentID
		opts.rolloutRetryCloudServer = nodeBinding.CloudServerID
		opts.rolloutRetryCloudAgent = nodeBinding.CloudAgentID
		opts.rolloutRetryJobID = req.SourceJobID
		opts.rolloutRetryKey = exactModernNodeRetryKey(req.StackID, req.SourceJobID, nodeBinding)
		opts.rolloutRetryNewID = exactRolloutRetryJobID(opts.rolloutRetryKey)
	} else {
		serverID = runtimeidentity.LeaseServerID(req.LeaseID)
		if serverID == "" {
			return nil, opts, "", fmt.Errorf("%w: lease has no canonical server identity", ErrRolloutRetryInvalid)
		}
		if !settlementSource {
			if validationErr := validateRolloutRetrySource(*source, req.StackID, req.LeaseID, serverID); validationErr != nil {
				return nil, opts, "", validationErr
			}
			if retryErr := rolloutRetryNotYet(o, source); retryErr != nil {
				return nil, opts, "", retryErr
			}
		}
		opts.RequiredLeaseID = req.LeaseID
		opts.RequiredServerID = serverID
		opts.rolloutRetryJobID = req.SourceJobID
		opts.rolloutRetryKey = exactRolloutRetryKey(req.StackID, req.SourceJobID, req.LeaseID)
		opts.rolloutRetryNewID = exactRolloutRetryJobID(opts.rolloutRetryKey)
	}
	if settlementSource {
		if req.CurrentSpecHash != "" {
			return nil, opts, "", fmt.Errorf("%w: a privileged route settlement takes no current spec hash", ErrRolloutRetryInvalid)
		}
		intent, intentErr := privilegedRouteSettlementIntent(stack.status, stack.config, *req, serverID)
		if intentErr != nil {
			return nil, opts, "", intentErr
		}
		opts.rolloutRetryIntent = intent
		return stack, opts, serverID, nil
	}
	// A Modern rollout's phase checkpoints come from the validated source job,
	// never from the request; the deploy job checks them again on the nodes.
	if record, ok := providerIdentityMap(source.Result[jobs.ModernRolloutField]); ok && len(record) > 0 {
		opts.rolloutRetryModern = cloneProvisionSpec(record)
	}
	// The accepted change travels with every retry of its rollout: the retry
	// payload carries it again, so a later retry reads it from this one.
	change, changeErr := jobs.ModernChangeFromPayload(source.Payload)
	if changeErr != nil {
		return nil, opts, "", fmt.Errorf("%w: %v", ErrRolloutRetryInvalid, changeErr)
	}
	opts.modernChange = change
	intentReq := *req
	if opts.rolloutRetryNodeBound {
		// The phase record is the resume authority. A native intent proof that
		// names a lease this retry does not carry does not stop it.
		intentReq.LeaseID = ""
		if req.CurrentSpecHash != "" {
			return nil, opts, "", fmt.Errorf("%w: current spec hash is only admitted for exact partial INIT recovery", ErrRolloutRetryInvalid)
		}
	}
	currentIntent, intentErr := o.rolloutRetryIntentForRequest(ctx, intentReq, *source, serverID, opts.rolloutRetryCandidateSHA)
	if intentErr != nil && !opts.rolloutRetryNodeBound {
		return nil, opts, "", intentErr
	}
	if intentErr == nil {
		opts.rolloutRetryIntent = currentIntent
		opts.rolloutRetryCurrentHash = req.CurrentSpecHash
	}
	return stack, opts, serverID, nil
}

func rolloutRetryNotYet(o *Orchestrator, source *controlplane.Job) error {
	if o == nil || source == nil {
		return nil
	}
	now := time.Now().UTC()
	if o.now != nil {
		now = o.now()
	}
	if retryAfter, limited := jobs.JobResultRetryAfter(source.Result); limited && now.Before(retryAfter) {
		return &RolloutRetryNotYetError{RetryAfter: retryAfter}
	}
	return nil
}

func (o *Orchestrator) dispatchRolloutRetry(
	ctx context.Context,
	stack *orchestratorStack,
	req RolloutRetryRequest,
	opts ProvisionStackOptions,
	serverID string,
	idempotentReplay bool,
) (*RolloutRetryResult, error) {
	if opts.rolloutRetryNodeBound {
		if targetErr := o.requireModernNodesStillBound(ctx, stack, modernNodeBinding{
			HomeAgentID: opts.rolloutRetryHomeAgent, HomeServerID: opts.rolloutRetryHomeServer,
			CloudAgentID: opts.rolloutRetryCloudAgent, CloudServerID: opts.rolloutRetryCloudServer,
		}); targetErr != nil {
			return nil, targetErr
		}
	} else {
		if targetErr := o.validateExactRetryTarget(ctx, stack, opts.RequiredLeaseID, opts.rolloutRetrySettlement); targetErr != nil {
			return nil, targetErr
		}
		if runtimeErr := o.requireExactManagedRuntimeDeploy(ctx, stack, opts.RequiredLeaseID, serverID); runtimeErr != nil {
			return nil, runtimeErr
		}
	}
	if repairErr := o.repairRolloutCandidate(ctx, req, stack, opts); repairErr != nil {
		return nil, repairErr
	}
	if bootstrapErr := issueRolloutRetryOwnerSpecBootstrap(req, &opts); bootstrapErr != nil {
		return nil, bootstrapErr
	}
	jobID, deployErr := o.deployStackWithOptionsLocked(ctx, req.StackID, opts)
	if deployErr != nil {
		return nil, deployErr
	}
	o.recordRolloutRetrySupersession(ctx, req.TenantID, req.SourceJobID, jobID)
	return &RolloutRetryResult{
		JobID: jobID, LeaseID: opts.RequiredLeaseID, ServerID: serverID, IdempotentReplay: idempotentReplay,
	}, nil
}

// recordRolloutRetrySupersession points the failed source job at its
// deterministic replacement so a client polling the source can follow it. The
// pointer is not an authority: a failed write leaves the dispatched retry
// intact and the next idempotent request records it again.
func (o *Orchestrator) recordRolloutRetrySupersession(ctx context.Context, tenantID, sourceJobID, replacementJobID string) {
	recorder, ok := o.jobStore.(controlplane.JobSupersessionRecorder)
	// A settlement without a failed deploy job has no source job to point.
	if !ok || strings.TrimSpace(replacementJobID) == "" || isPrivilegedRouteSettlementSourceRef(sourceJobID) {
		return
	}
	if err := recorder.RecordJobSupersededBy(ctx, tenantID, sourceJobID, replacementJobID); err != nil {
		o.log.Warn("rollout_retry_supersession_not_recorded",
			"tenant_id", tenantID, "source_job_id", sourceJobID, "replacement_job_id", replacementJobID, "error", err)
	}
}

func issueRolloutRetryOwnerSpecBootstrap(req RolloutRetryRequest, opts *ProvisionStackOptions) error {
	if req.IssueOwnerSpecBootstrap == nil || opts == nil {
		return nil
	}
	bootstrap, err := req.IssueOwnerSpecBootstrap()
	if err != nil {
		return fmt.Errorf("%w: issue owner bootstrap for rollout retry", ErrRolloutRetryUnavailable)
	}
	opts.OwnerSpecBootstrap = bootstrap
	return nil
}

// validateExactRetryTarget admits a retry on the stack's exact active lease.
// A failed rollout leaves the stack in error or provisioning; a privileged
// route settlement may also start on a running stack, whose earlier rollout
// applied before the owner opt-in rule.
func (o *Orchestrator) validateExactRetryTarget(ctx context.Context, stack *orchestratorStack, leaseID string, settlement bool) error {
	status := strings.ToLower(strings.TrimSpace(stack.status))
	if status != persistentStateError && status != persistentStateProvisioning && (!settlement || status != persistentStateRunning) {
		return fmt.Errorf("%w: stack is %q, not a failed rollout", ErrRolloutRetryInvalid, stack.status)
	}
	lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, leaseID)
	if err != nil {
		if errors.Is(err, stackrouting.ErrInvalid) {
			return fmt.Errorf("%w: source lease is not an active foundation target", ErrRolloutRetryInvalid)
		}
		return fmt.Errorf("%w: validate exact active lease: %v", ErrRolloutRetryUnavailable, err)
	}
	if lease == nil {
		return fmt.Errorf("%w: source lease is no longer active", ErrRolloutRetryInvalid)
	}
	return nil
}

func validateRolloutRetrySource(source controlplane.Job, stackID, leaseID, serverID string) error {
	state := canonicalEnrollmentJobState(source.State)
	// A canceled Modern change is unfinished like a failed one, and only its
	// own retry may finish it (the deploy refuses everything else).
	canceledChange := false
	if state == string(jobs.JobStateCancelled) {
		change, err := jobs.ModernChangeFromPayload(source.Payload)
		canceledChange = err == nil && change != nil
	}
	if strings.TrimSpace(source.StackID) != strings.TrimSpace(stackID) ||
		strings.ToLower(strings.TrimSpace(source.Type)) != string(jobs.JobTypeDeploy) ||
		(state != string(jobs.JobStateFailed) && !canceledChange) {
		return fmt.Errorf("%w: source job is not a failed deploy for this stack", ErrRolloutRetryInvalid)
	}
	for _, candidate := range []string{
		strings.TrimSpace(stringFromAny(source.Result[enrollmentResumeGenericLeaseField])),
		strings.TrimSpace(stringFromAny(source.Result["runtime_lease_id"])),
		strings.TrimSpace(stringFromAny(source.Result[rolloutRetryLeaseField])),
	} {
		if candidate == "" {
			continue
		}
		if candidate != strings.TrimSpace(leaseID) {
			return fmt.Errorf("%w: source job is bound to another lease", ErrRolloutRetryInvalid)
		}
	}
	// An orphaned generate job can die after resolving the lease and before
	// persisting lease_id on the result. The request still names the exact
	// lease, and validateExactRetryTarget checks it is this stack's active
	// foundation.
	for _, candidate := range []string{
		strings.TrimSpace(stringFromAny(source.Result[enrollmentResumeGenericServerField])),
		strings.TrimSpace(stringFromAny(source.Result["runtime_server_id"])),
		strings.TrimSpace(stringFromAny(source.Result[rolloutRetryServerField])),
	} {
		if candidate != "" && candidate != strings.TrimSpace(serverID) {
			return fmt.Errorf("%w: source job is bound to another canonical server", ErrRolloutRetryInvalid)
		}
	}
	return nil
}

func rolloutRetryDispatchResult(opts ProvisionStackOptions) map[string]any {
	if !isRolloutRetry(opts) {
		return nil
	}
	serverID := strings.TrimSpace(opts.RequiredServerID)
	if opts.rolloutRetryNodeBound {
		serverID = strings.TrimSpace(opts.rolloutRetryHomeServer)
	}
	result := map[string]any{
		rolloutRetryKindField:        rolloutRetryKindExact,
		rolloutRetryKeyField:         strings.TrimSpace(opts.rolloutRetryKey),
		rolloutRetrySourceField:      strings.TrimSpace(opts.rolloutRetryJobID),
		rolloutRetryLeaseField:       strings.TrimSpace(opts.RequiredLeaseID),
		rolloutRetryServerField:      serverID,
		rolloutRetryReplacementField: strings.TrimSpace(opts.rolloutRetryNewID),
		rolloutRetryCandidateField:   opts.rolloutRetryCandidateSHA,
	}
	if opts.rolloutRetryNodeBound {
		// No lease_id: a Cloud lease must not become the command channel.
		result[enrollmentResumeGenericServerField] = serverID
		result["runtime_agent_id"] = strings.TrimSpace(opts.rolloutRetryHomeAgent)
	} else {
		result[enrollmentResumeGenericLeaseField] = strings.TrimSpace(opts.RequiredLeaseID)
		result[enrollmentResumeGenericServerField] = serverID
	}
	if opts.rolloutRetryIntent != nil {
		result[jobs.RolloutRetryCurrentIntentField] = cloneProvisionSpec(opts.rolloutRetryIntent)
	}
	if opts.rolloutRetryCurrentHash != "" {
		result[jobs.RolloutRetryCurrentSpecHashField] = opts.rolloutRetryCurrentHash
	}
	if opts.rolloutRetrySettlement {
		result[jobs.RolloutRetryPrivilegedRouteSettlementField] = true
	}
	if len(opts.rolloutRetryModern) > 0 {
		result[jobs.ModernRolloutResumeField] = cloneProvisionSpec(opts.rolloutRetryModern)
	}
	return result
}

// A failed node Apply positively proves that INIT and generation established
// native intent. Preparation failures retain the ordinary fresh INIT path.
// This evidence comes from the validated source job, never the retry request.
func rolloutRetryCurrentIntent(source controlplane.Job, leaseID, serverID string) (map[string]any, error) {
	failure, _ := providerIdentityMap(source.Result["typed_stackkit_rollout"])
	if stringFromAny(failure["operation"]) != jobs.StackKitLifecycleApply {
		return nil, nil
	}
	proof, _ := providerIdentityMap(source.Result["e2e_proof"])
	path := strings.TrimSpace(stringFromAny(proof["stack_spec_path"]))
	kit := jobs.NormalizeStackKitRef(stringFromAny(proof["stackkit_ref"]))
	agentID := strings.TrimSpace(stringFromAny(proof["runtime_agent_id"]))
	release := strings.TrimSpace(stringFromAny(failure["release"]))
	if stringFromAny(failure["status"]) != "failed" ||
		stringFromAny(failure["command_id"]) != source.ID+"-"+jobs.StackKitLifecycleApply ||
		stringFromAny(proof["lease_id"]) != leaseID || stringFromAny(proof["server_id"]) != serverID ||
		path == "" || kit == "" || agentID == "" || release == "" {
		return nil, fmt.Errorf("%w: failed Apply has no exact native intent binding", ErrRolloutRetryInvalid)
	}
	return map[string]any{"source_job_id": source.ID, "lease_id": leaseID, "server_id": serverID,
		"agent_id": agentID, "stackkit": kit, "spec_path": path, "release": release}, nil
}

// rolloutRetryLineageDepth bounds how many retry replacements are followed
// back to the job that proved the node intent.
const rolloutRetryLineageDepth = 8

// rolloutRetryApplyProofField names, on an inherited intent, the failed Apply
// job that proved the node intent. source_job_id then names the direct source
// the bind compares with the dispatch.
const rolloutRetryApplyProofField = "apply_proof_job_id"

// storedRolloutRetryIntent returns the intent a retry replacement recorded at
// dispatch, after cross-checking that the record is the one deterministic job
// of its own source, lease and server. It returns nil for anything else.
func storedRolloutRetryIntent(stackID string, replacement controlplane.Job, leaseID, serverID string) map[string]any {
	key := stringFromAny(replacement.Result[rolloutRetryKeyField])
	sourceID := stringFromAny(replacement.Result[rolloutRetrySourceField])
	prior, _ := providerIdentityMap(replacement.Result[jobs.RolloutRetryCurrentIntentField])
	if key == "" || sourceID == "" || len(prior) == 0 ||
		stringFromAny(replacement.Result[rolloutRetryKindField]) != rolloutRetryKindExact ||
		stringFromAny(replacement.Result[rolloutRetryReplacementField]) != replacement.ID ||
		replacement.ID != exactRolloutRetryJobID(key) ||
		key != exactRolloutRetryKey(stackID, sourceID, leaseID) ||
		stringFromAny(prior["source_job_id"]) != sourceID ||
		stringFromAny(prior["lease_id"]) != leaseID || stringFromAny(prior["server_id"]) != serverID ||
		stringFromAny(prior["apply_source_job_id"]) != "" {
		return nil
	}
	for _, field := range []string{"agent_id", "stackkit", "spec_path", "release"} {
		if strings.TrimSpace(stringFromAny(prior[field])) == "" {
			return nil
		}
	}
	return prior
}

// inheritRolloutRetryIntent re-addresses a proven intent to a new direct
// source, keeping the Apply job that proved it as apply_proof_job_id.
func inheritRolloutRetryIntent(prior map[string]any, sourceID string) map[string]any {
	inherited := cloneProvisionSpec(prior)
	if stringFromAny(inherited[rolloutRetryApplyProofField]) == "" {
		inherited[rolloutRetryApplyProofField] = stringFromAny(prior["source_job_id"])
	}
	inherited["source_job_id"] = sourceID
	return inherited
}

// inheritedRolloutRetryIntent finds the proven node intent behind a source that
// carries no typed failure of its own: a replacement that, as far as its record
// shows, never reached the node (an absent typed record is the only evidence;
// it is not proof). It follows the chain of exact retry replacements, at most
// rolloutRetryLineageDepth, to the first one that recorded an intent or to the
// failed Apply that proves it, and re-addresses that intent to this source. A
// source that did reach the node is judged by its own typed failure instead.
func (o *Orchestrator) inheritedRolloutRetryIntent(ctx context.Context, req RolloutRetryRequest, source controlplane.Job, serverID string) (map[string]any, error) {
	current := source
	seen := map[string]bool{}
	for depth := 0; depth < rolloutRetryLineageDepth; depth++ {
		if seen[current.ID] || current.TenantID != req.TenantID {
			return nil, nil
		}
		seen[current.ID] = true
		// Every walked job must itself be a failed deploy of this stack on this lease
		// and server. The candidate digest is deliberately not compared: the applied
		// document is always the stack's current admitted candidate (an owner repair
		// between attempts changes it legitimately); the walk only proves which node
		// intent and file exist.
		if validateRolloutRetrySource(current, req.StackID, req.LeaseID, serverID) != nil {
			return nil, nil
		}
		if _, reachedNode := current.Result["typed_stackkit_rollout"]; reachedNode {
			if depth == 0 {
				return nil, nil
			}
			proven, err := rolloutRetryCurrentIntent(current, req.LeaseID, serverID)
			if err != nil || proven == nil {
				return nil, nil
			}
			return inheritRolloutRetryIntent(proven, source.ID), nil
		}
		if prior := storedRolloutRetryIntent(req.StackID, current, req.LeaseID, serverID); prior != nil {
			return inheritRolloutRetryIntent(prior, source.ID), nil
		}
		previousID := stringFromAny(current.Result[rolloutRetrySourceField])
		if previousID == "" || stringFromAny(current.Result[rolloutRetryKindField]) != rolloutRetryKindExact ||
			stringFromAny(current.Result[rolloutRetryKeyField]) != exactRolloutRetryKey(req.StackID, previousID, req.LeaseID) ||
			current.ID != exactRolloutRetryJobID(stringFromAny(current.Result[rolloutRetryKeyField])) {
			return nil, nil
		}
		previous, err := o.jobStore.GetJob(ctx, req.TenantID, previousID)
		if err != nil || previous == nil {
			return nil, nil
		}
		current = *previous
	}
	return nil, nil
}

// movedReleaseInspectIntent makes a failed INIT recoverable when it ran under a
// StackKits release other than the one its lineage recorded. The caller-hash
// lineage proves its producer by release and cannot follow a moved pin; the
// inspect lineage can, because PLAN reads the node's own current hash again, so
// the retry takes that path (the same CAS the failed Apply lineage uses)
// instead of demanding a hash for a release nobody pinned the caller to.
func movedReleaseInspectIntent(stackID string, source controlplane.Job, failure map[string]any, leaseID, serverID string) map[string]any {
	// A compare-and-swap conflict means someone else changed the node's intent;
	// the CLI's own message asks a person to review it, so only the caller's hash
	// may continue. The failure record carries that fact (cas_conflict).
	if conflict, _ := failure["cas_conflict"].(bool); conflict ||
		strings.Contains(stringFromAny(failure["stackkit_reason_code"]), "compare_and_swap") ||
		jobs.IsStackKitIntentConflictText(source.Error+" "+source.ErrorDetails+" "+source.Message) {
		return nil
	}
	prior := storedRolloutRetryIntent(stackID, source, leaseID, serverID)
	if prior == nil || rolloutRetryReleaseTag(stringFromAny(failure["release"])) == rolloutRetryReleaseTag(stringFromAny(prior["release"])) {
		return nil
	}
	return inheritRolloutRetryIntent(prior, source.ID)
}

func rolloutRetryReleaseTag(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
}

func isRolloutRetry(opts ProvisionStackOptions) bool {
	if strings.TrimSpace(opts.rolloutRetryJobID) == "" || strings.TrimSpace(opts.rolloutRetryKey) == "" ||
		strings.TrimSpace(opts.rolloutRetryNewID) == "" {
		return false
	}
	if strings.TrimSpace(opts.RequiredLeaseID) != "" && strings.TrimSpace(opts.RequiredServerID) != "" {
		return true
	}
	return opts.rolloutRetryNodeBound &&
		strings.TrimSpace(opts.rolloutRetryHomeServer) != "" && strings.TrimSpace(opts.rolloutRetryHomeAgent) != "" &&
		strings.TrimSpace(opts.rolloutRetryCloudServer) != "" && strings.TrimSpace(opts.rolloutRetryCloudAgent) != ""
}

func isDeterministicExactRecovery(opts ProvisionStackOptions) bool {
	return isEnrollmentResume(opts) || isRolloutRetry(opts)
}

func deterministicRecoveryJobID(opts ProvisionStackOptions) string {
	if isEnrollmentResume(opts) {
		return strings.TrimSpace(opts.enrollmentResumeNewID)
	}
	if isRolloutRetry(opts) {
		return strings.TrimSpace(opts.rolloutRetryNewID)
	}
	return ""
}

func exactRecoveryDispatchReceipt(candidate, expected map[string]any, opts ProvisionStackOptions) (bool, error) {
	if isEnrollmentResume(opts) {
		return exactEnrollmentResumeReceipt(candidate, expected)
	}
	if isRolloutRetry(opts) {
		return exactRolloutRetryReceipt(candidate, expected)
	}
	return false, nil
}

func withoutRolloutRetryHops(intent map[string]any) map[string]any {
	stripped := cloneProvisionSpec(intent)
	delete(stripped, "source_job_id")
	delete(stripped, rolloutRetryApplyProofField)
	return stripped
}

func exactRolloutRetryKey(stackID, sourceJobID, leaseID string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(stackID), strings.TrimSpace(sourceJobID), strings.TrimSpace(leaseID),
	}, "\x00")))
	return fmt.Sprintf("rollout-retry-%x", sum[:16])
}

func exactRolloutRetryJobID(key string) string {
	return "job-rollout-" + strings.TrimPrefix(strings.TrimSpace(key), "rollout-retry-")
}

func exactRolloutRetryReceipt(candidate, expected map[string]any) (bool, error) {
	if strings.TrimSpace(stringFromAny(candidate[rolloutRetryKindField])) != rolloutRetryKindExact ||
		strings.TrimSpace(stringFromAny(candidate[rolloutRetryKeyField])) != strings.TrimSpace(stringFromAny(expected[rolloutRetryKeyField])) ||
		strings.TrimSpace(stringFromAny(candidate[rolloutRetrySourceField])) != strings.TrimSpace(stringFromAny(expected[rolloutRetrySourceField])) {
		return false, nil
	}
	for _, field := range []string{rolloutRetryLeaseField, rolloutRetryServerField, rolloutRetryReplacementField, rolloutRetryCandidateField, jobs.RolloutRetryCurrentSpecHashField} {
		if strings.TrimSpace(stringFromAny(candidate[field])) != strings.TrimSpace(stringFromAny(expected[field])) {
			return false, fmt.Errorf("%w: rollout retry key belongs to another exact target", stackrouting.ErrIdempotencyConflict)
		}
	}
	candidateIntent, _ := providerIdentityMap(candidate[jobs.RolloutRetryCurrentIntentField])
	expectedIntent, _ := providerIdentityMap(expected[jobs.RolloutRetryCurrentIntentField])
	// A retry dispatched before intent inheritance recorded no intent for a
	// source that never reached the node. It is the same retry, not another
	// lineage, when the lineage now computed is an inherited one. Two inherited
	// intents are the same lineage when everything but the direct source and the
	// proving Apply agrees.
	if stringFromAny(expectedIntent[rolloutRetryApplyProofField]) != "" {
		if len(candidateIntent) == 0 {
			return true, nil
		}
		if reflect.DeepEqual(withoutRolloutRetryHops(candidateIntent), withoutRolloutRetryHops(expectedIntent)) {
			return true, nil
		}
	}
	if !reflect.DeepEqual(candidateIntent, expectedIntent) {
		return false, fmt.Errorf("%w: rollout retry native intent lineage changed", stackrouting.ErrIdempotencyConflict)
	}
	return true, nil
}

func (o *Orchestrator) findRolloutRetryReplay(
	ctx context.Context,
	tenantID, stackID string,
	opts ProvisionStackOptions,
	receipt map[string]any,
) (jobID string, found, rehydrate bool, err error) {
	replacement, getErr := o.jobStore.GetJob(ctx, tenantID, opts.rolloutRetryNewID)
	if errors.Is(getErr, controlplane.ErrNotFound) {
		return "", false, false, nil
	}
	if getErr != nil {
		return "", false, false, fmt.Errorf("%w: load deterministic retry: %v", ErrRolloutRetryUnavailable, getErr)
	}
	exact, exactErr := exactRolloutRetryReceipt(replacement.Result, receipt)
	if exactErr != nil || !exact || replacement.StackID != stackID ||
		strings.ToLower(strings.TrimSpace(replacement.Type)) != string(jobs.JobTypeDeploy) {
		return "", false, false, fmt.Errorf("%w: deterministic rollout job belongs to another dispatch", stackrouting.ErrIdempotencyConflict)
	}
	if queued, ok := o.queue.Get(replacement.ID); ok {
		snapshot := queued.Snapshot()
		if opts.rolloutRetryCurrentHash != "" {
			exactPayload, payloadErr := exactRolloutRetryReceipt(snapshot.Payload, receipt)
			if payloadErr != nil || !exactPayload {
				return "", false, false, fmt.Errorf("%w: queued retry precondition differs from its receipt", stackrouting.ErrIdempotencyConflict)
			}
		}
		switch snapshot.State {
		case jobs.JobStatePending, jobs.JobStateRunning, jobs.JobStateWaiting, jobs.JobStateCompleted:
			return replacement.ID, true, false, nil
		case jobs.JobStateFailed, jobs.JobStateCancelled:
			return "", false, false, fmt.Errorf("%w: retry replacement %s is terminal; retry from that job", ErrRolloutRetryInvalid, replacement.ID)
		}
	}
	switch canonicalEnrollmentJobState(replacement.State) {
	case persistentStatePending:
		return replacement.ID, true, true, nil
	case persistentStateRunning, string(jobs.JobStateCompleted):
		return replacement.ID, true, false, nil
	case string(jobs.JobStateFailed), string(jobs.JobStateCancelled):
		return "", false, false, fmt.Errorf("%w: retry replacement %s is terminal; retry from that job", ErrRolloutRetryInvalid, replacement.ID)
	default:
		return "", false, false, fmt.Errorf("%w: unknown retry replacement state %q", ErrRolloutRetryUnavailable, replacement.State)
	}
}

// jobWithPayload reads one job with its payload. The PostgreSQL GetJob leaves
// the payload out; its recovery read carries it.
func (o *Orchestrator) jobWithPayload(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error) {
	if reader, ok := o.jobStore.(interface {
		GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error)
	}); ok && reader != nil {
		return reader.GetJobForRecovery(ctx, tenantID, jobID)
	}
	return o.jobStore.GetJob(ctx, tenantID, jobID)
}
