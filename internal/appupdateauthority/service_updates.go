package appupdateauthority

import (
	"context"
	"database/sql"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// ServiceUpdates is what the application updates of one tenant look like now.
type ServiceUpdates struct {
	// Running maps a service to the version it is being updated to, whoever
	// started the update.
	Running map[string]string
	held    map[heldVersion]bool
}

// heldVersion names versions Homelab does not start by itself. A version that
// was taken back is held on every server (no server), one that was refused only
// where it was. An update without a known outcome holds every version (no
// version) of the application on its server.
type heldVersion struct{ server, module, version string }

// Holds says that Homelab does not start this version by itself.
func (updates ServiceUpdates) Holds(server, module, version string) bool {
	return updates.held[heldVersion{"", module, version}] || updates.held[heldVersion{server, module, version}] ||
		updates.held[heldVersion{server, module, ""}]
}

// ServiceUpdates reads one tenant. It decides nothing: Reserve checks every
// hold again under its locks.
func (store PostgresStore) ServiceUpdates(ctx context.Context, tenant string) (ServiceUpdates, error) {
	out := ServiceUpdates{Running: map[string]string{}, held: map[heldVersion]bool{}}
	if store.DB == nil || tenant == "" {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	tx, err := tenantcontext.Begin(ctx, store.DB, &sql.TxOptions{ReadOnly: true}, tenant)
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
  SELECT true,'',j.payload_json->>'service_id',j.payload_json->>'application_version' FROM jobs j
  WHERE j.tenant_id=$1 AND j.type='stackkit_lifecycle' AND j.state IN ('pending','running')
   AND j.payload_json->>'operation'='application_update' AND COALESCE(j.payload_json->>'application_component_ref','')=''
   AND COALESCE(j.payload_json->>'service_id','')<>'' AND COALESCE(j.payload_json->>'application_version','')<>''
  UNION ALL
  SELECT false,CASE WHEN c.status IN ('rolled_back','rollback_failed') THEN '' ELSE c.server_id END,c.application_module,
   CASE WHEN c.status='outcome_unknown' THEN '' ELSE c.target_version END FROM app_update_policy_claims c
  WHERE c.tenant_id=$1 AND c.application_module IS NOT NULL AND c.target_version IS NOT NULL AND c.hold_cleared_at IS NULL
   AND (c.status IN ('rolled_back','rollback_failed','outcome_unknown') OR (`+dataNotSaved+`) OR c.status='refused' AND c.updated_at>now()-interval '7 days')
  GROUP BY 2,3,4
  HAVING bool_or(c.status<>'refused' OR c.reason='checkpoint_failed') OR count(*)>1`, tenant)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var running bool
		var server, key, version string
		if err := rows.Scan(&running, &server, &key, &version); err != nil {
			return out, err
		}
		if running {
			out.Running[key] = version
		} else {
			out.held[heldVersion{server, key, version}] = true
		}
	}
	return out, rows.Err()
}
