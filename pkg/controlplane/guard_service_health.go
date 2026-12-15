package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// GuardServiceHealthProjector is an optional in-transaction observer. The
// previous healthy transition identifies an episode across missing samples.
// A measurement describes the service, it never authorizes a mutation.
type GuardServiceHealthProjector interface {
	ProjectGuardServiceHealth(ctx context.Context, tx *sql.Tx, server *ServerRuntime, service *ServiceRuntime, transition ServiceStateTransition, lastHealthyID int64) error
}

func currentGuardServiceHealth(server *ServerRuntime, service *ServiceRuntime, now time.Time) bool {
	fresh := func(at *time.Time) bool {
		return at != nil && !at.After(now) && now.Sub(*at) <= runtimehealth.FreshHeartbeatWindow
	}
	if server == nil || service == nil || strings.TrimSpace(server.OwnerSubjectID) == "" ||
		server.TenantID == "" || server.ID == "" || server.StackID == "" || server.WorkerID == "" ||
		server.LifecycleState != string(serverregistry.LifecycleActive) || server.DesiredState != string(serverregistry.DesiredRunning) ||
		(server.ConnectionState != string(serverregistry.ConnectionConnected) && server.ConnectionState != string(serverregistry.ConnectionDegraded)) ||
		!fresh(server.LastHeartbeatAt) {
		return false
	}
	revision, ok := inventoryMetadataInt64(service.Metadata, "inventory_revision")
	return ok && revision > 0 && revision == server.InventoryRevision && fresh(service.ObservedAt) &&
		service.TenantID == server.TenantID && service.ServerID == server.ID && service.StackID == server.StackID &&
		service.ID != "" && service.ServiceKey != "" && service.Source == serviceregistry.SourceStackKitsInventory &&
		service.ManagementState == string(serviceregistry.ManagementManaged) &&
		service.DesiredState == string(serviceregistry.DesiredRunning)
}

func projectGuardServiceHealthTx(ctx context.Context, tx *sql.Tx, observer GuardServiceHealthProjector, server *ServerRuntime, result *ServiceEventResult, now time.Time) error {
	service := result.Service
	if !currentGuardServiceHealth(server, service, now) {
		return nil
	}
	for _, change := range result.Transitions {
		if change.Dimension != serviceDimensionHealth || change.ID <= 0 || change.FromState == "" ||
			change.TenantID != server.TenantID || change.ServiceID != service.ID || change.Source != service.Source ||
			change.Evidence["source_authority"] != ServiceEventAuthorityGuard ||
			!change.ObservedAt.Equal(*service.ObservedAt) || change.ToState != service.HealthState {
			continue
		}
		failing := service.HealthState == string(serviceregistry.HealthUnhealthy) &&
			(service.ObservedState == string(serviceregistry.ObservedRunning) || service.ObservedState == string(serviceregistry.ObservedError))
		healthy := service.HealthState == string(serviceregistry.HealthHealthy) && service.ObservedState == string(serviceregistry.ObservedRunning)
		if !failing && !healthy {
			continue
		}

		// The service head is locked. Stop at an intentional stop or lost
		// management, even if the owner subsequently starts the service again.
		// Unknown and starting observations neither split nor close an episode.
		var anchor int64
		err := tx.QueryRowContext(ctx, `
			SELECT id FROM (
				SELECT id, dimension, source, observed_at, evidence_json FROM service_state_transitions
				WHERE tenant_id = $1 AND service_id = $2 AND id < $3 AND (
					(dimension = 'health' AND to_state = 'healthy') OR
					(dimension = 'desired' AND to_state = 'stopped') OR
					(dimension = 'management' AND to_state = 'observed'))
				ORDER BY id DESC LIMIT 1
			) previous
			WHERE dimension = 'health' AND source = $4 AND observed_at < $5
				AND evidence_json->>'source_authority' = $6`,
			service.TenantID, service.ID, change.ID, service.Source, change.ObservedAt, ServiceEventAuthorityGuard).Scan(&anchor)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("controlplane: load previous managed service health: %w", err)
		}
		return observer.ProjectGuardServiceHealth(ctx, tx, server, service, change, anchor)
	}
	return nil
}
