package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

// activeManagedRuntimeDeployServerBindings returns the canonical server/lease
// set owned by the current native-active lease inventory. A normal rollout
// admits the selected foundation plus active supplemental nodes; exact
// reconciliation admits only its required pair. Duplicate foundations, stale
// leases, and foreign stack or owner projections are excluded.
func (o *Orchestrator) activeManagedRuntimeDeployServerBindings(
	ctx context.Context,
	stack *orchestratorStack,
	managedPayload map[string]interface{},
	opts ProvisionStackOptions,
) (map[string]string, error) {
	if !managedRuntimeLeaseLookupReady(o, stack) {
		return nil, ErrManagedRuntimeLeaseNotNativeActive
	}
	selectedLeaseID := strings.TrimSpace(stringFromAny(managedPayload[runtimeFieldLeaseID]))
	allowed := map[string]string{}
	if serverID := strings.TrimSpace(opts.RequiredServerID); serverID != "" {
		lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, selectedLeaseID)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
		}
		if lease != nil && managedRuntimeLeaseMatchesStack(*lease, stack) && runtimeidentity.LeaseServerID(selectedLeaseID) == serverID {
			allowed[serverID] = selectedLeaseID
		}
		return allowed, nil
	}
	records, err := o.leaseLister.ListInventoryByTenant(ctx, stack.tenantID)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
	}
	for _, record := range records {
		lease := record.Lease
		leaseID := strings.TrimSpace(string(lease.ID))
		if !record.NativeActive() || !managedRuntimeLeaseMatchesStack(lease, stack) {
			continue
		}
		serverID := runtimeidentity.LeaseServerID(leaseID)
		if serverID == "" {
			continue
		}
		if isFoundationRoleLease(lease) && leaseID != selectedLeaseID {
			continue
		}
		allowed[serverID] = leaseID
	}
	return allowed, nil
}

func deployWorkersForLeaseServerBindings(
	workers []map[string]any,
	runtimes []controlplane.ServerRuntime,
	allowed map[string]string,
) []map[string]any {
	selected := make([]map[string]any, 0, len(workers))
	for _, worker := range workers {
		serverID := strings.TrimSpace(stringFromAny(worker["server_id"]))
		leaseID, ok := allowed[serverID]
		if !ok {
			continue
		}
		workerID := strings.TrimSpace(stringFromAny(worker["id"]))
		for _, runtime := range runtimes {
			if runtime.ID == serverID && runtime.WorkerID == workerID && runtime.LeaseID == leaseID {
				selected = append(selected, worker)
				break
			}
		}
	}
	return selected
}

// approvedDeployWorkers loads explicitly assigned workers from the mandatory
// control-plane projection and keeps the deployment selection owner-scoped.
func (o *Orchestrator) approvedDeployWorkers(
	ctx context.Context,
	stackID string,
	stack *orchestratorStack,
	runtimes []controlplane.ServerRuntime,
	observedAt time.Time,
) ([]map[string]any, error) {
	approved := []map[string]any{}
	if o.workerStore == nil || stack.tenantID == "" || stack.ownerID == "" {
		return approved, nil
	}
	workers, err := o.workerStore.ListWorkersByTenant(ctx, stack.tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to load assigned workers: %w", err)
	}
	candidates := make([]controlplane.Worker, 0, len(workers))
	for _, worker := range workers {
		if worker.OwnerSubjectID != stack.ownerID || worker.StackID != stackID || !workerIsDeployCandidate(worker) {
			continue
		}
		candidates = append(candidates, worker)
	}
	if len(candidates) == 0 {
		return approved, nil
	}
	for _, worker := range candidates {
		runtime, ok := workerDeployEligibleRuntime(worker, runtimes, observedAt)
		if !ok {
			continue
		}
		approved = append(approved, deployWorkerPayloadFromControlPlane(worker, runtime))
	}
	return approved, nil
}

func (o *Orchestrator) canonicalDeployRuntimeEvidence(
	ctx context.Context,
	stackID string,
	stack *orchestratorStack,
) ([]controlplane.ServerRuntime, time.Time, error) {
	serverStore := o.canonicalServerRuntimeStore()
	if serverStore == nil {
		return nil, time.Time{}, fmt.Errorf("%w: canonical ServerRuntime store is not configured", ErrDeployRuntimeEvidenceUnavailable)
	}
	runtimes, err := serverStore.ListServerRuntimesByTenant(ctx, stack.tenantID, stackID)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("%w: load canonical ServerRuntime evidence: %v", ErrDeployRuntimeEvidenceUnavailable, err)
	}
	return runtimes, time.Now().UTC(), nil
}

// canonicalServerRuntimeStore keeps deploy admission on the same aggregate
// adapter that owns Guard heartbeat, connection, and health evidence. Current
// Postgres and memory control-plane stores implement both interfaces. A split
// adapter that does not expose the canonical runtime projection fails closed.
func (o *Orchestrator) canonicalServerRuntimeStore() controlplane.ServerRuntimeStore {
	for _, candidate := range []any{o.workerStore, o.stackStore, o.jobStore} {
		if store, ok := candidate.(controlplane.ServerRuntimeStore); ok && store != nil {
			return store
		}
	}
	return nil
}

func (o *Orchestrator) DispatchRoutingRollout(ctx context.Context, req stackrouting.RolloutRequest) (*stackrouting.RolloutResult, error) {
	jobID, err := o.DeployStackWithOptions(req.StackID, ProvisionStackOptions{
		RequestContext: ctx, TenantID: req.TenantID, OwnerID: req.OwnerSubjectID,
		RequiredLeaseID: req.LeaseID, RequiredServerID: req.ServerID,
		RoutingRevision: req.RoutingRevision, RoutingIdempotencyKey: req.IdempotencyKey,
	})
	if errors.Is(err, ErrModernChangeUnfinished) {
		// The routing stays saved and undispatched; the same request starts
		// its rollout once the change is finished.
		return nil, fmt.Errorf("%w: %w", stackrouting.ErrChangeUnfinished, err)
	}
	if err != nil {
		return nil, err
	}
	return &stackrouting.RolloutResult{JobID: jobID}, nil
}

const (
	routingDispatchKindField     = "routing_dispatch_kind"
	routingDispatchKindExact     = "exact-stack-routing"
	routingDispatchKeyField      = "routing_idempotency_key"
	routingDispatchRevisionField = "routing_revision"
	routingDispatchServerField   = "routing_server_id"
	routingDispatchLeaseField    = "routing_lease_id"
)

func routingDispatchResult(opts ProvisionStackOptions) map[string]any {
	if strings.TrimSpace(opts.RoutingIdempotencyKey) == "" {
		return nil
	}
	return map[string]any{
		routingDispatchKindField:     routingDispatchKindExact,
		routingDispatchKeyField:      strings.TrimSpace(opts.RoutingIdempotencyKey),
		routingDispatchRevisionField: opts.RoutingRevision,
		routingDispatchServerField:   strings.TrimSpace(opts.RequiredServerID),
		routingDispatchLeaseField:    strings.TrimSpace(opts.RequiredLeaseID),
	}
}

func (o *Orchestrator) findRoutingDispatchReplay(ctx context.Context, stack *orchestratorStack, opts ProvisionStackOptions) (string, bool, error) {
	key := strings.TrimSpace(opts.RoutingIdempotencyKey)
	if key == "" {
		return "", false, nil
	}
	if o.jobStore == nil || stack == nil || strings.TrimSpace(stack.tenantID) == "" {
		return "", false, fmt.Errorf("%w: durable job store is required for routing dispatch idempotency", stackrouting.ErrUnavailable)
	}
	jobsForStack, err := o.jobStore.ListJobsByStack(ctx, stack.tenantID, stack.id, 100)
	if err != nil {
		return "", false, fmt.Errorf("%w: load routing dispatch receipt: %v", stackrouting.ErrUnavailable, err)
	}
	for _, job := range jobsForStack {
		if strings.TrimSpace(stringFromAny(job.Result[routingDispatchKindField])) != routingDispatchKindExact {
			continue
		}
		if strings.TrimSpace(stringFromAny(job.Result[routingDispatchKeyField])) != key {
			continue
		}
		if strings.TrimSpace(stringFromAny(job.Result[routingDispatchServerField])) != strings.TrimSpace(opts.RequiredServerID) ||
			strings.TrimSpace(stringFromAny(job.Result[routingDispatchLeaseField])) != strings.TrimSpace(opts.RequiredLeaseID) ||
			int64(intFromAny(job.Result[routingDispatchRevisionField])) != opts.RoutingRevision {
			return "", false, fmt.Errorf("%w: routing dispatch key belongs to a different exact target", stackrouting.ErrIdempotencyConflict)
		}
		return job.ID, true, nil
	}
	return "", false, nil
}

// buildDeployJobPayload assembles the deploy job payload from the assigned
// workers, the managed-runtime projection, and the request options.
//
//nolint:goconst // Payload keys intentionally mirror the job wire schema.
func buildDeployJobPayload(stack *orchestratorStack, approvedWorkers []map[string]any, managedPayload map[string]interface{}, opts ProvisionStackOptions) map[string]interface{} {
	payload := map[string]interface{}{
		"workers":          approvedWorkers,
		"apply":            true,
		stackOwnerIDField:  stack.ownerID,
		stackTenantIDField: stack.tenantID,
	}
	if stackKitID := firstNonEmptyString(stackStringValue(stack, runtimeFieldStackKitRef), stackStringValue(stack, "stackkit")); stackKitID != "" {
		payload["stackkit_id"] = stackKitID
	}
	for _, worker := range approvedWorkers {
		if nodeID := firstNonEmptyString(stringFromAny(worker["node_id"]), stringFromAny(worker["server_id"])); nodeID != "" {
			payload["node_id"] = nodeID
			break
		}
	}
	if opts.OwnerSpecBootstrap != nil {
		// The deploy handler enforces the StackKit identity handoff whenever a
		// bootstrap token rides in the payload, so this is what arms the
		// self-hosted owner handoff contract.
		payload["owner_spec_bootstrap"] = opts.OwnerSpecBootstrap
	}
	for key, value := range managedPayload {
		payload[key] = value
	}
	if stringFromAny(payload["stackkit_id"]) == "" {
		if stackKitID := stringFromAny(managedPayload[runtimeFieldStackKitRef]); stackKitID != "" {
			payload["stackkit_id"] = stackKitID
		}
	}
	if stringFromAny(payload["node_id"]) == "" {
		if nodeID := firstNonEmptyString(stringFromAny(managedPayload["node_id"]), stringFromAny(managedPayload["server_id"])); nodeID != "" {
			payload["node_id"] = nodeID
		}
	}
	for key, value := range deployDispatchResult(opts) {
		payload[key] = value
	}
	// config_json is the durable authority for a native-v2 Wizard projection.
	// Snapshot the exact value already loaded with the stack so a resumed bare
	// deploy can re-materialize its ephemeral disk sibling without another
	// repository or an unfenced second read.
	if projection, ok := stack.config["stack_spec_v2"]; ok {
		payload["stack_spec_v2"] = projection
	}
	if validation, ok := stack.config[importCandidateValidationField]; ok {
		if _, installed := jobs.DecodeStackKitRolloutBinding(stack.config[jobs.StackKitRolloutBindingResultField]); !installed {
			payload[importCandidateValidationField] = validation
		}
	}
	if opts.rolloutRetryCandidateSHA != "" {
		payload["stack_spec_v2"] = opts.rolloutRetryCandidate
	}
	return payload
}

// admitImportedCandidate verifies the actual worker input against the current
// durable receipt before the provision or deploy handler can change anything.
func (o *Orchestrator) admitImportedCandidate(ctx context.Context, job jobs.JobSnapshot, config map[string]any) error {
	if job.Type != jobs.JobTypeProvision && job.Type != jobs.JobTypeDeploy {
		return nil
	}
	nested, _ := job.Payload["spec"].(map[string]any)
	hasHandoff := job.Payload[importCandidateValidationField] != nil || nested[importCandidateValidationField] != nil
	if !hasHandoff {
		if _, exists := config[importCandidateValidationField]; !exists {
			return nil
		}
		if _, installed := jobs.DecodeStackKitRolloutBinding(config[jobs.StackKitRolloutBindingResultField]); installed {
			// Later dispatches use the installed setup and their own admission.
			return nil
		}
	}
	receipt, ok := config[importCandidateValidationField].(map[string]any)
	intentHash, _ := receipt["normalized_intent_hash"].(string)
	bindingPending, bindingKnown := receipt["plan_binding_pending"].(bool)
	if !ok || intentHash == "" || !bindingKnown {
		return jobs.NewPermanentError(errors.New("import candidate validation receipt is missing or invalid"))
	}
	approvedDigest, err := approvedImportSuccessor(job, config)
	if err != nil {
		return jobs.NewPermanentError(err)
	}
	inventory, _ := config[specv2.ImportCandidateInventoryKey].(string)
	inventorySHA, _ := receipt["inventory_sha256"].(string)
	planHash, _ := receipt["plan_hash"].(string)
	compilerVersion, _ := receipt["compiler_version"].(string)
	if bindingPending != (planHash == "" && inventorySHA == "") || (!bindingPending && (inventorySHA == "" || planHash == "")) {
		return jobs.NewPermanentError(errors.New("import candidate validation receipt has inconsistent plan binding"))
	}
	if inventory != "" && specv2.ImportInventoryDigest([]byte(inventory)) != inventorySHA {
		return jobs.NewPermanentError(errors.New("import candidate validation mismatch for inventory_sha256"))
	}
	if inventory == "" && !bindingPending && receipt["compiler_version"] != nil {
		return jobs.NewPermanentError(errors.New("import candidate validation is missing its bound Inventory"))
	}
	validator, err := specv2.NewCandidateCLIValidatorFromEnv()
	if err != nil {
		return fmt.Errorf("resolve pinned import candidate validator: %w", err)
	}
	if validator == nil {
		return errors.New("pinned import candidate validator is not available")
	}

	// Provision takes the nested spec. Auto-deploy can retain this payload
	// when it changes the job type, or carry a separate deploy snapshot.
	candidate, hasProjection := job.Payload["stack_spec_v2"]
	if job.Type == jobs.JobTypeProvision || !hasProjection {
		if err := verifyImportedCandidate(ctx, validator, nested["stack_spec_v2"], inventory, intentHash, planHash, compilerVersion, approvedDigest); err != nil {
			return err
		}
		if !hasProjection {
			return nil
		}
	}
	return verifyImportedCandidate(ctx, validator, candidate, inventory, intentHash, planHash, compilerVersion, approvedDigest)
}

// approvedImportSuccessor selects an exact replacement authorized by the
// existing rollout-repair or privileged-route settlement admission.
func approvedImportSuccessor(job jobs.JobSnapshot, config map[string]any) (string, error) {
	if job.Type == jobs.JobTypeDeploy && job.Payload[jobs.RolloutRetryPrivilegedRouteSettlementField] == true {
		pending, err := controlplane.PendingSettlementOf(config)
		if err != nil {
			return "", err
		}
		if pending == nil || pending.JobID != job.ID {
			return "", controlplane.ErrSettlementPending
		}
		return rolloutCandidateDigest(pending.Candidate)
	}

	approved := stringFromAny(config[importCandidateSuccessorField])
	if approved == "" {
		approved = stringFromAny(config[rolloutRetryCandidateField])
	}
	if approved == "" {
		return "", nil
	}
	current, _ := config["stack_spec_v2"].(map[string]any)
	digest, err := rolloutCandidateDigest(current)
	if err != nil || digest != approved {
		return "", errors.New("import candidate validation mismatch for the committed rollout repair")
	}
	return approved, nil
}

func verifyImportedCandidate(ctx context.Context, validator specv2.CandidateValidator, candidate any, inventory, intentHash, planHash, compilerVersion, approvedDigest string) error {
	document, err := registrySpecJSON(candidate)
	if err != nil || len(document) == 0 {
		return jobs.NewPermanentError(errors.New("import candidate validation cannot read the job's stack_spec_v2"))
	}
	if approvedDigest != "" {
		spec, _ := candidate.(map[string]any)
		digest, err := rolloutCandidateDigest(spec)
		if err != nil || digest != approvedDigest {
			return jobs.NewPermanentError(errors.New("import candidate validation mismatch for the job's approved rollout repair"))
		}
		// The receipt's Inventory was bound to the original import. The
		// approved successor gets its own host binding during execution.
		inventory = ""
	}
	validation, err := validator.ValidateCandidate(ctx, document, []byte(inventory))
	if err != nil {
		return fmt.Errorf("verify import candidate through pinned StackKits CLI: %w", err)
	}
	if !validation.Valid || (approvedDigest == "" && validation.NormalizedIntentHash != intentHash) {
		return jobs.NewPermanentError(errors.New("import candidate validation mismatch for normalized_intent_hash: stack_spec_v2 changed after import"))
	}
	if inventory != "" {
		if validation.PlanBindingPending || strings.TrimSpace(validation.PlanHash) == "" {
			return jobs.NewPermanentError(errors.New("import candidate validation mismatch for plan_hash: bound plan changed after import"))
		}
		receiptCompiler := strings.TrimSpace(compilerVersion)
		currentCompiler := strings.TrimSpace(validation.CompilerVersion)
		compilerChanged := receiptCompiler != "" && currentCompiler != "" && receiptCompiler != currentCompiler
		if validation.PlanHash != planHash && !compilerChanged {
			return jobs.NewPermanentError(errors.New("import candidate validation mismatch for plan_hash: bound plan changed after import"))
		}
	}
	return nil
}
