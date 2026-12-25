package appupdateauthority

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// ValidHoldDigest checks the signed target index digest format.
func ValidHoldDigest(value string) bool { return digestPattern.MatchString(value) }

// HoldScope identifies the service currently being inspected. The subject
// always comes from the authenticated request, never the request body.
type HoldScope struct{ TenantID, ServerID, ServiceID string }

type ApplicationHold struct {
	ClaimID string `json:"claim_id"`
	Digest  string `json:"digest"`
	Version string `json:"version"`
	Status  string `json:"status"`
}

func (s HoldScope) owner(ctx context.Context) string {
	actor := identity.FromContext(ctx)
	if actor == nil || !actor.IsAuthenticated() || s.TenantID == "" || actor.OrgID != s.TenantID || s.ServerID == "" || s.ServiceID == "" {
		return ""
	}
	return actor.UserID
}

// Both views use the original job and the current placement. A service ID
// alone is insufficient after a move, removal or change of ownership.
const ownedAttempt = `
 FROM app_update_policy_claims c
 JOIN jobs j ON j.tenant_id=c.tenant_id AND j.id=c.id AND j.type='stackkit_lifecycle'
 JOIN servers s ON s.tenant_id=c.tenant_id AND s.id=c.server_id AND s.stack_id=j.stack_id
 JOIN stacks k ON k.tenant_id=c.tenant_id AND k.id=j.stack_id
 JOIN services v ON v.tenant_id=c.tenant_id AND v.server_id=s.id AND v.stack_id=k.id
  AND v.id=j.payload_json->>'service_id' AND v.service_key=j.payload_json->>'service_key'
 WHERE c.tenant_id=$1 AND c.server_id=$2 AND v.id=$3 AND k.owner_subject_id=$4 AND s.owner_subject_id=$4
  AND k.deleted_at IS NULL AND s.decommissioned_at IS NULL
  AND c.application_module IS NOT NULL AND c.target_version IS NOT NULL
  AND j.payload_json @> jsonb_build_object(
   'operation','application_update','automatic_policy_authorized',true,'owner_approved',false,
   'automatic_policy_claim_id',c.id,'durable_job_id',c.id,'tenant_id',c.tenant_id,
   'owner_id',k.owner_subject_id,'managed_runtime_server_id',s.id,'stackkit_instance_id',k.stackkit_instance_id,
   'workload_ref',c.workload_ref,'application_digest',c.target_index_digest,'application_version',c.target_version)`

// A claim recorded before migration 234 has no signed module or version, so
// the version-equality payload check above can never bind it. Its job still
// carries the exact digest, workload and claim identity, which is enough to
// show and release that one failed attempt under the same owner placement.
const ownedAttemptLegacy = `
 FROM app_update_policy_claims c
 JOIN jobs j ON j.tenant_id=c.tenant_id AND j.id=c.id AND j.type='stackkit_lifecycle'
 JOIN servers s ON s.tenant_id=c.tenant_id AND s.id=c.server_id AND s.stack_id=j.stack_id
 JOIN stacks k ON k.tenant_id=c.tenant_id AND k.id=j.stack_id
 JOIN services v ON v.tenant_id=c.tenant_id AND v.server_id=s.id AND v.stack_id=k.id
  AND v.id=j.payload_json->>'service_id' AND v.service_key=j.payload_json->>'service_key'
 WHERE c.tenant_id=$1 AND c.server_id=$2 AND v.id=$3 AND k.owner_subject_id=$4 AND s.owner_subject_id=$4
  AND k.deleted_at IS NULL AND s.decommissioned_at IS NULL
  AND c.application_module IS NULL AND c.target_version IS NULL
  AND j.payload_json @> jsonb_build_object(
   'operation','application_update','automatic_policy_authorized',true,'owner_approved',false,
   'automatic_policy_claim_id',c.id,'durable_job_id',c.id,'tenant_id',c.tenant_id,
   'owner_id',k.owner_subject_id,'managed_runtime_server_id',s.id,'stackkit_instance_id',k.stackkit_instance_id,
   'workload_ref',c.workload_ref,'application_digest',c.target_index_digest)`

// ApplicationHolds returns the latest outstanding attempts. Uncertain results
// are shown first and are never eligible for an owner release. An attempt that
// did not start (not_started) needs none: the owner starts the update, and a
// later one that succeeded ends the entry.
func (store PostgresStore) ApplicationHolds(ctx context.Context, scope HoldScope) ([]ApplicationHold, error) {
	owner := scope.owner(ctx)
	if store.DB == nil || owner == "" {
		return nil, ErrNotAuthorized
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	tx, err := tenantcontext.Begin(ctx, store.DB, &sql.TxOptions{ReadOnly: true}, scope.TenantID)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id,target_index_digest,target_version,status FROM (
  SELECT c.id AS id,c.target_index_digest AS target_index_digest,c.target_version AS target_version,c.status AS status,c.created_at AS created_at`+ownedAttempt+`
  AND c.hold_cleared_at IS NULL AND c.status IN ('outcome_unknown','rolled_back','rollback_failed')
  UNION ALL
  SELECT c.id,c.target_index_digest,c.target_version,'not_started',c.created_at`+ownedAttempt+`
  AND `+dataNotSaved+` AND NOT EXISTS (
   SELECT 1 FROM jobs later WHERE later.tenant_id=c.tenant_id AND later.stack_id=j.stack_id AND later.type='stackkit_lifecycle'
    AND later.created_at>c.created_at AND later.payload_json->>'service_id'=v.id
    AND later.result_json#>>'{application_update_outcome,result}'='updated')
  UNION ALL
  SELECT c.id,c.target_index_digest,COALESCE(j.payload_json->>'application_version',''),c.status,c.created_at`+ownedAttemptLegacy+`
  AND c.hold_cleared_at IS NULL AND c.status IN ('outcome_unknown','rolled_back','rollback_failed')
 ) AS holds ORDER BY (status='outcome_unknown') DESC,created_at DESC,id DESC LIMIT 20`, scope.TenantID, scope.ServerID, scope.ServiceID, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	holds := make([]ApplicationHold, 0)
	for rows.Next() {
		var hold ApplicationHold
		if err := rows.Scan(&hold.ClaimID, &hold.Digest, &hold.Version, &hold.Status); err != nil {
			return nil, err
		}
		holds = append(holds, hold)
	}
	return holds, rows.Err()
}

// ReleaseApplicationHold records an explicit release of this single terminal
// attempt. A retry of that decision cannot clear a later incident, change the
// original attribution, reset another breaker or start a job.
func (store PostgresStore) ReleaseApplicationHold(ctx context.Context, scope HoldScope, claimID, targetDigest string) error {
	owner := scope.owner(ctx)
	if store.DB == nil || owner == "" || claimID == "" || !ValidHoldDigest(targetDigest) {
		return ErrNotAuthorized
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tenant := scope.TenantID
	tx, err := tenantcontext.Begin(ctx, store.DB, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, tenant)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var present bool
	if err = tx.QueryRowContext(ctx, `SELECT true FROM app_update_tenant_breakers WHERE tenant_id=$1 FOR UPDATE`, tenant).Scan(&present); err != nil {
		return notAuthorizedIfNoRows(err)
	}
	err = tx.QueryRowContext(ctx, `SELECT true`+ownedAttempt+`
  AND c.id=$5 AND c.target_index_digest=$6 AND c.status IN ('rolled_back','rollback_failed')
  FOR UPDATE OF c FOR SHARE OF j,s,k,v`, tenant, scope.ServerID, scope.ServiceID, owner, claimID, targetDigest).Scan(&present)
	if errors.Is(err, sql.ErrNoRows) {
		// A pre-234 claim has no module or version to bind, but the same
		// exact job, placement, claim and digest still identify it.
		err = tx.QueryRowContext(ctx, `SELECT true`+ownedAttemptLegacy+`
  AND c.id=$5 AND c.target_index_digest=$6 AND c.status IN ('rolled_back','rollback_failed')
  FOR UPDATE OF c FOR SHARE OF j,s,k,v`, tenant, scope.ServerID, scope.ServiceID, owner, claimID, targetDigest).Scan(&present)
	}
	if err != nil {
		return notAuthorizedIfNoRows(err)
	}
	if _, err = tx.ExecContext(ctx, `UPDATE app_update_policy_claims SET hold_cleared_at=clock_timestamp(),hold_cleared_by=$3
 WHERE tenant_id=$1 AND id=$2 AND hold_cleared_at IS NULL`, tenant, claimID, owner); err != nil {
		return err
	}
	return tx.Commit()
}
