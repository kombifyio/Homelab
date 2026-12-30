package controlplane

import (
	"context"
	"errors"
	"github.com/DATA-DOG/go-sqlmock"
	"regexp"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
)

func TestPostgresStoreGetMembershipUsesTenantScope(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatalf("sqlmock.New: %v", err)
	}
	defer db.Close()

	store := NewPostgresStore(db)
	now := time.Date(2026, 6, 28, 13, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	expectTenantGUC(mock, "tenant-1")
	mock.ExpectQuery(regexp.QuoteMeta("SELECT id, tenant_id, user_id, role_key, provider_key, subject_id")).
		WithArgs("tenant-1", "auth0|runtime-user").
		WillReturnRows(membershipRows().AddRow(
			"tenant-1:auth0|runtime-user", "tenant-1", "auth0|runtime-user", "global_admin", "cloud", "auth0|runtime-user", "active", `{"source":"auth0"}`, now, now,
		))
	mock.ExpectCommit()

	membership, err := store.GetMembership(context.Background(), "tenant-1", "auth0|runtime-user")
	if err != nil {
		t.Fatalf("GetMembership: %v", err)
	}
	if membership.RoleKey != "global_admin" || membership.Metadata["source"] != "auth0" {
		t.Fatalf("unexpected membership: %#v", membership)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet expectations: %v", err)
	}
}

func membershipRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "tenant_id", "user_id", "role_key", "provider_key", "subject_id", "status", "metadata_json", "created_at", "updated_at",
	})
}

func TestOperatorScopeCannotBecomeCustomerTenantOrMembership(t *testing.T) {
	database, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	store := NewPostgresStore(database)
	for _, tenant := range []string{operatortenant.ID, " OPS:BREAK-GLASS "} {
		if _, err := store.UpsertTenant(t.Context(), Tenant{ID: tenant}); !errors.Is(err, operatortenant.ErrReserved) {
			t.Fatalf("UpsertTenant = %v", err)
		}
		if _, err := store.EnsureTenant(t.Context(), Tenant{ID: tenant}); !errors.Is(err, operatortenant.ErrReserved) {
			t.Fatalf("EnsureTenant = %v", err)
		}
		if _, err := store.UpsertMembership(t.Context(), Membership{TenantID: tenant, UserID: "auth0|customer"}); !errors.Is(err, operatortenant.ErrReserved) {
			t.Fatalf("UpsertMembership = %v", err)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
