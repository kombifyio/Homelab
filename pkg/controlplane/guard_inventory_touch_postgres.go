package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type guardTouchHead struct {
	generation        int64
	sourceAuthority   string
	sourceID          string
	sourceEpoch       string
	sourceSequence    int64
	inventoryRevision int64
	lifecycleState    string
	storedDigest      string
}

func (s *PostgresStore) TouchGuardInventoryFreshness(
	ctx context.Context,
	command GuardInventoryFreshnessTouch,
) (*GuardInventoryFreshnessResult, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	prepared, err := normalizeGuardInventoryFreshnessTouch(command)
	if err != nil {
		return nil, err
	}

	var result GuardInventoryFreshnessResult
	err = s.withTenant(ctx, prepared.TenantID, func(tx *sql.Tx) error {
		head, headErr := lockGuardTouchHeadTx(ctx, tx, prepared.TenantID, prepared.ServerID)
		if headErr != nil {
			return headErr
		}
		proceed, decisionErr := evaluateGuardTouchHeadTx(ctx, tx, head, prepared, &result)
		if decisionErr != nil || !proceed {
			return decisionErr
		}
		return applyGuardInventoryTouchTx(ctx, tx, head, prepared, &result)
	})
	if err != nil {
		return nil, err
	}
	return &result, nil
}

func lockGuardTouchHeadTx(ctx context.Context, tx *sql.Tx, tenantID, serverID string) (guardTouchHead, error) {
	var head guardTouchHead
	err := tx.QueryRowContext(ctx, `
		SELECT generation, COALESCE(source_authority, ''), COALESCE(source_id, ''),
			COALESCE(source_epoch, ''), source_sequence, inventory_revision,
			lifecycle_state,
			CASE WHEN jsonb_typeof(metadata_json->'host') = 'object'
				AND metadata_json->'host' <> '{}'::jsonb
				THEN COALESCE(metadata_json->>$3, '') ELSE '' END
		FROM servers
		WHERE tenant_id = $1 AND id = $2
		FOR UPDATE
	`, tenantID, serverID, guardInventoryMaterialDigestKey).Scan(
		&head.generation, &head.sourceAuthority, &head.sourceID, &head.sourceEpoch,
		&head.sourceSequence, &head.inventoryRevision, &head.lifecycleState, &head.storedDigest,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return head, fmt.Errorf("%w: Guard inventory touch requires a canonical server", ErrConflict)
	}
	return head, err
}

func evaluateGuardTouchHeadTx(
	ctx context.Context,
	tx *sql.Tx,
	head guardTouchHead,
	prepared GuardInventoryFreshnessTouch,
	result *GuardInventoryFreshnessResult,
) (bool, error) {
	if guardTouchLifecycleStopped(head.lifecycleState) {
		return false, nil
	}
	if head.sourceAuthority != ServerEventAuthorityGuard || strings.TrimSpace(head.sourceID) != prepared.SourceID {
		result.FullRefreshRequired = true
		return false, nil
	}
	if strings.TrimSpace(head.sourceEpoch) != prepared.SourceEpoch {
		seen, seenErr := serverGuardEpochSeenTx(ctx, tx, &ServerRuntime{
			SourceEpoch: head.sourceEpoch,
		}, ServerEvent{
			TenantID:    prepared.TenantID,
			ServerID:    prepared.ServerID,
			Generation:  head.generation,
			Authority:   ServerEventAuthorityGuard,
			SourceID:    prepared.SourceID,
			SourceEpoch: prepared.SourceEpoch,
		})
		if seenErr != nil {
			return false, seenErr
		}
		if seen {
			return false, fmt.Errorf("%w: Guard source epoch was already superseded", ErrConflict)
		}
		result.FullRefreshRequired = true
		return false, nil
	}
	if prepared.SourceSequence <= head.sourceSequence {
		result.ServerGeneration = head.generation
		result.InventoryRevision = head.inventoryRevision
		result.ObservedAt = prepared.ObservedAt
		return false, nil
	}
	if head.inventoryRevision <= 0 || strings.ToLower(strings.TrimSpace(head.storedDigest)) != prepared.MaterialDigest {
		result.FullRefreshRequired = true
		return false, nil
	}
	return true, nil
}

func applyGuardInventoryTouchTx(
	ctx context.Context,
	tx *sql.Tx,
	head guardTouchHead,
	prepared GuardInventoryFreshnessTouch,
	result *GuardInventoryFreshnessResult,
) error {
	// Refresh the current inventory snapshot's observed_at first so
	// serviceInventorySeenAtSQL carries the new freshness for every
	// unchanged service row without rewriting the services table.
	snapRes, snapErr := tx.ExecContext(ctx, `
		UPDATE server_inventory_snapshots
		SET observed_at = $4
		WHERE tenant_id = $1 AND server_id = $2 AND revision = $3
	`, prepared.TenantID, prepared.ServerID, head.inventoryRevision, prepared.ObservedAt)
	if snapErr != nil {
		return snapErr
	}
	snapRows, snapRowsErr := snapRes.RowsAffected()
	if snapRowsErr != nil {
		return snapRowsErr
	}
	if snapRows == 0 {
		result.FullRefreshRequired = true
		return nil
	}
	if epochErr := recordServerGuardEpochTx(ctx, tx, ServerEvent{
		TenantID:       prepared.TenantID,
		ServerID:       prepared.ServerID,
		Generation:     head.generation,
		Authority:      ServerEventAuthorityGuard,
		SourceID:       prepared.SourceID,
		SourceEpoch:    prepared.SourceEpoch,
		SourceSequence: prepared.SourceSequence,
		ObservedAt:     prepared.ObservedAt,
	}); epochErr != nil {
		return epochErr
	}
	observedStr := prepared.ObservedAt.Format(time.RFC3339Nano)
	if _, srvErr := tx.ExecContext(ctx, `
		UPDATE servers
		SET source_sequence = $3,
			source_observed_at = $4,
			last_heartbeat_at = GREATEST(COALESCE(last_heartbeat_at, $5), $5),
			metadata_json = jsonb_set(
				COALESCE(metadata_json, '{}'::jsonb),
				'{inventory_observed_at}',
				to_jsonb($6::text),
				true
			),
			updated_at = now()
		WHERE tenant_id = $1 AND id = $2
	`, prepared.TenantID, prepared.ServerID, prepared.SourceSequence, prepared.ObservedAt, prepared.ReceiptAt, observedStr); srvErr != nil {
		return srvErr
	}
	if _, workerErr := tx.ExecContext(ctx, `
		UPDATE workers
		SET last_seen_at = GREATEST(COALESCE(last_seen_at, $3), $3), updated_at = now()
		WHERE tenant_id = $1 AND id = $2
	`, prepared.TenantID, prepared.SourceID, prepared.ObservedAt); workerErr != nil {
		return workerErr
	}
	if _, rilErr := tx.ExecContext(ctx, `
		UPDATE ril_servers
		SET last_seen_at = GREATEST(COALESCE(last_seen_at, $3), $3), updated_at = now()
		WHERE tenant_id = $1 AND id = $2
	`, prepared.TenantID, prepared.ServerID, prepared.ObservedAt); rilErr != nil {
		return rilErr
	}
	result.ServerGeneration = head.generation
	result.InventoryRevision = head.inventoryRevision
	result.ObservedAt = prepared.ObservedAt
	result.Applied = true
	return nil
}
