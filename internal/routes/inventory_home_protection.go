package routes

import (
	"context"
	"log/slog"
	"time"

	"github.com/kombifyio/homelab/internal/protection"
	"github.com/kombifyio/homelab/internal/storagerisk"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/storageforecast"
)

// homeVerdicts judges every home of the reader from the facts the backup read
// already holds, and what only the owner of a home may see besides them. It is
// nil, never empty of reasons, when no verdict can be made: for a household
// member or another delegated reader, whose own homes these are not, and when
// the facts cannot be read. A home the reader sees only in part gets none.
//
//nolint:gocyclo // the checks of who may read which home stand together
func (h inventoryHandlers) homeVerdicts(ctx context.Context, app *inventoryApplication, scope inventoryScope, facts []controlplane.InventoryBackupFacts, servers []runtimeBackupServer, views map[string]guardposture.View, readable bool, disks map[string]*storagerisk.Disk) ([]protection.Verdict, []storagerisk.Fact) {
	reader, ok := app.read.(controlplane.HomeProtectionReader)
	if !ok || scope.ownerID == "" || scope.householdOwnerID != "" {
		return nil, nil
	}
	now := app.now().UTC()
	homes, err := reader.ListHomeProtectionFacts(ctx, scope.tenantID, scope.ownerID, now)
	if err != nil {
		slog.Warn("home_protection_read_failed", "error", err.Error())
		return nil, nil
	}
	seen := map[string]int{}
	for i := range facts {
		seen[facts[i].ServerID] = i
	}
	verdicts := []protection.Verdict{}
	var storage []storagerisk.Server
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
			// A home that is still being set up has no storage to judge yet.
			if home.SetUp && !home.Restoring {
				storage = append(storage, storedStorage(in.Servers, disks, now)...)
			}
		}
	}
	return verdicts, storagerisk.Judge(storage)
}

// storedStorage is what the facts on record say about the storage of the
// servers of one home. The drives themselves are not on record: only the
// server lists them (GET /api/v1/servers/{serverId}/drives), so a drive that
// was just attached and data on the wrong storage are named there.
func storedStorage(servers []protection.Server, disks map[string]*storagerisk.Disk, now time.Time) []storagerisk.Server {
	out := make([]storagerisk.Server, 0, len(servers))
	for _, server := range servers {
		risk := storagerisk.Server{ID: server.Facts.ServerID, Name: server.Facts.Name, DriveFinding: server.Facts.DriveCopy,
			LastBackupAt: server.Facts.LastBackupAt, Disk: disks[server.Facts.ServerID], ObservedAt: server.Facts.ReportedAt}
		if server.Backup != nil && server.Backup.RemoteCopy != nil {
			risk.RemoteCopy = server.Backup.RemoteCopy.State
		}
		for _, library := range server.Libraries {
			if library.App != "" {
				risk.Libraries = append(risk.Libraries, storagerisk.Upload{App: library.App, Component: library.Component})
			}
		}
		out = append(out, risk)
	}
	return out
}

// storageDisks reads the measured share of each server's own storage with its
// trend. A server without a recent measurement has no entry and is not judged.
func storageDisks(ctx context.Context, reader controlplane.InventoryMonitoringReader, scope controlplane.InventoryReadScope, now time.Time) map[string]*storagerisk.Disk {
	series, err := reader.ListInventoryMetricHistory(ctx, scope, controlplane.MetricRange{
		Window: storageForecastWindow, Step: storageForecastStep, Resolution: controlplane.MetricCoarseResolution,
	}, now)
	if err != nil {
		slog.WarnContext(ctx, "storage_risk_history_unavailable", "error", err.Error())
		return nil
	}
	disks := make(map[string]*storagerisk.Disk, len(series))
	for _, server := range series {
		// The share stands for the bytes: 100 is the whole storage.
		samples := make([]storageforecast.Sample, 0, len(server.Points))
		for _, point := range server.Points {
			if point.Disk != nil {
				samples = append(samples, storageforecast.Sample{At: point.At, UsedBytes: *point.Disk, CapacityBytes: 100})
			}
		}
		if len(samples) == 0 {
			continue
		}
		latest := samples[len(samples)-1]
		if now.Sub(latest.At) > storageforecast.Freshness {
			continue
		}
		disks[server.ServerID] = &storagerisk.Disk{UsedPercent: latest.UsedBytes, ObservedAt: latest.At.UTC(),
			Forecast: storageforecast.Estimate(samples, now, storageShareStep)}
	}
	return disks
}
