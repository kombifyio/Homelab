package controlplane

import (
	"context"
	"database/sql"
	"errors"
)

// NodeIsBusyTx reports whether a pending or running job of any kind targets
// this server, or its homelab as a whole: the same rule that keeps server
// maintenance away from a running change. It reads in the caller's transaction.
func NodeIsBusyTx(ctx context.Context, tx *sql.Tx, tenantID, agentID, stackID string) (bool, error) {
	err := refuseBusyNodeTx(ctx, tx, tenantID, agentID, stackID)
	var busy *NodeBusyError
	if errors.As(err, &busy) {
		return true, nil
	}
	return false, err
}
