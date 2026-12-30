package providercontrol

import (
	"context"
	"crypto/rand"
	"database/sql"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// HeldManagedApp is one app of a person that is not proven gone at its provider.
type HeldManagedApp struct{ GenerationID, AppID, Placement string }

// ListHeldManagedApps returns the person's apps in one tenant that keep an
// account erasure open: a generation without the provider's evidence of absence,
// or a slot that is still held.
func ListHeldManagedApps(ctx context.Context, database *sql.DB, identity ManagedAppIdentity) ([]HeldManagedApp, error) {
	if identity.TenantID == "" || identity.SubjectID == "" {
		return nil, managedAppRefuse("identity_refused", "name the tenant and the person")
	}
	tx, err := tenantcontext.Begin(ctx, database, &sql.TxOptions{ReadOnly: true}, identity.TenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `
		SELECT generation_id, app_id, 'fly' FROM fly_machine_generations
		 WHERE tenant_id = $1 AND subject_id = $2 AND NOT released
		UNION
		SELECT c.generation_id, c.app_id, 'ionos-shared-pool' FROM ionos_pool_commands c
		 WHERE c.tenant_id = $1 AND c.subject_id = $2 AND NOT EXISTS (
		       SELECT 1 FROM ionos_pool_generations g
		        WHERE g.tenant_id = c.tenant_id AND g.generation_id = c.generation_id AND g.released)
		UNION
		SELECT generation_id, app_id, placement FROM managed_app_slot_reservations
		 WHERE tenant_id = $1 AND subject_id = $2 AND state <> 'released'
		 ORDER BY 1, 2, 3`, identity.TenantID, identity.SubjectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var held []HeldManagedApp
	for rows.Next() {
		var app HeldManagedApp
		if err := rows.Scan(&app.GenerationID, &app.AppID, &app.Placement); err != nil {
			return nil, err
		}
		held = append(held, app)
	}
	return held, rows.Err()
}

// RemoveForDataSubject decommissions one Fly Machine on reset or erasure. It returns
// nil only after Fly confirmed that the machine is gone and the custody recorded
// it. Any other outcome leaves the app counted as live; the next call takes it up
// again with a new command.
func (c *FlyMachinesControl) RemoveForDataSubject(ctx context.Context, identity ManagedAppIdentity, app HeldManagedApp, accountEnds bool) error {
	if err := erasureAuthority(ctx); err != nil {
		return err
	}
	result, err := c.execute(ctx, identity, FlyMachinesRequest{
		CommandID: subjectCommandID(accountEnds), GenerationID: app.GenerationID, AppID: app.AppID, Action: FlyMachineActionDecommission,
	}, erasureAdmission)
	if err == nil && result.State != "absent" {
		return managedAppRefuse("absence_unconfirmed", "retry until the provider confirms absence")
	}
	return err
}

// RemoveForDataSubject decommissions one pool app on reset or erasure, under the
// same conditions as for a Fly Machine.
func (c *IONOSSharedPoolControl) RemoveForDataSubject(ctx context.Context, identity ManagedAppIdentity, app HeldManagedApp, accountEnds bool) error {
	if err := erasureAuthority(ctx); err != nil {
		return err
	}
	result, err := c.execute(ctx, identity, IONOSPoolRequest{
		CommandID: subjectCommandID(accountEnds), GenerationID: app.GenerationID, AppID: app.AppID, Action: IONOSPoolDecommission,
	}, func(ctx context.Context, id IONOSPoolIdentity, _ IONOSPoolRequest) (ManagedAppBudget, error) {
		return erasureAdmission(ctx, id, FlyMachinesRequest{})
	})
	if err == nil && (result.State != "absent" || !result.IsolationRemoved) {
		return managedAppRefuse("absence_unconfirmed", "retry until the provider confirms absence")
	}
	return err
}

// erasureAuthority admits only service work: a person removes an app through the
// signed command route, and the database refuses the system login everything but
// a decommission (migration 252).
func erasureAuthority(ctx context.Context) error {
	if !tenantcontext.IsSystem(ctx) {
		return managedAppRefuse("authority_refused", "deliver the reset or erasure as service work")
	}
	return nil
}

// erasureAdmission stands in for the person's signed entitlement. A removal needs
// no allowance; ownership is checked on the locked rows.
func erasureAdmission(context.Context, ManagedAppIdentity, FlyMachinesRequest) (ManagedAppBudget, error) {
	return ManagedAppBudget{}, nil
}

func subjectCommandID(accountEnds bool) string {
	if accountEnds {
		return "erasure-" + rand.Text()
	}
	return "reset-" + rand.Text()
}

// requireIdentityLifetime refuses a person's command that could outlive the
// signed database context: the receipt could then not be written. The lifetime
// is read from the database verifier, never from untrusted token claims. The
// system login has no such context, and its authority does not expire.
func requireIdentityLifetime(ctx context.Context, tx *sql.Tx, budget time.Duration) error {
	if tenantcontext.IsSystem(ctx) {
		return nil
	}
	var remaining float64
	if err := tx.QueryRowContext(ctx, `SELECT EXTRACT(EPOCH FROM ((kombify_ctx.verified_context()).expires_at-clock_timestamp()))::double precision`).Scan(&remaining); err != nil {
		return err
	}
	if remaining < (budget + 30*time.Second).Seconds() {
		return managedAppRefuse("identity_refresh_required", "retry through Gateway with a fresh database identity before dispatch")
	}
	return nil
}
