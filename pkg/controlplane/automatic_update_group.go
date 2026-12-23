package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// The exclusive reader fence stabilizes group membership, including inserts.
// Writers share the same tenant-scoped fence and may proceed concurrently.
// Readers must acquire it before any installation, server or service row lock.
func (s *PostgresStore) LockUpdateGroupReadTx(ctx context.Context, tx *sql.Tx, tenant string) error {
	if s == nil || tx == nil || tenant == "" {
		return ErrInspectionMismatch
	}
	var acquired bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, updateGroupFenceKey(tenant)).Scan(&acquired); err != nil {
		return err
	}
	if !acquired {
		return ErrInspectionMismatch
	}
	return nil
}

func updateGroupFenceKey(tenant string) string {
	return fmt.Sprintf("homelab:update-group:%d:%s", len(tenant), tenant)
}

func lockUpdateGroupWriterTx(ctx context.Context, tx *sql.Tx, tenant string) error {
	if tx == nil || tenant == "" {
		return ErrInspectionMismatch
	}
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))`, updateGroupFenceKey(tenant))
	return err
}

// checkUpdateGroupTx is valid only after LockUpdateGroupReadTx. The caller
// holds the exclusive membership fence throughout the eligibility decision.
func checkUpdateGroupTx(ctx context.Context, tx *sql.Tx, tenant, stack, server, service, serviceKey string) error {
	if tx == nil || tenant == "" || stack == "" || server == "" || service == "" || serviceKey == "" {
		return ErrInspectionMismatch
	}
	// Reacquisition is safe when the caller already fenced before row locks.
	// If it did not, try-lock fails closed instead of waiting behind a writer.
	var fenced bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, updateGroupFenceKey(tenant)).Scan(&fenced); err != nil {
		return err
	}
	if !fenced {
		return ErrInspectionMismatch
	}
	// An absent component cannot express a veto. Require the complete
	// projection from the server's current inventory, including retained rows.
	var current int64
	if err := tx.QueryRowContext(ctx, `SELECT s.inventory_revision FROM servers s
 WHERE s.tenant_id=$1 AND s.stack_id=$2 AND s.id=$3 AND s.inventory_revision>0
 AND s.metadata_json->>'service_projection_expected' = (
  SELECT count(*)::text FROM services p
  WHERE p.tenant_id=s.tenant_id AND p.stack_id=s.stack_id AND p.server_id=s.id
   AND p.metadata_json->>'inventory_revision'=s.inventory_revision::text)
 FOR SHARE OF s`, tenant, stack, server).Scan(&current); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id,service_key,source,management_state,mutation_lock_state,desired_state,
 capabilities_json,metadata_json FROM services
 WHERE tenant_id=$1 AND stack_id=$2 AND server_id=$3
 AND (service_key=$4 OR (source=$5 AND metadata_json->>'application_key'=$4))
 ORDER BY id FOR SHARE`, tenant, stack, server, serviceKey, serviceregistry.SourceStackKitsInventory)
	if err != nil {
		return err
	}
	defer rows.Close()
	type groupRow struct {
		id, key, source, management, lock, desired string
		caps                                       []string
		meta                                       struct {
			Observed          bool        `json:"inventory_observed"`
			InventoryRevision json.Number `json:"inventory_revision"`
			ApplicationKey    string      `json:"application_key"`
			RuntimeIdentity   struct {
				ContainerName string `json:"container_name"`
			} `json:"runtime_identity"`
		}
	}
	var group []groupRow
	var control *groupRow
	for rows.Next() {
		var r groupRow
		var caps, meta []byte
		if err := rows.Scan(&r.id, &r.key, &r.source, &r.management, &r.lock, &r.desired, &caps, &meta); err != nil {
			return err
		}
		if json.Unmarshal(caps, &r.caps) != nil || json.Unmarshal(meta, &r.meta) != nil {
			return ErrInspectionMismatch
		}
		group = append(group, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for i := range group {
		r := &group[i]
		if r.key == serviceKey {
			if control != nil || r.id != service || r.source != serviceregistry.SourceStackKitsInventory || r.management != "managed" || len(r.caps) == 0 {
				return ErrInspectionMismatch
			}
			control = r
		}
	}
	if control == nil {
		return ErrInspectionMismatch
	}
	revision, err := strconv.ParseInt(string(control.meta.InventoryRevision), 10, 64)
	if err != nil || revision != current {
		return ErrInspectionMismatch
	}
	for _, r := range group {
		if r.id != service {
			if r.source != serviceregistry.SourceStackKitsInventory || r.meta.ApplicationKey != serviceKey || len(r.caps) != 0 || r.meta.RuntimeIdentity.ContainerName == "" {
				return ErrInspectionMismatch
			}
			componentRevision, err := strconv.ParseInt(string(r.meta.InventoryRevision), 10, 64)
			if err != nil || componentRevision != revision {
				return ErrInspectionMismatch
			}
		}
		if !r.meta.Observed || r.lock != "unlocked" || r.desired == "stopped" {
			return ErrInspectionMismatch
		}
	}
	return nil
}
