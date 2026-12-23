package diskcustody

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/unifier"
)

// The control-plane files of the data directory that hold no tenant data.
// Monitoring history and runtime logs are history only and are not copied;
// the agent CA is unused while agent gRPC is off and its private key never
// leaves the disk. accountForRemainder covers the rest: stacks no tenant owns,
// legacy directories and entries this import does not know.
const (
	hostKeyFile    = "runtime-host-keys.json"
	knownHostsFile = "known_hosts"
	stacksDir      = "stacks"
	instanceFile   = "instance.json"
	enrollmentFile = "enrollment.json"
)

// ImportReport is the evidence of one import: what the disk holds and what
// the database holds for the same items afterwards.
type ImportReport struct {
	DataDir string

	HostKeyFileSHA256 string
	HostKeyPins       int
	HostKeyImported   int
	HostKeyMatching   int
	// HostKeyRetired counts disk pins the database retired: their managed
	// server is proven gone, so they are not imported again.
	HostKeyRetired   int
	HostKeyConflicts []string

	StacksOnDisk         int
	StacksDeletedSkipped int
	StacksMapped         int
	StackFilesOnDisk     int // managed spec files of mapped stacks
	StackFilesImported   int
	StackFilesMatching   int
	StackArchiveFiles    int // every regular file of mapped stacks
	StackArchiveBytes    int64
	StackArchiveMatch    int
	// StacksOrphaned name a tenant (spec metadata) under which no stacks row
	// exists: the stack was deleted. StacksUnresolved carry no tenant the
	// database confirms.
	StacksOrphaned   []string
	StacksUnresolved []string

	ArchiveFiles    int
	ArchiveBytes    int64
	ArchiveMatching int

	// StacksUnownedWithFiles names the unresolved and orphaned stacks that hold
	// any file but provider plugins (UnownedFiles, UnownedBytes): a live stack
	// may hide there, and only a tenant-scoped row is restored. Every file of
	// such a stack is copied into the tenant-free archive, so the disk's
	// content survives the disk; the managed spec files are counted
	// separately (UnownedSpecFiles, read back as UnownedSpecMatching).
	StacksUnownedWithFiles []string
	UnownedFiles           int
	UnownedBytes           int64
	// UnownedMatching counts the archived copies of an unowned stack's files
	// that were read back byte for byte.
	UnownedMatching     int
	UnownedSpecFiles    int
	UnownedSpecMatching int

	// LegacyFiles and LegacyBytes count what the legacy directories still hold
	// (copied into the tenant-free archive; LegacyMatching names the copies
	// read back byte for byte). UnknownEntries are top-level entries this
	// import does not know.
	LegacyFiles    int
	LegacyBytes    int64
	LegacyMatching int
	LegacyListing  string
	UnknownEntries []string

	// SealSkipped counts files not stored because the installation has no
	// content key (HOMELAB_ENCRYPTION_KEY): custody never writes plaintext,
	// so the import stays incomplete until the key is set.
	SealSkipped int

	Errors int

	ArchiveConflicts []string
	ManifestSHA256   string
	ManifestMatching bool
	Manifest         []ManifestEntry

	// ArchiveOpened counts, in a verification only, the tenant-free archive
	// rows proven readable: the row is byte-identical to the sealed copy of the
	// disk file, and opening that copy yields the file.
	ArchiveOpened int
	// Unmatched names, in a verification only, the disk files whose current
	// bytes have no verified archive copy.
	Unmatched  []string
	verifyOnly bool
}

// Import copies the durable data-directory items into the runtime database.
// Existing pins and file bytes win; unchanged plaintext archive files are
// upgraded to sealed storage. A disagreeing pin is reported as a conflict.
// It is safe to run on every boot while a disk is still mounted.
func Import(ctx context.Context, pool *sql.DB, dataDir string, log *slog.Logger) (ImportReport, error) {
	return inspect(ctx, pool, dataDir, log, false)
}

// Verify compares the current disk with durable custody without writing either.
// A missing source directory is an error, never proof of an empty disk.
func Verify(ctx context.Context, pool *sql.DB, dataDir string, log *slog.Logger) (ImportReport, error) {
	return inspect(ctx, pool, dataDir, log, true)
}

func inspect(ctx context.Context, pool *sql.DB, dataDir string, log *slog.Logger, verifyOnly bool) (ImportReport, error) {
	report := ImportReport{DataDir: dataDir, verifyOnly: verifyOnly}
	if pool == nil {
		return report, errors.New("disk custody import requires the runtime database")
	}
	if strings.TrimSpace(dataDir) == "" {
		return report, errors.New("disk custody requires a source directory")
	}
	if info, err := os.Lstat(dataDir); err != nil || !info.IsDir() {
		return report, fmt.Errorf("disk custody source must be an existing directory: %s", dataDir)
	}
	if log == nil {
		log = slog.Default()
	}
	logInventory(dataDir, log)
	var errs []error
	if err := importHostKeys(ctx, pool, dataDir, &report); err != nil {
		errs = append(errs, fmt.Errorf("host key pins: %w", err))
	}
	if err := archiveControlPlaneFiles(ctx, pool, dataDir, &report); err != nil {
		errs = append(errs, fmt.Errorf("archive: %w", err))
	}
	if err := importStacks(ctx, pool, dataDir, &report); err != nil {
		errs = append(errs, fmt.Errorf("stacks: %w", err))
	}
	if err := accountForRemainder(ctx, pool, dataDir, &report); err != nil {
		errs = append(errs, fmt.Errorf("remainder: %w", err))
	}
	report.Errors = len(errs)
	if err := archiveManifest(ctx, pool, &report); err != nil {
		errs = append(errs, fmt.Errorf("manifest: %w", err))
	}
	report.Errors = len(errs)
	sort.Strings(report.Unmatched)
	log.Info("disk_custody_import",
		"data_dir", dataDir,
		"host_key_file_sha256", report.HostKeyFileSHA256,
		"host_key_pins", report.HostKeyPins,
		"host_key_imported", report.HostKeyImported,
		"host_key_matching", report.HostKeyMatching,
		"host_key_retired", report.HostKeyRetired,
		"host_key_conflicts", strings.Join(report.HostKeyConflicts, ","),
		"stacks_on_disk", report.StacksOnDisk,
		"stacks_mapped", report.StacksMapped,
		"stacks_deleted_skipped", report.StacksDeletedSkipped,
		"stack_files_on_disk", report.StackFilesOnDisk,
		"stack_files_imported", report.StackFilesImported,
		"stack_files_matching", report.StackFilesMatching,
		"stack_archive_files", report.StackArchiveFiles,
		"stack_archive_bytes", report.StackArchiveBytes,
		"stack_archive_matching", report.StackArchiveMatch,
		"stacks_orphaned_n", len(report.StacksOrphaned),
		"stacks_orphaned", strings.Join(capNames(report.StacksOrphaned), ","),
		"stacks_unresolved_n", len(report.StacksUnresolved),
		"stacks_unresolved", strings.Join(capNames(report.StacksUnresolved), ","),
		"archive_files", report.ArchiveFiles,
		"archive_bytes", report.ArchiveBytes,
		"archive_matching", report.ArchiveMatching,
		"unowned_spec_files", report.UnownedSpecFiles,
		"unowned_spec_matching", report.UnownedSpecMatching,
		"stacks_unowned_with_files_n", len(report.StacksUnownedWithFiles),
		"stacks_unowned_with_files", strings.Join(capNames(report.StacksUnownedWithFiles), ","),
		"unowned_files", report.UnownedFiles,
		"unowned_bytes", report.UnownedBytes,
		"unowned_matching", report.UnownedMatching,
		"legacy_files", report.LegacyFiles,
		"legacy_bytes", report.LegacyBytes,
		"legacy_matching", report.LegacyMatching,
		"legacy_listing", report.LegacyListing,
		"unknown_entries", strings.Join(capNames(report.UnknownEntries), ","),
		"seal_skipped", report.SealSkipped,
		"errors", report.Errors,
		"manifest_sha256", report.ManifestSHA256,
		"manifest_matching", report.ManifestMatching,
		"archive_conflicts", strings.Join(capNames(report.ArchiveConflicts), ","),
		"verify_only", verifyOnly,
		"archive_opened", report.ArchiveOpened,
		"unmatched_n", len(report.Unmatched),
		"unmatched", strings.Join(capNames(report.Unmatched), ","),
		"archived_not_imported", report.UnownedMatching+report.LegacyMatching,
		"complete", report.Complete(),
	)
	if report.SealSkipped > 0 {
		log.Warn("disk_custody_import_unsealed_skipped",
			"files", report.SealSkipped,
			"reason", "no content key; set HOMELAB_ENCRYPTION_KEY, nothing is archived as plaintext")
	}
	return report, errors.Join(errs...)
}

// Complete requires byte-verified custody, including a durable manifest. Unowned
// and legacy files are archived, not admitted as live tenant state. Deleted
// stacks remain fenced from import; their remaining disk trees prevent detach.
func (r ImportReport) Complete() bool {
	return r.Errors == 0 && len(r.HostKeyConflicts) == 0 && r.HostKeyMatching+r.HostKeyRetired == r.HostKeyPins &&
		r.StackFilesMatching == r.StackFilesOnDisk && r.StackArchiveMatch == r.StackArchiveFiles &&
		r.ArchiveMatching == r.ArchiveFiles && r.UnownedMatching == r.UnownedFiles &&
		r.UnownedSpecMatching == r.UnownedSpecFiles &&
		r.LegacyMatching == r.LegacyFiles && r.StacksDeletedSkipped == 0 &&
		len(r.UnknownEntries) == 0 && len(r.ArchiveConflicts) == 0 && r.SealSkipped == 0 && r.ManifestMatching
}

// capNames bounds a name list written to one log line.
func capNames(names []string) []string {
	if len(names) <= legacyListLimit {
		return names
	}
	return append(append([]string{}, names[:legacyListLimit]...), fmt.Sprintf("...+%d", len(names)-legacyListLimit))
}

func logInventory(dataDir string, log *slog.Logger) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		log.Info("disk_custody_inventory", "data_dir", dataDir, "error", err.Error())
		return
	}
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		files, bytes := treeSize(filepath.Join(dataDir, entry.Name()))
		parts = append(parts, fmt.Sprintf("%s:%d:%d", entry.Name(), files, bytes))
	}
	log.Info("disk_custody_inventory", "data_dir", dataDir, "entries", strings.Join(parts, " "))
}

func treeSize(root string) (int, int64) {
	files, total := 0, int64(0)
	_ = filepath.WalkDir(root, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		if info, infoErr := entry.Info(); infoErr == nil {
			files++
			total += info.Size()
		}
		return nil
	})
	return files, total
}

func importHostKeys(ctx context.Context, pool *sql.DB, dataDir string, report *ImportReport) error {
	path := filepath.Join(dataDir, hostKeyFile)
	raw, err := os.ReadFile(path) // #nosec G304 -- fixed name in the data directory.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	report.HostKeyFileSHA256 = sha256Hex(raw)
	pins, err := jobs.ReadRuntimeHostKeyPinFile(path)
	if err != nil {
		return err
	}
	report.HostKeyPins = len(pins)
	store := HostKeyPins{DB: pool}
	before, err := store.LoadPins(ctx)
	if err != nil {
		return err
	}
	retired, err := store.RetiredPins(ctx, pins)
	if err != nil {
		return err
	}
	addresses := make([]string, 0, len(pins))
	for address := range pins {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	for _, address := range addresses {
		if retired[address] {
			report.HostKeyRetired++
			continue
		}
		held := before[address]
		if !report.verifyOnly {
			var err error
			held, err = store.pinFirst(ctx, address, pins[address], pinSourceDiskImport)
			if err != nil {
				return err
			}
		}
		if _, existed := before[address]; !existed && !report.verifyOnly {
			report.HostKeyImported++
		}
		if held == pins[address] {
			report.HostKeyMatching++
		} else {
			report.HostKeyConflicts = append(report.HostKeyConflicts, address)
		}
	}
	return nil
}

// archiveControlPlaneFiles copies the tenant-free control-plane files.
func archiveControlPlaneFiles(ctx context.Context, pool *sql.DB, dataDir string, report *ImportReport) error {
	var errs []error
	for _, name := range []string{enrollmentFile, instanceFile, hostKeyFile, knownHostsFile} {
		data, kind, err := readArchiveEntry(filepath.Join(dataDir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		report.ArchiveFiles++
		report.ArchiveBytes += int64(len(data))
		matched, err := archiveEntry(ctx, pool, report, name, kind, data)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		if matched {
			report.ArchiveMatching++
		}
	}
	return errors.Join(errs...)
}

type diskStack struct {
	id       string
	dir      string
	managed  map[string][]byte
	evidence []string // tenant candidates from the stack's own spec metadata
}

func importStacks(ctx context.Context, pool *sql.DB, dataDir string, report *ImportReport) error {
	root := filepath.Join(dataDir, stacksDir)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	pending := map[string]*diskStack{}
	for _, entry := range entries {
		if !entry.IsDir() {
			report.UnknownEntries = append(report.UnknownEntries, "stacks/"+entry.Name())
			continue
		}
		report.StacksOnDisk++
		stack := &diskStack{id: entry.Name(), dir: filepath.Join(root, entry.Name()), managed: map[string][]byte{}}
		files, err := os.ReadDir(stack.dir)
		if err != nil {
			return err
		}
		for _, file := range files {
			if !file.Type().IsRegular() || !unifier.IsManagedSpecFilename(file.Name()) {
				continue
			}
			data, err := os.ReadFile(filepath.Join(stack.dir, file.Name())) // #nosec G304 -- managed filename in the data directory.
			if err != nil {
				return err
			}
			stack.managed[file.Name()] = data
		}
		stack.evidence = tenantEvidence(stack.managed)
		pending[stack.id] = stack
	}
	// First the tenant each stack names itself, then every tenant that holds
	// a stack (migration 207). Each match is a tenant-scoped stacks row.
	orphanCandidates := map[string]bool{}
	for id, stack := range pending {
		for _, tenantID := range stack.evidence {
			owned, err := tenantStacks(ctx, pool, tenantID, []string{id})
			if err != nil {
				return err
			}
			if len(owned) == 1 {
				if err := importStack(ctx, pool, tenantID, stack, report); err != nil {
					return fmt.Errorf("stack %s: %w", id, err)
				}
				delete(pending, id)
				break
			}
		}
		if _, still := pending[id]; still && len(stack.evidence) > 0 {
			orphanCandidates[id] = true
		}
	}
	if len(pending) > 0 {
		tenants, err := listTenants(ctx, pool)
		if err != nil {
			return err
		}
		for _, tenantID := range tenants {
			if len(pending) == 0 {
				break
			}
			ids := make([]string, 0, len(pending))
			for id := range pending {
				ids = append(ids, id)
			}
			owned, err := tenantStacks(ctx, pool, tenantID, ids)
			if err != nil {
				return err
			}
			for _, id := range owned {
				if err := importStack(ctx, pool, tenantID, pending[id], report); err != nil {
					return fmt.Errorf("stack %s: %w", id, err)
				}
				delete(pending, id)
			}
		}
	}
	for id := range pending {
		if orphanCandidates[id] {
			report.StacksOrphaned = append(report.StacksOrphaned, id)
		} else {
			report.StacksUnresolved = append(report.StacksUnresolved, id)
		}
	}
	sort.Strings(report.StacksOrphaned)
	sort.Strings(report.StacksUnresolved)
	return nil
}

// tenantEvidence reads the tenant and owner the stack's intent records.
func tenantEvidence(managed map[string][]byte) []string {
	var intent struct {
		Metadata map[string]string `yaml:"metadata"`
	}
	if err := yaml.Unmarshal(managed[unifier.IntentSpecFilename], &intent); err != nil {
		return nil
	}
	var out []string
	for _, key := range []string{"tenant_id", "owner_id"} {
		if value := strings.TrimSpace(intent.Metadata[key]); value != "" && !contains(out, value) {
			out = append(out, value)
		}
	}
	return out
}

func contains(values []string, value string) bool {
	for _, existing := range values {
		if existing == value {
			return true
		}
	}
	return false
}

// listTenants pages the secret-free directory of the tenants that hold a
// stack (migration 207). The stacks rows themselves stay behind tenant RLS:
// the directory function reads them under the migration role and returns
// tenant identifiers alone.
//
// A binary that runs before its migration falls back to the directory the
// drift schedule kept (migration 153), so the import keeps its previous
// behavior instead of failing the boot.
func listTenants(ctx context.Context, pool *sql.DB) ([]string, error) {
	tenants, err := listStackTenantDirectory(ctx, pool)
	if err == nil {
		return tenants, nil
	}
	if !errors.Is(err, errStackTenantDirectoryPending) {
		return nil, err
	}
	return listDriftScheduleTenants(ctx, pool)
}

// listDriftScheduleTenants pages the tenant directory of the drift schedule.
func listDriftScheduleTenants(ctx context.Context, pool *sql.DB) ([]string, error) {
	return pageTenants(ctx, pool, `SELECT tenant_id FROM public.techstack_list_drift_schedule_tenants($1, $2)`)
}

// pageTenants reads one bounded page of tenant identifiers at a time.
func pageTenants(ctx context.Context, pool *sql.DB, query string) ([]string, error) {
	const page = 100
	var tenants []string
	after := ""
	for {
		rows, err := pool.QueryContext(ctx, query, after, page)
		if err != nil {
			return nil, err
		}
		count := 0
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, err
			}
			tenants = append(tenants, id)
			after = id
			count++
		}
		iterErr := rows.Err()
		if closeErr := rows.Close(); iterErr != nil || closeErr != nil {
			return nil, errors.Join(iterErr, closeErr)
		}
		if count < page {
			return tenants, nil
		}
	}
}

func tenantStacks(ctx context.Context, pool *sql.DB, tenantID string, ids []string) ([]string, error) {
	tx, err := db.BeginTenantTransaction(ctx, pool, tenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM stacks WHERE tenant_id = $1 AND id = ANY($2::text[])`, tenantID, textArray(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var owned []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		owned = append(owned, id)
	}
	return owned, rows.Err()
}

// importStack copies the managed spec files into stack_spec_files and every
// regular file of the stack directory into the tenant's stack_disk_archive,
// both sealed (sealing.go), then reads both back.
func importStack(ctx context.Context, pool *sql.DB, tenantID string, stack *diskStack, report *ImportReport) error {
	var archive []string
	if err := filepath.WalkDir(stack.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		// Provider plugins are downloads OpenTofu restores itself, not state.
		if entry.IsDir() && entry.Name() == ".terraform" {
			return filepath.SkipDir
		}
		if !entry.IsDir() {
			rel, relErr := filepath.Rel(stack.dir, path)
			if relErr != nil {
				return relErr
			}
			archive = append(archive, filepath.ToSlash(rel))
		}
		return nil
	}); err != nil {
		return err
	}
	sort.Strings(archive)
	archiveData := make(map[string][]byte, len(archive))
	archiveKinds := make(map[string]string, len(archive))
	for _, rel := range archive {
		data, kind, err := readArchiveEntry(filepath.Join(stack.dir, filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		archiveData[rel] = data
		archiveKinds[rel] = kind
	}
	enc := custodyEncryptor()
	tx, err := db.BeginTenantTransaction(ctx, pool, tenantID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := custodyStack(ctx, tx, tenantID, stack.id, report.verifyOnly); errors.Is(err, sql.ErrNoRows) {
		report.StacksDeletedSkipped++
		return nil
	} else if err != nil {
		return err
	}
	for filename, data := range stack.managed {
		if report.verifyOnly {
			continue
		}
		sealed, sealErr := sealContent(enc, data)
		if sealErr != nil {
			// Without the content key nothing is stored rather than plaintext.
			report.SealSkipped++
			continue
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO stack_spec_files (tenant_id, stack_id, filename, content, sha256, source)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (tenant_id, stack_id, filename) DO NOTHING`,
			tenantID, stack.id, filename, sealed, sha256Hex(data), specSourceDiskImport)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n > 0 {
			report.StackFilesImported++
		}
	}
	digests := map[string]string{}
	for _, rel := range archive {
		data := archiveData[rel]
		digest := sha256Hex(data)
		digests[rel] = digest
		report.Manifest = append(report.Manifest, ManifestEntry{SourcePath: "stacks/" + stack.id + "/" + rel, Kind: archiveKinds[rel], SHA256: digest, ByteSize: len(data), TenantID: tenantID, Disposition: "imported"})
		report.StackArchiveBytes += int64(len(data))
		if report.verifyOnly {
			continue
		}
		sealed, sealErr := sealContent(enc, data)
		if sealErr != nil {
			report.SealSkipped++
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO stack_disk_archive (tenant_id, stack_id, relative_path, sha256, byte_size, content)
			VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (tenant_id, stack_id, relative_path, sha256) DO UPDATE
			SET content = EXCLUDED.content, byte_size = EXCLUDED.byte_size
			WHERE substring(stack_disk_archive.content FROM 1 FOR 7) IS DISTINCT FROM `+sealedPrefixSQL,
			tenantID, stack.id, rel, digest, len(sealed), sealed); err != nil {
			return err
		}
	}
	held, err := heldSpecDigests(ctx, tx, enc, tenantID, stack.id)
	if err != nil {
		return err
	}
	archived, err := archivedDigests(ctx, tx, enc, tenantID, stack.id, digests)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	report.StacksMapped++
	report.StackFilesOnDisk += len(stack.managed)
	for filename, data := range stack.managed {
		if held[filename] == sha256Hex(data) {
			report.StackFilesMatching++
		}
	}
	report.StackArchiveFiles += len(archive)
	for rel, digest := range digests {
		if archived[rel+"@"+digest] == digest {
			report.StackArchiveMatch++
		} else if report.verifyOnly {
			report.Unmatched = append(report.Unmatched, stacksDir+"/"+stack.id+"/"+rel)
		}
	}
	return nil
}

// archivedDigests reads back the archived copy of each file under its
// plaintext digest and returns the digest of the opened bytes, one row at a
// time, so the read-back holds one file in memory, not the stack's history.
func archivedDigests(ctx context.Context, tx *sql.Tx, enc *auth.SecretEncryptor, tenantID, stackID string, digests map[string]string) (map[string]string, error) {
	archived := map[string]string{}
	for rel, digest := range digests {
		var stored []byte
		err := tx.QueryRowContext(ctx, `SELECT content FROM stack_disk_archive
			WHERE tenant_id = $1 AND stack_id = $2 AND relative_path = $3 AND sha256 = $4`,
			tenantID, stackID, rel, digest).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		content, err := openContent(enc, stored)
		if err != nil {
			// Not verifiable: a plaintext row left before sealing, or no key.
			// Reported as not matching; the bytes are never read as content.
			continue
		}
		archived[rel+"@"+digest] = sha256Hex(content)
	}
	return archived, nil
}

func heldSpecDigests(ctx context.Context, tx *sql.Tx, enc *auth.SecretEncryptor, tenantID, stackID string) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT filename, sha256, content FROM stack_spec_files WHERE tenant_id = $1 AND stack_id = $2`, tenantID, stackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[string]string{}
	for rows.Next() {
		var key, digest string
		var stored []byte
		if err := rows.Scan(&key, &digest, &stored); err != nil {
			return nil, err
		}
		content, err := openContent(enc, stored)
		if err != nil {
			return nil, fmt.Errorf("verify stored spec %s: %w", key, err)
		}
		if sha256Hex(content) == digest {
			held[key] = digest
		}
	}
	return held, rows.Err()
}

// textArray renders a Postgres text[] literal for the stdlib driver.
func textArray(values []string) string {
	quoted := make([]string, 0, len(values))
	for _, value := range values {
		quoted = append(quoted, `"`+strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(value)+`"`)
	}
	return "{" + strings.Join(quoted, ",") + "}"
}
