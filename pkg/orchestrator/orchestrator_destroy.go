package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/mcporiginauth"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/preenrollment"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// CopiesWarningAcknowledgement carries server-admitted evidence that the stack
// owner personally acknowledged the advance Home Assistant copies warning
// before requesting deletion (D-2026-12-29-03, ADR-041).
type CopiesWarningAcknowledgement struct {
	Version  string
	WarnedAt time.Time
	TenantID string
	OwnerID  string
	StackID  string
}

// DestroyStackWithOptions creates and enqueues a destroy job with explicit
// request identity context for Postgres-backed control-plane stacks.
func (o *Orchestrator) DestroyStackWithOptions(stackID string, opts ProvisionStackOptions) (string, error) {
	if err := requireStackLifecycleIdentity(opts); err != nil {
		return "", err
	}
	ctx := opts.RequestContext
	if ctx == nil {
		ctx = o.ctx
	}

	unlockStack := o.stackLocks.lock(stackID)
	defer unlockStack()
	o.mu.RLock()
	defer o.mu.RUnlock()

	stack, err := o.findStackForJob(ctx, stackID, opts)
	if err != nil {
		return "", fmt.Errorf("stack not found: %w", err)
	}
	var copiesWarning *jobs.CopiesWarning
	if opts.CopiesWarning != nil {
		validated, warnErr := validateCopiesWarningAcknowledgement(opts.RequestContext, opts.CopiesWarning, stack)
		if warnErr != nil {
			return "", warnErr
		}
		copiesWarning = &validated
	}
	if o.cfg.SupportReplacement != nil {
		if checker, ok := o.cfg.SupportReplacement.Store.(jobs.SupportReplacementStackFenceChecker); ok && checker != nil {
			if fenceErr := checker.EnsureNoActiveSupportReplacementForStack(ctx, stack.tenantID, stack.id); fenceErr != nil {
				return "", fenceErr
			}
		}
		if checker, ok := o.cfg.SupportReplacement.Ops.(jobs.SupportReplacementStackFenceChecker); ok && checker != nil {
			if fenceErr := checker.EnsureNoActiveSupportReplacementForStack(ctx, stack.tenantID, stack.id); fenceErr != nil {
				return "", fenceErr
			}
		}
	}
	managedRuntimeDecommissionRequired, err := o.managedRuntimeDecommissionRequired(ctx, stack)
	if err != nil {
		return "", fmt.Errorf("classify managed runtime before destroy: %w", err)
	}

	// A refusal about the stack's servers is answered before anything is cancelled:
	// refusing is the normal first step of an offline removal and changes nothing.
	// The person must have been told what happens to the servers.
	if err := checkServerDisposition(opts.ServerDisposition, managedRuntimeDecommissionRequired); err != nil {
		return "", err
	}
	// A running operation of a local stack (a deploy or retry) may still
	// change what the deletion has to remove: the job then waits for it and
	// admits the deletion when it holds the stack, and only the servers' state
	// is checked now. A managed stack is admitted now, busy or not: its job
	// deletes the provider server before it releases the port claims, so the
	// claims it releases are the ones recorded here (no readmission).
	deferAdmission := false
	if !managedRuntimeDecommissionRequired {
		busy, err := o.stackExecutionRunning(ctx, stack)
		if err != nil {
			return "", err
		}
		deferAdmission = busy
	}
	if err := o.precheckOfflineRemoval(ctx, stack, managedRuntimeDecommissionRequired, opts.OfflineRemoval, deferAdmission); err != nil {
		return "", err
	}

	destroyResult := map[string]any{}
	if managedRuntimeDecommissionRequired {
		destroyResult[managedDecommissionRecoveryMarkerKey] = managedProviderDecommissionRecoveryMarker(stack.tenantID, stack.id)
	}
	if address := jobs.OwnHomeAddress(stack.config); address != "" {
		// What the removal has to close is known from the homelab itself, not
		// from the servers it still finds.
		destroyResult[jobs.OwnHomeAddressResultField] = address
	}
	if _, takenOver := nodehome.StackTakeover(stack.config); takenOver {
		destroyResult[jobs.TakenOverHomeResultField] = true
	}
	// Cancel process-local work first, then retire every durable pending offer
	// for this exact tenant/stack. Running work deliberately keeps its execution
	// lease: that claim remains the cross-replica barrier until its handler exits
	// or the orphan reclaimer terminalizes it.
	for _, canceledJobID := range o.queue.CancelStackOffers(stackID) {
		o.log.Info("stack_offer_canceled_for_destroy", "job_id", canceledJobID, "stack_id", stackID)
	}
	if o.jobStore != nil {
		cancelled, cancelErr := o.jobStore.CancelPendingStackOperations(ctx, stack.tenantID, stack.id, time.Now().UTC())
		if cancelErr != nil {
			return "", fmt.Errorf("cancel pending stack operations before destroy: %w", cancelErr)
		}
		for _, cancelledJobID := range cancelled {
			o.log.Info("durable_stack_offer_canceled_for_destroy", "job_id", cancelledJobID, "stack_id", stackID)
		}
	}
	if o.cfg.PortInventory != nil && !deferAdmission {
		admission, err := o.destroyNodeAdmission(ctx, stack, managedRuntimeDecommissionRequired, opts.OfflineRemoval, nil)
		if err != nil {
			return "", err
		}
		for key, value := range admission {
			destroyResult[key] = value
		}
	}
	// No renewal of the homelab's link starts from here on, and a running
	// one stops before its next lease (S7, decision 4). A refused deletion
	// above leaves the link renewing.
	if err := o.removeModernLink(ctx, stack.tenantID, stack.id); err != nil {
		return "", fmt.Errorf("stop the link renewal before destroy: %w", err)
	}
	jobID := jobs.NewID()
	job := &jobs.Job{
		ID:         jobID,
		Type:       jobs.JobTypeDestroy,
		TargetType: targetTypeStack,
		TargetID:   stackID,
		TargetName: stack.name,
		Payload: map[string]interface{}{
			stackOwnerIDField:  stack.ownerID,
			stackTenantIDField: stack.tenantID,
			jobs.ManagedRuntimeDecommissionRequiredField: managedRuntimeDecommissionRequired,
		},
		MaxAttempts: 3,
	}
	if opts.OfflineRemoval != nil {
		job.Payload[jobs.OfflineRemovalConfirmPayloadField] = append([]string(nil), opts.OfflineRemoval.ConfirmServerIDs...)
		if opts.OfflineRemoval.ReleaseAddress {
			job.Payload[jobs.ReleaseAddressPayloadField] = true
		}
	}
	if copiesWarning != nil {
		job.Payload[jobs.CopiesWarningVersionPayloadField] = copiesWarning.Version
		job.Payload[jobs.CopiesWarnedAtPayloadField] = copiesWarning.WarnedAt.UTC().Format(time.RFC3339Nano)
	}
	if len(destroyResult) > 0 {
		job.Result = destroyResult
	}
	jobs.CaptureJobAuthorization(ctx, job, stack.tenantID, stack.ownerID)

	jobID, createErr := o.createJobRecordForStack(ctx, stack, jobID, "destroy", "Queued for destruction", job.Payload, job.Result)
	if createErr != nil {
		return "", createErr
	}
	job.ID = jobID
	if err := o.persistStackStatusForJob(ctx, stack, "stopping"); err != nil {
		return "", fmt.Errorf("fence stack before destroy queue admission: %w", err)
	}

	if err := o.enqueueWithSync(job, stack.tenantID); err != nil {
		return "", err
	}

	o.log.Info("destroy_job_enqueued", "job_id", job.ID, "stack_id", stackID)

	return job.ID, nil
}

func requireStackLifecycleIdentity(opts ProvisionStackOptions) error {
	if strings.TrimSpace(opts.TenantID) == "" {
		return fmt.Errorf("stack lifecycle tenant id is required")
	}
	if strings.TrimSpace(opts.OwnerID) == "" {
		return fmt.Errorf("stack lifecycle owner id is required")
	}
	return nil
}

func validateCopiesWarningAcknowledgement(ctx context.Context, ack *CopiesWarningAcknowledgement, stack *orchestratorStack) (jobs.CopiesWarning, error) {
	if ack == nil || stack == nil {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement is incomplete")
	}
	if !jobs.ValidCopiesWarningVersion(ack.Version) {
		return jobs.CopiesWarning{}, errors.New("copies warning version is invalid")
	}
	if ack.WarnedAt.IsZero() {
		return jobs.CopiesWarning{}, errors.New("copies warning timestamp is required")
	}
	stackTenant := strings.TrimSpace(stack.tenantID)
	stackOwner := strings.TrimSpace(stack.ownerID)
	stackID := strings.TrimSpace(stack.id)
	if stackTenant == "" || stackOwner == "" || stackID == "" ||
		strings.TrimSpace(ack.TenantID) != stackTenant ||
		strings.TrimSpace(ack.OwnerID) != stackOwner ||
		strings.TrimSpace(ack.StackID) != stackID {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement does not match the target stack")
	}
	if ctx == nil {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement requires an owner request context")
	}
	if _, viaMCP := mcporiginauth.FromContext(ctx); viaMCP || preenrollment.AgentCall(ctx) {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement cannot come from an agent or MCP call")
	}
	if middleware.IsEdgeAuthenticated(ctx) && !middleware.OwnerInPerson(ctx) {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement requires the owner in person")
	}
	if claims, verified := middleware.VerifiedStepUpFromContext(ctx); verified &&
		(strings.TrimSpace(claims.PrincipalType) != middleware.PrincipalTypeUser || strings.TrimSpace(claims.AgentID) != "") {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement requires a direct user sign-in")
	}
	id := identity.FromContext(ctx)
	if id == nil || !id.IsAuthenticated() || strings.TrimSpace(id.UserID) != stackOwner {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement requires the authenticated stack owner")
	}
	if idOrg := strings.TrimSpace(id.OrgID); idOrg != "" && idOrg != stackTenant {
		return jobs.CopiesWarning{}, errors.New("copies warning acknowledgement tenant does not match the target stack")
	}
	return jobs.CopiesWarning{
		Version:  ack.Version,
		WarnedAt: ack.WarnedAt.UTC(),
	}, nil
}

func (o *Orchestrator) managedRuntimeDecommissionRequired(ctx context.Context, stack *orchestratorStack) (bool, error) {
	if stack == nil {
		return false, errors.New("stack is missing")
	}
	if payloadHasManagedRuntimeLease(stackManagedRuntimePayload(stack)) {
		return true, nil
	}
	if o == nil || o.leaseLister == nil {
		// Local/BYO stacks can retire their own control-plane projection without
		// a managed lease authority. Explicit managed intent still waits
		// fail-closed; when a lister exists we always query it so legacy or
		// quarantined leases remain discoverable even on older stack configs.
		if !managedProviderIntent(stack.config) {
			return false, nil
		}
		return false, errors.New("authority-aware lease inventory is not configured")
	}
	tenantID := strings.TrimSpace(stack.tenantID)
	if tenantID == "" {
		return false, errors.New("stack tenant is missing")
	}
	records, err := o.leaseLister.ListInventoryByTenant(ctx, tenantID)
	if err != nil {
		return false, err
	}
	for _, record := range records {
		lease := record.Lease
		if strings.TrimSpace(lease.Metadata["stack_id"]) != strings.TrimSpace(stack.id) ||
			!managedRuntimeLeaseVisibleToStackOwner(lease, stack) {
			continue
		}
		_, managedProvider := serverruntime.MonthlyRuntimeProfileForProvider(strings.ToLower(strings.TrimSpace(lease.Resource.ProviderID)))
		customerSubstrate := vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) &&
			lease.CustodyClass == vmlease.CustodyCustomerSubstrate
		if monthlyruntime.IsMonthlyRuntimeMetadata(lease.Metadata) || managedProvider || customerSubstrate {
			// Cancellation, archived desired state, and a missing local workspace do
			// not prove that the provider resource is gone. Historical/quarantined
			// rows therefore still require native terminal decommission read-back.
			return true, nil
		}
	}
	return false, nil
}

// DurableReconciliationReady reports whether exact reconcile_lease work has
// restart-safe and HA-fenced custody. The generic in-process queue currently
// does not: its Postgres job schema does not admit reconcile_lease and it has no
// safe stale-running provider-side-effect reclaim. Force must therefore stay
// disabled instead of pretending that an enqueue survived a restart.
func (o *Orchestrator) DurableReconciliationReady() bool {
	return false
}

// EnqueueManagedLeaseReconciliation remains the future adapter seam, but is
// deliberately fail-closed until DurableReconciliationReady can truthfully
// return true. In particular this method must not create an unpersistable
// reconcile_lease row or admit process-local work.
func (o *Orchestrator) EnqueueManagedLeaseReconciliation(ctx context.Context, stackID, tenantID, ownerID, leaseID, resourceGenerationDigest string) (string, error) {
	return "", ErrManagedLeaseReconciliationDurabilityUnavailable
}

// destroyNodeAdmission decides what a destroy of a stack on the owner's own
// servers removes: the port-claim snapshot, the servers confirmed gone, a
// Modern Homelab's teardown authority and the local removal authority (or the
// proof that nothing was applied). It reads the current state and changes
// nothing. The destroy request runs it once at admission; the destroy job
// runs it again each time it starts holding the stack (readmitDestroy), so a
// rollout that ran in between is torn down as it is then, never as it was.
// carried is the evidence of an earlier admission of the same deletion: a
// server it confirmed gone whose custody has ended since stays confirmed.
func (o *Orchestrator) destroyNodeAdmission(ctx context.Context, stack *orchestratorStack, managedRuntimeDecommissionRequired bool, request *OfflineRemovalRequest, carried *jobs.OfflineRemovalEvidence) (map[string]any, error) {
	destroyResult := map[string]any{}
	snapshot, snapshotErr := o.cfg.PortInventory.SnapshotForTeardown(ctx, portinventory.TeardownSnapshotRequest{
		TenantID: stack.tenantID, OwnerSubjectID: stack.ownerID, KitDeploymentID: stack.id,
	})
	if snapshotErr == nil {
		snapshotErr = portinventory.ValidateTeardownSnapshot(snapshot)
	}
	if snapshotErr != nil {
		return nil, fmt.Errorf("snapshot port claims before destroy: %w", snapshotErr)
	}
	destroyResult[jobs.PortTeardownSnapshotResultField] = snapshot
	var modern *modernTeardown
	var err error
	if !managedRuntimeDecommissionRequired {
		// A Modern Homelab also ends the cloud server's access and removes
		// the link and the cloud's apps (S6b); nil for every other kit.
		if modern, err = o.modernTeardownAdmission(ctx, stack, snapshot); err != nil {
			return nil, err
		}
	}
	if !managedRuntimeDecommissionRequired && (len(snapshot.Generations) > 0 || modern != nil) {
		// A server whose Guard is silent for good is proven gone by the owner's
		// confirmation, never by a dispatch that cannot arrive: its node-side
		// removal is replaced by evidence, while every reachable server keeps
		// the typed removal on its node.
		offline, offlineErr := o.offlineRemovalEvidence(ctx, stack, snapshot, request, carried, modern)
		if offlineErr != nil {
			return nil, offlineErr
		}
		if offline != nil {
			destroyResult[jobs.OfflineRemovalEvidenceResultField] = *offline
		}
		if modern != nil {
			if err := o.refuseOutdatedGuards(ctx, stack, modern, offlineGone(offline)); err != nil {
				return nil, err
			}
			if err := refuseUnremovableCloudApps(modern, offlineGone(offline)); err != nil {
				return nil, err
			}
			destroyResult[jobs.ModernTeardownAuthorityResultField] = modern.authority
		}
		if len(snapshot.Generations) > 0 && (offline == nil || !offline.CoversEveryGeneration(snapshot)) {
			if o.cfg.StackKitCommander == nil {
				return nil, fmt.Errorf("snapshot port claims before local destroy: typed StackKits dispatcher is not configured")
			}
			applied, appliedErr := o.teardownRuntimeSummary(ctx, stack)
			if appliedErr != nil {
				return nil, fmt.Errorf("read applied workloads before local destroy: %w", appliedErr)
			}
			bindings, bindingErr := o.localStackKitTeardownNodeBindings(ctx, stack, stringFromAny(applied[runtimeFieldStackKitRef]))
			if bindingErr != nil {
				return nil, fmt.Errorf("bind local StackKits teardown nodes: %w", bindingErr)
			}
			authority, authorityErr := jobs.BuildLocalStackKitTeardownAuthority(
				stack.id, stack.stackKitInstanceID, stack.tenantID, stack.ownerID, applied, snapshot, bindings,
			)
			switch {
			case authorityErr == nil:
				home := stackKitRolloutBinding(stack)
				authority.SpecPath, authority.WorkingDirectory = home.SpecPath, home.WorkingDirectory
				destroyResult[jobs.LocalStackKitTeardownAuthorityResultField] = authority
			case errors.Is(authorityErr, jobs.ErrLocalTeardownNoAppliedWorkloads):
				// Nothing was applied, so there is no workload to remove on a node;
				// the job history must prove that no Apply ran before the stack is
				// removed without node teardown.
				noApply, proofErr := o.noApplyRemovalEvidence(ctx, stack, snapshot)
				if proofErr != nil {
					return nil, fmt.Errorf("bind local StackKits teardown authority: %w (removal without node teardown refused: %v)", authorityErr, proofErr)
				}
				destroyResult[jobs.NoApplyRemovalEvidenceResultField] = noApply
			default:
				return nil, fmt.Errorf("bind local StackKits teardown authority: %w", authorityErr)
			}
		}
	}
	return destroyResult, nil
}

// stackExecutionRunning reports a stack with a running operation other than a
// deletion: it holds the stack's execution fence, so a deletion queued now
// waits for it.
func (o *Orchestrator) stackExecutionRunning(ctx context.Context, stack *orchestratorStack) (bool, error) {
	if o.jobStore == nil {
		return false, nil
	}
	history, err := o.jobStore.ListJobsByStack(ctx, stack.tenantID, stack.id, jobs.NoApplyJobScanLimit)
	if err != nil {
		return false, fmt.Errorf("read the operations of stack %s: %w", stack.id, err)
	}
	for index := range history {
		job := &history[index]
		if job.Type != string(jobs.JobTypeDestroy) && strings.EqualFold(strings.TrimSpace(job.State), string(jobs.JobStateRunning)) {
			return true, nil
		}
	}
	return false, nil
}

// readmitDestroy admits a destroy job again at the start of an attempt, with
// the confirmation the person gave at the request and the evidence earlier
// attempts recorded (a server they retired stays confirmed). See
// jobs.DestroyReadmission.
func (o *Orchestrator) readmitDestroy(ctx context.Context, job jobs.JobSnapshot) (map[string]interface{}, bool, error) {
	if o == nil || o.cfg.PortInventory == nil {
		return nil, false, nil
	}
	tenantID, _ := job.Payload[stackTenantIDField].(string)
	ownerID, _ := job.Payload[stackOwnerIDField].(string)
	stack, err := o.findStackForJob(ctx, job.TargetID, ProvisionStackOptions{TenantID: tenantID, OwnerID: ownerID})
	if errors.Is(err, controlplane.ErrNotFound) {
		// The stack's projection is already retired: the deletion keeps its
		// recorded admission and finishes.
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the stack before its deletion: %w", err)
	}
	var carried *jobs.OfflineRemovalEvidence
	if raw, ok := job.Result[jobs.OfflineRemovalEvidenceResultField]; ok {
		evidence, decodeErr := jobs.DecodeOfflineRemovalEvidence(raw)
		if decodeErr != nil {
			return nil, false, fmt.Errorf("read the deletion's earlier offline evidence: %w", decodeErr)
		}
		carried = &evidence
	}
	var request *OfflineRemovalRequest
	if confirmed := payloadStrings(job.Payload[jobs.OfflineRemovalConfirmPayloadField]); len(confirmed) > 0 {
		// A confirmed server an earlier attempt retired needs no confirmation
		// any more (a retired Cloud server is no longer one of the stack's
		// servers at all); the others stay confirmed.
		remaining := make([]string, 0, len(confirmed))
		for _, serverID := range confirmed {
			retired, retiredErr := o.modernServerRetired(ctx, stack, strings.TrimSpace(serverID))
			if retiredErr != nil {
				return nil, false, retiredErr
			}
			if !retired {
				remaining = append(remaining, serverID)
			}
		}
		if len(remaining) > 0 {
			request = &OfflineRemovalRequest{ConfirmServerIDs: remaining}
		}
	}
	fields, err := o.destroyNodeAdmission(ctx, stack, false, request, carried)
	if err != nil {
		var modernRefusal *ModernTeardownRefusal
		if errors.As(err, &modernRefusal) {
			servers := make([]string, 0, len(modernRefusal.Servers))
			for _, server := range modernRefusal.Servers {
				servers = append(servers, firstNonEmptyString(server.Name, server.ID))
			}
			return nil, false, &jobs.DestroyAdmissionRefusal{Code: modernRefusal.Code, Message: modernRefusal.Message, Servers: servers}
		}
		var offlineRefusal *OfflineRemovalError
		if errors.As(err, &offlineRefusal) && offlineRefusal.Code != ReasonOfflineRemovalUnavailable {
			return nil, false, &jobs.DestroyAdmissionRefusal{Code: offlineRefusal.Code, Message: offlineRefusal.Message}
		}
		return nil, false, err
	}
	return fields, true, nil
}
