package routes

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// FirstSetupInstallations finds every Home Assistant on one server from what
// its Guard reported, for the decision whether a first setup needs the
// household's approval. It asks nobody who starts the setup and reads the raw
// inventory, because service rows exist only within a stack. Anything short of
// a finished search of a current inventory is reported as not searched.
func FirstSetupInstallations(servers controlplane.ServerRuntimeStore, services controlplane.ServiceRuntimeStore) func(ctx context.Context, tenantID, ownerID, serverID string) (jobs.FirstSetupState, error) {
	return func(ctx context.Context, tenantID, ownerID, serverID string) (jobs.FirstSetupState, error) {
		reader, ok := servers.(controlplane.ServerInventoryReader)
		if !ok || services == nil {
			return jobs.FirstSetupState{}, errors.New("the server inventory is unavailable")
		}
		server, err := servers.GetServerRuntime(ctx, tenantID, serverID)
		if err != nil {
			return jobs.FirstSetupState{}, err
		}
		if server == nil || server.TenantID != tenantID || server.OwnerSubjectID != ownerID {
			return jobs.FirstSetupState{}, errors.New("the server belongs to another household")
		}
		rows, err := services.ListServiceRuntimes(ctx, tenantID, "", server.ID)
		if err != nil {
			return jobs.FirstSetupState{}, err
		}
		state := jobs.FirstSetupState{ServerName: strings.TrimSpace(server.Name), Runtime: containerruntime.FromServerMetadata(server.Metadata)}
		_ = roundTrip(server.Metadata[measuredAfterCommandsKey], &state.MeasuredAfter)
		found := map[string]jobs.FirstSetupInstallation{}
		add := func(row controlplane.ServiceRuntime) {
			linked := row.Metadata[homeAssistantLinkKey] != nil
			if absentObservation(row) || (!linked && !isHomeAssistantInstallation(row)) {
				return
			}
			source := detectedAppSource(*server, row, time.Now().UTC())
			found[source.Ref] = jobs.FirstSetupInstallation{ServerID: server.ID, ServerName: state.ServerName, App: homeAssistantAppID, Name: strings.TrimSpace(row.Name), Ref: source.Ref, Binding: source.Binding}
		}
		for _, row := range rows {
			add(row)
		}
		if server.InventoryRevision > 0 {
			snapshot, err := reader.GetServerInventory(ctx, tenantID, server.ID, server.InventoryRevision)
			if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
				return jobs.FirstSetupState{}, err
			}
			if err == nil && snapshot != nil {
				state.Reported = firstSetupReported(*server, snapshot, time.Now().UTC())
				state.Searched = state.Reported && controlplane.InventoryDiscoveryComplete(snapshot.Inventory)
				for _, service := range sliceOfMapsFromAny(snapshot.Inventory["services"]) {
					source := stringFromAnyMap(service, "source")
					// The snapshot is read last: it is the exact current container.
					row := controlplane.ServiceRuntime{
						TenantID: tenantID, ServerID: server.ID, ServiceKey: stringFromAnyMap(service, "key"), Name: stringFromAnyMap(service, "name"),
						Source: source, ManagementState: string(serviceregistry.ManagementStateForSource(source)), ObservedAt: &snapshot.ObservedAt,
						Metadata: mergeAnyMaps(service, map[string]any{"inventory_revision": snapshot.Revision}),
					}
					add(row)
					platform := stringFromAnyMap(service, "platform_type")
					// Only a container can stay hidden while Docker does not run. A system
					// service shows either way; one that is new came with the approved
					// packages, such as docker.service.
					if row.ManagementState == string(serviceregistry.ManagementObserved) && !strings.EqualFold(platform, "systemd") {
						state.Contents = append(state.Contents, detectedDigest("contents", server.ID, platform, row.Name)[:16])
					}
				}
			}
		}
		for _, installation := range found {
			state.Installations = append(state.Installations, installation)
		}
		return state, nil
	}
}

// isHomeAssistantInstallation counts a stopped one and one under a Supervisor
// as well: their data is on this server either way.
func isHomeAssistantInstallation(row controlplane.ServiceRuntime) bool {
	if isHomeAssistantSupervisor(row) {
		return true
	}
	if isHomeAssistantHelper(row) {
		return false
	}
	entry := serviceCatalogEntry(row)
	return entry != nil && entry.ID == homeAssistantAppID
}

// firstSetupReported: the server still reports and its last look is recent. A
// heartbeat alone confirms nothing.
func firstSetupReported(server controlplane.ServerRuntime, snapshot *controlplane.ServerInventorySnapshot, now time.Time) bool {
	observedAt := &snapshot.ObservedAt
	if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(stringFromAnyMap(server.Metadata, "inventory_observed_at"))); err == nil {
		observedAt = &at
	}
	reports := server.ConnectionState == terminalStatusConnected || server.ConnectionState == "degraded"
	return reports && freshObservation(server.LastHeartbeatAt, now) && freshObservation(observedAt, now)
}
