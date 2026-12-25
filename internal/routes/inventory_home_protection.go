package routes

import (
	"context"
	"log/slog"

	"github.com/kombifyio/homelab/internal/protection"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
)

// homeVerdicts judges every home of the reader from the facts the backup read
// already holds, and what only the owner of a home may see besides them. It is
// nil, never empty of reasons, when no verdict can be made: for a household
// member or another delegated reader, whose own homes these are not, and when
// the facts cannot be read. A home the reader sees only in part gets none.
//
//nolint:gocyclo // the checks of who may read which home stand together
func (h inventoryHandlers) homeVerdicts(ctx context.Context, app *inventoryApplication, scope inventoryScope, facts []controlplane.InventoryBackupFacts, servers []runtimeBackupServer, views map[string]guardposture.View, readable bool) []protection.Verdict {
	reader, ok := app.read.(controlplane.HomeProtectionReader)
	if !ok || scope.ownerID == "" || scope.householdOwnerID != "" {
		return nil
	}
	now := app.now().UTC()
	homes, err := reader.ListHomeProtectionFacts(ctx, scope.tenantID, scope.ownerID, now)
	if err != nil {
		slog.Warn("home_protection_read_failed", "error", err.Error())
		return nil
	}
	seen := map[string]int{}
	for i := range facts {
		seen[facts[i].ServerID] = i
	}
	verdicts := []protection.Verdict{}
	for _, home := range homes {
		if !home.SetUp && !home.SettingUp && !home.Restoring && len(home.Servers) == 0 {
			continue // a plan for a home, nothing that could hold data
		}
		in := protection.Input{Home: home, PlansApply: h.homesHavePlans, Now: now}
		whole := true
		for _, server := range home.Servers {
			at, visible := seen[server.ServerID]
			if whole = whole && visible; !whole {
				break
			}
			view, reported := views[server.WorkerID]
			if !reported && h.posture != nil {
				view = h.posture.View(nil)
			}
			in.Servers = append(in.Servers, protection.Server{Facts: server, Backup: &facts[at], View: view, Readable: readable,
				AppliedAt: servers[at].VerifiedApply.VerifiedAt, Photos: servers[at].PhotoProtection,
				Libraries: view.LibraryBackups(scope.ownerID, server.ServerID, servers[at].VerifiedApply.PlanHash, servers[at].VerifiedApply.workloads)})
		}
		if whole {
			verdicts = append(verdicts, protection.Judge(in))
		}
	}
	return verdicts
}
