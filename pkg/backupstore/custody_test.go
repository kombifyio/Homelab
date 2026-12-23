package backupstore

import (
	"context"
	"net/url"

	"errors"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/kombifyio/homelab/pkg/auth"
)

func TestCustodyRequiresEncryptionKey(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := NewPostgresCustodyStore(db, nil); !errors.Is(err, auth.ErrNoEncryptionKey) {
		t.Fatalf("expected fail-closed encryption error, got %v", err)
	}
}

func TestCustodyUpsertEncryptsAndVerifiesReturnedRow(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	encryptor := testEncryptor(t)
	returnedSecret, _ := encryptor.Encrypt("s3-secret")
	returnedPassword, _ := encryptor.Encrypt("repo-password")
	observedAt := time.Date(2026, 8, 6, 10, 0, 0, 0, time.UTC)

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config($1, $2, true), set_config('kombify.ctx_token', '', true)")).
		WithArgs(custodyTenantGUC, "tenant-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("INSERT INTO stack_backup_stores").
		WithArgs("tenant-a", "stack-a", "", "skbk-stack-a", "https://acct.r2.cloudflarestorage.com",
			"token-a", "access-a", sqlmock.AnyArg(), sqlmock.AnyArg()).
		WillReturnRows(custodyRows().AddRow("tenant-a", "stack-a", "skbk-stack-a", "https://acct.r2.cloudflarestorage.com", "token-a", "access-a", returnedSecret, returnedPassword, observedAt, nil, nil, ""))
	mock.ExpectCommit()

	store, err := NewPostgresCustodyStore(db, encryptor)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := store.Upsert(context.Background(), testCredentials())
	if err != nil {
		t.Fatal(err)
	}
	if evidence.ObservedAt != observedAt || len(evidence.BindingEvidence) == 0 || len(evidence.TargetEvidence) == 0 {
		t.Fatalf("incomplete evidence: %#v", evidence)
	}
	if len(evidence.AttestationEvidence) != 0 {
		t.Fatal("durable custody must not masquerade as operational target attestation")
	}
	for _, evidencePart := range [][]byte{evidence.BindingEvidence, evidence.TargetEvidence, evidence.AttestationEvidence} {
		for _, forbidden := range []string{"bucket", "token", "secret", "account"} {
			if strings.Contains(strings.ToLower(string(evidencePart)), forbidden) {
				t.Fatalf("evidence leaked %q", forbidden)
			}
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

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

func TestCustodyRejectsEndpointPathsAndEncryptedInputs(t *testing.T) {
	db, _, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store, _ := NewPostgresCustodyStore(db, testEncryptor(t))
	withPath := testCredentials()
	withPath.Endpoint += "/bucket"
	if _, err := store.Upsert(context.Background(), withPath); !errors.Is(err, ErrInvalidCustody) {
		t.Fatalf("endpoint path was accepted: %v", err)
	}
	encryptedInput := testCredentials()
	encryptedInput.SecretAccessKey = auth.EncryptedPrefix + "not-ciphertext"
	if _, err := store.Upsert(context.Background(), encryptedInput); !errors.Is(err, ErrInvalidCustody) {
		t.Fatalf("pre-encrypted input was accepted: %v", err)
	}
}

func TestCustodyRecordsAttestationOnlyForCurrentGeneration(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	encryptor := testEncryptor(t)
	secret, _ := encryptor.Encrypt("s3-secret")
	password, _ := encryptor.Encrypt("repo-password")
	updatedAt := time.Now().UTC().Add(-time.Minute)
	attestedAt := updatedAt.Add(30 * time.Second)
	row := custodyRow{TenantID: "tenant-a", StackID: "stack-a", Bucket: "skbk-stack-a", Endpoint: "https://acct.r2.cloudflarestorage.com",
		TokenID: "token-a", AccessKeyID: "access-a", SecretAccessKeyEncrypted: secret, RepositoryPasswordEncrypted: password, UpdatedAt: updatedAt}
	verified := evidenceFor(row)
	verified.AttestationEvidence = []byte("sha256:" + strings.Repeat("a", 64))
	verified.ObservedAt = attestedAt

	mock.ExpectBegin()
	mock.ExpectExec(regexp.QuoteMeta("SELECT set_config($1, $2, true), set_config('kombify.ctx_token', '', true)")).WithArgs(custodyTenantGUC, "tenant-a").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery("SELECT tenant_id, stack_id, bucket.*FOR UPDATE").WithArgs("tenant-a", "stack-a", "").
		WillReturnRows(custodyRows().AddRow(row.TenantID, row.StackID, row.Bucket, row.Endpoint, row.TokenID, row.AccessKeyID, secret, password, updatedAt, nil, nil, ""))
	mock.ExpectQuery("UPDATE stack_backup_stores").WithArgs("tenant-a", "stack-a", "", string(verified.AttestationEvidence), attestedAt).
		WillReturnRows(custodyRows().AddRow(row.TenantID, row.StackID, row.Bucket, row.Endpoint, row.TokenID, row.AccessKeyID, secret, password, updatedAt, string(verified.AttestationEvidence), attestedAt, ""))
	mock.ExpectCommit()
	store, _ := NewPostgresCustodyStore(db, encryptor)
	recorded, err := store.RecordAttestation(context.Background(), "tenant-a", "stack-a", "", verified)
	if err != nil {
		t.Fatal(err)
	}
	if string(recorded.AttestationEvidence) != string(verified.AttestationEvidence) || !recorded.ObservedAt.Equal(attestedAt) {
		t.Fatalf("recorded evidence = %#v", recorded)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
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

type exportListFake struct {
	input  *s3.ListObjectsV2Input
	output *s3.ListObjectsV2Output
	err    error
}

func (f *exportListFake) ListObjectsV2(_ context.Context, input *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.input = input
	return f.output, f.err
}

func TestExportPresignAndValidation(t *testing.T) {
	ctx := context.Background()
	custody := testCredentials()
	custody.Endpoint = "https://acct.eu.r2.cloudflarestorage.com"
	signer, err := NewExportSignerForCustody(ctx, custody)
	if err != nil {
		t.Fatal(err)
	}
	link, err := signer.PresignDownload(ctx, "stack-a", "folder/test.html", 0)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := url.Parse(link.URL)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Scheme != "https" || parsed.Host != "acct.eu.r2.cloudflarestorage.com" || parsed.Path != "/skbk-stack-a/folder/test.html" || link.Method != "GET" {
		t.Fatalf("unexpected link: %#v", link)
	}
	q := parsed.Query()
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" || q.Get("X-Amz-Expires") != "900" || q.Get("response-content-disposition") != `attachment; filename="test.html"` || strings.Contains(link.URL, custody.SecretAccessKey) {
		t.Fatalf("unexpected signed URL: %s", link.URL)
	}
	if _, err := signer.PresignDownload(ctx, "stack-b", "key", 0); !errors.Is(err, ErrInvalidExportRequest) {
		t.Fatalf("cross-stack: %v", err)
	}
	custody.Bucket = "skbk-stack-b"
	if _, err := NewExportSignerForCustody(ctx, custody); !errors.Is(err, ErrInvalidCustody) {
		t.Fatalf("mismatched custody: %v", err)
	}
	for _, ttl := range []time.Duration{30 * time.Second, -time.Minute, 61 * time.Minute, 24 * time.Hour} {
		if _, err := signer.PresignDownload(ctx, "stack-a", "key", ttl); !errors.Is(err, ErrInvalidExportRequest) {
			t.Errorf("ttl %v: %v", ttl, err)
		}
	}
	for _, key := range []string{
		"../secret", "/abs", ".kombify", ".kombify/target-attestation/abc",
		"./.kombify/target-attestation/abc", ".", "a/./b", "a//b",
		"x\r\ny", "x\u0085y", "x\u202ey", "\xff\xfe",
		strings.Repeat("a", 1025), "x\\y",
	} {
		if _, err := signer.PresignDownload(ctx, "stack-a", key, 0); !errors.Is(err, ErrExportObjectForbidden) {
			t.Errorf("key %q: %v", key, err)
		}
		if _, err := signer.ListObjects(ctx, "stack-a", ExportListOptions{Prefix: key}); !errors.Is(err, ErrExportObjectForbidden) {
			t.Errorf("prefix %q: %v", key, err)
		}
	}
	if _, err := signer.PresignDownload(ctx, "stack-a", "snapshots/", 0); !errors.Is(err, ErrExportObjectForbidden) {
		t.Fatalf("trailing slash key should be rejected: %v", err)
	}
	if got := attachmentDisposition("evil\"\r\nX-Injected: 1.html"); got != `attachment; filename="evil___X-Injected__1.html"` {
		t.Fatalf("disposition: %q", got)
	}
}

func TestExportPageAndJurisdiction(t *testing.T) {
	ctx := context.Background()
	signer, err := NewExportSignerForCustody(ctx, testCredentials())
	if err != nil {
		t.Fatal(err)
	}
	modified := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	fake := &exportListFake{output: &s3.ListObjectsV2Output{Contents: []types.Object{
		{Key: aws.String(".kombify/target-attestation/abc")}, {Key: aws.String("../unsafe")},
		{Key: aws.String("backup.tar"), Size: aws.Int64(42), ETag: aws.String(`"etag"`), LastModified: &modified},
	}, IsTruncated: aws.Bool(true), NextContinuationToken: aws.String("next")}}
	signer.listClient = fake
	page, err := signer.PresignExportPage(ctx, "stack-a", ExportListOptions{ContinuationToken: "previous"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if page.Bucket != "skbk-stack-a" || !page.Truncated || page.NextContinuationToken != "next" || len(page.Links) != 1 || page.Links[0].SizeBytes != 42 || page.Links[0].ETag != `"etag"` || !page.Links[0].LastModified.Equal(modified) || aws.ToString(fake.input.ContinuationToken) != "previous" || aws.ToInt32(fake.input.MaxKeys) != DefaultExportPageSize {
		t.Fatalf("page: %#v input: %#v", page, fake.input)
	}
	for _, max := range []int32{-1, 501} {
		if _, err := signer.ListObjects(ctx, "stack-a", ExportListOptions{MaxKeys: max}); !errors.Is(err, ErrInvalidExportRequest) {
			t.Errorf("max %d: %v", max, err)
		}
	}
	fake.err = errors.New("NoSuchBucket")
	if _, err := signer.ListObjects(ctx, "stack-a", ExportListOptions{}); !errors.Is(err, ErrBucketMissing) {
		t.Fatalf("missing bucket: %v", err)
	}
	t.Setenv("R2_ACCESS_KEY_ID", "access")
	t.Setenv("R2_SECRET_ACCESS_KEY", "secret")
	if _, err := ExportSignerFromEnv("", "eu", "stack-a"); err == nil {
		t.Fatal("accepted empty account id")
	}
	t.Setenv("R2_ENDPOINT", "https://acct.r2.cloudflarestorage.com")
	if _, err := ExportSignerFromEnv("acct", "eu", "stack-a"); err == nil {
		t.Fatal("accepted mismatched jurisdiction")
	}
	t.Setenv("R2_ENDPOINT", "https://acct.eu.r2.cloudflarestorage.com/")
	adminSigner, err := ExportSignerFromEnv("acct", "eu", "stack-a")
	if err != nil {
		t.Fatalf("valid trailing-slash EU endpoint rejected: %v", err)
	}
	if _, err := adminSigner.PresignDownload(ctx, "stack-b", "backup.tar", 0); !errors.Is(err, ErrInvalidExportRequest) {
		t.Fatalf("admin signer must stay pinned to stack-a: %v", err)
	}
}
