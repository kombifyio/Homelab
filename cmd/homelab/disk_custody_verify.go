package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/diskcustody"
)

// runDiskCustodyVerify opens only a read-only database session. It starts no
// server, migration, import, worker or provider operation.
func runDiskCustodyVerify(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("use: homelab disk-custody-verify <source-directory>")
	}
	if auth.GetEncryptor() == nil {
		return errors.New("disk custody verification requires HOMELAB_ENCRYPTION_KEY; custody cannot be verified without its content key")
	}
	cfg, err := db.ConfigFromEnv()
	if err != nil {
		return err
	}
	dsn, err := url.Parse(cfg.DSN)
	if err != nil || (dsn.Scheme != "postgres" && dsn.Scheme != "postgresql") {
		return errors.New("disk custody verification requires a PostgreSQL URL")
	}
	query := dsn.Query()
	query.Set("options", query.Get("options")+" -c default_transaction_read_only=on")
	dsn.RawQuery = query.Encode()
	cfg.DSN = dsn.String()
	cfg.MaxOpenConns, cfg.MaxIdleConns = 1, 1
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	pool, err := db.OpenContext(ctx, cfg)
	if err != nil {
		return fmt.Errorf("disk custody verification database connection: %w", err)
	}
	defer pool.Close()
	var readOnly string
	if err := pool.QueryRowContext(ctx, "SHOW default_transaction_read_only").Scan(&readOnly); err != nil || readOnly != "on" {
		return errors.New("disk custody verification requires read-only database sessions")
	}
	report, verifyErr := diskcustody.Verify(ctx, pool.DB, args[0], nil)
	// The report exposes counts, paths and digests, never archived content.
	if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
		return err
	}
	if verifyErr != nil {
		return verifyErr
	}
	if !report.Complete() {
		return errors.New("disk custody incomplete: retain the disk and inspect the manifest and skipped counts")
	}
	return nil
}
