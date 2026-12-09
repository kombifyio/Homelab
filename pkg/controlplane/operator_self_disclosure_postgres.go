package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

const operatorSelfDisclosureColumns = `id, tenant_id, owner_subject_id, source,
		disclosure_json::text, created_at, updated_at`

func (s *PostgresStore) GetOperatorSelfDisclosure(ctx context.Context, tenantID, ownerSubjectID string) (*OperatorSelfDisclosure, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID = strings.TrimSpace(tenantID)
	ownerSubjectID = strings.TrimSpace(ownerSubjectID)
	if tenantID == "" || ownerSubjectID == "" {
		return nil, fmt.Errorf("controlplane: tenant and owner are required")
	}

	var out *OperatorSelfDisclosure
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		row, err := scanOperatorSelfDisclosure(tx.QueryRowContext(ctx, `
			SELECT `+operatorSelfDisclosureColumns+`
			FROM operator_self_disclosures
			WHERE tenant_id = $1 AND owner_subject_id = $2
		`, tenantID, ownerSubjectID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		writeV2, err := operatorSelfDisclosureWriteV2(ctx, tx)
		if err != nil {
			return err
		}
		projectOperatorSelfDisclosure(row, writeV2)
		out = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *PostgresStore) UpsertOperatorSelfDisclosure(ctx context.Context, disclosure OperatorSelfDisclosure, ifUnchanged *OperatorSelfDisclosureValue) (*OperatorSelfDisclosure, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	normalized, err := normalizeOperatorSelfDisclosure(disclosure)
	if err != nil {
		return nil, err
	}
	if ifUnchanged != nil {
		expected := *ifUnchanged
		if err := expected.Disclosure.Normalize(); err != nil {
			return nil, fmt.Errorf("controlplane: expected self-disclosure: %w", err)
		}
		ifUnchanged = &expected
	}
	var out *OperatorSelfDisclosure
	// A check violation aborts PostgreSQL's transaction. Retry once in a new
	// transaction, reacquiring the lock and re-reading the committed mode.
	// A deadlock is retried the same way: the hosted forward batch locks the
	// mode table before migration 219 takes the exclusive advisory lock, so a
	// writer holding only the shared lock can be chosen as the victim.
	for attempt := 0; attempt < 2; attempt++ {
		err = s.withTenant(ctx, normalized.TenantID, func(tx *sql.Tx) error {
			// First statement in the tenant callback, before the schema-mode
			// read or row locks. withTenant already installed app.tenant_id.
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, OperatorSelfDisclosureSchemaLock); err != nil {
				return err
			}
			writeV2, err := operatorSelfDisclosureWriteV2(ctx, tx)
			if err != nil {
				return err
			}
			stored, err := scanOperatorSelfDisclosure(tx.QueryRowContext(ctx, `
                SELECT `+operatorSelfDisclosureColumns+`
                FROM operator_self_disclosures
                WHERE tenant_id = $1 AND owner_subject_id = $2 FOR UPDATE`, normalized.TenantID, normalized.OwnerSubjectID))
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if ifUnchanged != nil && !sameOperatorSelfDisclosure(stored, ifUnchanged) {
				return ErrConflict
			}
			answers, err := selfDisclosureForWrite(normalized.Disclosure, stored, writeV2)
			if err != nil {
				return err
			}
			answersJSON, err := json.Marshal(answers)
			if err != nil {
				return fmt.Errorf("controlplane: encode self-disclosure: %w", err)
			}
			row, err := scanOperatorSelfDisclosure(tx.QueryRowContext(ctx, `
                INSERT INTO operator_self_disclosures (
                    id, tenant_id, owner_subject_id, schema_version, source, disclosure_json
                ) VALUES ($1, $2, $3, 1, $4, $5::jsonb)
                ON CONFLICT (tenant_id, owner_subject_id)
                DO UPDATE SET source = EXCLUDED.source,
                    disclosure_json = CASE
                        WHEN $6 AND NOT (EXCLUDED.disclosure_json ? 'setup_autonomy')
                            AND operator_self_disclosures.disclosure_json ? 'setup_autonomy'
                        THEN EXCLUDED.disclosure_json || jsonb_build_object(
                            'setup_autonomy', operator_self_disclosures.disclosure_json->'setup_autonomy')
                        ELSE EXCLUDED.disclosure_json
                    END
                RETURNING `+operatorSelfDisclosureColumns,
				normalized.ID, normalized.TenantID, normalized.OwnerSubjectID,
				normalized.Source, string(answersJSON), writeV2))
			if err != nil {
				return err
			}
			projectOperatorSelfDisclosure(row, writeV2)
			out = row
			return nil
		})
		var pgErr *pgconn.PgError
		if err == nil || !errors.As(err, &pgErr) || (pgErr.Code != "23514" && pgErr.Code != "40P01") {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func operatorSelfDisclosureWriteV2(ctx context.Context, tx *sql.Tx) (bool, error) {
	var writeV2 bool
	err := tx.QueryRowContext(ctx, `SELECT write_v2 FROM operator_self_disclosure_schema_mode WHERE id`).Scan(&writeV2)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return writeV2, err
}

func scanOperatorSelfDisclosure(row rowScanner) (*OperatorSelfDisclosure, error) {
	var (
		out         OperatorSelfDisclosure
		answersJSON string
	)
	if err := row.Scan(
		&out.ID, &out.TenantID, &out.OwnerSubjectID, &out.Source,
		&answersJSON, &out.CreatedAt, &out.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if strings.TrimSpace(answersJSON) != "" {
		if err := json.Unmarshal([]byte(answersJSON), &out.Disclosure); err != nil {
			return nil, fmt.Errorf("controlplane: decode self-disclosure: %w", err)
		}
	}
	return &out, nil
}

var _ OperatorSelfDisclosureStore = (*PostgresStore)(nil)
