package diskcustody

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/db"
)

const (
	// resealSpecBatch and resealArchiveBatch bound the rows one transaction
	// holds in memory; archive rows carry whole files.
	resealSpecBatch    = 50
	resealArchiveBatch = 10
	// maxResealRowsPerBoot bounds one boot pass. Rows it leaves are sealed by
	// the next boot: the pass is idempotent.
	maxResealRowsPerBoot = 20000
	resealBatchTimeout   = 30 * time.Second
)

// ResealReport counts one boot pass of ResealPlaintext. It carries counts
// only, never content.
type ResealReport struct {
	Tenants            int
	SpecFilesSealed    int
	StackArchiveSealed int
	JobTokensSealed    int
	// Contended counts tenant tables left for the next boot after a full
	// batch sealed nothing.
	Contended int
	// Bounded is true when the pass stopped at maxResealRowsPerBoot; the next
	// boot continues.
	Bounded bool
	Errors  int
}

func (r ResealReport) sealed() int {
	return r.SpecFilesSealed + r.StackArchiveSealed + r.JobTokensSealed
}

// ResealPlaintext seals, in place, every tenant row written in plaintext
// before sealing at rest (platform-scsolm): stack_spec_files and
// stack_disk_archive content, and the registration token of jobs.result_json.
// It works per tenant through the tenant transaction (FORCE RLS keeps each
// tenant's rows to that tenant). Only the application holds the key, so no
// governed SQL operation can do this. control_plane_disk_archive is not
// resealed: the application role may only insert there, so its plaintext
// rows are deleted by a governed scrub and the disk import archives the
// files again, sealed.
//
// It runs once per boot and is idempotent: a row is selected and updated only
// while its value lacks the enc:v1 marker. A spec or archive row keeps its
// plaintext sha256 and byte_size becomes the sealed length. Concurrent
// instances skip rows another one holds. Without a key it seals nothing and
// says so.
func ResealPlaintext(ctx context.Context, pool *sql.DB, log *slog.Logger) (ResealReport, error) {
	var report ResealReport
	if log == nil {
		log = slog.Default()
	}
	if pool == nil {
		return report, errors.New("disk custody reseal requires the runtime database")
	}
	enc := custodyEncryptor()
	if enc == nil {
		log.Warn("disk_custody_reseal_skipped", "reason", "no content key; set HOMELAB_ENCRYPTION_KEY")
		return report, nil
	}
	var errs []error
	tenants, err := listTenants(ctx, pool)
	if err != nil {
		errs = append(errs, fmt.Errorf("tenants: %w", err))
	}
	report.Tenants = len(tenants)
	for _, tenantID := range tenants {
		if report.sealed() >= maxResealRowsPerBoot {
			report.Bounded = true
			break
		}
		if err := resealTenantTable(ctx, pool, enc, tenantID, specFilesReseal, &report.SpecFilesSealed, &report); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s spec files: %w", tenantID, err))
		}
		if err := resealTenantTable(ctx, pool, enc, tenantID, stackArchiveReseal, &report.StackArchiveSealed, &report); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s stack archive: %w", tenantID, err))
		}
		if err := resealTenantTable(ctx, pool, enc, tenantID, jobTokensReseal, &report.JobTokensSealed, &report); err != nil {
			errs = append(errs, fmt.Errorf("tenant %s job tokens: %w", tenantID, err))
		}
	}
	report.Errors = len(errs)
	log.Info("disk_custody_reseal",
		"tenants", report.Tenants,
		"spec_files_sealed", report.SpecFilesSealed,
		"stack_archive_sealed", report.StackArchiveSealed,
		"jobs_tokens_sealed", report.JobTokensSealed,
		"contended", report.Contended,
		"bounded", report.Bounded,
		"errors", report.Errors,
	)
	return report, errors.Join(errs...)
}

// tenantReseal names one tenant table's row key and how a sealed row is
// written back.
type tenantReseal struct {
	selectSQL string
	updateSQL string
	batch     int
}

// Each select returns stack_id, two key columns and content; each update
// takes tenant, stack, both keys and the sealed content.
var specFilesReseal = tenantReseal{
	selectSQL: `SELECT stack_id, filename, ''::text, content FROM stack_spec_files
		WHERE tenant_id = $1 AND substring(content FROM 1 FOR 7) IS DISTINCT FROM ` + sealedPrefixSQL + `
		ORDER BY stack_id, filename LIMIT $2 FOR UPDATE SKIP LOCKED`,
	updateSQL: `UPDATE stack_spec_files SET content = $5
		WHERE tenant_id = $1 AND stack_id = $2 AND filename = $3 AND $4::text = ''
		  AND substring(content FROM 1 FOR 7) IS DISTINCT FROM ` + sealedPrefixSQL,
	batch: resealSpecBatch,
}

var stackArchiveReseal = tenantReseal{
	selectSQL: `SELECT stack_id, relative_path, sha256, content FROM stack_disk_archive
		WHERE tenant_id = $1 AND substring(content FROM 1 FOR 7) IS DISTINCT FROM ` + sealedPrefixSQL + `
		ORDER BY stack_id, relative_path, sha256 LIMIT $2 FOR UPDATE SKIP LOCKED`,
	updateSQL: `UPDATE stack_disk_archive SET content = $5, byte_size = octet_length($5::bytea)
		WHERE tenant_id = $1 AND stack_id = $2 AND relative_path = $3 AND sha256 = $4
		  AND substring(content FROM 1 FOR 7) IS DISTINCT FROM ` + sealedPrefixSQL,
	batch: resealArchiveBatch,
}

// jobPlaintextTokenSQL selects a jobs row whose top-level registration token
// is a plaintext string. A running job is left alone: the row update moves
// updated_at, which the stale-execution reclaim reads, and its next result
// write seals the token anyway.
const jobPlaintextTokenSQL = `state <> 'running'
		  AND jsonb_typeof(result_json -> 'registration_token') = 'string'
		  AND result_json ->> 'registration_token' <> ''
		  AND left(result_json ->> 'registration_token', 7) <> 'enc:v1:'`

// The jobs row key is its id; the token travels as its UTF-8 bytes.
var jobTokensReseal = tenantReseal{
	selectSQL: `SELECT COALESCE(stack_id, ''), id, ''::text, convert_to(result_json ->> 'registration_token', 'UTF8') FROM jobs
		WHERE tenant_id = $1 AND ` + jobPlaintextTokenSQL + `
		ORDER BY id LIMIT $2 FOR UPDATE SKIP LOCKED`,
	updateSQL: `UPDATE jobs SET result_json = jsonb_set(result_json, '{registration_token}', to_jsonb(convert_from($5, 'UTF8')))
		WHERE tenant_id = $1 AND COALESCE(stack_id, '') = $2 AND id = $3 AND $4::text = ''
		  AND ` + jobPlaintextTokenSQL,
	batch: resealSpecBatch,
}

// resealTenantTable seals one tenant's plaintext rows of one table, a bounded
// batch per transaction, until none is left or the boot bound is reached.
func resealTenantTable(ctx context.Context, pool *sql.DB, enc *auth.SecretEncryptor, tenantID string, table tenantReseal, sealed *int, report *ResealReport) error {
	for report.sealed() < maxResealRowsPerBoot {
		n, more, err := resealTenantBatch(ctx, pool, enc, tenantID, table)
		if err != nil {
			return err
		}
		*sealed += n
		if !more {
			return nil
		}
		if n == 0 {
			// A full batch that sealed nothing (its rows changed under the
			// pass, e.g. sealed by a concurrent instance): leave the rest of
			// this tenant's table to the next boot and move on.
			report.Contended++
			return nil
		}
	}
	report.Bounded = true
	return nil
}

// resealTenantBatch seals one batch and reports whether more rows may follow.
func resealTenantBatch(ctx context.Context, pool *sql.DB, enc *auth.SecretEncryptor, tenantID string, table tenantReseal) (int, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, resealBatchTimeout)
	defer cancel()
	tx, err := db.BeginTenantTransaction(ctx, pool, tenantID)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	type row struct {
		stackID, key, key2 string
		content            []byte
	}
	rows, err := tx.QueryContext(ctx, table.selectSQL, tenantID, table.batch)
	if err != nil {
		return 0, false, err
	}
	var batch []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.stackID, &r.key, &r.key2, &r.content); err != nil {
			_ = rows.Close()
			return 0, false, err
		}
		batch = append(batch, r)
	}
	iterErr := rows.Err()
	if closeErr := rows.Close(); iterErr != nil || closeErr != nil {
		return 0, false, errors.Join(iterErr, closeErr)
	}
	sealedRows := 0
	for _, r := range batch {
		sealed, err := sealContent(enc, r.content)
		if err != nil {
			return 0, false, err
		}
		result, err := tx.ExecContext(ctx, table.updateSQL, tenantID, r.stackID, r.key, r.key2, sealed)
		if err != nil {
			return 0, false, err
		}
		if n, _ := result.RowsAffected(); n > 0 {
			sealedRows++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return sealedRows, len(batch) == table.batch, nil
}
