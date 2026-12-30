package homeassistant

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/lib/pq"
)

// Journal keeps native dispatch intent separate from its response. A process
// restart can reconcile a claimed request, but can never blindly submit it
// again. Recovery passwords are separately encrypted, never workflow payloads.
// Every statement runs in a transaction scoped to TenantID (app.tenant_id),
// ahead of FORCE RLS on both journal tables (D-2026-10-22-02).
type Journal struct {
	DB        *sql.DB
	Encryptor *auth.SecretEncryptor
	TenantID  string
}

func (j *Journal) valid() error {
	if j == nil || j.DB == nil || j.Encryptor == nil || j.TenantID == "" {
		return errors.New("home Assistant durable encrypted operation custody unavailable")
	}
	return nil
}

// scoped runs fn in a transaction whose app.tenant_id is the journal's tenant.
func (j *Journal) scoped(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTenantTransaction(ctx, j.DB, j.TenantID)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (j *Journal) Claim(ctx context.Context, key string) (bool, map[string]any, error) {
	if err := j.valid(); err != nil {
		return false, nil, err
	}
	if key == "" {
		return false, nil, errors.New("operation key required")
	}
	var n int64
	var raw []byte
	err := j.scoped(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO home_assistant_operations (tenant_id,operation_key) VALUES ($1,$2) ON CONFLICT DO NOTHING`, j.TenantID, key)
		if err != nil {
			return err
		}
		if n, err = result.RowsAffected(); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT receipt FROM home_assistant_operations WHERE tenant_id=$1 AND operation_key=$2`, j.TenantID, key).Scan(&raw)
	})
	if err != nil {
		return false, nil, err
	}
	var receipt map[string]any
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return false, nil, err
	}
	return n == 1, receipt, nil
}
func (j *Journal) Lookup(ctx context.Context, key string) (map[string]any, bool, error) {
	if err := j.valid(); err != nil {
		return nil, false, err
	}
	var raw []byte
	err := j.scoped(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT receipt FROM home_assistant_operations WHERE tenant_id=$1 AND operation_key=$2`, j.TenantID, key).Scan(&raw)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var receipt map[string]any
	return receipt, true, json.Unmarshal(raw, &receipt)
}

// ListCopies filters before limiting so an abandoned claim or a store that
// is no longer available cannot displace an older, downloadable copy. The
// cursor names an immutable index key. It never selects a tenant or a store.
func (j *Journal) ListCopies(ctx context.Context, prefix, after string, targets []string, limit int) ([]map[string]any, error) {
	if err := j.valid(); err != nil {
		return nil, err
	}
	out := []map[string]any{}
	err := j.scoped(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT item.receipt
			FROM home_assistant_operations item
			LEFT JOIN home_assistant_operations anchor
			  ON anchor.tenant_id = item.tenant_id AND anchor.operation_key = $2 || $3
			    AND anchor.receipt->'complete' = 'true'::jsonb
			WHERE item.tenant_id = $1 AND starts_with(item.operation_key, $2)
			  AND item.receipt->'complete' = 'true'::jsonb
			  AND ($4::text[] IS NULL OR item.receipt->>'archive_target' = ANY($4::text[]))
			  AND ($3 = '' OR item.created_at < anchor.created_at
			    OR (item.created_at = anchor.created_at AND item.operation_key > anchor.operation_key))
			ORDER BY item.created_at DESC, item.operation_key
			LIMIT $5`, j.TenantID, prefix, after, pq.Array(targets), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			var receipt map[string]any
			if err = rows.Scan(&raw); err != nil {
				return err
			}
			if err = json.Unmarshal(raw, &receipt); err != nil {
				return err
			}
			out = append(out, receipt)
		}
		return rows.Err()
	})
	return out, err
}

// errReceiptComplete says that a parallel call already completed the operation.
var errReceiptComplete = errors.New("operation already completed")

// Save replaces the receipt of a claimed operation. A completed one is final,
// also against a slower parallel call of the same operation.
func (j *Journal) Save(ctx context.Context, key string, receipt map[string]any) error {
	if err := j.valid(); err != nil {
		return err
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return j.scoped(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE home_assistant_operations SET receipt=$3::jsonb,updated_at=now() WHERE tenant_id=$1 AND operation_key=$2 AND receipt->'complete' IS DISTINCT FROM 'true'::jsonb`, j.TenantID, key, raw)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		var claimed bool
		if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM home_assistant_operations WHERE tenant_id=$1 AND operation_key=$2)`, j.TenantID, key).Scan(&claimed); err != nil {
			return err
		}
		if claimed {
			return errReceiptComplete
		}
		return errors.New("operation claim missing")
	})
}

var errNotAdvanced = errors.New("the record changed or a claim exists")

// Advance replaces a record only while it still reads as seen, and claims every
// added operation with its receipt. All of it happens or nothing does. Without a
// key it only claims.
func (j *Journal) Advance(ctx context.Context, key string, seen, next map[string]any, added map[string]map[string]any) (bool, error) {
	if err := j.valid(); err != nil {
		return false, err
	}
	err := j.scoped(ctx, func(tx *sql.Tx) error {
		one := func(query string, args ...any) error {
			result, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 1 {
				return err
			}
			return errNotAdvanced
		}
		if key != "" {
			before, err := json.Marshal(seen)
			if err != nil {
				return err
			}
			after, err := json.Marshal(next)
			if err != nil {
				return err
			}
			if err = one(`UPDATE home_assistant_operations SET receipt=$4::jsonb,updated_at=now() WHERE tenant_id=$1 AND operation_key=$2 AND receipt=$3::jsonb`, j.TenantID, key, before, after); err != nil {
				return err
			}
		}
		for _, claim := range slices.Sorted(maps.Keys(added)) {
			raw, err := json.Marshal(added[claim])
			if err != nil {
				return err
			}
			if err = one(`INSERT INTO home_assistant_operations (tenant_id,operation_key,receipt) VALUES ($1,$2,$3::jsonb) ON CONFLICT DO NOTHING`, j.TenantID, claim, raw); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, errNotAdvanced) {
		return false, nil
	}
	return err == nil, err
}

func (j *Journal) RecoveryKey(ctx context.Context, key string) (string, error) {
	if err := j.valid(); err != nil {
		return "", err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	encrypted, err := j.Encryptor.Encrypt(base64.RawURLEncoding.EncodeToString(secret))
	if err != nil {
		return "", err
	}
	err = j.scoped(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO home_assistant_recovery_keys (tenant_id,operation_key,password_enc) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, j.TenantID, key, encrypted)
		return err
	})
	if err != nil {
		return "", err
	}
	return j.ReadRecoveryKey(ctx, key)
}

func (j *Journal) ReadRecoveryKey(ctx context.Context, key string) (string, error) {
	if err := j.valid(); err != nil {
		return "", err
	}
	var stored string
	err := j.scoped(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT password_enc FROM home_assistant_recovery_keys WHERE tenant_id=$1 AND operation_key=$2`, j.TenantID, key).Scan(&stored)
	})
	if err != nil {
		return "", err
	}
	return j.Encryptor.Decrypt(stored)
}
