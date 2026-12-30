package appupdateauthority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var ErrNotAuthorized = errors.New("automatic update not authorized")

type PolicyClaim struct {
	ID, TenantID, ServerID, WorkloadRef                  string
	ExpectedOldPlatformManifestDigest, TargetIndexDigest string
	TargetPlatformManifestDigest                         string
	// QualificationReceiptSHA256 notes kombify's own check of this move, or is
	// empty. No decision reads it.
	QualificationReceiptSHA256 string
	ExecuteBefore              time.Time
}

type Store interface {
	VerifyAndDispatchClaim(context.Context, Dispatch) (PolicyClaim, error)
	RecordOutcome(context.Context, string, string, string) error
}

type PostgresStore struct {
	DB    *sql.DB
	local installedApplications
	feed  *appreleases.Reader
}

func (store PostgresStore) begin(ctx context.Context, tenant string) (*sql.Tx, error) {
	if store.DB == nil || store.local == nil || store.feed == nil || tenant == "" {
		return nil, ErrNotAuthorized
	}
	// Schedule any due refresh before database locks. Decisions below use
	// only Snapshot and the watermark locked in this transaction.
	_ = store.feed.Status()
	tx, err := tenantcontext.Begin(ctx, store.DB, &sql.TxOptions{Isolation: sql.LevelReadCommitted}, tenant)
	if err != nil {
		return nil, err
	}
	// Give owner changes priority over background work. Never retain the
	// breaker and worker row locks through an unbounded wait.
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// All claim, dispatch and outcome paths lock the breaker row before any
// claim. The row is only a lock anchor now: automatic failures are held by
// their own claim (app_update_release_held), never by a tenant-wide trip, so
// a pre-234 tripped value left in the row cannot block unrelated
// applications in the tenant. Explicit owner stops are the update-behavior and signed
// intent checks in current(), not this row.
func lockBreaker(ctx context.Context, tx *sql.Tx, tenant string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO app_update_tenant_breakers (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, tenant); err != nil {
		return err
	}
	var present bool
	return tx.QueryRowContext(ctx, `SELECT true FROM app_update_tenant_breakers WHERE tenant_id=$1 FOR UPDATE`, tenant).Scan(&present)
}

// An attempt whose data could not be saved never started the new version, so it
// says nothing against that version elsewhere. On this server the same attempt
// would only pause the application again: Homelab does not repeat it by itself,
// and the owner starts it when there is room.
const dataNotSaved = `c.status='refused' AND c.reason='checkpoint_failed'`

// The module comes from the signed feed, never the job or
// request. All callers hold the tenant lock across the check and write.
func releaseHeld(ctx context.Context, tx *sql.Tx, plan Reservation) (bool, error) {
	var held bool
	err := tx.QueryRowContext(ctx, `SELECT app_update_release_held($1,$2,$3,$4,$5,$6) OR EXISTS (
  SELECT 1 FROM app_update_policy_claims c WHERE c.tenant_id=$1 AND c.server_id=$2 AND c.workload_ref=$3
   AND c.target_index_digest=$5 AND ((`+dataNotSaved+`) OR (`+controlplane.UnboundModuleRollback+`)))`,
		plan.TenantID, plan.ServerID, plan.WorkloadRef, plan.module, plan.IndexDigest, plan.Version).Scan(&held)
	return held, err
}

// Reserve selects the actual update and persists its normal service job and
// claim in one transaction. The writer must not enqueue before commit.
func (store PostgresStore) Reserve(ctx context.Context, t Target, write func(*sql.Tx, Reservation) error) (string, error) {
	if write == nil {
		return "", ErrNotAuthorized
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := store.begin(ctx, t.TenantID)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err := lockBreaker(ctx, tx, t.TenantID); err != nil {
		return "", err
	}
	if err := controlplane.LockServiceReservationTx(ctx, tx, t.TenantID, t.StackID); err != nil {
		return "", err
	}
	// Only a never-dispatched claim whose job is already terminal can be
	// retired here. Dispatched and unknown outcomes require reconciliation.
	// It counts as a refused attempt, so retire it before the next decision.
	if _, err = tx.ExecContext(ctx, `UPDATE app_update_policy_claims c
  SET status='refused',reason='job_closed_before_dispatch',updated_at=now()
  FROM jobs j WHERE c.tenant_id=$1 AND c.server_id=$2 AND c.status='claimed'
   AND j.tenant_id=c.tenant_id AND j.id=c.id AND j.stack_id=$3 AND j.payload_json->>'service_id'=$4 AND j.state IN ('failed','cancelled')`,
		t.TenantID, t.ServerID, t.StackID, t.ServiceID); err != nil {
		return "", err
	}
	plan, err := store.current(ctx, tx, t)
	if err != nil {
		return "", err
	}
	hold, err := releaseHeld(ctx, tx, plan)
	if err != nil {
		return "", err
	}
	if hold {
		return "", ErrNotAuthorized
	}
	claim := plan.claim
	result, err := tx.ExecContext(ctx, `INSERT INTO app_update_policy_claims
  (id,tenant_id,server_id,workload_ref,status,expected_old_platform_manifest_digest,target_index_digest,target_platform_manifest_digest,qualification_receipt_sha256,execute_before,application_module,target_version)
  VALUES ($1,$2,$3,$4,'claimed',$5,$6,$7,$8,$9,$10,$11) ON CONFLICT DO NOTHING`,
		claim.ID, claim.TenantID, claim.ServerID, claim.WorkloadRef, claim.ExpectedOldPlatformManifestDigest,
		claim.TargetIndexDigest, claim.TargetPlatformManifestDigest, claim.QualificationReceiptSHA256, claim.ExecuteBefore, plan.module, plan.Version)
	if err != nil {
		return "", fmt.Errorf("claim automatic update: %w", err)
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return "", ErrNotAuthorized
	}
	if err = write(tx, plan); err != nil {
		return "", err
	}
	if err = checkJob(ctx, tx, plan.Dispatch, "pending"); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return claim.ID, nil
}

func checkJob(ctx context.Context, tx *sql.Tx, d Dispatch, state string) error {
	var found bool
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN state='running'
		THEN execution_owner_id=$7 AND execution_lease_expires_at>clock_timestamp()
		ELSE $6::timestamptz > clock_timestamp() END FROM jobs
  WHERE tenant_id=$1 AND id=$2 AND stack_id=$3 AND state=$4 AND type='stackkit_lifecycle'
   AND payload_json->>'service_id'=$5 AND payload_json->>'operation'='application_update'
   AND payload_json->>'node_id'=$8 AND payload_json->>'node_ref'=$9
   AND payload_json->>'automatic_policy_claim_id'=$2 AND payload_json->>'durable_job_id'=$2
   AND payload_json->'automatic_policy_authorized'='true'::jsonb AND payload_json->'owner_approved'='false'::jsonb
   AND payload_json->'accept_untested'='true'::jsonb
  FOR SHARE`, d.TenantID, d.ID, d.StackID, state, d.ServiceID, d.ExecuteBefore, controlplane.ProcessExecutionOwnerID(), d.NodeID, d.NodeRef).Scan(&found)
	if err != nil {
		return notAuthorizedIfNoRows(err)
	}
	if !found {
		return ErrNotAuthorized
	}
	return nil
}

// VerifyAndDispatchClaim recomputes the signed offer, policy, live binding
// and observation under lock. A new sample may extend its validity but never
// the grant's original upper bound. A revoked/stale pending claim is closed
// without executing or settling an outcome. A lost commit is never replayed.
func (store PostgresStore) VerifyAndDispatchClaim(ctx context.Context, d Dispatch) (PolicyClaim, error) {
	var zero PolicyClaim
	if d.ID == "" || d.ExecuteBefore.IsZero() {
		return zero, ErrNotAuthorized
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tx, err := store.begin(ctx, d.TenantID)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback()
	if err := lockBreaker(ctx, tx, d.TenantID); err != nil {
		return zero, err
	}
	var c PolicyClaim
	var module, version sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT id,tenant_id,server_id,workload_ref,expected_old_platform_manifest_digest,
  target_index_digest,target_platform_manifest_digest,qualification_receipt_sha256,execute_before,application_module,target_version
  FROM app_update_policy_claims WHERE id=$1 AND tenant_id=$2 AND server_id=$3 AND workload_ref=$4
   AND status='claimed' FOR UPDATE`, d.ID, d.TenantID, d.ServerID, d.WorkloadRef).Scan(
		&c.ID, &c.TenantID, &c.ServerID, &c.WorkloadRef, &c.ExpectedOldPlatformManifestDigest, &c.TargetIndexDigest,
		&c.TargetPlatformManifestDigest, &c.QualificationReceiptSHA256, &c.ExecuteBefore, &module, &version)
	if err != nil {
		return zero, notAuthorizedIfNoRows(err)
	}
	if !c.ExecuteBefore.Equal(d.ExecuteBefore) || c.ExpectedOldPlatformManifestDigest != d.OldManifest || c.TargetIndexDigest != d.IndexDigest {
		return zero, ErrNotAuthorized
	}
	fresh, err := store.current(ctx, tx, d.Target)
	if err != nil && !errors.Is(err, ErrNotAuthorized) {
		return zero, err
	}
	admitted := err == nil && !fresh.ExecuteBefore.Before(c.ExecuteBefore) &&
		module.Valid && module.String == fresh.module && version.Valid && version.String == fresh.Version
	if admitted {
		held, checkErr := releaseHeld(ctx, tx, fresh)
		if checkErr != nil {
			return zero, checkErr
		}
		admitted = !held
	}
	fresh.ExecuteBefore = d.ExecuteBefore
	admitted = admitted && fresh.Dispatch == d && fresh.claim.TargetPlatformManifestDigest == c.TargetPlatformManifestDigest
	if err = checkJob(ctx, tx, d, "running"); err != nil {
		return zero, err
	}
	var status string
	err = tx.QueryRowContext(ctx, `UPDATE app_update_policy_claims
  SET status=CASE WHEN $2 AND execute_before>clock_timestamp() THEN 'dispatched' ELSE 'refused' END,updated_at=clock_timestamp()
  WHERE id=$1 AND status='claimed' RETURNING status`, c.ID, admitted).Scan(&status)
	if err != nil {
		return zero, notAuthorizedIfNoRows(err)
	}
	if err = tx.Commit(); err != nil {
		return zero, err
	}
	if status != "dispatched" {
		return zero, ErrNotAuthorized
	}
	return c, nil
}

func notAuthorizedIfNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotAuthorized
	}
	return err
}

func (store PostgresStore) RecordOutcome(ctx context.Context, claimID, outcome, reason string) error {
	return store.recordOutcome(ctx, claimID, outcome, reason, nil)
}

func (store PostgresStore) recordOutcome(ctx context.Context, claimID, outcome, reason string, proof *VerifiedReceipt) error {
	switch outcome {
	case "outcome_unknown", "updated", "rolled_back", "rollback_failed", "refused":
	default:
		return ErrNotAuthorized
	}
	if store.DB == nil || claimID == "" || (outcome == "updated" || outcome == "rolled_back") != (proof != nil) {
		return ErrNotAuthorized
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock order is breaker row, then claim row (as in VerifyAndDispatchClaim
	// and Reserve). The tenant is read unlocked first; it never
	// changes for a claim id.
	var tenant, current string
	if err = tx.QueryRowContext(ctx, `SELECT tenant_id FROM app_update_policy_claims WHERE id=$1`, claimID).Scan(&tenant); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO app_update_tenant_breakers (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, tenant); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `SELECT 1 FROM app_update_tenant_breakers WHERE tenant_id=$1 FOR UPDATE`, tenant); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, `SELECT status FROM app_update_policy_claims WHERE id=$1 FOR UPDATE`, claimID).Scan(&current); err != nil {
		return err
	}
	if proof != nil {
		if err := proof.persist(ctx, tx, tenant, current, outcome); err != nil {
			return err
		}
		if current == outcome {
			// A repeated identical receipt must not re-hold a cleared attempt.
			return tx.Commit()
		}
	}
	if current == outcome {
		return tx.Commit()
	}
	if current != "claimed" && current != "dispatched" && current != "outcome_unknown" {
		return ErrNotAuthorized
	}
	if (current == "claimed" && outcome != "refused") || (current == "outcome_unknown" && outcome == "refused") {
		return ErrNotAuthorized
	}
	if _, err = tx.ExecContext(ctx, `UPDATE app_update_policy_claims SET status=$2,reason=$3,updated_at=now() WHERE id=$1`, claimID, outcome, reason); err != nil {
		return err
	}
	// The settled claim is itself the durable hold: app_update_release_held
	// scopes it to this tenant and application (its module, or for a
	// pre-234 claim the same server, workload and failed target digest).
	// No outcome trips a tenant-wide breaker, so one application's rollback
	// never blocks unrelated applications. Unknown outcomes remain fenced
	// by the affected claim until reconciliation.
	return tx.Commit()
}
