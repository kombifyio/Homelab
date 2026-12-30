package db

import (
	"context"
	"database/sql"
	"path"
	"strings"
	"testing"
)

func pinApplyMigrationsBefore(t *testing.T, ctx context.Context, target *DB, stopPrefix string) {
	t.Helper()
	pinExec(t, ctx, target.DB, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`)
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() >= stopPrefix {
			continue
		}
		pinApplyMigration(t, ctx, target, entry.Name())
	}
}

func pinApplyMigration(t *testing.T, ctx context.Context, target *DB, name string) {
	t.Helper()
	body, err := migrationsFS.ReadFile(path.Join("migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	tx, err := target.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := executePendingMigration(ctx, tx, name, body); err != nil {
		_ = tx.Rollback()
		t.Fatalf("migration %s: %v", name, err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(version) VALUES($1)", name); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func pinExec(t *testing.T, ctx context.Context, database *sql.DB, statement string, args ...any) {
	t.Helper()
	if _, err := database.ExecContext(ctx, statement, args...); err != nil {
		t.Fatalf("%s: %v", strings.Join(strings.Fields(statement), " "), err)
	}
}

func pinBeginInTenant(t *testing.T, ctx context.Context, database *sql.DB, tenantID string) *sql.Tx {
	t.Helper()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	return tx
}

func pinExecInTenant(t *testing.T, ctx context.Context, database *sql.DB, tenantID, statement string, args ...any) {
	t.Helper()
	tx := pinBeginInTenant(t, ctx, database, tenantID)
	if _, err := tx.ExecContext(ctx, statement, args...); err != nil {
		_ = tx.Rollback()
		t.Fatalf("%s: %v", strings.Join(strings.Fields(statement), " "), err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
