package orchestrator

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

type transactionalServiceJobs interface {
	CreateServiceOperationJobTx(context.Context, *sql.Tx, controlplane.UpsertJobRequest, string) (*controlplane.Job, error)
}

// ScheduleAutomaticApplicationUpdate reserves one service through the same
// lifecycle handler as a manual update. A scanner supplies identity only.
// A nonempty ID with an error means the job committed but waking it failed.
func (o *Orchestrator) ScheduleAutomaticApplicationUpdate(ctx context.Context, ownerID string, t appupdateauthority.Target) (string, error) {
	if o == nil || o.queue == nil || o.cfg.AutomaticUpdates == nil || o.cfg.AdvancedIssuer == nil || !o.ownsJobType(jobs.JobTypeStackKitLifecycle) {
		return "", ErrStackKitLifecycleUnavailable
	}
	writer, ok := o.jobStore.(transactionalServiceJobs)
	if !ok || ownerID == "" || t.TenantID == "" || t.StackID == "" || t.ServiceID == "" || t.ServerID == "" {
		return "", ErrStackKitLifecycleUnavailable
	}
	release, err := jobs.TargetStackKitReleaseForStack(ctx, t.TenantID, t.StackID)
	if err != nil {
		return "", err
	}
	if release == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	catalog, err := release.AdvancedOperations()
	if err != nil || catalog.Dispatchable(stackkitcommand.ApplicationUpdateAutomaticOperation) != nil {
		return "", jobs.ErrAutomaticPolicyReleaseTooOld
	}
	servers := o.canonicalServerRuntimeStore()
	if servers == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	server, err := servers.GetServerRuntime(ctx, t.TenantID, t.ServerID)
	if err != nil {
		return "", err
	}
	if server == nil || !jobs.HomeRunsApplicationUpdates(ctx, t.TenantID, server.WorkerID) {
		return "", jobs.ErrAutomaticPolicyReleaseTooOld
	}
	stack, err := o.findStackForJob(ctx, t.StackID, ProvisionStackOptions{RequestContext: ctx, TenantID: t.TenantID, OwnerID: ownerID})
	if err != nil {
		return "", err
	}
	if stack == nil || stack.id != t.StackID || stack.ownerID != ownerID || stack.tenantID != t.TenantID {
		return "", ErrStackKitLifecycleUnavailable
	}
	var job *jobs.Job
	id, err := o.cfg.AutomaticUpdates.Reserve(ctx, t, func(tx *sql.Tx, plan appupdateauthority.Reservation) error {
		prepared, err := automaticApplicationJob(plan, stack)
		if err != nil {
			return err
		}
		if err = prepared.BindTenantID(t.TenantID); err != nil {
			return err
		}
		_, err = writer.CreateServiceOperationJobTx(ctx, tx, controlplane.UpsertJobRequest{
			ID: prepared.ID, TenantID: t.TenantID, StackID: t.StackID, Type: string(prepared.Type), State: persistentStatePending,
			Step: "Queued automatic application update", Message: "Queued automatic application update",
			Result: prepared.Result, Payload: redactedJobPayloadForRecovery(prepared.Payload),
		}, t.ServiceID)
		if err != nil {
			return err
		}
		job = prepared
		return nil
	})
	if err != nil {
		return "", err
	}
	if err = o.enqueueReservedJob(job, t.TenantID); err != nil {
		return id, fmt.Errorf("automatic update reserved but pending wake: %w", err)
	}
	return id, nil
}

func automaticApplicationJob(plan appupdateauthority.Reservation, stack *orchestratorStack) (*jobs.Job, error) {
	if stack == nil || stack.id != plan.StackID || stack.ownerID != plan.OwnerID || stack.tenantID != plan.TenantID ||
		stack.stackKitInstanceID != plan.InstanceID || plan.WorkerID == "" || plan.AgentID == "" || plan.ServerID == "" || plan.NodeID == "" || plan.NodeRef == "" {
		return nil, ErrStackKitLifecycleUnavailable
	}
	req := jobs.ApplyStackKitRolloutDefaults(jobs.StackKitLifecycleRequest{
		Operation: jobs.StackKitLifecycleApplicationUpdate, TenantID: plan.TenantID, OwnerID: plan.OwnerID, StackID: plan.StackID, StackName: stack.name,
		StackKitInstanceID: plan.InstanceID, AgentID: plan.AgentID, ManagedRuntimeServerID: plan.ServerID, NodeID: plan.NodeID, NodeRef: plan.NodeRef,
		ServiceID: plan.ServiceID, ServiceKey: plan.ServiceKey, WorkloadRef: plan.WorkloadRef, UseCase: plan.UseCase,
		ApplicationVersion: plan.Version, ApplicationDigest: plan.IndexDigest, AcceptUntested: true,
		AutomaticPolicyAuthorized: true, AutomaticPolicyClaimID: plan.ID,
		AutomaticExecuteBefore: plan.ExecuteBefore.UTC().Format(time.RFC3339), ExpectedOldPlatformManifestDigest: plan.OldManifest,
		DurableJobID: plan.ID, ServiceActionDigest: plan.RequestDigest,
	}, stackKitRolloutBinding(stack), stackKitCatalogRef(stack))
	if req.StackKit != plan.Kit {
		return nil, ErrStackKitLifecycleUnavailable
	}
	if err := jobs.RequireStackKitNode(req.StackKit, req.NodeRef); err != nil {
		return nil, err
	}
	req, err := jobs.NormalizeStackKitLifecycleRequest(req)
	if err != nil {
		return nil, err
	}
	return &jobs.Job{ID: req.DurableJobID, Type: jobs.JobTypeStackKitLifecycle, TargetType: targetTypeStack,
		TargetID: stack.id, TargetName: stack.name, MaxAttempts: 1, Payload: jobs.StackKitLifecyclePayload(req),
		Result: map[string]any{"service_action_receipt": jobs.StackKitServiceActionReceipt(req)}}, nil
}
