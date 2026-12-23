package main

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/diskcustody"
	"github.com/kombifyio/homelab/pkg/logger"
)

// startDiskCustodyImport hands the durable data-directory items (host-key
// pins, stack spec files and an archive copy) to the runtime database in the
// background (kombify-Techstack-6vse8). Readiness does not wait: until the
// import finishes the host-key store still honors the file's pins and a job
// adopts its stack's local spec files itself.
func startDiskCustodyImport(ctx context.Context, pool *sql.DB, log *logger.Logger) {
	dataDir := strings.TrimSpace(os.Getenv("HOMELAB_DATA_DIR"))
	if dataDir == "" {
		dataDir = "data"
	}
	if info, err := os.Stat(dataDir); err != nil || !info.IsDir() { // #nosec G703 -- HOMELAB_DATA_DIR is the operator-configured data directory; Stat only
		return
	}
	go func() {
		if _, err := diskcustody.Import(ctx, pool, dataDir, log.Logger); err != nil {
			log.Error("disk_custody_import_failed", "error", err)
		}
	}()
}

// startLeftoverDiskVerify compares, once per boot and in the background, a
// persistent disk that is still mounted but no longer used by the hosted
// runtime with its custody in the database, and logs the result
// (platform-fl2jyt). It only reads: nothing is imported, because the database
// has moved on since the runtime left the disk and an old file must not become
// live state again. Without a disk the image's directory is empty and nothing
// runs.
func startLeftoverDiskVerify(ctx context.Context, cfg *config.Config, pool *sql.DB, log *logger.Logger) {
	if pool == nil || !hostedRuntime(cfg) || config.SecondaryChannel() {
		return
	}
	entries, err := os.ReadDir(hostedStateMount)
	if err != nil || len(entries) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		defer cancel()
		if _, err := diskcustody.Verify(ctx, pool, hostedStateMount, log.Logger); err != nil {
			log.Error("disk_custody_leftover_verify_failed", "error", err)
		}
	}()
}

// startDiskCustodyReseal seals, once per boot and in the background, the
// custody rows written in plaintext before content was sealed at rest
// (platform-scsolm). It logs counts only; readiness does not wait.
func startDiskCustodyReseal(ctx context.Context, pool *sql.DB, log *logger.Logger) {
	if pool == nil {
		return
	}
	go func() {
		if _, err := diskcustody.ResealPlaintext(ctx, pool, log.Logger); err != nil {
			log.Error("disk_custody_reseal_failed", "error", err)
		}
	}()
}
