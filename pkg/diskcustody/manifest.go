package diskcustody

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
)

// The manifest preserves entry type as well as bytes. A symlink is archived as
// its link text, never followed or restored as a regular runtime file.
type ManifestEntry struct {
	SourcePath  string `json:"source_path"`
	Kind        string `json:"kind"`
	SHA256      string `json:"sha256"`
	ByteSize    int    `json:"byte_size"`
	TenantID    string `json:"tenant_id,omitempty"`
	Disposition string `json:"disposition"`
}

func readArchiveEntry(path string) ([]byte, string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := os.Readlink(path)
		return []byte(target), "symlink", err
	}
	if !info.Mode().IsRegular() {
		return nil, "", fmt.Errorf("unsupported disk entry %s (%s)", path, info.Mode().Type())
	}
	data, err := readBoundedArchiveFile(path, maxArchiveFileBytes)
	return data, "file", err
}

func archiveEntry(ctx context.Context, pool *sql.DB, report *ImportReport, source, kind string, data []byte) (bool, error) {
	report.Manifest = append(report.Manifest, ManifestEntry{
		SourcePath: source, Kind: kind, SHA256: sha256Hex(data), ByteSize: len(data), Disposition: "archived-not-imported",
	})
	return archiveVersioned(ctx, pool, report, source, data)
}

func archiveManifest(ctx context.Context, pool *sql.DB, report *ImportReport) error {
	sort.SliceStable(report.Manifest, func(i, j int) bool { return report.Manifest[i].SourcePath < report.Manifest[j].SourcePath })
	data, err := json.Marshal(struct {
		Schema               string          `json:"schema"`
		DeletedStacksSkipped int             `json:"deleted_stacks_skipped"`
		Errors               int             `json:"errors"`
		SealSkipped          int             `json:"seal_skipped"`
		StacksUnresolved     []string        `json:"stacks_unresolved"`
		UnknownEntries       []string        `json:"unknown_entries"`
		ArchiveConflicts     []string        `json:"archive_conflicts"`
		ScanComplete         bool            `json:"scan_complete"`
		Entries              []ManifestEntry `json:"entries"`
	}{
		Schema: "homelab.disk-custody.v1", DeletedStacksSkipped: report.StacksDeletedSkipped,
		Errors: report.Errors, SealSkipped: report.SealSkipped,
		StacksUnresolved: report.StacksUnresolved, UnknownEntries: report.UnknownEntries,
		ArchiveConflicts: report.ArchiveConflicts,
		ScanComplete:     report.Errors == 0 && len(report.UnknownEntries) == 0,
		Entries:          report.Manifest,
	})
	if err != nil {
		return err
	}
	report.ManifestSHA256 = sha256Hex(data)
	// Content-addressing makes the manifest immutable and an unchanged boot a
	// no-op. It is sealed and byte-verified through the existing custody store.
	matched, err := archiveVersioned(ctx, pool, report, "custody-manifests/"+report.ManifestSHA256+".json", data)
	report.ManifestMatching = matched
	return err
}

func custodyStack(ctx context.Context, tx *sql.Tx, tenantID, stackID string, verifyOnly bool) error {
	if !verifyOnly {
		return lockLiveStack(ctx, tx, tenantID, stackID)
	}
	var id string
	return tx.QueryRowContext(ctx, `SELECT id FROM stacks WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL`, tenantID, stackID).Scan(&id)
}

var errArchiveEntryChanged = errors.New("disk entry changed while being archived")
