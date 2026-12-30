package backupstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

const custodyTenantGUC = "app.tenant_id"

var (
	ErrCustodyNotFound = errors.New("managed backup custody not found")
	ErrInvalidCustody  = errors.New("invalid managed backup custody")
	// ErrStoreNotYetAvailable: a server of a Modern Homelab cannot have its
	// store yet, because the old (tenant, stack) key still stands or because
	// its home server has none. Callers wait for it: no bucket is provisioned
	// and it is never a failure of the server that asked.
	ErrStoreNotYetAvailable = errors.New("the store of this server is not available yet")
	// ErrHomeStoreMissing is the second of the two: the Cloud server was asked
	// before its home server had a store. The first copy of Home ends the wait.
	ErrHomeStoreMissing = fmt.Errorf("%w: its home server has none", ErrStoreNotYetAvailable)
	// ErrStoreEmptying refuses a store past its deadline: the wipe sweep may
	// already be removing its objects, so nothing may open it again. After the
	// wipe a new store can be made. The queries count the last five minutes as
	// past, because the sweep goes by the clock of its process.
	ErrStoreEmptying = errors.New("the former backup store is still being emptied")
)

// Credentials are the control-plane-only credentials needed by the managed
// backup operations process. This value must never be logged or serialized
// into StackKits intent, artifacts, or Inventory.
type Credentials struct {
	TenantID string
	StackID  string
	// NodeRef is the store's server within the stack: '' for the stack's one
	// server, the kit node name (home-main, cloud-edge) beside it.
	NodeRef            string
	Bucket             string
	Endpoint           string
	TokenID            string
	AccessKeyID        string
	SecretAccessKey    string
	RepositoryPassword string
}

// CustodyEvidence contains opaque-reference source material. Durable custody
// establishes binding and target evidence only. AttestationEvidence remains
// empty until a separate real target read/write/delete verification succeeds.
// Callers may hash these values but must never project the bytes themselves.
type CustodyEvidence struct {
	BindingEvidence     []byte
	TargetEvidence      []byte
	AttestationEvidence []byte
	ObservedAt          time.Time
}

// PostgresCustodyStore durably holds per-stack credentials. An explicit
// encryptor is required: unlike optional UI-secret helpers, this repository
// never permits plaintext fallback.
type PostgresCustodyStore struct {
	db        *sql.DB
	encryptor *auth.SecretEncryptor
}

func NewPostgresCustodyStore(db *sql.DB, encryptor *auth.SecretEncryptor) (*PostgresCustodyStore, error) {
	if db == nil {
		return nil, fmt.Errorf("managed backup custody: database not configured")
	}
	if encryptor == nil {
		return nil, auth.ErrNoEncryptionKey
	}
	return &PostgresCustodyStore{db: db, encryptor: encryptor}, nil
}

// Upsert encrypts both secrets, persists them under tenant RLS, and verifies
// the row returned by PostgreSQL before producing custody evidence.
func (s *PostgresCustodyStore) Upsert(ctx context.Context, credentials Credentials) (CustodyEvidence, error) {
	credentials = normalizeCredentials(credentials)
	if err := validateCredentials(credentials); err != nil {
		return CustodyEvidence{}, err
	}
	if auth.IsEncrypted(credentials.SecretAccessKey) || auth.IsEncrypted(credentials.RepositoryPassword) {
		return CustodyEvidence{}, fmt.Errorf("%w: repository accepts plaintext inputs only", ErrInvalidCustody)
	}
	secretEncrypted, err := s.encryptor.Encrypt(credentials.SecretAccessKey)
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("encrypt managed backup access secret: %w", err)
	}
	passwordEncrypted, err := s.encryptor.Encrypt(credentials.RepositoryPassword)
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("encrypt managed backup repository password: %w", err)
	}

	var stored custodyRow
	err = s.withTenant(ctx, credentials.TenantID, func(tx *sql.Tx) error {
		return scanCustodyRow(tx.QueryRowContext(ctx, `
			INSERT INTO stack_backup_stores (
				tenant_id, stack_id, node_ref, bucket, endpoint, token_id, access_key_id,
				secret_access_key_enc, kopia_repo_password_enc
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (tenant_id, stack_id, node_ref) DO UPDATE SET
				bucket = EXCLUDED.bucket,
				endpoint = EXCLUDED.endpoint,
				token_id = EXCLUDED.token_id,
				access_key_id = EXCLUDED.access_key_id,
				secret_access_key_enc = EXCLUDED.secret_access_key_enc,
				kopia_repo_password_enc = EXCLUDED.kopia_repo_password_enc,
				custody_attestation_evidence = NULL,
				attested_at = NULL,
				node_backup_target_ref = NULL,
				node_custody_attestation_ref = NULL,
				node_binding_recorded_at = NULL,
				wipe_after = NULL, `+ClearCopyRelease+`,
				token_revoked_at = NULL,
				wiped_at = NULL,
				updated_at = now()
			WHERE stack_backup_stores.wiped_at IS NOT NULL OR stack_backup_stores.wipe_after IS NULL
				OR stack_backup_stores.wipe_after > now() + interval '5 minutes'
			RETURNING tenant_id, stack_id, bucket, endpoint, token_id, access_key_id,
				secret_access_key_enc, kopia_repo_password_enc, updated_at,
				custody_attestation_evidence, attested_at, node_ref, generation
		`, credentials.TenantID, credentials.StackID, credentials.NodeRef, credentials.Bucket, credentials.Endpoint,
			credentials.TokenID, credentials.AccessKeyID, secretEncrypted, passwordEncrypted), &stored)
	})
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrStoreEmptying
	}
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("persist managed backup custody: %w", err)
	}
	verified, err := s.decryptRow(stored)
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("verify persisted managed backup custody: %w", err)
	}
	if verified != credentials {
		return CustodyEvidence{}, errors.New("persisted managed backup custody does not match requested binding")
	}
	return evidenceFor(stored), nil
}

func (s *PostgresCustodyStore) Get(ctx context.Context, tenantID, stackID, nodeRef string) (Credentials, error) {
	stored, err := s.loadRow(ctx, tenantID, stackID, nodeRef)
	if err != nil {
		return Credentials{}, err
	}
	return s.decryptRow(stored)
}

// Evidence returns opaque-reference material only after the stored ciphertext
// has been successfully decrypted and structurally verified.
func (s *PostgresCustodyStore) Evidence(ctx context.Context, tenantID, stackID, nodeRef string) (CustodyEvidence, error) {
	stored, err := s.loadRow(ctx, tenantID, stackID, nodeRef)
	if err != nil {
		return CustodyEvidence{}, err
	}
	if _, err := s.decryptRow(stored); err != nil {
		return CustodyEvidence{}, fmt.Errorf("verify managed backup custody: %w", err)
	}
	return evidenceFor(stored), nil
}

// RetainedPassword returns the repository password of a store whose token was
// revoked and whose copies are still kept, or ErrStoreEmptying past the
// deadline of those copies.
func (s *PostgresCustodyStore) RetainedPassword(ctx context.Context, tenantID, stackID, nodeRef string) (string, bool, error) {
	var encrypted string
	var emptying bool
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT kopia_repo_password_enc, COALESCE(wipe_after <= now() + interval '5 minutes', false) FROM stack_backup_stores
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND wiped_at IS NULL AND (token_revoked_at IS NOT NULL OR wipe_after <= now() + interval '5 minutes')`,
			tenantID, stackID, nodeRef).Scan(&encrypted, &emptying)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("load retained backup repository password: %w", err)
	}
	if emptying {
		return "", false, ErrStoreEmptying
	}
	password, err := s.encryptor.Decrypt(encrypted)
	if err != nil {
		return "", false, errors.New("retained backup repository password does not decrypt")
	}
	return password, true, nil
}

// CurrentStoreRef names the store this server of the stack uses now. A restored
// home has a store of its own (see stack_home_restores).
func (s *PostgresCustodyStore) CurrentStoreRef(ctx context.Context, tenantID, stackID, nodeRef string) (string, error) {
	generation := 0
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT generation FROM stack_backup_stores WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3`, tenantID, stackID, nodeRef).Scan(&generation)
	})
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("load managed backup store generation: %w", err)
	}
	return StoreRef(stackID, generation), nil
}

func (s *PostgresCustodyStore) loadRow(ctx context.Context, tenantID, stackID, nodeRef string) (custodyRow, error) {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" {
		return custodyRow{}, fmt.Errorf("%w: tenant id and stack id are required", ErrInvalidCustody)
	}
	var stored custodyRow
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		err := scanCustodyRow(tx.QueryRowContext(ctx, `
			SELECT tenant_id, stack_id, bucket, endpoint, token_id, access_key_id,
				secret_access_key_enc, kopia_repo_password_enc, updated_at,
				custody_attestation_evidence, attested_at, node_ref, generation
			FROM stack_backup_stores
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3 AND token_revoked_at IS NULL AND (wipe_after IS NULL OR wipe_after > now() + interval '5 minutes')
		`, tenantID, stackID, nodeRef), &stored)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrCustodyNotFound
		}
		return err
	})
	if err != nil {
		return custodyRow{}, fmt.Errorf("load managed backup custody: %w", err)
	}
	return stored, nil
}

// RecordAttestation binds one real target-verification result to the current
// custody generation. It refuses stale or mismatched binding/target evidence.
func (s *PostgresCustodyStore) RecordAttestation(ctx context.Context, tenantID, stackID, nodeRef string, verified CustodyEvidence) (CustodyEvidence, error) {
	tenantID, stackID = strings.TrimSpace(tenantID), strings.TrimSpace(stackID)
	if tenantID == "" || stackID == "" || !validEvidenceDigest(verified.AttestationEvidence) || verified.ObservedAt.IsZero() {
		return CustodyEvidence{}, fmt.Errorf("%w: complete verified evidence is required", ErrInvalidCustody)
	}
	var stored custodyRow
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		if err := scanCustodyRow(tx.QueryRowContext(ctx, `
			SELECT tenant_id, stack_id, bucket, endpoint, token_id, access_key_id,
				secret_access_key_enc, kopia_repo_password_enc, updated_at,
				custody_attestation_evidence, attested_at, node_ref, generation
			FROM stack_backup_stores
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
			FOR UPDATE
		`, tenantID, stackID, nodeRef), &stored); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrCustodyNotFound
			}
			return err
		}
		base := evidenceFor(stored)
		if !bytes.Equal(verified.BindingEvidence, base.BindingEvidence) || !bytes.Equal(verified.TargetEvidence, base.TargetEvidence) ||
			verified.ObservedAt.Before(stored.UpdatedAt) || verified.ObservedAt.After(time.Now().UTC().Add(5*time.Minute)) {
			return errors.New("managed backup attestation does not match the current custody generation")
		}
		return scanCustodyRow(tx.QueryRowContext(ctx, `
			UPDATE stack_backup_stores
			SET custody_attestation_evidence = $4, attested_at = $5
			WHERE tenant_id = $1 AND stack_id = $2 AND node_ref = $3
			RETURNING tenant_id, stack_id, bucket, endpoint, token_id, access_key_id,
				secret_access_key_enc, kopia_repo_password_enc, updated_at,
				custody_attestation_evidence, attested_at, node_ref, generation
		`, tenantID, stackID, nodeRef, string(verified.AttestationEvidence), verified.ObservedAt.UTC()), &stored)
	})
	if err != nil {
		return CustodyEvidence{}, fmt.Errorf("record managed backup custody attestation: %w", err)
	}
	if _, err := s.decryptRow(stored); err != nil {
		return CustodyEvidence{}, fmt.Errorf("verify attested managed backup custody: %w", err)
	}
	return evidenceFor(stored), nil
}

type custodyRow struct {
	TenantID, StackID, Bucket, Endpoint, TokenID, AccessKeyID string
	NodeRef                                                   string
	Generation                                                int
	SecretAccessKeyEncrypted, RepositoryPasswordEncrypted     string
	UpdatedAt                                                 time.Time
	AttestationEvidence                                       sql.NullString
	AttestedAt                                                sql.NullTime
}

type rowScanner interface{ Scan(...any) error }

func scanCustodyRow(row rowScanner, destination *custodyRow) error {
	return row.Scan(&destination.TenantID, &destination.StackID, &destination.Bucket,
		&destination.Endpoint, &destination.TokenID, &destination.AccessKeyID,
		&destination.SecretAccessKeyEncrypted, &destination.RepositoryPasswordEncrypted,
		&destination.UpdatedAt, &destination.AttestationEvidence, &destination.AttestedAt,
		&destination.NodeRef, &destination.Generation)
}

func (s *PostgresCustodyStore) decryptRow(row custodyRow) (Credentials, error) {
	if !auth.IsEncrypted(row.SecretAccessKeyEncrypted) || !auth.IsEncrypted(row.RepositoryPasswordEncrypted) {
		return Credentials{}, errors.New("managed backup custody contains plaintext or unsupported ciphertext")
	}
	secret, err := s.encryptor.Decrypt(row.SecretAccessKeyEncrypted)
	if err != nil {
		return Credentials{}, err
	}
	password, err := s.encryptor.Decrypt(row.RepositoryPasswordEncrypted)
	if err != nil {
		return Credentials{}, err
	}
	credentials := Credentials{TenantID: row.TenantID, StackID: row.StackID, NodeRef: row.NodeRef, Bucket: row.Bucket,
		Endpoint: row.Endpoint, TokenID: row.TokenID, AccessKeyID: row.AccessKeyID,
		SecretAccessKey: secret, RepositoryPassword: password}
	if err := validateCredentials(credentials); err != nil {
		return Credentials{}, err
	}
	return credentials, nil
}

// LegacyStackKeyStands reports whether a unique index over exactly
// (tenant_id, stack_id) — valid, without predicate, in the current schema —
// still stands on the named backup table: the state before the contract
// step, in which a second store row for one stack cannot exist. The catalog
// is readable by every role, so the check needs no tenant scope and decides
// by the real database state, before and after contract. This is the one
// shared catalog question; the schedule store (backupjobs) asks it through
// the same function inside its transaction.
func LegacyStackKeyStands(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, table string) (bool, error) {
	if table != "stack_backup_stores" && table != "stack_backup_schedules" && table != "stack_backup_usage" {
		return false, fmt.Errorf("%w: unknown backup table %q", ErrInvalidCustody, table)
	}
	var stands bool
	err := q.QueryRowContext(ctx, legacyStackKeyQuery, table).Scan(&stands)
	if err != nil {
		return false, fmt.Errorf("inspect backup store key contract: %w", err)
	}
	return stands, nil
}

// LegacyStackKeyStands implements the shared catalog question on this store.
func (s *PostgresCustodyStore) LegacyStackKeyStands(ctx context.Context, table string) (bool, error) {
	return LegacyStackKeyStands(ctx, s.db, table)
}

// legacyStackKeyQuery finds a valid, predicate-free unique index over
// exactly (tenant_id, stack_id) on $1 in the current schema.
const legacyStackKeyQuery = `
	SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_index i
		JOIN pg_catalog.pg_class t ON t.oid = i.indrelid
		WHERE t.relname = $1
			AND t.relnamespace = (SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = current_schema())
			AND i.indisunique AND i.indisvalid AND i.indpred IS NULL AND i.indnatts = 2
			AND (SELECT string_agg(a.attname, ',' ORDER BY k.ord)
				FROM pg_catalog.unnest(i.indkey) WITH ORDINALITY AS k(attnum, ord)
				JOIN pg_catalog.pg_attribute a ON a.attrelid = t.oid AND a.attnum = k.attnum)
			= 'tenant_id,stack_id')`

// StoreNodes lists the server node refs that have a store row for one stack
// (empty for its one server), in node order.
func (s *PostgresCustodyStore) StoreNodes(ctx context.Context, tenantID, stackID string) ([]string, error) {
	return s.storeNodes(ctx, tenantID, stackID, false)
}

// UnwipedStoreNodes lists the nodes whose store still holds its copies, also
// when its token is already revoked.
func (s *PostgresCustodyStore) UnwipedStoreNodes(ctx context.Context, tenantID, stackID string) ([]string, error) {
	return s.storeNodes(ctx, tenantID, stackID, true)
}

func (s *PostgresCustodyStore) storeNodes(ctx context.Context, tenantID, stackID string, unwipedOnly bool) ([]string, error) {
	var nodes []string
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT node_ref FROM stack_backup_stores
			WHERE tenant_id = $1 AND stack_id = $2 AND (NOT $3 OR wiped_at IS NULL) ORDER BY node_ref
		`, tenantID, stackID, unwipedOnly)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var node string
			if err := rows.Scan(&node); err != nil {
				return err
			}
			nodes = append(nodes, node)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("list managed backup store nodes: %w", err)
	}
	return nodes, nil
}

func (s *PostgresCustodyStore) withTenant(ctx context.Context, tenantID string, fn func(*sql.Tx) error) error {
	tx, err := tenantcontext.Database(ctx, s.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return fmt.Errorf("set tenant context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func normalizeCredentials(value Credentials) Credentials {
	value.TenantID = strings.TrimSpace(value.TenantID)
	value.StackID = strings.TrimSpace(value.StackID)
	value.NodeRef = strings.TrimSpace(value.NodeRef)
	value.Bucket = strings.TrimSpace(value.Bucket)
	value.Endpoint = strings.TrimSpace(value.Endpoint)
	value.TokenID = strings.TrimSpace(value.TokenID)
	value.AccessKeyID = strings.TrimSpace(value.AccessKeyID)
	return value
}

func validateCredentials(value Credentials) error {
	if value.TenantID == "" || value.StackID == "" || value.Bucket == "" || value.TokenID == "" ||
		value.AccessKeyID == "" || value.SecretAccessKey == "" || value.RepositoryPassword == "" {
		return fmt.Errorf("%w: all identity and credential fields are required", ErrInvalidCustody)
	}
	parsed, err := url.Parse(value.Endpoint)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("%w: endpoint must be an authority-only HTTPS URL", ErrInvalidCustody)
	}
	return nil
}

func evidenceFor(row custodyRow) CustodyEvidence {
	digest := func(parts ...string) []byte {
		sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
		return []byte(fmt.Sprintf("sha256:%x", sum))
	}
	evidence := CustodyEvidence{
		BindingEvidence: digest(row.TenantID, row.StackID, row.NodeRef, row.UpdatedAt.UTC().Format(time.RFC3339Nano)),
		TargetEvidence:  digest(row.Bucket, row.Endpoint, row.TokenID, row.AccessKeyID, row.SecretAccessKeyEncrypted, row.RepositoryPasswordEncrypted),
		ObservedAt:      row.UpdatedAt.UTC(),
	}
	if row.AttestationEvidence.Valid && row.AttestedAt.Valid && validEvidenceDigest([]byte(row.AttestationEvidence.String)) {
		evidence.AttestationEvidence = []byte(row.AttestationEvidence.String)
		evidence.ObservedAt = row.AttestedAt.Time.UTC()
	}
	return evidence
}

func validEvidenceDigest(value []byte) bool {
	text := string(value)
	if len(text) != len("sha256:")+64 || !strings.HasPrefix(text, "sha256:") {
		return false
	}
	for _, character := range strings.TrimPrefix(text, "sha256:") {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}
