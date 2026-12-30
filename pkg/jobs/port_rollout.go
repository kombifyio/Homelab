package jobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/portinventory"
)

const portLifecycleReconciliationTimeout = 5 * time.Second

// A server enrolled seconds ago has not published its first listener inventory
// yet; the Guard reports it shortly after its first heartbeat. Admission waits
// this long for that first evidence instead of failing the first rollout, and
// still fails closed with host_baseline_unverified when it never arrives.
const (
	hostBaselineWaitBudget       = 90 * time.Second
	hostBaselineWaitPollInterval = 3 * time.Second
)

func deployApplyEnabled(job *Job) bool {
	if job == nil || job.Payload == nil {
		return true
	}
	if value, ok := job.Payload["apply"].(bool); ok {
		return value
	}
	if value, ok := job.Payload["apply"].(string); ok {
		if parsed, err := strconv.ParseBool(value); err == nil {
			return parsed
		}
	}
	return true
}

// runPortGovernedLifecycle keeps port admission and runtime mutation in one
// explicit ordering seam: simulation -> Modern preflight -> evaluate/admit -> mutation fence ->
// bootstrap/apply -> verify -> activate.
func (r *deployRollout) runPortGovernedLifecycle(ctx context.Context) (applied bool, lifecycleErr error) {
	if err := r.runSimulationGate(ctx); err != nil {
		return false, err
	}
	apply := deployApplyEnabled(r.job)
	if apply {
		// Apply and the verify-only branch (an already activated plan) both
		// address the node's StackSpec by this one name.
		if err := r.resolveNodeSpecName(); err != nil {
			// The same failure surfaced inside the StackKits rollout before; keep its step and guidance.
			return false, wrapProvisionCause(StepRolloutRunner, fmt.Errorf("StackKits rollout failed: %w", err), "")
		}
		// The Modern preflight refuses before listener admission: that step
		// asks the Guard for inventory and reserves a generation, and an active
		// one goes straight to verify.
		if err := r.admitModernRollout(ctx); err != nil {
			breadcrumbStep(ctx, StepRolloutRunner, "StackKits rollout failed", map[string]interface{}{stackIDField: r.job.TargetID, "stack_kit": r.unifiedSpec.StackKit})
			return false, wrapProvisionCause(StepRolloutRunner, fmt.Errorf("StackKits rollout failed: %w", err), rolloutFailureDetails(err))
		}
	}
	if apply {
		// Listener admission needs a complete inventory, and a stopped Docker
		// gives none.
		if err := r.admitContainerRuntime(ctx); err != nil {
			return false, err
		}
	}
	if err := r.admitRuntimeListeners(ctx, apply); err != nil {
		return false, err
	}
	if !apply {
		return false, nil
	}
	if r.portGeneration != nil {
		defer func() {
			lifecycleErr = r.reconcilePortLifecycle(ctx, lifecycleErr)
		}()
	}
	// An already active listener generation of this plan goes straight to
	// verify, except for a Modern rollout: its resume and its new lease come
	// first, so the rollout always runs.
	verifyOnly := r.portActivated && r.modernSeam == nil
	// An approval the job carries is spent on every way: once the home counts as
	// set up, nobody may still take it back.
	if !verifyOnly || r.job.Snapshot().Payload[FirstSetupApprovalField] != nil {
		if err := r.admitFirstSetup(ctx); err != nil {
			return false, err
		}
	}
	if !verifyOnly {
		if err := r.runRollout(ctx); err != nil {
			return true, err
		}
	}
	if err := r.runVerify(ctx); err != nil {
		return true, err
	}
	return true, nil
}

func (r *deployRollout) admitRuntimeListeners(ctx context.Context, apply bool) error {
	if r == nil || r.cfg == nil {
		return wrapProvisionError(StepPortAdmission,
			"runtime listener authority is not configured",
			"Homelab Runtime cannot evaluate or reserve compiler-declared host listeners. No host mutation was started.")
	}
	enrollment := r.actionReq.HomelabEnrollment
	if enrollment == nil || strings.TrimSpace(enrollment.TenantID) == "" || strings.TrimSpace(enrollment.ServerID) == "" {
		return wrapProvisionError(StepPortAdmission,
			"runtime listener admission requires an exact tenant-owned RuntimeServer",
			"Homelab Runtime could not bind the compiler plan to a canonical runtime server. No host mutation was started.")
	}
	document, err := readResolvedPlanForPortAdmission(r.actionReq.UnifiedPath)
	if err != nil {
		return wrapProvisionCause(StepPortAdmission, err, "Homelab Runtime could not read the canonical compiler plan. No host mutation was started.")
	}
	listenerSet, projectionErr := parseResolvedPlanListenerSet(document)
	if listenerSet.PlanHash == "" {
		reason := "canonical ResolvedPlan identity is incomplete"
		if projectionErr != nil {
			reason = projectionErr.Error()
		}
		return wrapProvisionError(StepPortAdmission, reason, "Only a canonical, hash-bound ResolvedPlan can authorize StackKits apply. No fallback identity was used.")
	}
	if !resolvedPlanHashPattern.MatchString(r.generatedPlanHash) || r.generatedPlanHash != listenerSet.PlanHash {
		return wrapProvisionError(StepPortAdmission,
			"canonical ResolvedPlan hash does not match the pinned artifact generation receipt",
			"Regenerate the StackKit artifacts before reserving host listeners. No host mutation was started.")
	}
	if projectionErr != nil {
		return wrapProvisionCause(StepPortAdmission, projectionErr, "Refresh the pinned StackKits plan. Missing compiler listener authority cannot authorize host mutation.")
	}
	primaryListeners, err := listenerSet.selectPrimaryRuntimeTarget(r.actionReq.StackKit)
	if err != nil {
		return wrapProvisionCause(StepPortAdmission, err, "The plan must name the exact target Node before host mutation.")
	}
	if r.cfg.PortInventory == nil {
		if len(primaryListeners.Listeners) == 0 {
			return nil
		}
		return wrapProvisionError(StepPortAdmission,
			"runtime listener authority is not configured",
			"Homelab Runtime cannot evaluate or reserve compiler-declared host listeners. No host mutation was started.")
	}
	request := portinventory.CurrentAdmissionRequest{
		TenantID: strings.TrimSpace(enrollment.TenantID), ServerID: strings.TrimSpace(enrollment.ServerID),
		OwnerSubjectID: strings.TrimSpace(enrollment.OwnerID),
		StackID:        strings.TrimSpace(r.actionReq.StackID), ResolvedPlanHash: primaryListeners.PlanHash, Requirements: primaryListeners.portRequirements(),
	}
	r.portRequirements = append([]portinventory.Requirement(nil), request.Requirements...)
	if err := r.awaitHostBaseline(ctx, portinventory.GenerationRef{ServerRef: portinventory.ServerRef{TenantID: request.TenantID, ServerID: request.ServerID}, StackID: request.StackID}); err != nil {
		return err
	}
	if !apply {
		_, err = r.cfg.PortInventory.EvaluateCurrent(ctx, request)
		return r.portAdmissionError(err)
	}
	admission, err := r.cfg.PortInventory.AdmitCurrent(ctx, request)
	if err != nil {
		return r.portAdmissionError(err)
	}
	r.portGeneration = &admission.GenerationRef
	r.portActivated = admission.State == portinventory.ClaimStateActive
	r.job.mutateResult(func(result map[string]interface{}) {
		result[RuntimeListenerPlanHashResultField] = admission.GenerationRef.ResolvedPlanHash
		result["runtime_listener_server_generation"] = admission.GenerationRef.ServerGeneration
		result["runtime_listener_claim_count"] = len(admission.Admission.Claims)
	})
	return nil
}

// continueWithoutPortProjection keeps Homelab's optional port inventory out
// of the StackKits execution authority. A valid, hash-bound ResolvedPlan may
// use a custom or newer listener shape that this Homelab release cannot
// project yet. That makes port visibility unavailable; it does not make the
// user-owned StackKit invalid and must not stop apply.

func (set resolvedPlanListenerSet) portRequirements() []portinventory.Requirement {
	requirements := make([]portinventory.Requirement, 0, len(set.Listeners))
	for _, listener := range set.Listeners {
		requirements = append(requirements, portinventory.Requirement{
			ID: listener.ID, NodeRef: listener.NodeRef, Transport: portinventory.Transport(listener.Transport),
			BindAddress: listener.BindAddress, Port: listener.Port, Sharing: portinventory.Sharing(listener.Sharing),
			ListenerGroupRef: listener.ListenerGroupRef, Exposure: portinventory.Exposure(listener.Exposure),
			SourceRouteRefs: append([]string(nil), listener.SourceRouteRefs...),
		})
	}
	return requirements
}

// selectPrimaryRuntimeTarget validates every listener nodeRef against the
// kit's declared execution nodes and returns the listeners owned by the
// primary (authority) node that HomelabEnrollment.ServerID addresses.
// Single-node kits still refuse listeners for any node other than their one
// binding; multi-node kits validate all declared nodes and admit the primary
// node's listeners against the primary server's host baseline.
func (set resolvedPlanListenerSet) selectPrimaryRuntimeTarget(stackKit string) (resolvedPlanListenerSet, error) {
	if len(set.Listeners) == 0 {
		return set, nil
	}
	nodes, err := localExecutionNodes(stackKit)
	if err != nil {
		return resolvedPlanListenerSet{}, err
	}
	allowed := make(map[string]struct{}, len(nodes))
	for _, node := range nodes {
		allowed[node.NodeRef] = struct{}{}
	}
	primary := nodes[0]
	selected := make([]resolvedPlanRuntimeListener, 0, len(set.Listeners))
	for _, listener := range set.Listeners {
		if _, ok := allowed[listener.NodeRef]; !ok {
			return resolvedPlanListenerSet{}, fmt.Errorf("runtime listener nodeRef %q does not select an admitted rollout node for StackKit %q", listener.NodeRef, stackKit)
		}
		if listener.NodeRef == primary.NodeRef {
			selected = append(selected, listener)
		}
	}
	return resolvedPlanListenerSet{
		StackKitInstanceID: set.StackKitInstanceID,
		PlanHash:           set.PlanHash,
		NodeRef:            primary.NodeRef,
		Listeners:          selected,
	}, nil
}

func readResolvedPlanForPortAdmission(path string) ([]byte, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("runtime listener admission requires the canonical ResolvedPlan path")
	}
	file, err := os.Open(path) // #nosec G304 -- pinned StackKits generator output selected by DeployHandler.
	if err != nil {
		return nil, fmt.Errorf("open canonical ResolvedPlan for runtime listener admission: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxResolvedPlanListenerDocumentLen {
		return nil, errors.New("canonical ResolvedPlan for runtime listener admission must be a non-empty bounded regular file")
	}
	document := make([]byte, info.Size())
	if _, err = io.ReadFull(file, document); err != nil {
		return nil, fmt.Errorf("read canonical ResolvedPlan for runtime listener admission: %w", err)
	}
	return document, nil
}

func (r *deployRollout) markPortMutationStarted(ctx context.Context) error {
	if r == nil || r.portGeneration == nil || r.cfg == nil || r.cfg.PortInventory == nil {
		return nil
	}
	if err := r.checkHostBaseline(ctx, *r.portGeneration); err != nil {
		return err
	}
	if r.portActivated {
		// A Modern rollout of an already active generation: its listeners
		// stay claimed as they are, and the generation is never reopened.
		return nil
	}
	if err := r.cfg.PortInventory.MarkMutationStarted(ctx, *r.portGeneration); err != nil {
		return err
	}
	r.portMutationStarted = true
	return nil
}

func (r *deployRollout) activatePortClaims(ctx context.Context) error {
	if r == nil || r.portGeneration == nil || r.cfg == nil || r.cfg.PortInventory == nil {
		return nil
	}
	// A verified Modern rollout activates its generation even when it was
	// already active: Activate is idempotent and releases the generations of a
	// later plan that failed and left its reservations uncertain.
	if r.portActivated && r.modernSeam == nil {
		return nil
	}
	if err := r.cfg.PortInventory.Activate(ctx, *r.portGeneration); err != nil {
		return err
	}
	r.portActivated = true
	return nil
}

func (r *deployRollout) reconcilePortLifecycle(ctx context.Context, lifecycleErr error) error {
	if r == nil || r.portGeneration == nil || r.portActivated || r.cfg == nil || r.cfg.PortInventory == nil {
		return lifecycleErr
	}
	reconcileCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), portLifecycleReconciliationTimeout)
	defer cancel()
	var err error
	if r.portMutationStarted {
		err = r.cfg.PortInventory.MarkUncertain(reconcileCtx, *r.portGeneration)
	} else {
		err = r.cfg.PortInventory.AbortBeforeMutation(reconcileCtx, *r.portGeneration)
	}
	if err == nil {
		return lifecycleErr
	}
	reconcileErr := fmt.Errorf("reconcile runtime listener claim generation: %w", err)
	if lifecycleErr == nil {
		return reconcileErr
	}
	return errors.Join(lifecycleErr, reconcileErr)
}

func (r *deployRollout) portAdmissionError(err error) error {
	if err == nil {
		return nil
	}
	var conflict *portinventory.ConflictError
	if errors.As(err, &conflict) {
		r.job.mutateResult(func(result map[string]interface{}) {
			result["port_admission_error"] = map[string]interface{}{
				"error_code": conflict.ErrorCode, "reason_code": conflict.ReasonCode, "retryable": conflict.Retryable,
				"transport": conflict.Transport, "bind_address": conflict.BindAddress, "port": conflict.Port,
				"user_guidance": conflict.UserGuidance,
			}
		})
		return wrapProvisionCause(StepPortAdmission, conflict, conflict.UserGuidance.Body)
	}
	return wrapProvisionCause(StepPortAdmission, fmt.Errorf("runtime listener admission failed: %w", err),
		"Homelab Runtime could not reserve the compiler-declared host listeners. No host mutation was started.")
}

// awaitHostBaseline admits the rollout once the node's listener inventory is
// verified. Missing, incomplete or stale evidence (host_baseline_unverified) is
// retried for a bounded time with a customer-visible waiting state, because a
// Guard is explicitly asked to publish a fresh inventory. A conflicting
// listener or any other error is returned at once, and
// evidence that never verifies fails closed with the original refusal.
func (r *deployRollout) awaitHostBaseline(ctx context.Context, generation portinventory.GenerationRef) error {
	started := time.Now()
	deadline := started.Add(hostBaselineWaitBudget)
	waiting := false
	for {
		evaluation, err := r.evaluateHostBaseline(ctx, generation)
		if err != nil {
			return err
		}
		if evaluation == nil {
			if waiting {
				r.recordHostBaselineWait("verified", started, deadline)
			}
			return nil
		}
		var conflict *portinventory.ConflictError
		unverified := errors.As(evaluation, &conflict) && conflict.ReasonCode == "host_baseline_unverified" && conflict.Retryable
		if !unverified || !time.Now().Before(deadline) {
			if waiting {
				state := "blocked"
				if unverified {
					state = "timed_out"
				}
				r.recordHostBaselineWait(state, started, deadline)
			}
			return r.portAdmissionError(evaluation)
		}
		if !waiting {
			if r.cfg.RequestHostInventory == nil {
				return wrapProvisionError(StepPortAdmission, "Guard inventory refresh is unavailable", "The server's host inventory could not be requested. No host mutation was started.")
			}
			requestCtx, cancel := context.WithTimeout(ctx, portLifecycleReconciliationTimeout)
			requestErr := r.cfg.RequestHostInventory(requestCtx, generation.TenantID, generation.ServerID, generation.StackID, deadline)
			cancel()
			if requestErr != nil {
				return wrapProvisionCause(StepPortAdmission, requestErr, "The server's host inventory could not be requested. No host mutation was started.")
			}
			waiting = true
			r.recordHostBaselineWait("waiting", started, deadline)
			step, progress := r.job.stepProgress()
			r.updateJobStepProgress(step, progress, "Fresh host inventory requested from the Guard; waiting for its verified report before rollout.")
		}
		timer := time.NewTimer(hostBaselineWaitPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (r *deployRollout) recordHostBaselineWait(state string, started, deadline time.Time) {
	r.job.mutateResult(func(result map[string]interface{}) {
		result["host_baseline_wait"] = map[string]interface{}{
			"state": state, "started_at": started.UTC(), "deadline": deadline.UTC(),
			"inventory_refresh_requested": true,
			"message":                     "Fresh host inventory was requested from the Guard; rollout waits for its verified report (at most " + hostBaselineWaitBudget.String() + ").",
		}
	})
}

func (r *deployRollout) checkHostBaseline(ctx context.Context, generation portinventory.GenerationRef) error {
	evaluation, err := r.evaluateHostBaseline(ctx, generation)
	if err != nil {
		return err
	}
	return r.portAdmissionError(evaluation)
}

// evaluateHostBaseline returns a read failure as err and the baseline verdict
// as evaluation, so a caller can wait on an unverified verdict without
// publishing it as a port admission error.
func (r *deployRollout) evaluateHostBaseline(ctx context.Context, generation portinventory.GenerationRef) (evaluation error, err error) {
	if len(r.portRequirements) == 0 {
		return nil, nil
	}
	reader, ok := r.cfg.PortInventory.(portinventory.ReadAuthority)
	if !ok {
		return nil, wrapProvisionError(StepPortAdmission, "host baseline authority is unavailable", "Refresh the Node inventory before rollout. No host mutation was started.")
	}
	inventory, err := reader.ReadCurrent(ctx, portinventory.InventoryRequest{TenantID: generation.TenantID, ServerID: generation.ServerID}, time.Now().UTC())
	if err != nil {
		return nil, r.portAdmissionError(err)
	}
	if generation.ServerGeneration != 0 && inventory.ServerGeneration != generation.ServerGeneration {
		return nil, r.portAdmissionError(portinventory.ErrStaleServerGeneration)
	}
	r.job.mutateResult(func(result map[string]interface{}) {
		result["host_baseline"] = map[string]interface{}{"server_id": inventory.ServerID, "server_generation": inventory.ServerGeneration, "inventory_revision": inventory.InventoryRevision, "observed_at": inventory.ObservedAt, "expires_at": inventory.ExpiresAt, "listeners_complete": inventory.ListenersComplete}
	})
	now := time.Now().UTC()
	evaluation = portinventory.EvaluateHostBaseline(inventory, r.portRequirements, generation.StackID, now)
	if evaluation != nil && r.baselineProof.covers(inventory) {
		// The node published nothing since the observation admission already
		// verified (a rollout can delay the node's own inventory write). No
		// newer evidence contradicts it, so judge that same observation at the
		// time it was verified instead of failing on its age.
		proven, readErr := reader.ReadCurrent(ctx, portinventory.InventoryRequest{TenantID: generation.TenantID, ServerID: generation.ServerID}, r.baselineProof.verifiedAt)
		if readErr == nil && r.baselineProof.covers(proven) {
			evaluation = portinventory.EvaluateHostBaseline(proven, r.portRequirements, generation.StackID, r.baselineProof.verifiedAt)
		}
	}
	if evaluation == nil && r.baselineProof == nil && inventory.ObservedAt != nil {
		r.baselineProof = &hostBaselineProof{observedAt: inventory.ObservedAt.UTC(), revision: inventory.InventoryRevision, verifiedAt: now}
	}
	return evaluation, nil
}

type hostBaselineProof struct {
	observedAt time.Time
	revision   int64
	verifiedAt time.Time
}

func (proof *hostBaselineProof) covers(inventory portinventory.Inventory) bool {
	return proof != nil && inventory.ObservedAt != nil && inventory.ObservedAt.UTC().Equal(proof.observedAt) &&
		inventory.InventoryRevision == proof.revision
}
