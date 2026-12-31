package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// EnvDatabaseMigrationMode selects governed apply (default) or read-only verify.
const EnvDatabaseMigrationMode = "HOMELAB_DATABASE_MIGRATION_MODE"

// SchemaFloor is the highest migration number this binary's serving code needs.
// Bump it in the same pull request that adds a migration the code depends on;
// an expand migration the code does not read yet may stay above it.
// Migration 222 flips the self-disclosure schema mode to v2 and backfills
// tech_affinity, so the two-axis UI is served only after write_v2 committed.
// Migration 225 adds Journey D's fresh-tenant Guard admission, which the
// reader route serves as soon as the row exists.
// Migration 232 stores unacknowledged alert deliveries with the transition.
// Migration 236 stores the latest Guard photo evidence with its backup observation.
// Migration 241 scopes pre-234 automatic-update failures by tenant, server,
// workload and failed digest in app_update_release_held and widens
// app_update_hold_clear so those holds can be owner-released; this binary
// never trips a tenant-wide breaker, so it must not run against the
// pre-241 predicate, which would silently re-admit a legacy failed release.
// Migration 244 records a refused remote copy, which the backup dispatch writes.
// Migrations 246 and 247 hold a Modern Homelab's link and admit its renewal
// job, which the terminal-job observer and the renewal sweeper write.
// Migration 249 holds the plan terms and results of a home's remote copy.
// Migration 255 holds the restore of a lost home and the store of its server.
// Migration 256 says of every store of its copies who can open it and whether it
// was given up, and holds the one access an Owner has to them.
// Migration 257 holds when each home's restore test is repeated.
// Migration 259 admits the job that confirms a server at home.
// Migration 263 binds a graph and any queued actions to one HA installation.
// Migration 264 stores the latest observation of a server's kombify connector.
// Migration 267 holds the local reads, which every check of an adopted Home
// Assistant looks up and the removal of a homelab clears.
// Migrations 268 and 269 record the release of protected Home Assistant
// copies in the current and former stores. Erasure and retirement need both.
// Migration 271 separates personal retained Home Assistant copy download access
// from the Owner's copy-key access on stack_backup_stores.
// Migrations 272 and 273 bind a confirmed home end to the managed stores
// whose personal Home Assistant copy download period starts then.
// Migration 274 serializes managed Home Assistant uploads with a change of backup key.
// Migration 275 holds the app recipes a homelab proved on its own servers.
// Migration 276 lets a routine Guard key renewal keep the pairing at Connect.
const SchemaFloor = 276

// PlatformProjectionSchemaFloor is what the private platform projection process
// of the same binary needs: the role, grants and policies of migration 173. The
// serving process never reads them, so a rollout that has not applied 173 yet
// still boots; only the projection process refuses until it is applied.
const PlatformProjectionSchemaFloor = 173

// HouseholdWorkerSchemaFloor is what the private household worker needs: its
// read of the service inventory from migration 177, and the homelab authority
// pointer columns of migration 185 that every homelab read selects.
const HouseholdWorkerSchemaFloor = 185

// ErrSchemaFloorUnmet means a migration at or below SchemaFloor is not applied.
var ErrSchemaFloorUnmet = errors.New("schema floor unmet")

// VerifyMigrations admits an existing, identity-pinned schema whose ledger
// meets this binary's schema floor. Newer or not yet applied migrations above
// the floor pass. It never repairs or applies schema or data.
func (db *DB) VerifyMigrations(ctx context.Context) error {
	pin, pinned, err := ExpectedDatabaseIdentityFromEnv()
	if err != nil {
		return err
	}
	if !pinned {
		return fmt.Errorf("read-only migration verification requires %s", EnvExpectedDatabaseIdentity)
	}
	return db.VerifyMigrationsWithIdentity(ctx, pin)
}

// VerifyMigrationsWithIdentity reuses the embedded ledger verifier for a separately pinned private role.
func (db *DB) VerifyMigrationsWithIdentity(ctx context.Context, pin ExpectedDatabaseIdentity) error {
	return db.VerifyMigrationsAtFloor(ctx, pin, SchemaFloor)
}

// VerifyMigrationsAtFloor is VerifyMigrationsWithIdentity for a private process
// whose own schema floor is higher than the serving process's.
func (db *DB) VerifyMigrationsAtFloor(ctx context.Context, pin ExpectedDatabaseIdentity, floor int) error {
	ctx, cancel := context.WithTimeout(ctx, migrationExecutionLimit)
	defer cancel()
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return fmt.Errorf("begin read-only migration verification: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err = verifyMigrationIdentity(ctx, tx, pin); err != nil {
		return err
	}
	if err := verifyGenesisAllowed(ctx, tx); err != nil {
		return err
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	expected := make(map[string]bool)
	for _, entry := range entries {
		if !entry.IsDir() {
			expected[entry.Name()] = true
		}
	}
	rows, err := tx.QueryContext(ctx, "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		return fmt.Errorf("read migration ledger: %w", err)
	}
	applied := make(map[string]bool)
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan migration ledger: %w", err)
		}
		applied[version] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate migration ledger: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close migration ledger: %w", err)
	}
	if len(applied) == 0 {
		return fmt.Errorf("%w: read-only verification requires an existing populated ledger", ErrImplicitGenesisRefused)
	}
	if err := verifySchemaFloor(expected, applied, floor); err != nil {
		return err
	}

	if err := verifyRequiredControlPlaneTables(ctx, tx); err != nil {
		return err
	}
	if floor >= 205 {
		var exists bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1
				FROM information_schema.tables
				WHERE table_schema = ANY(current_schemas(false))
				  AND table_name = 'managed_runtime_support_replacements'
			)
		`).Scan(&exists); err != nil {
			return fmt.Errorf("verify control-plane table managed_runtime_support_replacements: %w", err)
		}
		if !exists {
			return fmt.Errorf("control-plane migration missing required table managed_runtime_support_replacements")
		}
	}
	return nil
}

func verifyMigrationIdentity(ctx context.Context, tx migrationTableQuerier, pin ExpectedDatabaseIdentity) error {
	if pin.DatabaseName == "" {
		return fmt.Errorf("migration verification requires a database identity")
	}
	var name, system string
	if err := tx.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		return err
	}
	if pin.SystemIdentifier != "" {
		if err := tx.QueryRowContext(ctx, `SELECT system_identifier::text FROM pg_catalog.pg_control_system()`).Scan(&system); err != nil {
			return err
		}
	}
	if err := pin.Verify(name, system); err != nil {
		return err
	}
	return nil
}

// verifySchemaFloor applies a schema floor (D-2026-10-27-06, platform-dtyn6):
// every embedded migration numbered at or below the floor must be in the
// ledger. Each migration and its ledger row commit in one transaction, so the
// ledger has no dirty rows. A newer or unknown ledger row and an embedded
// migration above the floor that is not applied yet both pass and are only
// logged, so this binary and its schema roll out in any order.
func verifySchemaFloor(expected, applied map[string]bool, floor int) error {
	missing, pending, ahead := []string{}, []string{}, []string{}
	for version := range expected {
		if applied[version] {
			continue
		}
		// An unnumbered embedded file cannot be placed against the floor and
		// stays required.
		if number, ok := migrationNumber(version); ok && number > floor {
			pending = append(pending, version)
			continue
		}
		missing = append(missing, version)
	}
	for version := range applied {
		if !expected[version] {
			ahead = append(ahead, version)
		}
	}
	sort.Strings(missing)
	sort.Strings(pending)
	sort.Strings(ahead)
	if len(missing) != 0 {
		return fmt.Errorf("%w: floor %d needs [%s]", ErrSchemaFloorUnmet, floor, strings.Join(missing, ", "))
	}
	if len(pending) != 0 {
		fmt.Printf("Schema floor %d met; embedded migrations above the floor not applied yet: %s\n", floor, strings.Join(pending, ", "))
	}
	if len(ahead) != 0 {
		fmt.Printf("Schema floor %d met; ledger carries migrations this binary does not embed: %s\n", floor, strings.Join(ahead, ", "))
	}
	return nil
}

// WaitForSchemaFloor repeats the read-only verification until this binary's
// schema floor is applied. The Render pre-deploy step uses it so a service
// activation waits only for its own Delivery's database leg, never for
// another environment. Any refusal other than an unmet floor returns at once.
func (db *DB) WaitForSchemaFloor(ctx context.Context, limit, interval time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		err := db.VerifyMigrations(ctx)
		if err == nil || !errors.Is(err, ErrSchemaFloorUnmet) || time.Now().Add(interval).After(deadline) {
			return err
		}
		fmt.Printf("Waiting for this deploy's database leg: %v\n", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// SchemaState is the health endpoint's schema block.
type SchemaState struct {
	Floor       int  `json:"floor"`
	EmbeddedMax int  `json:"embedded_max"`
	AppliedMax  *int `json:"applied_max"`
}

// EmbeddedSchemaState reports the floor and the newest embedded migration.
func EmbeddedSchemaState() SchemaState {
	state := SchemaState{Floor: SchemaFloor}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return state
	}
	for _, entry := range entries {
		if number, ok := migrationNumber(entry.Name()); ok && !entry.IsDir() && number > state.EmbeddedMax {
			state.EmbeddedMax = number
		}
	}
	return state
}

// AppliedSchemaMax reads the highest numbered ledger row.
func AppliedSchemaMax(ctx context.Context, q migrationLedgerReader) (int, error) {
	rows, err := q.QueryContext(ctx, "SELECT version FROM schema_migrations")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	highest := 0
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return 0, err
		}
		if number, ok := migrationNumber(version); ok && number > highest {
			highest = number
		}
	}
	return highest, rows.Err()
}
