package backupstore

import (
	"context"
	"errors"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestUsageNotMeasuredIsNotZeroUsage(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store, err := NewPostgresUsageStore(db)
	if err != nil {
		t.Fatal(err)
	}

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config($1, $2, true), set_config('kombify.ctx_token', '', true)")).
		WithArgs(custodyTenantGUC, "tenant-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT bucket, stored_bytes, object_count, measured_at").
		WithArgs("tenant-a", "stack-a", "").
		WillReturnRows(sqlmock.NewRows([]string{"bucket", "stored_bytes", "object_count", "measured_at"}))

	if _, err := store.Usage(context.Background(), "tenant-a", "stack-a", ""); !errors.Is(err, ErrUsageNotFound) {
		t.Fatalf("an unmeasured stack must not read as zero usage, got %v", err)
	}
}
