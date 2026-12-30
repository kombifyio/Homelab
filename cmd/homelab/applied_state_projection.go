package main

import (
	"context"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

type appliedStateStore interface {
	controlplane.AppliedStateWriter
	ListServerRuntimesByTenant(ctx context.Context, tenantID, stackID string) ([]controlplane.ServerRuntime, error)
}

// appliedStateProjector writes the per-node applied-state record
// (stack_applied_states, platform-pi2zxk) from the terminal snapshot of every
// job that can change what a kit deployment runs. It is idempotent: the store
// refuses a second write of the same job and a write older than the row, so
// the orchestrator may observe the same terminal snapshot again.
type appliedStateProjector struct {
	store appliedStateStore
}

func (p appliedStateProjector) ObserveTerminalJob(ctx context.Context, job jobs.JobSnapshot) error {
	if p.store == nil {
		return nil
	}
	facts := appliedStateCatalog(ctx, job)
	var servers []controlplane.ServerRuntime
	if tenantID := appliedStateTenant(job); tenantID != "" && (job.Type == jobs.JobTypeDeploy || job.Type == jobs.JobTypeStackKitLifecycle) {
		listed, err := p.store.ListServerRuntimesByTenant(ctx, tenantID, strings.TrimSpace(job.TargetID))
		if err != nil {
			return err
		}
		servers, facts.Servers = listed, jobs.AppliedStateActiveServers(listed, strings.TrimSpace(job.TargetID))
	}
	change, ok := jobs.AppliedStateChangeForJob(job, facts)
	if !ok {
		return nil
	}
	err := p.record(ctx, change, servers)
	if errors.Is(err, controlplane.ErrAppliedStateNotProvisioned) {
		// Before migration 210 no row exists that a skipped write could leave
		// wrong; retrying would hold the job's terminal sync open.
		return nil
	}
	return err
}

func (p appliedStateProjector) record(ctx context.Context, change jobs.AppliedStateChange, servers []controlplane.ServerRuntime) error {
	if verification := change.Verification; verification != nil {
		// Bind each node to the server that holds it now, so a server that
		// later takes over the node slot never inherits this evidence.
		verification.ServerIDs = map[string]string{}
		for nodeRef := range verification.NodeWorkloads {
			verification.ServerIDs[nodeRef] = jobs.AppliedStateServerForNode(servers, verification.StackID, nodeRef)
		}
		if scope := strings.TrimSpace(verification.ScopeNodeRef); scope != "" {
			verification.ServerIDs[scope] = jobs.AppliedStateServerForNode(servers, verification.StackID, scope)
			if verification.SourceAgentID != "" {
				workerMatches := false
				for _, server := range servers {
					if server.ID == verification.ServerIDs[scope] && server.WorkerID == verification.SourceAgentID {
						workerMatches = true
						break
					}
				}
				if !workerMatches {
					return p.store.RecordAppliedStateInvalidation(ctx, controlplane.AppliedStateInvalidation{
						TenantID: verification.TenantID, StackID: verification.StackID, NodeRef: scope, Release: verification.Release,
						ReasonCode: jobs.AppliedStateReasonChangeSetVerify, SourceJobID: verification.SourceJobID,
						SourceOperation: verification.SourceOperation, ObservedAt: verification.ObservedAt,
					})
				}
			}
		}
		return p.store.RecordAppliedStateVerification(ctx, *verification)
	}
	for _, invalidation := range change.Invalidations {
		if err := p.store.RecordAppliedStateInvalidation(ctx, invalidation); err != nil {
			return err
		}
	}
	if change.Confirmation != nil {
		return p.store.RecordAppliedStateConfirmation(ctx, *change.Confirmation)
	}
	return nil
}

func appliedStateTenant(job jobs.JobSnapshot) string {
	tenantID, _ := job.Payload["tenant_id"].(string)
	if tenantID == "" {
		tenantID, _ = job.Result["tenant_id"].(string)
	}
	return strings.TrimSpace(tenantID)
}

// appliedStateCatalog is the use-case catalog Homelab runs with and the
// exact pinned release of the job's deployment. Without both
// the record keeps workloads unresolved.
func appliedStateCatalog(ctx context.Context, job jobs.JobSnapshot) jobs.AppliedStateCatalog {
	release, err := jobs.TargetStackKitReleaseForStack(ctx, appliedStateTenant(job), job.TargetID)
	if err != nil || release == nil {
		return jobs.AppliedStateCatalog{}
	}
	receipt := release.Receipt()
	facts := jobs.AppliedStateCatalog{Release: controlplane.AppliedRelease{
		Version: receipt.Version, ArchiveSHA256: receipt.ArchiveSHA256, IndexSHA256: receipt.IndexSHA256,
		Edition: stackkitrelease.PinnedRuntimeEdition(receipt.Version, receipt.IndexSHA256),
	}}
	if catalog, err := stackkitrelease.ResolveUseCaseCatalog(); err == nil {
		facts.Catalog = &catalog
	}
	return facts
}
