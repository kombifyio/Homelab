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
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

// provisionConfig keeps every handler registration on the same control-plane
// reconciliation boundary. In particular, an explicit destroy that finds no
// local workspace must not leave its independently stored stack card behind.
func (o *Orchestrator) provisionConfig(actions jobs.RuntimeActions) *jobs.ProvisionConfig {
	if o == nil {
		return &jobs.ProvisionConfig{RuntimeActions: actions}
	}
	return &jobs.ProvisionConfig{
		WorkDir:                      o.cfg.WorkDir,
		RuntimeActions:               actions,
		RecordManagedProvider:        o.recordManagedProvider,
		StackKitCommander:            o.stackKitCommander,
		StackKitLifecycle:            o.stackKitLifecycleConfig,
		ManagedStackKitInventory:     o.managedStackKitInventory,
		StackKitNodeAgents:           o.resolveStackKitNodeAgent,
		StackKitServerPublicIPv4:     o.stackKitServerPublicIPv4,
		FederationBindingIssuer:      o.cfg.FederationBindingIssuer,
		PortInventory:                o.cfg.PortInventory,
		RequestHostInventory:         o.requestHostInventory,
		FirstSetup:                   o,
		RoutingStore:                 o.routingStore,
		SpecFiles:                    o.cfg.SpecFiles,
		AutoDeployAdmission:          o.admitProvisionAutoDeploy,
		RemoteCopies:                 o.cfg.RemoteCopies,
		AdvancedIssuer:               o.cfg.AdvancedIssuer,
		BackupNodeResolver:           o.resolveBackupNode,
		BackupDecommissioner:         o.cfg.BackupDecommissioner,
		OwnHomeAddress:               o.ownHomeAddress,
		PendingHomeAddress:           o,
		AddressRelease:               o.ReleaseAddress,
		AddressKeep:                  o.keepAddress,
		OriginCertificates:           o.cfg.OriginCertificates,
		NoWorkspaceDestroyReconciler: o.reconcileNoWorkspaceDestroy,
		OfflineServerRetirer:         o.retireOfflineServer,
		DestroyReadmission:           o.readmitDestroy,
		FederationLinks:              o.federationLinkReader(),
		DriftServers:                 o.canonicalServerRuntimeStore(),
		RemoteEnrollment:             o.cfg.RemoteEnrollment,
		SupportReplacement:           o.cfg.SupportReplacement,
	}
}

func (o *Orchestrator) claimDurableJobExecution(ctx context.Context, claim jobs.ExecutionClaim) error {
	if !o.ownsJobType(claim.JobType) {
		return jobs.ErrExecutionClaimFenced
	}
	if o.jobStore == nil || strings.TrimSpace(claim.TenantID) == "" {
		return nil
	}
	if _, err := o.jobStore.StartKnownJob(ctx, claim.TenantID, claim.JobID, claim.StartedAt, claim.PreviousStartedAt); err != nil {
		if errors.Is(err, controlplane.ErrNodeUnderMaintenance) {
			return fmt.Errorf("%w: %s", jobs.ErrExecutionNodeMaintenance, claim.TargetID)
		}
		if errors.Is(err, controlplane.ErrStackExecutionBusy) {
			return fmt.Errorf("%w: %s", jobs.ErrExecutionTargetBusy, claim.TargetID)
		}
		if errors.Is(err, controlplane.ErrConflict) || errors.Is(err, controlplane.ErrNotFound) {
			return fmt.Errorf("%w: %s", jobs.ErrExecutionClaimFenced, claim.JobID)
		}
		return fmt.Errorf("claim durable job execution: %w", err)
	}
	return nil
}

// ConfigureRuntimeActions rewires job handlers with runtime integrations that
// become available after route/bootstrap setup, such as the VM Lease Authority.
func (o *Orchestrator) ConfigureRuntimeActions(actions jobs.RuntimeActions) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.cfg.RuntimeActions = actions
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(actions))
}

// ConfigureRemoteEnrollment late-binds the connect-remote enrollment executor
// once route custody (wallet, pairing store, origin) is wired, and re-registers
// the default handlers so the durable remote_enrollment type becomes runnable.
func (o *Orchestrator) ConfigureRemoteEnrollment(executor jobs.RemoteEnrollmentExecutor) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.cfg.RemoteEnrollment = executor
	jobs.RegisterDefaultHandlers(o.queue, o.provisionConfig(o.cfg.RuntimeActions))
}

// EnqueuePreparedJob admits an already-persisted pending job into this
// process's queue. Exact running/completed enrollment replays retain the durable
// outcome; the queue's execution claim stays the single authority for running it.
func (o *Orchestrator) EnqueuePreparedJob(job *jobs.Job, tenantID string) error {
	if o == nil || o.queue == nil || job == nil {
		return fmt.Errorf("orchestrator is not configured for prepared jobs")
	}
	unlockStack := o.stackLocks.lock(job.TargetID)
	defer unlockStack()
	if job.Type == jobs.JobTypeRemoteEnrollment {
		if dispatched, err := o.preparedEnrollmentAlreadyDispatched(job, tenantID); err != nil || dispatched {
			return err
		}
		if current, exists := o.queue.Get(job.ID); exists && !current.Snapshot().PersistenceSuppressed {
			snapshot := current.Snapshot()
			if snapshot.Payload["tenant_id"] != strings.TrimSpace(tenantID) || snapshot.Payload["owner_id"] != job.Payload["owner_id"] || snapshot.Payload["planned_server_id"] != job.Payload["planned_server_id"] || snapshot.TargetID != job.TargetID || snapshot.Type != job.Type {
				return fmt.Errorf("prepared enrollment identity conflict")
			}
			return nil
		}
		if err := o.enqueueWithSync(job, tenantID); err != nil {
			// Another process may claim/complete the pending row between the
			// read and admission. Only the same durable operation is a replay.
			if dispatched, readErr := o.preparedEnrollmentAlreadyDispatched(job, tenantID); readErr == nil && dispatched {
				return nil
			}
			return err
		}
		return nil
	}
	return o.enqueueWithSync(job, tenantID)
}

func (o *Orchestrator) preparedEnrollmentAlreadyDispatched(job *jobs.Job, tenantID string) (bool, error) {
	reader, ok := o.jobStore.(interface {
		GetJobForRecovery(context.Context, string, string) (*controlplane.Job, error)
	})
	if !ok {
		return false, fmt.Errorf("durable prepared enrollment recovery is unavailable")
	}
	tenantID = strings.TrimSpace(tenantID)
	snapshot := job.Snapshot()
	owner, ownerOK := snapshot.Payload["owner_id"].(string)
	server, serverOK := snapshot.Payload["planned_server_id"].(string)
	if tenantID == "" || !ownerOK || strings.TrimSpace(owner) == "" || !serverOK || strings.TrimSpace(server) == "" || snapshot.Payload["tenant_id"] != tenantID {
		return false, fmt.Errorf("%w: prepared enrollment identity required", controlplane.ErrConflict)
	}
	durable, err := reader.GetJobForRecovery(o.ctx, tenantID, snapshot.ID)
	if err != nil {
		return false, err
	}
	if durable == nil || durable.ID != snapshot.ID || durable.TenantID != tenantID || durable.StackID != snapshot.TargetID || durable.Type != string(snapshot.Type) || durable.Payload["tenant_id"] != tenantID || durable.Payload["owner_id"] != owner || durable.Payload["planned_server_id"] != server {
		return false, fmt.Errorf("%w: prepared enrollment identity conflict", controlplane.ErrConflict)
	}
	switch canonicalEnrollmentJobState(durable.State) {
	case persistentStateRunning, string(jobs.JobStateCompleted):
		return true, nil
	case persistentStatePending:
		// The repeated request continues the row, also after an interrupted run.
		job.StartedAt = durable.StartedAt
		job.Interrupted, job.Recorded = durable.StartedAt != nil, durable.CreatedAt
		return false, nil
	default:
		return false, fmt.Errorf("%w: prepared enrollment is no longer pending", controlplane.ErrConflict)
	}
}

// admitProvisionAutoDeploy is the read-only control-plane fence for the one
// remaining provision-to-deploy handoff. It reuses the same native lease and
// canonical Guard predicates as explicit and recovery deploys.
func (o *Orchestrator) admitProvisionAutoDeploy(ctx context.Context, req jobs.AutoDeployAdmissionRequest) error {
	if strings.TrimSpace(req.ExistingServerID) != "" {
		stack, err := o.findControlPlaneStackForJob(ctx, req.StackID, ProvisionStackOptions{TenantID: req.TenantID, OwnerID: req.OwnerID})
		if err != nil {
			return err
		}
		_, err = o.deployJobPayload(ctx, req.StackID, stack, ProvisionStackOptions{ExistingServerID: req.ExistingServerID})
		return err
	}
	stackID := strings.TrimSpace(req.StackID)
	tenantID := strings.TrimSpace(req.TenantID)
	ownerID := strings.TrimSpace(req.OwnerID)
	leaseID := strings.TrimSpace(req.LeaseID)
	if stackID == "" || tenantID == "" || ownerID == "" || leaseID == "" {
		return fmt.Errorf("%w: phase=identity reason=exact_binding_missing", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	if o.canonicalServerRuntimeStore() == nil || o.effectiveStackStore() == nil || o.leaseLister == nil {
		return fmt.Errorf("%w: phase=authority reason=canonical_store_unavailable", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	stack, err := o.findControlPlaneStackForJob(ctx, stackID, ProvisionStackOptions{
		TenantID:         tenantID,
		OwnerID:          ownerID,
		RequiredLeaseID:  leaseID,
		RequiredServerID: runtimeidentity.LeaseServerID(leaseID),
	})
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return fmt.Errorf("%w: phase=identity reason=stack_not_found", jobs.ErrAutoDeployAdmissionPrerequisite)
		}
		return fmt.Errorf("%w: %v", ErrDeployRuntimeEvidenceUnavailable, err)
	}
	if stack.tenantID != tenantID || stack.ownerID != ownerID {
		return fmt.Errorf("%w: phase=identity reason=owner_tenant_mismatch", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, leaseID)
	if err != nil {
		if errors.Is(err, stackrouting.ErrInvalid) || errors.Is(err, controlplane.ErrNotFound) {
			return fmt.Errorf("%w: phase=provider reason=lease_not_native_active", jobs.ErrAutoDeployAdmissionPrerequisite)
		}
		return fmt.Errorf("%w: %v", ErrManagedRuntimeLeaseNotNativeActive, err)
	}
	if lease == nil {
		return fmt.Errorf("%w: phase=provider reason=lease_not_native_active", jobs.ErrAutoDeployAdmissionPrerequisite)
	}
	serverID := runtimeidentity.LeaseServerID(leaseID)
	if serverID == "" {
		return fmt.Errorf("%w: canonical lease server id is unavailable", ErrDeployRuntimeEvidenceUnavailable)
	}
	runtimes, observedAt, err := o.canonicalDeployRuntimeEvidence(ctx, stack.id, stack)
	if err != nil {
		return err
	}
	if exactManagedRuntimeHasDeployEligibleRuntime(stack, leaseID, serverID, runtimes, observedAt) {
		return nil
	}
	for _, runtime := range runtimes {
		if runtime.ID != serverID || runtime.LeaseID != leaseID {
			continue
		}
		if runtime.TenantID != tenantID || runtime.OwnerSubjectID != ownerID || runtime.StackID != stackID {
			return fmt.Errorf("%w: phase=identity reason=server_binding_mismatch", jobs.ErrAutoDeployAdmissionPrerequisite)
		}
		if failure, ok := runtime.Metadata["guard_bootstrap_failure"].(map[string]any); ok && req.OperationID != "" {
			operationID, _ := failure["operation_id"].(string)
			reason, _ := failure["reason"].(string)
			observed, _ := failure["observed_at"].(string)
			failedAt, parseErr := time.Parse(time.RFC3339Nano, observed)
			deadline, bounded := ctx.Deadline()
			if operationID == req.OperationID && reason != "" && parseErr == nil && !failedAt.IsZero() &&
				!failedAt.After(observedAt) && bounded && observedAt.Before(deadline) && ctx.Err() == nil {
				return fmt.Errorf("%w: phase=bootstrap reason=%s", jobs.ErrAutoDeployAdmissionPrerequisite, reason)
			}
		}
		switch runtime.LifecycleState {
		case "failed", "decommissioning", "decommissioned", "archived":
			return fmt.Errorf("%w: phase=bootstrap reason=%s", jobs.ErrAutoDeployAdmissionPrerequisite, firstNonEmptyString(runtime.LifecycleReasonCode, runtime.LifecycleState))
		}
	}
	return ErrNoAssignedWorkers
}

func (o *Orchestrator) ConfigureManagedRuntimeLeases(lister ManagedRuntimeLeaseLister) {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.cfg.LeaseLister = lister
	o.leaseLister = lister
}

// Start begins job processing.
func (o *Orchestrator) Start() {
	o.log.Info("starting_orchestrator")
	o.queue.Start(o.ctx)
}

// Stop gracefully stops job processing.
func (o *Orchestrator) Stop() {
	o.log.Info("stopping_orchestrator")
	o.queue.Stop()

	syncDone := make(chan struct{})
	go func() {
		o.wg.Wait()
		close(syncDone)
	}()
	select {
	case <-syncDone:
	case <-time.After(5 * time.Second):
		o.log.Warn("job_sync_shutdown_deadline_reached")
	}
	o.cancel()
	<-syncDone
}

// Queue returns the underlying job queue for direct access.
func (o *Orchestrator) Queue() *jobs.Queue {
	return o.queue
}

// GetJobStatus returns the current status of a job.
func (o *Orchestrator) GetJobStatus(jobID string) (*jobs.Job, error) {
	job, ok := o.queue.Get(jobID)
	if !ok {
		return nil, fmt.Errorf("job not found: %s", jobID)
	}
	return job.DetachedCopy(), nil
}

// GetQueueStats returns queue statistics.
func (o *Orchestrator) GetQueueStats() map[string]int {
	return o.queue.Stats()
}
