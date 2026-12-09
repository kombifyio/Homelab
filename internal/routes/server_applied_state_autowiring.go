package routes

// The generic post-deploy auto-wiring plan on the applied-state read. The plan
// itself is release-catalog driven (stackkitrelease.BuildAutoWiringPlan); this
// file only supplies the node's verified applied state and its live relay.

import (
	"context"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// autoWiringPlan projects the plan of one server's applied state. It is
// additive evidence: an unavailable catalog, reach read or plan leaves the
// field absent instead of failing the applied-state read.
func (h serverRuntimeHandlers) autoWiringPlan(ctx context.Context, server controlplane.ServerRuntime, fact serverAppliedStateResponse) *stackkitrelease.AutoWiringPlan {
	if fact.Status != appliedStateCurrent || fact.ApplyGeneration == nil || len(fact.Workloads) == 0 {
		return nil
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return nil
	}
	plan, err := jobs.AutoWiringPlanForAppliedWorkloads(&catalog, server.ID, *fact.ApplyGeneration, fact.Workloads, h.relayReady(ctx, server))
	if err != nil {
		return nil
	}
	return &plan
}

// relayReady reports whether this server is published at its kombify.me
// address and its Guard relay session is connected. Reach is the owner's
// opt-in, so an unpublished server is never relay-ready; the relay
// authenticates the Guard with a per-connection host proof, never a stored
// token.
func (h serverRuntimeHandlers) relayReady(ctx context.Context, server controlplane.ServerRuntime) bool {
	if h.reach == nil || strings.TrimSpace(server.WorkerID) == "" {
		return false
	}
	view := h.reachByWorker(ctx, server.TenantID)[server.WorkerID]
	return view != nil && view.Public.Enabled && view.Relay != nil && view.Relay.State == guardreach.RelayStateConnected
}
