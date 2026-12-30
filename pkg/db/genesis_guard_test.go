package db

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const (
	currentDatabaseQueryPattern = `SELECT pg_catalog\.current_database\(\)`
	controlSystemQueryPattern   = `SELECT system_identifier::pg_catalog\.text FROM pg_catalog\.pg_control_system\(\)`
	ledgerPresenceQueryPattern  = `SELECT pg_catalog\.to_regclass\(\s+pg_catalog\.format\('%I\.schema_migrations', pg_catalog\.current_schema\(\)\)\s+\) IS NOT NULL`
	ledgerCountQueryPattern     = `SELECT COUNT\(\*\) FROM schema_migrations`
)

func clearGuardEnv(t *testing.T) {
	t.Helper()
	t.Setenv("KOMBIFY_EDITION", "")
	t.Setenv("DEPLOYMENT_MODE", "")
	t.Setenv(EnvExpectedDatabaseIdentity, "")
	t.Setenv(EnvAllowDBGenesis, "")
}

func TestMigrateRefusesMismatchedExpectedIdentityBeforeAnyDDL(t *testing.T) {
	clearGuardEnv(t)
	t.Setenv(EnvExpectedDatabaseIdentity, "kombify_runtime")

	sqlDB, mock, err := sqlmock.New()
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	mock.ExpectExec(migrationLockQueryPattern).
		WithArgs(migrationAdvisoryLockKey).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(migrationTimeoutQueryPattern).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(currentDatabaseQueryPattern).
		WillReturnRows(sqlmock.NewRows([]string{"current_database"}).AddRow("kombify_platform"))
	mock.ExpectExec(migrationResetQueryPattern).
		WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(migrationUnlockQueryPattern).
		WithArgs(migrationAdvisoryLockKey).
		WillReturnRows(sqlmock.NewRows([]string{"unlocked"}).AddRow(true))

	err = (&DB{DB: sqlDB}).Migrate(context.Background())
	if !errors.Is(err, ErrDatabaseIdentityMismatch) || !strings.Contains(err.Error(), "env contract stale") {
		t.Fatalf("Migrate error = %v, want env-contract-stale identity mismatch", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet SQL expectations: %v", err)
	}
}
