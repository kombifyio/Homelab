package backupstore

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/kombifyio/homelab/pkg/auth"
)

func TestCustodyGetDecryptsTenantScopedRow(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	encryptor := testEncryptor(t)
	secret, _ := encryptor.Encrypt("s3-secret")
	password, _ := encryptor.Encrypt("repo-password")
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config($1, $2, true), set_config('kombify.ctx_token', '', true)")).
		WithArgs(custodyTenantGUC, "tenant-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT tenant_id, stack_id, bucket").WithArgs("tenant-a", "stack-a", "").
		WillReturnRows(custodyRows().AddRow("tenant-a", "stack-a", "skbk-stack-a", "https://acct.r2.cloudflarestorage.com", "token-a", "access-a", secret, password, time.Now(), nil, nil, ""))
	mock.ExpectCommit()
	store, _ := NewPostgresCustodyStore(db, encryptor)
	got, err := store.Get(context.Background(), "tenant-a", "stack-a", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != testCredentials() {
		t.Fatalf("credentials mismatch: %#v", got)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestCustodyRejectsPlaintextReturnedByDatabase(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config($1, $2, true), set_config('kombify.ctx_token', '', true)")).WithArgs(custodyTenantGUC, "tenant-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT tenant_id, stack_id, bucket").WithArgs("tenant-a", "stack-a", "").
		WillReturnRows(custodyRows().AddRow("tenant-a", "stack-a", "skbk-stack-a", "https://acct.r2.cloudflarestorage.com", "token-a", "access-a", "plaintext", "plaintext", time.Now(), nil, nil, ""))
	mock.ExpectCommit()
	store, _ := NewPostgresCustodyStore(db, testEncryptor(t))
	if _, err := store.Get(context.Background(), "tenant-a", "stack-a", ""); err == nil || !strings.Contains(err.Error(), "plaintext") {
		t.Fatalf("expected plaintext rejection, got %v", err)
	}
}

func custodyRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"tenant_id", "stack_id", "bucket", "endpoint", "token_id", "access_key_id", "secret_access_key_enc", "kopia_repo_password_enc", "updated_at", "custody_attestation_evidence", "attested_at", "node_ref"})
}

func testEncryptor(t *testing.T) *auth.SecretEncryptor {
	t.Helper()
	encryptor, err := auth.NewSecretEncryptor([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	return encryptor
}

func testCredentials() Credentials {
	return Credentials{TenantID: "tenant-a", StackID: "stack-a", Bucket: "skbk-stack-a",
		Endpoint: "https://acct.r2.cloudflarestorage.com", TokenID: "token-a", AccessKeyID: "access-a",
		SecretAccessKey: "s3-secret", RepositoryPassword: "repo-password"}
}
