package controlplane

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// MaxInventorySubstrateGuests bounds one owner's guest placement read.
const MaxInventorySubstrateGuests = 4096

// SubstrateGuestPlacement binds a kombify-managed server to the virtual
// machine it runs as on a customer hypervisor node (platform-184qg0.3). It is
// read from the immutable guest custody record, not from a server's mutable
// metadata, so a renamed or re-enrolled guest keeps its host.
type SubstrateGuestPlacement struct {
	ServerID          string
	SubstrateServerID string
	GuestID           int
}

// InventorySubstrateReader lists the guest placements of the visible servers.
// A store without customer substrates does not implement it.
type InventorySubstrateReader interface {
	ListInventorySubstrateGuests(ctx context.Context, scope InventoryReadScope) ([]SubstrateGuestPlacement, error)
}

// ListInventorySubstrateGuests answers the guest placements whose guest server
// and hypervisor server are both visible under the owner scope, with the same
// stack visibility as ListInventoryServers (a server in a deleted stack is not
// visible). A decommissioned guest server no longer runs on its host and is
// left out.
func (s *PostgresStore) ListInventorySubstrateGuests(ctx context.Context, scope InventoryReadScope) ([]SubstrateGuestPlacement, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	if !inventoryScopeAllowsServerCollection(scope) {
		return nil, ErrInvalidInventoryReadScope
	}
	placements := make([]SubstrateGuestPlacement, 0, 8)
	err := s.withTenantInventorySnapshot(ctx, scope.tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT guest.server_id, guest.substrate_server_id, guest.guest_id
			FROM substrate_guest_leases guest
			JOIN servers guest_server ON guest_server.tenant_id = guest.tenant_id AND guest_server.id = guest.server_id
			JOIN servers host_server ON host_server.tenant_id = guest.tenant_id AND host_server.id = guest.substrate_server_id
			WHERE guest.tenant_id = $1
				AND ($2 = '' OR (guest_server.owner_subject_id = $2 AND host_server.owner_subject_id = $2))
				AND guest_server.lifecycle_state <> 'decommissioned'
				AND (NULLIF(btrim(guest_server.stack_id), '') IS NULL OR EXISTS (
					SELECT 1 FROM stacks owned_stack
					WHERE owned_stack.tenant_id = guest_server.tenant_id
						AND owned_stack.id = guest_server.stack_id
						AND owned_stack.owner_subject_id = guest_server.owner_subject_id
						AND ($2 = '' OR owned_stack.owner_subject_id = $2)
						AND owned_stack.deleted_at IS NULL
				))
				AND (NULLIF(btrim(host_server.stack_id), '') IS NULL OR EXISTS (
					SELECT 1 FROM stacks owned_stack
					WHERE owned_stack.tenant_id = host_server.tenant_id
						AND owned_stack.id = host_server.stack_id
						AND owned_stack.owner_subject_id = host_server.owner_subject_id
						AND ($2 = '' OR owned_stack.owner_subject_id = $2)
						AND owned_stack.deleted_at IS NULL
				))
			ORDER BY guest.substrate_server_id, guest.guest_id, guest.server_id
			LIMIT $3`, scope.tenantID, scope.ownerSubjectID, MaxInventorySubstrateGuests)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var placement SubstrateGuestPlacement
			if err := rows.Scan(&placement.ServerID, &placement.SubstrateServerID, &placement.GuestID); err != nil {
				return err
			}
			placement.ServerID = strings.TrimSpace(placement.ServerID)
			placement.SubstrateServerID = strings.TrimSpace(placement.SubstrateServerID)
			placements = append(placements, placement)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return placements, nil
}
