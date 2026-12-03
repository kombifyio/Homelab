package appupdateauthority

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/kombifyio/homelab/pkg/appreleases"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var ErrNotAuthorized = errors.New("automatic update not authorized")

type PolicyClaim struct {
	ID, TenantID, ServerID, WorkloadRef                             string
	ExpectedOldPlatformManifestDigest, TargetIndexDigest            string
	TargetPlatformManifestDigest                                    string
	QualificationReceiptSHA256                                      string
	ExecuteBefore                                                   time.Time
}

type TenantBreakerState struct {
	TenantID string
	Tripped  bool
	Reason   string
}

type AutomaticAuthorizationInput struct {
	Claim                                                     PolicyClaim
	Qualification                                             appreleases.QualificationEntry
	Module, Kit, OSPin, Arch, TargetIndexDigest, GuardVersion string
	UpdateSetting                                             string
	MaintenanceWindowStart, MaintenanceWindowEnd              time.Time
	InventoryObservedAt                                       time.Time
	InventoryValidUntil                                       time.Time
	ObservedPlatformManifestDigest                            string
}

type AutomaticDecision struct {
	Claim PolicyClaim
}

type Store interface {
	ClaimAutomaticUpdate(context.Context, *sql.Tx, AutomaticAuthorizationInput) (AutomaticDecision, error)
	// VerifyAndDispatchClaim rechecks, at dispatch time and in one transaction,
	// that the tenant breaker is open, no outcome_unknown claim fences the
	// workload and the claimed row still matches the exact update (old image
	// digest and candidate target index digest) the caller is about to dispatch
	// and has not expired; it then moves the claim to dispatched. Any mismatch
	// or expiry returns ErrNotAuthorized.
	VerifyAndDispatchClaim(ctx context.Context, claimID, tenantID, serverID, workloadRef, expectedOldDigest, targetIndexDigest string) (PolicyClaim, error)
	RecordOutcome(context.Context, string, string, string) error
	ClearBreaker(context.Context, string) error
}

type PostgresStore struct{ DB *sql.DB }

func (store PostgresStore) ClaimAutomaticUpdate(ctx context.Context, tx *sql.Tx, req AutomaticAuthorizationInput) (AutomaticDecision, error) {
	if tx == nil {
		return AutomaticDecision{}, ErrNotAuthorized
	}
	claim, receipt := req.Claim, req.Qualification
	var now time.Time
	if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return AutomaticDecision{}, err
	}
	if claim.ID == "" || claim.TenantID == "" || claim.ServerID == "" || claim.WorkloadRef == "" ||
		!digestPattern.MatchString(claim.ExpectedOldPlatformManifestDigest) || !digestPattern.MatchString(claim.TargetPlatformManifestDigest) ||
		!digestPattern.MatchString(req.TargetIndexDigest) || (claim.TargetIndexDigest != "" && claim.TargetIndexDigest != req.TargetIndexDigest) ||
		claim.QualificationReceiptSHA256 == "" ||
		req.Module == "" || req.Kit == "" || req.OSPin == "" || req.Arch == "" || req.GuardVersion == "" ||
		receipt.Mode != "advanced_guard" || receipt.Module != req.Module || receipt.Kit != req.Kit || receipt.OSPin != req.OSPin ||
		receipt.PlatformArch != req.Arch || receipt.GuardVersion != req.GuardVersion || receipt.TargetIndexDigest != req.TargetIndexDigest ||
		receipt.OldPlatformManifestDigest != claim.ExpectedOldPlatformManifestDigest || receipt.NewPlatformManifestDigest != claim.TargetPlatformManifestDigest ||
		receipt.ReceiptSHA256 != claim.QualificationReceiptSHA256 || !receipt.ExpiresAt.After(now) ||
		req.UpdateSetting != "automatic" || req.MaintenanceWindowStart.After(now) || !req.MaintenanceWindowEnd.After(now) || req.MaintenanceWindowStart.IsZero() ||
		req.InventoryObservedAt.IsZero() || req.InventoryObservedAt.After(now) || !req.InventoryValidUntil.After(now) ||
		req.ObservedPlatformManifestDigest != claim.ExpectedOldPlatformManifestDigest || !claim.ExecuteBefore.After(now) || claim.ExecuteBefore.After(req.MaintenanceWindowEnd) {
		return AutomaticDecision{}, ErrNotAuthorized
	}
	claim.TargetIndexDigest = req.TargetIndexDigest
	if _, err := tx.ExecContext(ctx, `INSERT INTO app_update_tenant_breakers (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, claim.TenantID); err != nil {
		return AutomaticDecision{}, err
	}
	var tripped, unresolved bool
	if err := tx.QueryRowContext(ctx, `SELECT tripped FROM app_update_tenant_breakers WHERE tenant_id=$1 FOR UPDATE`, claim.TenantID).Scan(&tripped); err != nil {
		return AutomaticDecision{}, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM app_update_policy_claims WHERE tenant_id=$1 AND workload_ref=$2 AND status='outcome_unknown')`, claim.TenantID, claim.WorkloadRef).Scan(&unresolved); err != nil {
		return AutomaticDecision{}, err
	}
	if tripped || unresolved {
		return AutomaticDecision{}, ErrNotAuthorized
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO app_update_policy_claims (id,tenant_id,server_id,workload_ref,status,expected_old_platform_manifest_digest,target_index_digest,target_platform_manifest_digest,qualification_receipt_sha256,execute_before) VALUES ($1,$2,$3,$4,'claimed',$5,$6,$7,$8,$9)`, claim.ID, claim.TenantID, claim.ServerID, claim.WorkloadRef, claim.ExpectedOldPlatformManifestDigest, claim.TargetIndexDigest, claim.TargetPlatformManifestDigest, claim.QualificationReceiptSHA256, claim.ExecuteBefore)
	if err != nil {
		return AutomaticDecision{}, fmt.Errorf("claim automatic update: %w", err)
	}
	return AutomaticDecision{Claim: claim}, nil
}

// VerifyAndDispatchClaim is the dispatch-time recheck of an automatic update
// claim. Lock order is breaker row, then claim row, the same as
// ClaimAutomaticUpdate and RecordOutcome.
func (store PostgresStore) VerifyAndDispatchClaim(ctx context.Context, claimID, tenantID, serverID, workloadRef, expectedOldDigest, targetIndexDigest string) (PolicyClaim, error) {
	if store.DB == nil || claimID == "" || tenantID == "" || serverID == "" || workloadRef == "" ||
		!digestPattern.MatchString(expectedOldDigest) || !digestPattern.MatchString(targetIndexDigest) {
		return PolicyClaim{}, ErrNotAuthorized
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return PolicyClaim{}, err
	}
	defer tx.Rollback()
	var tripped, unresolved bool
	if err = tx.QueryRowContext(ctx, `SELECT tripped FROM app_update_tenant_breakers WHERE tenant_id=$1 FOR UPDATE`, tenantID).Scan(&tripped); err != nil {
		return PolicyClaim{}, notAuthorizedIfNoRows(err)
	}
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM app_update_policy_claims WHERE tenant_id=$1 AND workload_ref=$2 AND status='outcome_unknown')`, tenantID, workloadRef).Scan(&unresolved); err != nil {
		return PolicyClaim{}, err
	}
	if tripped || unresolved {
		return PolicyClaim{}, ErrNotAuthorized
	}
	var claim PolicyClaim
	var status string
	var live bool
	if err = tx.QueryRowContext(ctx, `SELECT id,tenant_id,server_id,workload_ref,status,expected_old_platform_manifest_digest,target_index_digest,target_platform_manifest_digest,qualification_receipt_sha256,execute_before,execute_before > clock_timestamp() FROM app_update_policy_claims WHERE id=$1 FOR UPDATE`, claimID).Scan(
		&claim.ID, &claim.TenantID, &claim.ServerID, &claim.WorkloadRef, &status, &claim.ExpectedOldPlatformManifestDigest, &claim.TargetIndexDigest, &claim.TargetPlatformManifestDigest, &claim.QualificationReceiptSHA256, &claim.ExecuteBefore, &live); err != nil {
		return PolicyClaim{}, notAuthorizedIfNoRows(err)
	}
	if status != "claimed" || !live || claim.TenantID != tenantID || claim.ServerID != serverID || claim.WorkloadRef != workloadRef ||
		claim.ExpectedOldPlatformManifestDigest != expectedOldDigest || claim.TargetIndexDigest != targetIndexDigest {
		return PolicyClaim{}, ErrNotAuthorized
	}
	if _, err = tx.ExecContext(ctx, `UPDATE app_update_policy_claims SET status='dispatched',updated_at=now() WHERE id=$1`, claimID); err != nil {
		return PolicyClaim{}, err
	}
	if err = tx.Commit(); err != nil {
		return PolicyClaim{}, err
	}
	return claim, nil
}

func notAuthorizedIfNoRows(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotAuthorized
	}
	return err
}

// tripsBreaker names the outcomes after which automatic updates of the tenant
// stop until the owner clears the breaker: an unknown outcome, a rollback and
// a failed rollback (GUARD-RELIABILITY-SECURITY-TARGET.md section 4.5).
func tripsBreaker(outcome string) bool {
	return outcome == "outcome_unknown" || outcome == "rolled_back" || outcome == "rollback_failed"
}

func (store PostgresStore) RecordOutcome(ctx context.Context, claimID, outcome, reason string) error {
	switch outcome {
	case "dispatched", "outcome_unknown", "updated", "rolled_back", "rollback_failed", "refused":
	default:
		return ErrNotAuthorized
	}
	if store.DB == nil || claimID == "" {
		return ErrNotAuthorized
	}
	tx, err := store.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock order is breaker row, then claim row (as in VerifyAndDispatchClaim
	// and ClaimAutomaticUpdate). The tenant is read unlocked first; it never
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
	if current != outcome && current != "claimed" && current != "dispatched" && current != "outcome_unknown" {
		return ErrNotAuthorized
	}
	if current == "outcome_unknown" && outcome == "dispatched" {
		return ErrNotAuthorized
	}
	if _, err = tx.ExecContext(ctx, `UPDATE app_update_policy_claims SET status=$2,reason=$3,updated_at=now() WHERE id=$1`, claimID, outcome, reason); err != nil {
		return err
	}
	if tripsBreaker(outcome) {
		if _, err = tx.ExecContext(ctx, `UPDATE app_update_tenant_breakers SET tripped=true,reason=$2,updated_at=now() WHERE tenant_id=$1`, tenant, reason); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (store PostgresStore) ClearBreaker(ctx context.Context, tenantID string) error {
	if store.DB == nil || tenantID == "" {
		return ErrNotAuthorized
	}
	_, err := store.DB.ExecContext(ctx, `UPDATE app_update_tenant_breakers SET tripped=false,reason='',updated_at=now() WHERE tenant_id=$1`, tenantID)
	return err
}
