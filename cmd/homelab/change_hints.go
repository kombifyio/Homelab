package main

import (
	"context"
	"strings"

	"github.com/kombifyio/homelab/pkg/auth/serverownerfga"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// changeHintAnnouncer tells the Companion's notification edge that an owner's
// homelab lists changed so cached reads revalidate. Announce is best-effort,
// never blocks and never fails the caller.
type changeHintAnnouncer interface {
	Announce(ownerSubject string)
}

// serverEventHintProjector keeps the in-transaction node-lifecycle projection
// and adds post-commit notifications (change hints and Administration FGA
// server-owner reconciliation): controlplane calls ServerEventCommitted only
// after the server event's transaction committed.
type serverEventHintProjector struct {
	nodeLifecycleNotificationProjector
	hints     changeHintAnnouncer
	fgaOwners *serverownerfga.EventDispatcher
}

func (p serverEventHintProjector) ServerEventCommitted(result *controlplane.ServerEventResult) {
	if p.hints != nil && serverEventChangesLists(result) {
		p.hints.Announce(result.Server.OwnerSubjectID)
	}
	if p.fgaOwners != nil && serverEventReconcilesOwnerFGA(result) {
		input, err := serverownerfga.InputFromProjectedServer(projectedServerForFGA(*result.Server))
		if err != nil {
			// Pass through Enqueue so invalid aggregate states are logged, never silently dropped.
			p.fgaOwners.Enqueue(serverownerfga.ServerOwnerInput{
				TenantID: result.Server.TenantID,
				ServerID: result.Server.ID,
				OwnerSub: result.Server.OwnerSubjectID,
			})
			return
		}
		p.fgaOwners.Enqueue(input)
	}
}

// serverEventReconcilesOwnerFGA skips plain heartbeats while reconciling new
// servers, lifecycle/state transitions, and decommission/detach commits.
// Periodic full-aggregate resync covers any missed or retried transitions.
func serverEventReconcilesOwnerFGA(result *controlplane.ServerEventResult) bool {
	if result == nil || !result.Applied || result.Server == nil {
		return false
	}
	return result.Server.Revision <= 1 || len(result.Transitions) > 0 || result.Server.DecommissionedAt != nil
}

// serverEventChangesLists is false for a plain heartbeat and for an
// observation that only refreshed an unchanged inventory revision.
func serverEventChangesLists(result *controlplane.ServerEventResult) bool {
	if result == nil || !result.Applied || result.Server == nil {
		return false
	}
	return len(result.Transitions) > 0 || (result.Inventory != nil && !result.InventoryRefreshed)
}

// terminalJobHintObserver announces the owner of a terminal job that changed
// services or servers. The job store already accepted the snapshot, so the
// change is committed; the observer never returns an error.
type terminalJobHintObserver struct {
	hints changeHintAnnouncer
}

func (o terminalJobHintObserver) ObserveTerminalJob(_ context.Context, job jobs.JobSnapshot) error {
	if o.hints == nil || !terminalJobChangesLists(job) {
		return nil
	}
	o.hints.Announce(stackKitNotificationString(job, "owner_id"))
	return nil
}

func terminalJobChangesLists(job jobs.JobSnapshot) bool {
	switch job.Type {
	case jobs.JobTypeProvision, jobs.JobTypeDeploy, jobs.JobTypeDestroy, jobs.JobTypeReconcileLease,
		jobs.JobTypeDriftResolve, jobs.JobTypeRemoteEnrollment:
		return true
	case jobs.JobTypeStackKitLifecycle:
		switch strings.ToLower(stackKitNotificationString(job, "operation")) {
		// Service start, stop and restart run as governed action cards, never
		// as jobs (run_managed_service_action has one write path).
		case jobs.StackKitLifecycleApply, jobs.StackKitLifecycleUpgrade, jobs.StackKitLifecycleDriftReconcile,
			jobs.StackKitLifecycleRemove, jobs.StackKitLifecycleAddressBind, jobs.StackKitLifecycleNetworkRebind,
			jobs.StackKitLifecycleAdvancedChangeSet, jobs.StackKitLifecycleRollback,
			jobs.StackKitLifecycleBackupRestoreActivate, jobs.StackKitLifecycleBackupRestoreRecover,
			jobs.StackKitLifecycleAIProvider, jobs.StackKitLifecycleHomeTakeover,
			jobs.StackKitLifecycleHomeReach:
			return true
		}
	}
	return false
}
