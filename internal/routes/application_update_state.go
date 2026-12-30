package routes

import (
	"context"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// What happens to a newer version without the person acting.
const (
	// updateStateUpdating: the application is being updated now, by Homelab
	// itself or because the person started it.
	updateStateUpdating = "updating"
	// updateStateAutomatic: Homelab installs `latest` by itself.
	updateStateAutomatic = "automatic"
)

// applyUpdateState says whether the person has anything to do about a newer
// version. A version Homelab does not install by itself, because this server
// cannot or because an earlier attempt failed, stays an ordinary offer.
func (h *serviceRuntimeHandlers) applyUpdateState(ctx context.Context, version *serviceVersion, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime) {
	if version == nil || server == nil || h.holds.DB == nil {
		return
	}
	updates, ok := h.serviceUpdates(ctx, service.TenantID)
	if !ok {
		return
	}
	if target := updates.Running[service.ID]; target != "" {
		version.UpdateState, version.UpdatingTo = updateStateUpdating, target
		return
	}
	offer := version.automaticOffer
	if offer == nil || version.UpdateMode != updateModeApplicationUpdate || version.UpdateSetting != controlplane.StackKitsUpdateAutomatic ||
		updates.Holds(server.ID, version.automaticModule, offer.Version) ||
		service.MutationLock.Locked() || len(serviceGroupLockSources(service)) != 0 || adoptedApplication(&service) ||
		service.DesiredState != string(serviceregistry.DesiredRunning) || service.ObservedState != string(serviceregistry.ObservedRunning) ||
		service.HealthState != string(serviceregistry.HealthHealthy) {
		return
	}
	if node, _ := cachedNodeStackKitsUpdate(ctx, service.TenantID, server.WorkerID); !node.AutomaticApplicationUpdates {
		return
	}
	if fix := version.SecurityFix; fix != nil {
		// Homelab does not install this fix by itself, so it stays the offer.
		if order, comparable := appcatalog.CompareVersions(offer.Version, fix.Version); !comparable || order < 0 {
			return
		}
	}
	version.UpdateState = updateStateAutomatic
	version.offerVersion(offer)
}

// A list projects every service of a tenant; they share one short read.
const serviceUpdatesTTL = 5 * time.Second

type serviceUpdatesEntry struct {
	updates appupdateauthority.ServiceUpdates
	ok      bool
	expires time.Time
}

var serviceUpdateReads = struct {
	sync.Mutex
	entries map[string]serviceUpdatesEntry
}{entries: map[string]serviceUpdatesEntry{}}

func (h *serviceRuntimeHandlers) serviceUpdates(ctx context.Context, tenantID string) (appupdateauthority.ServiceUpdates, bool) {
	serviceUpdateReads.Lock()
	entry, found := serviceUpdateReads.entries[tenantID]
	serviceUpdateReads.Unlock()
	if found && time.Now().Before(entry.expires) {
		return entry.updates, entry.ok
	}
	if ctx == nil {
		ctx = context.Background()
	}
	updates, err := h.holds.ServiceUpdates(context.WithoutCancel(ctx), tenantID)
	serviceUpdateReads.Lock()
	defer serviceUpdateReads.Unlock()
	if len(serviceUpdateReads.entries) >= 4096 {
		serviceUpdateReads.entries = map[string]serviceUpdatesEntry{}
	}
	serviceUpdateReads.entries[tenantID] = serviceUpdatesEntry{updates: updates, ok: err == nil, expires: time.Now().Add(serviceUpdatesTTL)}
	return updates, err == nil
}
