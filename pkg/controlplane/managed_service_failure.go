package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/runtimehealth"
)

// ManagedServiceFailure is a reference to a measured failure, never permission
// to operate on the service. The previous healthy transition spans repeated
// unhealthy, unknown and starting samples until the service recovers.
type ManagedServiceFailure struct {
	StackID           string `json:"stackId"`
	WorkerID          string `json:"workerId"`
	ServiceKey        string `json:"serviceKey"`
	Generation        int64  `json:"generation"`
	InventoryRevision int64  `json:"inventoryRevision"`
	ServiceRevision   int64  `json:"serviceRevision"`
	LastHealthyID     int64  `json:"lastHealthyId"`
	TransitionID      int64  `json:"transitionId"`
}

type GuardFailureProjector interface {
	ProjectGuardFailure(context.Context, *sql.Tx, *ServerRuntime, string, ManagedServiceFailure, time.Time) error
}

func observeManagedFailureTx(ctx context.Context, tx *sql.Tx, observer GuardFailureProjector, server *ServerRuntime, service *ServiceRuntime) error {
	if service.ObservedAt == nil || server.OwnerSubjectID == "" || server.ConnectionState != "connected" {
		return nil
	}
	failure, observedAt, err := LockManagedServiceFailureTx(ctx, tx, server.TenantID, server.OwnerSubjectID, server.ID, service.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("controlplane: read managed failure: %w", err)
	}
	// PostgreSQL stores microsecond timestamps. A later inventory refresh
	// must not reopen an earlier failure or adopt an old owner's incident.
	if observedAt.UnixMicro() != service.ObservedAt.UnixMicro() {
		return nil
	}
	return observer.ProjectGuardFailure(ctx, tx, server, service.ID, failure, observedAt.UTC())
}

// LockManagedServiceFailureTx is called inside the tenant transaction after
// locking the server. It reads stored intent, never the seed from Guard. A
// changed revision, owner stop, switch to observation, migration or maintenance
// invalidates the candidate. A stale historical failure cannot earn new work
// from a freshness-only heartbeat.
func LockManagedServiceFailureTx(ctx context.Context, tx *sql.Tx, tenant, owner, server, service string) (ManagedServiceFailure, time.Time, error) {
	var f ManagedServiceFailure
	var at time.Time
	err := tx.QueryRowContext(ctx, `
        SELECT s.stack_id,v.worker_id,s.service_key,v.generation,v.inventory_revision,s.revision,
               anchor.id, failure.id, failure.observed_at
        FROM services s
        JOIN servers v ON v.tenant_id=s.tenant_id AND v.id=s.server_id AND v.stack_id=s.stack_id
        JOIN stacks k ON k.tenant_id=v.tenant_id AND k.id=v.stack_id AND k.owner_subject_id=v.owner_subject_id
        CROSS JOIN LATERAL (
            SELECT id,observed_at,source,to_state,evidence_json FROM service_state_transitions
            WHERE tenant_id=s.tenant_id AND service_id=s.id AND dimension='health'
            ORDER BY id DESC LIMIT 1
        ) failure
        CROSS JOIN LATERAL (
            SELECT id,dimension,source,observed_at,evidence_json FROM service_state_transitions
            WHERE tenant_id=s.tenant_id AND service_id=s.id AND id<failure.id AND (
                (dimension='health' AND to_state='healthy') OR (dimension='desired' AND to_state='stopped') OR
                (dimension='management' AND to_state='observed'))
            ORDER BY id DESC LIMIT 1
        ) anchor
        WHERE s.tenant_id=$1 AND v.owner_subject_id=$2 AND v.id=$3 AND s.id=$4
          AND k.deleted_at IS NULL AND v.lifecycle_state='active' AND v.desired_state='running'
          AND v.connection_state='connected' AND v.generation>0 AND COALESCE(v.worker_id,'')<>''
          AND v.last_heartbeat_at BETWEEN clock_timestamp()-$5*interval '1 second' AND clock_timestamp()
          AND v.inventory_revision>0 AND s.metadata_json->>'inventory_revision'=v.inventory_revision::text
          AND s.metadata_json->>'inventory_observed'='true' AND s.metadata_json->>'lifecycle'='daemon'
          AND s.source='stackkits-inventory' AND s.management_state='managed'
          AND s.desired_state='running' AND s.observed_state IN ('running','error')
          AND s.health_state='unhealthy' AND s.mutation_lock_state='unlocked'
          AND s.status IN ('running','error') AND COALESCE(s.migration_status,'')=''
          AND NOT EXISTS (SELECT 1 FROM services other
              WHERE other.tenant_id=s.tenant_id AND other.stack_id=s.stack_id AND other.id<>s.id
                AND other.server_id IN (v.id,v.node_id)
                AND (other.service_key=s.service_key OR other.metadata_json->>'application_key'=s.service_key))
          AND failure.source=s.source AND failure.evidence_json->>'source_authority'='guard'
          AND failure.to_state='unhealthy' AND failure.observed_at=s.observed_at
          AND failure.evidence_json->>'service_revision'=s.revision::text
          AND failure.observed_at BETWEEN clock_timestamp()-$5*interval '1 second' AND clock_timestamp()
          AND anchor.dimension='health' AND anchor.observed_at<failure.observed_at AND anchor.source=s.source
          AND anchor.evidence_json->>'source_authority'='guard'
          AND NOT EXISTS (SELECT 1 FROM server_maintenance_jobs m
              WHERE m.tenant_id=s.tenant_id AND m.state IN `+serverMaintenanceActiveStates+`
                AND m.action<>'os_update_plan' AND (m.deadline_at IS NULL OR m.deadline_at>clock_timestamp())
                AND (m.server_id=v.id OR m.agent_id=v.worker_id OR m.stack_id=v.stack_id))
        FOR UPDATE OF s`, tenant, owner, server, service, int64(runtimehealth.FreshHeartbeatWindow/time.Second)).
		Scan(&f.StackID, &f.WorkerID, &f.ServiceKey, &f.Generation, &f.InventoryRevision, &f.ServiceRevision, &f.LastHealthyID, &f.TransitionID, &at)
	return f, at, err
}
