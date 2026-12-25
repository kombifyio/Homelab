package datasubject

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/kombifyio/homelab/pkg/db"
)

const (
	pgRestrictViolation     = "23001"
	pgFKViolation           = "23503"
	pgUndefinedFunction     = "42883"
	pgInsufficientPrivilege = "42501"
	pgRaiseException        = "P0001"
	pgNotInPrerequisite     = "55000"
)

// Tables are discovered from the catalog by owner_subject_id (plus the lease
// table's subject_id), so a new owner-scoped table is covered without touching
// this code. Columns that name an acting operator (actor_subject_id,
// requested_by_subject_id, ...) are audit trail, not owner data, and stay out
// of that scan. Account tables have no owner column; migration 242 counts and
// deletes them. household_projection_bindings is owner-scoped but invisible to
// this login, so its count comes from that routine too.
//
// deletable is whether the store's login holds DELETE on the table. A DELETE
// without the privilege fails with insufficient_privilege even when no row
// matches, which used to fail every erase that reached the delete pass.
type ownerTable struct {
	name      string
	deletable bool
}

// owned is the condition for the subject's rows, with $1 as the subject. A
// lease may name its owner in either of two columns. Row level security limits
// every table to the tenant except the recovery candidates, which have none.
func (t ownerTable) owned() string {
	switch t.name {
	case "techstack_vm_leases":
		return "(owner_subject_id = $1 OR subject_id = $1)"
	case "provider_stale_capacity_recovery_candidates":
		return "owner_subject_id = $1 AND tenant_id = current_setting('app.tenant_id')"
	default:
		return "owner_subject_id = $1"
	}
}

// directoryTables are cross-tenant lookups without row level security, so a
// login that can read them would reach the subject's entries in every tenant.
// They are not the subject's data: the triggers and routines that maintain them
// remove an entry with the row it points at.
var directoryTables = []string{
	"techstack_subject_directory",
	"provider_managed_lease_renewal_directory",
	"provider_never_enrolled_runtime_leases",
}

// evidenceTables hold provider execution evidence (cost-bearing capacity
// ledgers and identity mutation receipts). Erasure keeps them and reports them
// as retained. Capacity evidence of an erased lease cannot stay in its table,
// because it references the lease and the stack: providerErase retains an
// unchanged copy and reports it under the same table name.
var evidenceTables = map[string]bool{
	"managed_runtime_capacity_reservations":       true,
	"managed_runtime_server_slots":                true,
	"provider_stale_capacity_recovery_candidates": true,
	"homelab_identity_mutation_receipts":          true,
}

// workloadCustodyTables hold the custody of app workloads at a provider
// (migrations 202 and 204). They name no owner, so they appear only as what
// keeps a tenant.
var workloadCustodyTables = map[string]bool{
	"ionos_pool_generations":        true,
	"ionos_pool_commands":           true,
	"managed_app_slot_reservations": true,
	"fly_machine_generations":       true,
	"fly_machine_commands":          true,
}

// providerTables are never deleted by the store's own statements, whatever the
// login may do. Only providerErase removes them, after it proved for each
// lease and server that no provider resource is left.
var providerTables = map[string]bool{
	"servers":                              true,
	"techstack_vm_leases":                  true,
	"managed_runtime_support_replacements": true,
}

// accountBindingTables bind the person to Homelab and carry the account-side
// audit trail. A reset keeps them (the person starts again from fresh
// onboarding on the same account) and reports them as kept; an erase deletes
// them through homelab_datasubject_account_erase. auth_sessions is deleted
// with the account because its session hash would otherwise survive the user
// row. None of these tables carry owner_subject_id, so the catalog scan never
// finds them.
var accountBindingTables = map[string]bool{
	"techstack_tenants":      true,
	"techstack_users":        true,
	"techstack_memberships":  true,
	"identity_subject_links": true,
	"local_auth_identities":  true,
	"auth_config":            true,
	"auth_sessions":          true,
	"audit_events":           true,
	"activity_log":           true,
	"feature_audit":          true,
}

// householdBindingTable is visible only to a verified owner or the household
// worker, so the store never counts or deletes its rows itself. An erase leaves
// them to the account routine, which deletes them after the subject's stacks
// (migration 258; before it the routine answers with a block). A reset keeps
// them.
const householdBindingTable = "household_projection_bindings"

// SQLStore is the Postgres Store over the kombify_runtime database. Every
// statement runs in a transaction scoped to the principal's tenant, so row
// level security applies.
type SQLStore struct{ DB *sql.DB }

// sqlProcessorRoute inspects the selected driver's configuration, never an edition label.
func sqlProcessorRoute(ctx context.Context, database *sql.DB) (processorRoute, error) {
	if database == nil {
		return "", BlockedError{Reason: "processor_route_unqualified"}
	}
	conn, err := database.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	var route processorRoute
	err = conn.Raw(func(raw any) error {
		c, ok := raw.(*stdlib.Conn)
		if !ok {
			return BlockedError{Reason: "processor_route_unqualified"}
		}
		cfg := c.Conn().Config()
		route, err = postgresProcessorRoute(cfg.Host)
		if err != nil {
			return BlockedError{Reason: "processor_route_unqualified"}
		}
		for _, fallback := range cfg.Fallbacks {
			r, ferr := postgresProcessorRoute(fallback.Host)
			if ferr != nil || r != route {
				return BlockedError{Reason: "processor_route_unqualified"}
			}
		}
		return nil
	})
	return route, err
}

func (s *SQLStore) processorBinding(ctx context.Context) error {
	_, err := sqlProcessorRoute(ctx, s.DB)
	return err
}
func (d *SQLDirectory) processorBinding(ctx context.Context) error {
	_, err := sqlProcessorRoute(ctx, d.DB)
	return err
}

func ident(parts ...string) string { return pgx.Identifier(parts).Sanitize() }

func (s *SQLStore) tx(ctx context.Context, p Principal) (*sql.Tx, error) {
	if s == nil || s.DB == nil {
		return nil, errors.New("datasubject: database handle is nil")
	}
	return db.BeginTenantTransaction(ctx, s.DB, p.TenantID)
}

// subjectTables returns the tables holding the subject, each once.
func subjectTables(ctx context.Context, tx *sql.Tx) ([]ownerTable, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT c.table_name,
		       has_table_privilege(format('%I.%I', c.table_schema, c.table_name), 'DELETE')
		FROM information_schema.columns c
		JOIN information_schema.tables t
		  ON t.table_schema = c.table_schema AND t.table_name = c.table_name AND t.table_type = 'BASE TABLE'
		WHERE c.table_schema = 'public' AND c.column_name = 'owner_subject_id'
		ORDER BY c.table_name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ownerTable
	for rows.Next() {
		var table ownerTable
		if err := rows.Scan(&table.name, &table.deletable); err != nil {
			return nil, err
		}
		if !slices.Contains(directoryTables, table.name) {
			out = append(out, table)
		}
	}
	return out, rows.Err()
}

// liveResources counts servers and leases that still map to provider capacity.
// A lease counts until its decommission is handed to provider control
// (desired_state 'absent', the indexed column's name for the archived lease);
// its server row then counts until provider absence is proven. A lease from
// before provider control keeps its desired state for good. Its capacity
// retirement (migration 055) proves that no provider was ever asked for it, so
// neither the lease nor its unattached server row is live. An app workload at a
// provider counts until its release is recorded with the provider's evidence of
// absence. The runtime login cannot read those tables, so the account routine
// counts them; what it cannot read fails the check and is never "none". An
// off-site store of a home, also the one of a lost server the home was restored
// from, counts until the sweep has emptied it: its row goes with the stack, and
// nothing would name the bucket after that.
func liveResources(ctx context.Context, tx *sql.Tx, tables []ownerTable, p Principal, onRead func()) (int64, error) {
	_, total, blocked, err := accountErase(ctx, tx, p, true)
	if err != nil {
		return 0, err
	}
	onRead()
	if len(blocked) > 0 {
		return 0, &IncompleteError{Tables: blocked}
	}
	for _, tc := range tables {
		var query string
		switch tc.name {
		case "servers":
			query = `SELECT count(*) FROM servers s WHERE s.owner_subject_id = $1
				AND ((s.provider_ref IS NOT NULL AND s.lifecycle_state <> 'decommissioned')
				     OR (s.lifecycle_state IN ('provisioning', 'enrolling', 'active', 'decommissioning')
				         AND NOT (s.worker_id IS NULL AND EXISTS (
				             SELECT 1 FROM techstack_vm_leases l WHERE l.tenant_id = s.tenant_id AND l.id = s.lease_id AND ` + retiredLease + `))))`
		case "techstack_vm_leases":
			query = `SELECT count(*) FROM techstack_vm_leases l WHERE ` + tc.owned() + ` AND l.desired_state <> 'absent' AND NOT ` + retiredLease
		case "stacks":
			query = `SELECT (SELECT count(*) FROM stack_home_restores r JOIN stacks s ON s.tenant_id = r.tenant_id AND s.id = r.stack_id
				          WHERE s.owner_subject_id = $1 AND r.store_wiped_at IS NULL)
				      + (SELECT count(*) FROM stack_backup_stores b JOIN stacks s ON s.tenant_id = b.tenant_id AND s.id = b.stack_id
				          WHERE s.owner_subject_id = $1 AND b.wiped_at IS NULL)`
		default:
			continue
		}
		var n int64
		if err := tx.QueryRowContext(ctx, query, p.Subject).Scan(&n); err != nil {
			return 0, err
		}
		onRead()
		total += n
	}
	return total, nil
}

// retiredLease holds for a lease l whose exact resource generation was retired
// as never dispatched to a provider.
const retiredLease = `EXISTS (SELECT 1 FROM managed_runtime_capacity_quarantine_retirements q
	WHERE q.tenant_id = l.tenant_id AND q.lease_id = l.id AND q.resource_generation_id = l.resource_generation_id)`

// Inventory counts the principal's rows per table and its live resources.
func (s *SQLStore) Inventory(ctx context.Context, p Principal) (Inventory, error) {
	route, err := sqlProcessorRoute(ctx, s.DB)
	if err != nil {
		return Inventory{}, err
	}
	tx, err := s.tx(ctx, p)
	if err != nil {
		return Inventory{}, err
	}
	defer func() { _ = tx.Rollback() }()
	tables, err := subjectTables(ctx, tx)
	if err != nil {
		return Inventory{}, err
	}
	recordProcessor(ctx, route, processorStoreRead, "")
	action := processorStoreRead
	if kind, _ := ctx.Value(processorInventoryKind{}).(bool); kind {
		action = processorExportInventoryRead
	}
	onRead := func() { recordProcessor(ctx, route, action, "") }
	var inv Inventory
	for _, tc := range tables {
		if tc.name == householdBindingTable {
			continue
		}
		var n int64
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, ident(tc.name), tc.owned()), p.Subject).Scan(&n); err != nil {
			return Inventory{}, err
		}
		onRead()
		if n > 0 {
			inv.Tables = append(inv.Tables, TableRows{Table: tc.name, Rows: n, Evidence: evidenceTables[tc.name], Binding: accountBindingTables[tc.name]})
		}
	}
	coverage, err := coverageInventory(ctx, tx, p)
	if err != nil {
		return Inventory{}, err
	}
	onRead()
	mergeCoverage(&inv, coverage)
	provider, err := providerErase(ctx, tx, p, false)
	if err != nil {
		return Inventory{}, err
	}
	onRead()
	mergeRetained(&inv, provider.retained)
	if inv.LiveResources, err = liveResources(ctx, tx, tables, p, onRead); err != nil {
		return Inventory{}, err
	}
	sort.Slice(inv.Tables, func(i, j int) bool { return inv.Tables[i].Table < inv.Tables[j].Table })
	return inv, nil
}

// Erase deletes the principal's non-evidence rows. Live resources are checked
// again inside the deleting transaction, so a server provisioned between the
// inventory and the delete still blocks.
func (s *SQLStore) Erase(ctx context.Context, p Principal) (Erased, error) {
	return s.deleteOwnedRows(ctx, p, false)
}

// Reset deletes the principal's content except evidence and account binding
// rows, with the same transaction discipline as Erase. The subject directory
// entry stays, so the person resolves again and starts from fresh onboarding.
func (s *SQLStore) Reset(ctx context.Context, p Principal) (map[string]int64, error) {
	erased, err := s.deleteOwnedRows(ctx, p, true)
	return erased.Deleted, err
}

func (s *SQLStore) deleteOwnedRows(ctx context.Context, p Principal, reset bool) (Erased, error) {
	route, err := sqlProcessorRoute(ctx, s.DB)
	if err != nil {
		return Erased{}, err
	}
	tx, err := s.tx(ctx, p)
	if err != nil {
		return Erased{}, err
	}
	defer func() { _ = tx.Rollback() }()
	// Deferred foreign keys and constraint triggers would otherwise fire only at
	// COMMIT, outside the per-table savepoints, and fail the whole erasure.
	if _, err := tx.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		return Erased{}, err
	}
	tables, err := subjectTables(ctx, tx)
	if err != nil {
		return Erased{}, err
	}
	onRead := func() { recordProcessor(ctx, route, processorStoreRead, "") }
	onRead()
	live, err := liveResources(ctx, tx, tables, p, onRead)
	if err != nil {
		return Erased{}, err
	}
	if live > 0 {
		return Erased{}, BlockedError{Reason: ReasonLiveResources}
	}
	// The rows of the subject's stacks, servers and workers that name them only
	// by a plain column. Their ids are gone after the deletes below.
	dependents, err := collectDependents(ctx, tx, p)
	if err != nil {
		return Erased{}, err
	}
	onRead()
	var erasable []ownerTable
	for _, tc := range tables {
		if tc.name == householdBindingTable {
			continue
		}
		if !evidenceTables[tc.name] && !(reset && accountBindingTables[tc.name]) {
			erasable = append(erasable, tc)
		}
	}
	// Provider rows go first: stacks, homelabs and workers are referenced by
	// them. An unproven or foreign row ends the erasure here, and the rollback
	// undoes everything.
	provider, err := providerErase(ctx, tx, p, true)
	if err != nil {
		return Erased{}, err
	}
	onRead()
	if len(provider.blocked) > 0 {
		return Erased{}, &IncompleteError{Tables: provider.blocked}
	}
	deleted := provider.deleted
	if err := dependents.erase(ctx, tx, p, deleted); err != nil {
		return Erased{}, err
	}
	// A table the login cannot delete from is never attempted; the check below
	// reports it when it still holds the subject's rows.
	var pending []ownerTable
	for _, tc := range erasable {
		if tc.deletable && !providerTables[tc.name] {
			pending = append(pending, tc)
		}
	}
	refused := map[ownerTable]string{}
	lastFKCode := map[ownerTable]string{}
	for len(pending) > 0 {
		var next []ownerTable
		for _, tc := range pending {
			n, outcome, sqlstate, err := deleteOwned(ctx, tx, tc, p.Subject)
			if err != nil {
				return Erased{}, err
			}
			switch outcome {
			case deleteFKBlocked:
				lastFKCode[tc] = sqlstate
				next = append(next, tc)
			case deleteRefused:
				refused[tc] = sqlstate
			default:
				deleted[tc.name] += n
			}
		}
		if len(next) == len(pending) {
			// No progress with immediate constraints: the remaining tables may
			// reference each other. Delete them together with constraints
			// deferred, then check them all at once; a violation undoes the set.
			n, ok, err := deleteDeferredSet(ctx, tx, next, p.Subject)
			if err != nil {
				return Erased{}, err
			}
			if ok {
				for table, rows := range n {
					deleted[table] += rows
				}
			} else {
				for _, tc := range next {
					if code := lastFKCode[tc]; code != "" {
						refused[tc] = code
					} else {
						refused[tc] = pgFKViolation
					}
				}
			}
			break
		}
		pending = next
	}
	// Account tables are not in the catalog scan. The routine deletes this
	// tenant's exact rows. A reset keeps them. A blocked outcome rolls
	// the owner-table deletes back with the rest of the transaction.
	account := Erased{}
	if !reset {
		var blocked []string
		if account, live, blocked, err = accountErase(ctx, tx, p, false); err != nil {
			return Erased{}, err
		}
		onRead()
		// A workload that appeared since the check above.
		if live > 0 {
			return Erased{}, BlockedError{Reason: ReasonLiveResources}
		}
		if len(blocked) > 0 {
			return Erased{}, &IncompleteError{Tables: blocked}
		}
	}
	for table, n := range account.Deleted {
		deleted[table] += n
	}
	// Erase and reset either remove every erasable row or nothing: a refused
	// table, a table without DELETE or a row-level policy that hides rows from
	// the DELETE leaves rows behind, and the transaction rolls back. One count
	// per table serves both this check and the directory decision. The household
	// table is omitted here; its real count was taken above and rechecked by
	// the account routine.
	erasableSet := map[ownerTable]bool{}
	for _, tc := range erasable {
		erasableSet[tc] = true
	}
	var remaining int64
	for _, n := range provider.retained {
		remaining += n
	}
	keptSet := map[string]bool{}
	for _, tc := range tables {
		if tc.name == householdBindingTable {
			continue
		}
		var n int64
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, ident(tc.name), tc.owned()), p.Subject).Scan(&n); err != nil {
			return Erased{}, err
		}
		onRead()
		remaining += n
		if n > 0 && erasableSet[tc] {
			keptSet[incompleteTable(tc, refused[tc])] = true
		}
	}
	if len(keptSet) > 0 {
		kept := make([]string, 0, len(keptSet))
		for entry := range keptSet {
			kept = append(kept, entry)
		}
		sort.Strings(kept)
		return Erased{}, &IncompleteError{Tables: kept}
	}
	// Once nothing at all remains (retained evidence rows still name the
	// subject), the directory entry goes too: it holds the raw subject id.
	// A kept tenant shell still names this subject. Forgetting the directory
	// would hide it from the next erasure. Provider and household blockers
	// already returned above, so this commit does not claim those rows are gone.
	if remaining == 0 && !reset && !account.TenantKept {
		if _, err := tx.ExecContext(ctx, `SELECT techstack_forget_subject_directory($1, $2)`, p.TenantID, p.Subject); err != nil {
			return Erased{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Erased{}, err
	}
	for _, n := range deleted {
		if n > 0 {
			recordProcessor(ctx, route, processorDeleted, "")
			break
		}
	}
	account.Deleted = deleted
	return account, nil
}

// SQLDirectory resolves subject refs through the migration-owned subject
// directory. Its only read path is an exact-ref SECURITY DEFINER lookup, so
// row-level security stays in force for every other query. With the migration
// not applied the lookup fails with an undefined-function error, which the
// executor reports as blocked rather than as "nothing held".
type SQLDirectory struct{ DB *sql.DB }

func (d *SQLDirectory) Lookup(ctx context.Context, subjectRef string) ([]Principal, error) {
	if d == nil || d.DB == nil {
		return nil, errors.New("datasubject: database handle is nil")
	}
	route, err := sqlProcessorRoute(ctx, d.DB)
	if err != nil {
		return nil, err
	}
	rows, err := d.DB.QueryContext(ctx, `SELECT tenant_id, owner_subject_id FROM techstack_lookup_subject_directory($1)`, subjectRef)
	if err != nil {
		return nil, err
	}
	recordProcessor(ctx, route, processorSubjectLookup, "")
	defer rows.Close()
	var out []Principal
	for rows.Next() {
		var p Principal
		if err := rows.Scan(&p.TenantID, &p.Subject); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// deleteOutcome is how one table's DELETE ended inside its savepoint.
type deleteOutcome int

const (
	deleteDone deleteOutcome = iota
	deleteFKBlocked
	deleteRefused
)

// deleteOwned deletes one table's rows inside a savepoint. A foreign-key
// violation only skips that table for this pass; a privilege refusal or a
// retention trigger (raise_exception) skips it for good. Both leave the
// transaction usable. Any other error fails the erasure.
func deleteOwned(ctx context.Context, tx *sql.Tx, tc ownerTable, sub string) (int64, deleteOutcome, string, error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT datasubject_erase"); err != nil {
		return 0, deleteDone, "", err
	}
	res, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s`, ident(tc.name), tc.owned()), sub)
	if err != nil {
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			return 0, deleteDone, "", err
		}
		var outcome deleteOutcome
		switch pgErr.Code {
		case pgFKViolation, pgRestrictViolation:
			outcome = deleteFKBlocked
		case pgInsufficientPrivilege, pgRaiseException:
			outcome = deleteRefused
		default:
			return 0, deleteDone, "", err
		}
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT datasubject_erase"); rbErr != nil {
			return 0, deleteDone, "", rbErr
		}
		return 0, outcome, pgErr.Code, nil
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT datasubject_erase"); err != nil {
		return 0, deleteDone, "", err
	}
	n, _ := res.RowsAffected()
	return n, deleteDone, "", nil
}

// deleteDeferredSet deletes the subject's rows of tables whose foreign keys
// may form a cycle: inside one savepoint with deferrable constraints deferred,
// then checked at once. On a foreign-key violation or a refusal the savepoint
// is rolled back and ok is false. Non-deferrable constraints still fire per
// statement and refuse the set the same way.
func deleteDeferredSet(ctx context.Context, tx *sql.Tx, set []ownerTable, sub string) (map[string]int64, bool, error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT datasubject_erase_set"); err != nil {
		return nil, false, err
	}
	undo := func() (map[string]int64, bool, error) {
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT datasubject_erase_set"); err != nil {
			return nil, false, err
		}
		if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT datasubject_erase_set"); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	refusal := func(err error) bool {
		var pgErr *pgconn.PgError
		return errors.As(err, &pgErr) && (pgErr.Code == pgFKViolation || pgErr.Code == pgRestrictViolation || pgErr.Code == pgInsufficientPrivilege || pgErr.Code == pgRaiseException)
	}
	if _, err := tx.ExecContext(ctx, "SET CONSTRAINTS ALL DEFERRED"); err != nil {
		return nil, false, err
	}
	deleted := map[string]int64{}
	for _, tc := range set {
		res, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s`, ident(tc.name), tc.owned()), sub)
		if err != nil {
			if refusal(err) {
				return undo()
			}
			return nil, false, err
		}
		n, _ := res.RowsAffected()
		deleted[tc.name] += n
	}
	// SET CONSTRAINTS ... IMMEDIATE checks every pending deferred constraint now.
	if _, err := tx.ExecContext(ctx, "SET CONSTRAINTS ALL IMMEDIATE"); err != nil {
		if refusal(err) {
			// SET CONSTRAINTS is transactional, so the rollback restores IMMEDIATE.
			return undo()
		}
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT datasubject_erase_set"); err != nil {
		return nil, false, err
	}
	return deleted, true, nil
}

type coverageRow struct {
	table string
	rows  int64
	kind  string
}

func coverageInventory(ctx context.Context, tx *sql.Tx, p Principal) ([]coverageRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT table_name, row_count, kind FROM homelab_datasubject_coverage_inventory($1, $2)`, p.TenantID, p.Subject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []coverageRow
	for rows.Next() {
		var row coverageRow
		if err := rows.Scan(&row.table, &row.rows, &row.kind); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func mergeCoverage(inv *Inventory, rows []coverageRow) {
	var household int64
	for _, row := range rows {
		if row.rows <= 0 {
			continue
		}
		switch row.kind {
		case "household_live", "household_tombstone", "household_other":
			household += row.rows
		case "account":
			inv.Tables = append(inv.Tables, TableRows{Table: row.table, Rows: row.rows, Binding: true})
		}
	}
	if household > 0 {
		inv.Tables = append(inv.Tables, TableRows{Table: householdBindingTable, Rows: household, Binding: true})
	}
}

// dependentTables name a stack, server or worker by a plain column, without a
// foreign key that takes the row along. Without this list the command history,
// alerts, policies and enrollments of a deleted server stay in a tenant that
// other people still use. In the tenant of one person alone the account routine
// clears everything (migration 258). $1 is the tenant, $2 the stacks, $3 the
// servers and $4 the workers of the subject. Referencing tables come first.
//
// The login has no DELETE on app_update_policy_claims, guard_key_custody,
// home_assistant_operations and home_assistant_recovery_keys.
var dependentTables = []struct{ name, where string }{
	{"ril_heal_events", `server_id = ANY($3) OR server_id IN (SELECT id FROM ril_servers WHERE tenant_id = $1 AND stack_id = ANY($2))`},
	{"ril_workflow_runs", `server_id = ANY($3) OR server_id IN (SELECT id FROM ril_servers WHERE tenant_id = $1 AND stack_id = ANY($2))`},
	{"ril_commands", `server_id = ANY($3) OR server_id IN (SELECT id FROM ril_servers WHERE tenant_id = $1 AND stack_id = ANY($2))`},
	{"ril_servers", `id = ANY($3) OR stack_id = ANY($2)`},
	{"typed_agent_commands", `agent_id = ANY($4)`},
	{"techstack_agent_enrollments", `agent_id = ANY($4)`},
	{"guard_command_round_trips", `agent_id = ANY($4)`},
	{"guard_repair_policies", `worker_id = ANY($4)`},
	{"guard_repair_policy_versions", `worker_id = ANY($4)`},
	{"guard_telemetry_cursors", `worker_id = ANY($4)`},
	{"guard_drive_health_outbox", `server_id = ANY($3)`},
	{"guard_drive_health", `server_id = ANY($3) OR worker_id = ANY($4)`},
	{"guard_posture_repairs", `server_id = ANY($3) OR worker_id = ANY($4)`},
	{"monitoring_alert_states", `server_id = ANY($3)`},
	{"security_update_policies", `server_id = ANY($3)`},
	{"user_notice_admissions", `stack_id = ANY($2)`},
	{"advanced_capability_issuances", `stack_id = ANY($2)`},
	{"advanced_trust_bindings", `stack_id = ANY($2)`},
	{"stack_applied_states", `stack_id = ANY($2) OR server_id = ANY($3)`},
	{"wallet_items", `stack_id = ANY($2)`},
	{"agent_commands", `stack_id = ANY($2) OR worker_id = ANY($4)`},
}

// ownedResources are the ids the dependent rows are found by.
type ownedResources struct{ stacks, servers, workers []string }

func collectDependents(ctx context.Context, tx *sql.Tx, p Principal) (ownedResources, error) {
	var out ownedResources
	for _, src := range []struct {
		table string
		ids   *[]string
	}{{"stacks", &out.stacks}, {"servers", &out.servers}, {"workers", &out.workers}} {
		owned := ownerTable{name: src.table}.owned()
		ids, err := stringColumn(ctx, tx, `SELECT id FROM `+ident("public", src.table)+` WHERE tenant_id = $2 AND `+owned, p.Subject, p.TenantID)
		if err != nil {
			return ownedResources{}, err
		}
		*src.ids = ids
	}
	return out, nil
}

// stringColumn returns the first column of a query; never nil without an error.
func stringColumn(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (o ownedResources) erase(ctx context.Context, tx *sql.Tx, p Principal, deleted map[string]int64) error {
	if len(o.stacks)+len(o.servers)+len(o.workers) == 0 {
		return nil
	}
	names := make([]string, 0, len(dependentTables))
	for _, t := range dependentTables {
		names = append(names, t.name)
	}
	deletable, err := stringColumn(ctx, tx, `SELECT n FROM unnest($1::text[]) n
		WHERE to_regclass(format('public.%I', n)) IS NOT NULL AND has_table_privilege(format('public.%I', n), 'DELETE')`, names)
	if err != nil {
		return err
	}
	for _, t := range dependentTables {
		if !slices.Contains(deletable, t.name) {
			continue
		}
		// The CTE names every parameter once, so each statement has all four.
		res, err := tx.ExecContext(ctx, `WITH ids AS (SELECT $2::text[] AS stacks, $3::text[] AS servers, $4::text[] AS workers)
			DELETE FROM `+ident("public", t.name)+` USING ids WHERE tenant_id = $1 AND (`+t.where+`)`,
			p.TenantID, o.stacks, o.servers, o.workers)
		if err != nil {
			return fmt.Errorf("%s: %w", t.name, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n > 0 {
			deleted[t.name] += n
		}
	}
	return nil
}

// accountErase returns what the account routine deleted, whether it kept the
// tenant shell (so the directory entry must stay) and for which tables, which
// records of a shared tenant still name the person, how many live app workloads
// it found, and the blocked "<table>:<cause>" entries. With countLive it changes
// nothing and only counts those workloads.
func accountErase(ctx context.Context, tx *sql.Tx, p Principal, countLive bool) (Erased, int64, []string, error) {
	// Without this the routine keeps to the outcomes of migration 248.
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.datasubject_outcomes', 'all', true)`); err != nil {
		return Erased{}, 0, nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT table_name, row_count, outcome FROM homelab_datasubject_account_erase($1, $2, $3)`, p.TenantID, p.Subject, countLive)
	if err != nil {
		return Erased{}, 0, nil, err
	}
	defer rows.Close()
	out := Erased{Deleted: map[string]int64{}, Records: map[string]int64{}}
	var live int64
	var blocked []string
	for rows.Next() {
		var table, outcome string
		var n int64
		if err := rows.Scan(&table, &n, &outcome); err != nil {
			return Erased{}, 0, nil, err
		}
		switch {
		case outcome == "deleted" && n > 0:
			out.Deleted[table] += n
		case outcome == "kept:tenant_container":
			out.TenantKept = true
			if table != tenantTable {
				out.TenantHolders = append(out.TenantHolders, tenantHolder(table, n))
			}
		case outcome == "retained":
			out.Records[table] = n
		case outcome == "live" || outcome == "blocked:live_resource":
			live += n
		case strings.HasPrefix(outcome, "blocked:") && table != "":
			blocked = append(blocked, table+":"+strings.TrimPrefix(outcome, "blocked:"))
		default:
			return Erased{}, 0, nil, fmt.Errorf("datasubject: unexpected coverage outcome %q", outcome)
		}
	}
	if err := rows.Err(); err != nil {
		return Erased{}, 0, nil, err
	}
	sort.Strings(blocked)
	return out, live, blocked, nil
}

// tenantTable is the shell an erasure deletes last.
const tenantTable = "techstack_tenants"

// tenantHolder names a table that keeps the tenant and why, without any row
// value. The account routine returns a table it cannot read with no rows.
func tenantHolder(table string, rows int64) string {
	switch {
	case rows == 0:
		return table + ":unreadable"
	case evidenceTables[table] || workloadCustodyTables[table]:
		return table + ":provider_evidence"
	case providerTables[table]:
		return table + ":other_owner"
	default:
		return table + ":unowned_rows"
	}
}

// providerOutcome is what homelab_datasubject_provider_erase (migration 245)
// did or found: deleted rows, retained evidence copies, and "<table>:<cause>"
// blockers. With a blocker nothing was deleted.
type providerOutcome struct {
	deleted, retained map[string]int64
	blocked           []string
}

// providerErase removes the subject's servers and leases with every row that
// exists only because of them, or reports what forbids it. Without apply it
// only counts the evidence copies an earlier erasure retained.
func providerErase(ctx context.Context, tx *sql.Tx, p Principal, apply bool) (providerOutcome, error) {
	out := providerOutcome{deleted: map[string]int64{}, retained: map[string]int64{}}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT datasubject_provider_erase"); err != nil {
		return out, err
	}
	err := func() error {
		rows, err := tx.QueryContext(ctx, `SELECT table_name, row_count, outcome FROM homelab_datasubject_provider_erase($1, $2, $3)`, p.TenantID, p.Subject, apply)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var table, outcome string
			var n int64
			if err := rows.Scan(&table, &n, &outcome); err != nil {
				return err
			}
			switch {
			case outcome == "deleted":
				out.deleted[table] += n
			case outcome == "retained":
				out.retained[table] += n
			case strings.HasPrefix(outcome, "blocked:") && table != "":
				out.blocked = append(out.blocked, table+":"+strings.TrimPrefix(outcome, "blocked:"))
			default:
				return fmt.Errorf("datasubject: unexpected provider outcome %q", outcome)
			}
		}
		return rows.Err()
	}()
	if err != nil {
		// A table added later that references or protects these rows refuses the
		// delete. That is an unfinished erasure with a named table, not a crash.
		var pgErr *pgconn.PgError
		if !apply || !errors.As(err, &pgErr) {
			return out, err
		}
		switch pgErr.Code {
		case pgFKViolation, pgRestrictViolation, pgRaiseException, pgNotInPrerequisite:
		default:
			return out, err
		}
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT datasubject_provider_erase"); rbErr != nil {
			return out, rbErr
		}
		table := pgErr.TableName
		if table == "" {
			table = "servers"
		}
		return providerOutcome{blocked: []string{table + ":sqlstate_" + pgErr.Code}}, nil
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT datasubject_provider_erase"); err != nil {
		return out, err
	}
	sort.Strings(out.blocked)
	return out, nil
}

// mergeRetained adds retained evidence copies to the inventory of the table
// they came from.
func mergeRetained(inv *Inventory, retained map[string]int64) {
	for table, n := range retained {
		if i := slices.IndexFunc(inv.Tables, func(t TableRows) bool { return t.Table == table && t.Evidence }); i >= 0 {
			inv.Tables[i].Rows += n
			continue
		}
		inv.Tables = append(inv.Tables, TableRows{Table: table, Rows: n, Evidence: true})
	}
}

// incompleteTable names a table that kept the subject's rows and why, without
// any row value: "<table>:<cause>".
func incompleteTable(tc ownerTable, sqlstate string) string {
	switch {
	case !tc.deletable:
		return tc.name + ":no_delete_privilege"
	case sqlstate != "":
		return tc.name + ":sqlstate_" + sqlstate
	default:
		return tc.name + ":rows_kept_after_delete"
	}
}
