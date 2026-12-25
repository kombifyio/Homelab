package controlplane

import (
	"context"
	"database/sql"
	"errors"

	"github.com/kombifyio/homelab/internal/systemdb"
)

const HouseholdSystemRole = "techstack_household_worker"

// This constructor checks a separate login. It never upgrades an application
// connection and does not put a fabricated owner token into a context.
type HouseholdSystemStore struct{ *PostgresStore }

// NewHouseholdSystemStore is for the household worker only: its role check
// admits the household role beside unreachable widening policies
// (systemdb.AssertSystemRoleBesideWidening), after that worker verified its
// exact privileges.
func NewHouseholdSystemStore(ctx context.Context, database *sql.DB) (*HouseholdSystemStore, error) {
	if database == nil {
		return nil, ErrHouseholdProjectionUnavailable
	}
	if err := systemdb.AssertSystemRoleBesideWidening(ctx, database, HouseholdSystemRole); err != nil {
		return nil, err
	}
	return &HouseholdSystemStore{PostgresStore: NewPostgresStore(database)}, nil
}

func (s *HouseholdSystemStore) ResolveProjectionOwnerTenant(ctx context.Context, owner, member string) (string, error) {
	// A retained pair remains authoritative for removal after inventory or
	// membership changes. Never resolve a retry onto a different organization.
	var retained string
	err := s.db.QueryRowContext(ctx, `SELECT tenant_id FROM household_projection_bindings WHERE owner_subject_id=$1 AND cloud_subject IN ($2,$3) LIMIT 1`,
		owner, member, ErasedHouseholdSubject(owner, member)).Scan(&retained)
	if err == nil {
		return retained, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return s.ResolveOwnerTenant(ctx, "", owner)
}

func (s *HouseholdSystemStore) ResolveOwnerTenant(ctx context.Context, hint, owner string) (string, error) {
	if owner == "" {
		return "", ErrNotFound
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT m.tenant_id FROM techstack_memberships m JOIN techstack_tenants t ON t.id=m.tenant_id
  WHERE m.subject_id=$1 AND m.user_id=$1 AND m.status='active' AND t.status='active' ORDER BY m.tenant_id LIMIT 2`, owner)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var matches []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			return "", err
		}
		matches = append(matches, tenant)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(matches) != 1 || (hint != "" && hint != matches[0]) {
		return "", ErrHouseholdProjectionUnavailable
	}
	return matches[0], nil
}

// ListHouseholdProjectionBindings returns every retained projection binding of
// one owner. The legacy cleanup reads it to prove that the removed person has
// no target and that a node username belongs to nobody else.
func (s *HouseholdSystemStore) ListHouseholdProjectionBindings(ctx context.Context, tenant, owner string) ([]HouseholdProjectionBinding, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+householdProjectionColumns+`
  FROM household_projection_bindings WHERE tenant_id=$1 AND owner_subject_id=$2 ORDER BY cloud_subject`, tenant, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var bindings []HouseholdProjectionBinding
	for rows.Next() {
		binding, err := scanHouseholdProjection(rows)
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, *binding)
	}
	return bindings, rows.Err()
}

// RunsPocketID reports whether the stack's service inventory holds the Pocket ID
// that StackKits rolled out, by its service key or name (platform-n3dcz), and
// whether the stack reported any service at all. Access is not required: a
// Basement LAN issuer records none.
func (s *HouseholdSystemStore) RunsPocketID(ctx context.Context, tenant, stack string) (runs, inventoried bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(bool_or(management_state='managed'
   AND (translate(lower(btrim(service_key)),' -','__') IN('pocket_id','pocketid') OR translate(lower(btrim(name)),' -','__') IN('pocket_id','pocketid'))),false),
  count(*)>0 FROM services WHERE tenant_id=$1 AND stack_id=$2`, tenant, stack).Scan(&runs, &inventoried)
	return runs, inventoried, err
}

func verifyHouseholdSystemScope(ctx context.Context, tx *sql.Tx, intent HouseholdProjectionIntent) error {
	var allowed bool
	err := tx.QueryRowContext(ctx, `SELECT current_user=session_user AND session_user=$1
  AND EXISTS(SELECT 1 FROM kombify_ctx.role_class WHERE role_name=session_user AND class='system')
  AND (EXISTS(SELECT 1 FROM household_projection_bindings WHERE tenant_id=$2 AND owner_subject_id=$3 AND cloud_subject IN ($4,$5))
   OR EXISTS(SELECT 1 FROM techstack_memberships WHERE tenant_id=$2 AND user_id=$3 AND subject_id=$3 AND status='active'))`,
		HouseholdSystemRole, intent.TenantID, intent.OwnerSubjectID, intent.CloudSubject, ErasedHouseholdSubject(intent.OwnerSubjectID, intent.CloudSubject)).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrHouseholdProjectionUnavailable
	}
	return nil
}
