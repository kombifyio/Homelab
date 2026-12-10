// Package diskcustody keeps the control-plane state that used to live only on
// the instance's data disk in the runtime database, so a deploy can start the
// new instance before the old one stops (kombify-Techstack-6vse8): the
// managed-target SSH host-key pins and the stacks' managed spec files.
package diskcustody

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/unifier"
)

const (
	pinSourceObserved   = "observed"
	pinSourceDiskImport = "disk_import"

	specSourceWrite      = "write"
	specSourceDiskImport = "disk_import"

	specOperationTimeout = 30 * time.Second
)

// errStackTenantDirectoryPending reports that the tenant directory of the
// stacks table (migration 207) does not exist yet. The import then falls
// back to the directory it had, so a binary that runs before its migration
// keeps its previous behavior instead of failing the boot.
var errStackTenantDirectoryPending = errors.New("stack tenant directory is not rolled out yet")

// routinePending maps missing migration-207 tables or routines (42P01 / 42883)
// to the caller's pending sentinel, scoped to the specific migration-207 calls.
func routinePending(err error, pending error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "42883") {
		return fmt.Errorf("%w: %s", pending, pgErr.Message)
	}
	return err
}

// listStackTenantDirectory pages the tenant directory of the stacks table
// (migration 207), mapping 42P01/42883 to errStackTenantDirectoryPending so
// pre-207 databases fall back to the drift-schedule directory.
func listStackTenantDirectory(ctx context.Context, pool *sql.DB) ([]string, error) {
	tenants, err := pageTenants(ctx, pool, `SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`)
	if err != nil {
		return nil, routinePending(err, errStackTenantDirectoryPending)
	}
	return tenants, nil
}

type controlPlaneArchiveDigest struct {
	OtherVersions int
	ContentSHA256 string
	ByteSize      int64
	HasMatch      bool
}

// readControlPlaneArchiveDigest queries the bounded SECURITY DEFINER digest
// routine (migration 207) so runtime roles verify archived control-plane and
// remainder files without holding SELECT on control_plane_disk_archive.content.
func readControlPlaneArchiveDigest(ctx context.Context, pool *sql.DB, source, digest string) (controlPlaneArchiveDigest, error) {
	var out controlPlaneArchiveDigest
	var matchedSHA sql.NullString
	var byteSize sql.NullInt64
	var archivedAt sql.NullTime
	err := pool.QueryRowContext(ctx,
		`SELECT other_versions, content_sha256, byte_size, archived_at
		 FROM public.techstack_control_plane_disk_archive_digest($1, $2)`,
		source, digest,
	).Scan(&out.OtherVersions, &matchedSHA, &byteSize, &archivedAt)
	if err != nil {
		return out, err
	}
	if matchedSHA.Valid && byteSize.Valid {
		out.ContentSHA256 = matchedSHA.String
		out.ByteSize = byteSize.Int64
		out.HasMatch = true
	}
	return out, nil
}

// HostKeyPins is the runtime_host_key_pins table: one pin per normalized
// host:port, never overwritten by the runtime. A pin is bound to the managed
// lease that took it and retired by the database once that lease's provider
// resources are proven absent (migration 176).
type HostKeyPins struct {
	DB *sql.DB
}

var _ jobs.RuntimeHostKeyPinBackend = HostKeyPins{}

// LoadPins returns every pin.
func (p HostKeyPins) LoadPins(ctx context.Context) (map[string]string, error) {
	if p.DB == nil {
		return nil, errors.New("host key pin database is not configured")
	}
	rows, err := p.DB.QueryContext(ctx, `SELECT address, fingerprint FROM runtime_host_key_pins`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	pins := map[string]string{}
	for rows.Next() {
		var address, fingerprint string
		if err := rows.Scan(&address, &fingerprint); err != nil {
			return nil, err
		}
		pins[address] = fingerprint
	}
	return pins, rows.Err()
}

// LookupPin returns the pin of one address.
func (p HostKeyPins) LookupPin(ctx context.Context, address string) (string, bool, error) {
	if p.DB == nil {
		return "", false, errors.New("host key pin database is not configured")
	}
	var fingerprint string
	err := p.DB.QueryRowContext(ctx, `SELECT fingerprint FROM runtime_host_key_pins WHERE address = $1`, address).Scan(&fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return fingerprint, true, nil
}

// PinFirst stores an observed pin unless the address already has one and
// returns the pin that holds. A bound pin is written in the lease's tenant
// scope with the lease in app.runtime_host_key_lease; the admit trigger of
// migration 176 keeps the binding only for that tenant's lease recording the
// pinned host and refuses a lease already proven absent.
func (p HostKeyPins) PinFirst(ctx context.Context, address, fingerprint string, binding jobs.RuntimeHostKeyBinding) (string, error) {
	if p.DB == nil {
		return "", errors.New("host key pin database is not configured")
	}
	if binding.TenantID == "" || binding.LeaseID == "" {
		slog.Default().Warn("runtime_host_key_pin_unbound", "address", address, "reason", "no managed lease")
		return p.pinFirst(ctx, address, fingerprint, pinSourceObserved)
	}
	tx, err := db.BeginTenantTransaction(ctx, p.DB, binding.TenantID)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.runtime_host_key_lease', $1, true)`, binding.LeaseID); err != nil {
		_ = tx.Rollback()
		return "", err
	}
	inserted, err := tx.ExecContext(ctx, `INSERT INTO runtime_host_key_pins (address, fingerprint, source)
		VALUES ($1, $2, $3) ON CONFLICT (address) DO NOTHING`, address, fingerprint, pinSourceObserved)
	if err != nil {
		_ = tx.Rollback()
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if rows, _ := inserted.RowsAffected(); rows == 1 {
		p.warnUnbound(ctx, address, binding)
	}
	pinned, ok, err := p.LookupPin(ctx, address)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("host key pin for %s was not stored", address)
	}
	return pinned, nil
}

// warnUnbound reports a new pin the database stored without its lease: it
// does not retire with the lease, so a recycled address would refuse the next
// server again.
func (p HostKeyPins) warnUnbound(ctx context.Context, address string, binding jobs.RuntimeHostKeyBinding) {
	var bound bool
	err := p.DB.QueryRowContext(ctx, `SELECT lease_binding IS NOT NULL FROM runtime_host_key_pins WHERE address = $1`, address).Scan(&bound)
	if err != nil || bound {
		return
	}
	slog.Default().Warn("runtime_host_key_pin_unbound", "address", address, "tenant_id", binding.TenantID, "lease_id", binding.LeaseID)
}

// RetiredPins returns the candidate addresses whose given fingerprint the
// database retired.
func (p HostKeyPins) RetiredPins(ctx context.Context, candidates map[string]string) (map[string]bool, error) {
	retired := map[string]bool{}
	if len(candidates) == 0 {
		return retired, nil
	}
	if p.DB == nil {
		return nil, errors.New("host key pin database is not configured")
	}
	addresses := make([]string, 0, len(candidates))
	fingerprints := make([]string, 0, len(candidates))
	for address, fingerprint := range candidates {
		addresses = append(addresses, address)
		fingerprints = append(fingerprints, fingerprint)
	}
	rows, err := p.DB.QueryContext(ctx, `SELECT DISTINCT retired.address
		FROM runtime_host_key_pin_retirements AS retired
		JOIN unnest($1::text[], $2::text[]) AS candidate(address, fingerprint)
		  ON candidate.address = retired.address AND candidate.fingerprint = retired.fingerprint`,
		addresses, fingerprints)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var address string
		if err := rows.Scan(&address); err != nil {
			return nil, err
		}
		retired[address] = true
	}
	return retired, rows.Err()
}

func (p HostKeyPins) pinFirst(ctx context.Context, address, fingerprint, source string) (string, error) {
	if p.DB == nil {
		return "", errors.New("host key pin database is not configured")
	}
	if _, err := p.DB.ExecContext(ctx, `INSERT INTO runtime_host_key_pins (address, fingerprint, source)
		VALUES ($1, $2, $3) ON CONFLICT (address) DO NOTHING`, address, fingerprint, source); err != nil {
		return "", err
	}
	pinned, ok, err := p.LookupPin(ctx, address)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("host key pin for %s was not stored", address)
	}
	return pinned, nil
}

// SpecFiles is the tenant-isolated stack_spec_files table. Content is sealed
// at rest (sealing.go); callers write and read the plain file bytes.
type SpecFiles struct {
	DB *sql.DB
}

var _ jobs.SpecFileStore = SpecFiles{}

// SpecFiles binds one stack's custody.
func (s SpecFiles) SpecFiles(tenantID, stackID string) unifier.SpecFileMirror {
	return stackSpecFiles{db: s.DB, tenantID: strings.TrimSpace(tenantID), stackID: strings.TrimSpace(stackID)}
}

type stackSpecFiles struct {
	db       *sql.DB
	tenantID string
	stackID  string
}

func (s stackSpecFiles) withTenant(fn func(context.Context, *sql.Tx) error) error {
	if s.db == nil {
		return errors.New("spec file database is not configured")
	}
	if s.tenantID == "" || s.stackID == "" {
		return errors.New("spec file custody requires tenant and stack")
	}
	ctx, cancel := context.WithTimeout(context.Background(), specOperationTimeout)
	defer cancel()
	tx, err := db.BeginTenantTransaction(ctx, s.db, s.tenantID)
	if err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

var ErrStackDeleted = errors.New("diskcustody: stack deleted or not found")

func (s stackSpecFiles) PutSpecFile(filename string, data []byte) error {
	if !unifier.IsManagedSpecFilename(filename) {
		return fmt.Errorf("unsupported managed spec filename %q", filename)
	}
	sealed, err := sealContent(custodyEncryptor(), data)
	if err != nil {
		return fmt.Errorf("seal spec file %s: %w", filename, err)
	}
	// The sha256 column is the plaintext digest. A row that still holds
	// plaintext from before sealing is replaced by its sealed copy even when
	// the file did not change.
	return s.withTenant(func(ctx context.Context, tx *sql.Tx) error {
		if err := lockLiveStack(ctx, tx, s.tenantID, s.stackID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrStackDeleted
			}
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO stack_spec_files (tenant_id, stack_id, filename, content, sha256, source)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (tenant_id, stack_id, filename) DO UPDATE
			SET content = EXCLUDED.content, sha256 = EXCLUDED.sha256, source = EXCLUDED.source, updated_at = now()
			WHERE stack_spec_files.sha256 IS DISTINCT FROM EXCLUDED.sha256
			   OR substring(stack_spec_files.content FROM 1 FOR 7) IS DISTINCT FROM `+sealedPrefixSQL,
			s.tenantID, s.stackID, filename, sealed, sha256Hex(data), specSourceWrite)
		return err
	})
}

// Serialize custody writes with deletion so a deleted stack cannot regain files.
func lockLiveStack(ctx context.Context, tx *sql.Tx, tenantID, stackID string) error {
	var id string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM stacks WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL FOR UPDATE`, tenantID, stackID).Scan(&id); err != nil {
		return fmt.Errorf("lock live stack for custody: %w", err)
	}
	return nil
}

func (s stackSpecFiles) LoadSpecFiles() (map[string][]byte, error) {
	files := map[string][]byte{}
	err := s.withTenant(func(ctx context.Context, tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT filename, content, sha256 FROM stack_spec_files
			WHERE tenant_id = $1 AND stack_id = $2`, s.tenantID, s.stackID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var filename, digest string
			var stored []byte
			if err := rows.Scan(&filename, &stored, &digest); err != nil {
				return err
			}
			content, err := openContent(custodyEncryptor(), stored)
			if err != nil {
				return fmt.Errorf("open stack spec file %s: %w", filename, err)
			}
			if sha256Hex(content) != digest {
				return fmt.Errorf("stack spec file %s does not match its recorded digest", filename)
			}
			files[filename] = content
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
