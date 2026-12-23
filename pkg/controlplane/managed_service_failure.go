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
	StackID  string `json:"stackId"`
	WorkerID string `json:"workerId"`
	// ServiceKey is the only command input. The signal's ServiceID,
	// ComponentKey and ServiceRevision identify the measured daemon.
	ServiceKey        string `json:"serviceKey"`
	ControlID         string `json:"controlId"`
	ControlRevision   int64  `json:"controlRevision"`
	ComponentKey      string `json:"componentKey"`
	Generation        int64  `json:"generation"`
	InventoryRevision int64  `json:"inventoryRevision"`
	ServiceRevision   int64  `json:"serviceRevision"`
	LastHealthyID     int64  `json:"lastHealthyId"`
	TransitionID      int64  `json:"transitionId"`
	// DaemonID identifies the measured container or unit. A replaced daemon is
	// never the one that was measured.
	DaemonID string `json:"daemonId"`
}

// sameEpisode reports whether other measures the same open failure of the same
// daemon. Only the revisions and the newest failing sample may differ.
func (f ManagedServiceFailure) sameEpisode(other ManagedServiceFailure) bool {
	f.InventoryRevision, f.ServiceRevision, f.ControlRevision, f.TransitionID =
		other.InventoryRevision, other.ServiceRevision, other.ControlRevision, other.TransitionID
	return f == other
}

// ErrManagedFailureUnsettled means that the episode is open, but the newest
// Guard sample does not measure it. The next report decides.
var ErrManagedFailureUnsettled = errors.New("controlplane: managed failure is not measured right now")

type GuardFailureProjector interface {
	ProjectGuardFailure(context.Context, *sql.Tx, *ServerRuntime, string, ManagedServiceFailure, time.Time) error
}

// Recovery evidence has a stricter clock budget than general inventory.
// Cover subsecond host drift with a two-second ceiling. A longer lead
// must not keep a repair pending while the observed state can change.
const maxMeasurementLead = 2 * time.Second

func observeManagedFailureTx(ctx context.Context, tx *sql.Tx, observer GuardFailureProjector, server *ServerRuntime, service *ServiceRuntime) error {
	if service.ObservedAt == nil || server.OwnerSubjectID == "" {
		return nil
	}
	// Guard and PostgreSQL have independent clocks. A transition is projected
	// only once, so retain small leads as measurements. The outbox defers
	// delivery until observedAt, and admission below always requires zero lead.
	failure, observedAt, err := lockManagedServiceFailureTx(ctx, tx, server.TenantID, server.OwnerSubjectID, server.ID, service.ID, managedFirstMeasurementSQL, maxMeasurementLead)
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

// RemeasureManagedServiceFailureTx measures the saved failure again. It is
// called inside the tenant transaction after locking the server and reads
// stored intent, never the seed from Guard. Guard keeps reporting while a
// repair is decided, so the revisions may have moved on. An owner stop, a
// switch to observation, a migration, maintenance, a recovery or a replaced
// daemon ends the episode (sql.ErrNoRows).
func RemeasureManagedServiceFailureTx(ctx context.Context, tx *sql.Tx, tenant, owner, server, service string, saved ManagedServiceFailure) (ManagedServiceFailure, error) {
	current, _, err := lockManagedServiceFailureTx(ctx, tx, tenant, owner, server, service, managedLaterMeasurementSQL, 0)
	if err == nil {
		if !current.sameEpisode(saved) {
			return ManagedServiceFailure{}, sql.ErrNoRows
		}
		return current, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return ManagedServiceFailure{}, err
	}
	var open bool
	if err := tx.QueryRowContext(ctx, managedUnsettledSQL, tenant, owner, server, service,
		saved.StackID, saved.WorkerID, saved.Generation, saved.LastHealthyID).Scan(&open); err != nil {
		return ManagedServiceFailure{}, err
	}
	if open {
		return ManagedServiceFailure{}, ErrManagedFailureUnsettled
	}
	return ManagedServiceFailure{}, sql.ErrNoRows
}

func lockManagedServiceFailureTx(ctx context.Context, tx *sql.Tx, tenant, owner, server, service, measurementSQL string, maxLead time.Duration) (ManagedServiceFailure, time.Time, error) {
	var f ManagedServiceFailure
	var at time.Time
	err := tx.QueryRowContext(ctx, `
        SELECT s.stack_id,v.worker_id,ctl.service_key,ctl.id,ctl.revision,s.service_key,
               v.generation,v.inventory_revision,s.revision,
               anchor.id, failure.id, failure.observed_at,
               encode(sha256(convert_to(concat_ws(' ',s.metadata_json->>'platform_id',s.metadata_json->>'runtime_identity'),'UTF8')),'hex')
        FROM services s
        JOIN servers v ON v.tenant_id=s.tenant_id AND v.id=s.server_id AND v.stack_id=s.stack_id
        JOIN stacks k ON k.tenant_id=v.tenant_id AND k.id=v.stack_id AND k.owner_subject_id=v.owner_subject_id
        JOIN services ctl ON ctl.tenant_id=s.tenant_id AND ctl.stack_id=s.stack_id
          AND ctl.server_id=s.server_id AND ctl.service_instance=s.service_instance
          AND ctl.service_key=CASE WHEN s.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
              THEN s.metadata_json->>'application_key' ELSE s.service_key END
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
          AND (v.connection_state='connected' OR (`+managedCriticalFailureSQL+`))
          AND v.generation>0 AND COALESCE(v.worker_id,'')<>''
          AND v.last_heartbeat_at BETWEEN clock_timestamp()-$5*interval '1 second' AND clock_timestamp()
          AND v.inventory_revision>0 AND s.metadata_json->>'inventory_revision'=v.inventory_revision::text
          AND s.metadata_json->>'inventory_observed'='true' AND s.metadata_json->>'lifecycle'='daemon'
          AND s.source='stackkits-inventory' AND s.management_state='managed'
          AND s.desired_state='running' AND s.observed_state IN ('running','error')
          AND s.health_state='unhealthy' AND s.mutation_lock_state='unlocked'
          AND s.status IN ('running','error') AND COALESCE(s.migration_status,'')=''
          AND ctl.capabilities_json ? 'restart'
          AND (ctl.id=s.id OR (`+managedSeparateControlSQL+`))
          AND (`+managedDaemonEvidenceSQL+`)
          AND NOT EXISTS (`+managedCompetingServiceSQL+`)
          AND failure.source=s.source AND failure.evidence_json->>'source_authority'='guard'
          AND failure.to_state='unhealthy' AND (`+measurementSQL+`)
          AND failure.observed_at<=clock_timestamp()+$6*interval '1 second'
          AND anchor.dimension='health' AND anchor.observed_at<failure.observed_at AND anchor.source=s.source
          AND anchor.evidence_json->>'source_authority'='guard'
          AND NOT EXISTS (SELECT 1 FROM server_maintenance_jobs m
              WHERE m.tenant_id=s.tenant_id AND m.state IN `+serverMaintenanceActiveStates+`
                AND m.action<>'os_update_plan' AND (m.deadline_at IS NULL OR m.deadline_at>clock_timestamp())
                AND (m.server_id=v.id OR m.agent_id=v.worker_id OR m.stack_id=v.stack_id))
        FOR UPDATE OF s,ctl`, tenant, owner, server, service, runtimehealth.FreshHeartbeatWindow.Seconds(), maxLead.Seconds()).
		Scan(&f.StackID, &f.WorkerID, &f.ServiceKey, &f.ControlID, &f.ControlRevision, &f.ComponentKey,
			&f.Generation, &f.InventoryRevision, &f.ServiceRevision, &f.LastHealthyID, &f.TransitionID, &at, &f.DaemonID)
	return f, at, err
}

// The first measurement is the report that made the service unhealthy. A stale
// historical failure cannot earn new work from a later refresh.
const managedFirstMeasurementSQL = `
    failure.observed_at=s.observed_at AND failure.evidence_json->>'service_revision'=s.revision::text
    AND failure.observed_at>=clock_timestamp()-$5*interval '1 second'`

// A later measurement needs a fresh report of the current inventory, in which
// the service is still unhealthy. No intent may have changed since it failed,
// even when the owner has started the service again.
const managedLaterMeasurementSQL = `
    failure.observed_at<=s.observed_at
    AND EXISTS (
        SELECT 1 FROM server_inventory_snapshots seen
        WHERE seen.tenant_id=v.tenant_id AND seen.server_id=v.id AND seen.revision=v.inventory_revision
          AND seen.source='guard-inventory' AND seen.observed_at>=clock_timestamp()-$5*interval '1 second')
    AND NOT EXISTS (
        SELECT 1 FROM service_state_transitions changed
        WHERE changed.tenant_id=s.tenant_id AND changed.service_id=s.id AND changed.id>failure.id
          AND changed.dimension IN ('desired','management'))`

// The episode is open while the same worker's service is meant to run and none
// of the transitions that end an episode has happened since it was healthy.
const managedUnsettledSQL = `
    SELECT EXISTS (
        SELECT 1 FROM services s
        JOIN servers v ON v.tenant_id=s.tenant_id AND v.id=s.server_id AND v.stack_id=s.stack_id
        WHERE s.tenant_id=$1 AND v.owner_subject_id=$2 AND v.id=$3 AND s.id=$4
          AND v.stack_id=$5 AND v.worker_id=$6 AND v.generation=$7
          AND s.management_state='managed' AND s.desired_state='running'
          AND s.health_state IN ('unknown','starting') AND s.mutation_lock_state='unlocked'
          AND COALESCE(s.migration_status,'')=''
          AND NOT EXISTS (
              SELECT 1 FROM service_state_transitions ended
              WHERE ended.tenant_id=s.tenant_id AND ended.service_id=s.id AND ended.id>$8 AND (
                  (ended.dimension='health' AND ended.to_state='healthy') OR
                  (ended.dimension='desired' AND ended.to_state='stopped') OR
                  (ended.dimension='management' AND ended.to_state='observed'))))`

// projectServerInventory marks a fresh connection degraded when a critical
// daemon fails. Accept only that inventory and a single critical failure. A
// repeated report of the same inventory moves only the server's clock.
// Never infer reachability from the degraded state alone.
const managedCriticalFailureSQL = `
    v.connection_state='degraded' AND v.health_state='degraded'
    AND v.connection_reason_code IS NULL AND v.health_reason_code IS NULL
    AND v.metadata_json->>'observed_host_state'='degraded'
    AND v.metadata_json->>'authority'='guard' AND v.metadata_json->>'inventory_source'='guard-inventory'
    AND v.metadata_json->>'runtime_agent_id'=v.worker_id AND v.source_observed_at>=s.observed_at
    AND s.metadata_json->>'operational_impact'='critical'
    AND NOT EXISTS (
        SELECT 1 FROM services fault
        WHERE fault.tenant_id=s.tenant_id AND fault.server_id=v.id AND fault.id<>s.id
          AND fault.metadata_json->>'lifecycle'='daemon'
          AND fault.metadata_json->>'operational_impact'='critical' AND fault.health_state='unhealthy')`

// A manifest may publish one endpoint control (auth) for a differently
// named daemon (tinyauth). Keep both rows and require the control to have
// existed at the healthy observation. A later stop or loss of management
// ends that history even if the owner subsequently starts the service.
const managedSeparateControlSQL = `
    s.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
    AND s.capabilities_json='[]'::jsonb AND s.node_id=v.id AND ctl.node_id=v.id
    AND ctl.service_key<>s.service_key AND ctl.service_key NOT IN ('','system')
    AND NULLIF(btrim(s.metadata_json#>>'{runtime_identity,container_name}'),'') IS NOT NULL
    AND ctl.source=s.source AND ctl.management_state='managed'
    AND ctl.desired_state='running' AND ctl.observed_state IN ('running','error')
    AND ctl.status IN ('running','error') AND ctl.mutation_lock_state='unlocked'
    AND COALESCE(ctl.migration_status,'')='' AND ctl.observed_at=s.observed_at
    AND ctl.metadata_json->>'inventory_revision'=v.inventory_revision::text
    AND ctl.metadata_json->'inventory_observed'='true'::jsonb
    AND COALESCE(ctl.metadata_json->>'application_key','')=''
    AND COALESCE(ctl.metadata_json#>>'{runtime_identity,kind}','')=''
    AND EXISTS (
        SELECT 1 FROM service_state_transitions first_seen
        WHERE first_seen.tenant_id=ctl.tenant_id AND first_seen.service_id=ctl.id
          AND first_seen.dimension='management' AND first_seen.to_state='managed'
          AND first_seen.source=ctl.source AND first_seen.evidence_json->>'source_authority'='guard'
          AND first_seen.observed_at<=anchor.observed_at)
    AND NOT EXISTS (
        SELECT 1 FROM service_state_transitions changed
        WHERE changed.tenant_id=ctl.tenant_id AND changed.service_id=ctl.id
          AND changed.observed_at>=anchor.observed_at AND (
              (changed.dimension='desired' AND changed.to_state='stopped') OR
              (changed.dimension='management' AND changed.to_state='observed')))`

// Guard measures two daemon kinds. Missing identity cannot prove a systemd
// unit. Earlier Guards could pick the first Compose replica, so require two
// qualified observations and complete discovery at the current revision.
const managedDaemonEvidenceSQL = `
    (s.metadata_json#>>'{runtime_identity,kind}'='systemd_unit'
        AND s.metadata_json->>'platform_type'='systemd'
        AND NULLIF(btrim(s.metadata_json->>'platform_id'),'') IS NOT NULL
        AND s.metadata_json#>>'{runtime_identity,unit}'=s.metadata_json->>'platform_id'
        AND NOT (anchor.evidence_json ? 'compose_daemon_v1')
        AND NOT (failure.evidence_json ? 'compose_daemon_v1'))
    OR (
        s.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
        AND s.metadata_json->>'platform_type'='docker'
        AND s.metadata_json#>>'{runtime_identity,measurement}'='compose-daemon/v1'
        AND strpos(s.metadata_json#>>'{runtime_identity,file}',',')=0
        AND NULLIF(btrim(s.metadata_json#>>'{runtime_identity,file}'),'') IS NOT NULL
        AND s.metadata_json->>'platform_id' ~ '^[0-9a-f]{64}$'
        AND s.metadata_json->>'platform_id'=s.metadata_json->>'container_id'
        AND NULLIF(btrim(s.metadata_json#>>'{runtime_identity,project}'),'') IS NOT NULL
        AND NULLIF(btrim(s.metadata_json#>>'{runtime_identity,service}'),'') IS NOT NULL
        AND failure.evidence_json->>'compose_daemon_v1' ~ '^[0-9a-f]{64}$'
        AND failure.evidence_json->>'compose_daemon_v1'=anchor.evidence_json->>'compose_daemon_v1'
        AND EXISTS (
            SELECT 1 FROM server_inventory_snapshots snap
            WHERE snap.tenant_id=v.tenant_id AND snap.server_id=v.id AND snap.revision=v.inventory_revision
              AND snap.source='guard-inventory' AND snap.observed_at>=failure.observed_at
              AND snap.inventory_json#>'{deployment,` + guardProjectionEnvelopeKey + `}' @> jsonb_build_object(
                  'schema','` + guardProjectionSchema + `','generation',v.generation,'source_epoch',v.source_epoch,
                  'manifest_observed',true,'discovery_observed',true,'discovery_complete',true,
                  'docker_discovery_complete',true)
        )
    )`

// Lock siblings before evaluating their owner locks. Only an observed row
// explicitly retired at this revision for this same Compose selector can be
// ignored. Missing or partial evidence, including SQL NULL, stays a conflict.
// The retired row's application_key is not compared: discovery names the app
// from its image (vaultwarden), the manifest names the use case (vault).
const managedCompetingServiceSQL = `
    WITH siblings AS MATERIALIZED (
        SELECT other.* FROM services other
        WHERE other.tenant_id=s.tenant_id AND other.stack_id=s.stack_id AND other.id NOT IN (s.id,ctl.id)
          AND (other.server_id IN (v.id,v.node_id) OR
               (other.server_id IS NULL AND other.node_id IN (v.id,v.node_id)))
          AND (other.service_key IN (s.service_key,ctl.service_key)
               OR other.metadata_json->>'application_key' IN (s.service_key,ctl.service_key) OR
               (s.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
                AND other.metadata_json#>>'{runtime_identity,project}'=s.metadata_json#>>'{runtime_identity,project}'
                AND other.metadata_json#>>'{runtime_identity,service}'=s.metadata_json#>>'{runtime_identity,service}'))
        ORDER BY other.id FOR UPDATE
    )
    SELECT 1 FROM siblings old
    WHERE (
        s.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
        AND old.server_id=v.id AND old.node_id=v.id AND old.service_key NOT IN (s.service_key,ctl.service_key)
        AND old.source='observed' AND old.management_state='observed'
        AND old.metadata_json->>'platform_type'='docker'
        AND old.capabilities_json='[]'::jsonb
        AND old.mutation_lock_state='unlocked' AND COALESCE(old.migration_status,'')=''
        AND old.status='stopped' AND old.observed_state='stopped' AND old.health_state='unknown'
        AND old.access_json='` + guardDiscoveredServiceAbsentAccessJSON + `'::jsonb
        AND old.metadata_json->>'inventory_revision'=v.inventory_revision::text
        AND old.metadata_json->'inventory_observed'='true'::jsonb
        AND old.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
        AND old.metadata_json#>>'{runtime_identity,project}'=s.metadata_json#>>'{runtime_identity,project}'
        AND old.metadata_json#>>'{runtime_identity,service}'=s.metadata_json#>>'{runtime_identity,service}'
        AND strpos(old.metadata_json#>>'{runtime_identity,file}',',')=0
        AND (old.metadata_json#>>'{runtime_identity,file}'=s.metadata_json#>>'{runtime_identity,file}'
             OR right(old.metadata_json#>>'{runtime_identity,file}',1+length(s.metadata_json#>>'{runtime_identity,file}'))
                  ='/' || (s.metadata_json#>>'{runtime_identity,file}'))
    ) IS NOT TRUE`
