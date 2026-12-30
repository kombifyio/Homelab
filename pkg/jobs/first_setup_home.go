package jobs

import (
	"context"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehome"
)

// HomeOnServer is the same proof for first setup, joining a server and
// maintenance. A home or approval on one node says nothing about a sibling.
// Only a stack with one confirmed server can use a stack-wide apply record.
func HomeOnServer(ctx context.Context, server *controlplane.ServerRuntime, stack *controlplane.Stack,
	workers workerReader, servers controlplane.ServerRuntimeStore, applied controlplane.AppliedStateReader,
	appliedPlan func() (string, error),
) (bool, error) {
	if server == nil || stack == nil || server.ID == "" || server.WorkerID == "" || server.TenantID == "" ||
		server.OwnerSubjectID == "" || stack.ID == "" || server.StackID != stack.ID ||
		server.TenantID != stack.TenantID || server.OwnerSubjectID != stack.OwnerSubjectID ||
		server.DecommissionedAt != nil || server.DesiredState == "decommissioned" ||
		stack.DeletedAt != nil || strings.EqualFold(stack.Status, "destroyed") {
		return false, nil
	}
	record, takeover := nodehome.StackTakeover(stack.Config)
	if takeover && (record.State != nodehome.TakeoverJoined || record.WorkerID != server.WorkerID ||
		record.InstanceID == "" || record.Workspace == "") {
		return false, nil
	}
	if workers != nil {
		w, err := workers.GetWorker(ctx, server.TenantID, server.WorkerID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return false, err
		}
		if w != nil {
			if w.ID != server.WorkerID || w.TenantID != server.TenantID || (w.StackID != "" && w.StackID != stack.ID) {
				return false, nil
			}
			home, reported := nodehome.WorkerReport(w.Capabilities)
			if reported {
				if takeover {
					return home.Same(record.Workspace, record.InstanceID) ||
						(home.State == nodehome.StateBlocked && home.Reason == nodehome.ReasonNotInstalled && home.Workspace == record.Workspace), nil
				}
				expected := strings.TrimSpace(stack.StackKitInstanceID)
				for _, values := range []map[string]any{stack.Config, stack.RuntimeSummary} {
					binding, ok := DecodeStackKitRolloutBinding(values[StackKitRolloutBindingResultField])
					if expected == "" && ok {
						expected = strings.TrimSpace(binding.InstanceID)
					}
				}
				return home.State == nodehome.StateFound && expected != "" && home.InstanceID == expected, nil
			}
			// A damaged observation is not the absence of an observation.
			if _, present := w.Capabilities[nodehome.WorkerCapabilityKey]; present {
				return false, nil
			}
		}
	}
	if takeover {
		return true, nil
	}
	if applied != nil {
		rows, err := applied.ListStackAppliedStates(ctx, server.TenantID, stack.ID)
		if err != nil && !errors.Is(err, controlplane.ErrAppliedStateNotProvisioned) {
			return false, err
		}
		if err == nil && len(rows) > 0 {
			for _, row := range rows {
				if row.ServerID == server.ID && row.TenantID == server.TenantID && row.StackID == stack.ID &&
					row.Status == controlplane.AppliedStateStatusVerified && row.ReasonCode != AppliedStateReasonDestroyed &&
					strings.TrimSpace(row.PlanHash) != "" {
					return true, nil
				}
			}
			return false, nil
		}
	}
	if servers == nil {
		return false, nil
	}
	peers, err := servers.ListServerRuntimesByTenant(ctx, server.TenantID, stack.ID)
	if err != nil {
		return false, err
	}
	active := AppliedStateActiveServers(peers, stack.ID)
	if len(active) != 1 || active[0].ID != server.ID || active[0].WorkerID != server.WorkerID {
		return false, nil
	}
	if hash, _ := stack.RuntimeSummary[AppliedPlanHashResultField].(string); strings.TrimSpace(hash) != "" {
		return true, nil
	}
	if appliedPlan == nil {
		return false, nil
	}
	hash, err := appliedPlan()
	return strings.TrimSpace(hash) != "" && err == nil, err
}
