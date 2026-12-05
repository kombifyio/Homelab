package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

const issuedLeaseReaperLock = "ril/issued-lease-reaper"

// RunIssuedLeaseReaper resumes both secret-free due indexes after restart.
// Each deletion remains fenced by exact tenant, identity and database clock.
// lock keeps one replica sweeping at a time during a rolling deploy; a nil
// lock sweeps unlocked.
func RunIssuedLeaseReaper(ctx context.Context, db *sql.DB, lock *backgroundlock.Locker) {
	if db == nil {
		return
	}
	pass := func() {
		_, lockErr := lock.Run(ctx, issuedLeaseReaperLock, func(passCtx context.Context) {
			if err := reapIssuedLeases(passCtx, db); err != nil && passCtx.Err() == nil {
				slog.Error("ril_issued_lease_reaper_failed", "error", err)
			}
			if err := reapQueuedProofs(passCtx, db); err != nil && passCtx.Err() == nil {
				slog.Error("ril_queued_proof_reaper_failed", "error", err)
			}
		})
		if lockErr != nil && ctx.Err() == nil {
			slog.Error("ril_issued_lease_reaper_lock_failed", "error", lockErr)
		}
	}
	pass()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pass()
		}
	}
}
func reapIssuedLeases(ctx context.Context, db *sql.DB) error {
	return reapRILExpiry(ctx, db, `SELECT tenant_id,card_id FROM techstack_list_due_ril_leases()`,
		`UPDATE ril_action_cards SET issued_lease_ciphertext=NULL,issued_lease_expires_at=NULL WHERE tenant_id=$1 AND id IN (SELECT jsonb_array_elements_text($2::jsonb)) AND issued_lease_expires_at<=clock_timestamp()`)
}
func reapQueuedProofs(ctx context.Context, db *sql.DB) error {
	return reapRILExpiry(ctx, db, `SELECT tenant_id,command_id FROM techstack_list_due_ril_queue_proofs()`,
		`UPDATE typed_agent_commands SET ril_proof_ciphertext=NULL,ril_proof_expires_at=NULL WHERE tenant_id=$1 AND command_id IN (SELECT jsonb_array_elements_text($2::jsonb)) AND ril_proof_expires_at<=clock_timestamp()`)
}

// The fixed query pairs are internal source constants; neither is caller input.
func reapRILExpiry(ctx context.Context, db *sql.DB, listSQL, clearSQL string) error {
	rows, err := db.QueryContext(ctx, listSQL)
	if err != nil {
		return fmt.Errorf("list due RIL authority: %w", err)
	}
	var (
		tenantOrder  []string
		malformedErr error
	)
	byTenant := make(map[string][]string)
	for rows.Next() {
		var tenant, id string
		if err = rows.Scan(&tenant, &id); err != nil {
			rows.Close()
			return err
		}
		if tenant == "" || id == "" {
			slog.Error("ril_expiry_invalid_index_identity", "tenant_present", tenant != "", "id_present", id != "")
			if malformedErr == nil {
				malformedErr = fmt.Errorf("invalid RIL expiry index identity")
			}
			continue
		}
		if _, seen := byTenant[tenant]; !seen {
			tenantOrder = append(tenantOrder, tenant)
		}
		byTenant[tenant] = append(byTenant[tenant], id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, tenant := range tenantOrder {
		idsJSON, e := json.Marshal(byTenant[tenant])
		if e != nil {
			return e
		}
		tx, e := tenantcontext.Database(ctx, db).BeginTx(ctx, nil)
		if e != nil {
			return e
		}
		if e = tenantcontext.ApplyTenant(ctx, tx, tenant); e == nil {
			_, e = tx.ExecContext(ctx, clearSQL, tenant, idsJSON)
		}
		if e != nil {
			tx.Rollback()
			return e
		}
		if e = tx.Commit(); e != nil {
			return e
		}
	}
	return malformedErr
}
