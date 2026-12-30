package main

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	storageauth "github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const (
	defaultBackupRetention  = 30 * 24 * time.Hour
	backupWipeSweepInterval = time.Hour
)

// backupRetention drives the decommission of the managed off-site backup
// store: the token is revoked when the stack is destroyed, the bucket is wiped
// once the stored deadline passes.
type backupRetention struct {
	retirer       *backupstore.Retirer
	retention     func(tenantID string) time.Duration
	quiet         func(tenantID string) time.Duration
	log           *logger.Logger
	sweepInterval time.Duration
	lock          *backgroundlock.Locker
}

// composeBackupRetention returns nil when no managed backup provider or
// encrypted custody is configured: such a runtime holds no off-site store.
func composeBackupRetention(boot *v2Boot, log *logger.Logger) *backupRetention {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	custody, err := backupstore.NewPostgresCustodyStore(boot.db.DB, storageauth.GetEncryptor())
	if err != nil {
		return nil
	}
	providerConfig, err := backupstore.FromEnv()
	if err != nil {
		return nil
	}
	provider, err := backupstore.NewClient(providerConfig)
	if err != nil {
		return nil
	}
	// A missing purger is not fatal here: the token still revokes at once. A
	// wipe without it fails closed and retries, and the log says why.
	purger, purgerErr := backupstore.S3PurgerFromEnv(providerConfig.AccountID, providerConfig.Jurisdiction)
	if purgerErr != nil && log != nil {
		log.Warn("backup_wipe_purger_unavailable", "error", purgerErr)
	}
	var objects backupstore.ObjectPurger
	if purger != nil {
		objects = purger
	}
	retirer, err := backupstore.NewRetirer(custody, provider, objects)
	if err != nil {
		return nil
	}
	e2eTenant := monthlyruntime.LocalRuntimeE2EBackupGrantTenant(boot.saasMode)
	return &backupRetention{
		retirer:       retirer,
		retention:     func(tenantID string) time.Duration { return backupRetentionFor(tenantID, e2eTenant) },
		quiet:         func(tenantID string) time.Duration { return backupQuietFor(tenantID, e2eTenant) },
		log:           log,
		sweepInterval: backupWipeSweepInterval,
		lock:          boot.backgroundLock,
	}
}

// backupRetentionFor is how long a decommissioned stack's backups stay
// restorable. The runtime E2E tenant keeps none, so its cleanup proof is
// immediate. HOMELAB_BACKUPSTORE_RETENTION_DAYS overrides the 30-day default.
func backupRetentionFor(tenantID, e2eTenant string) time.Duration {
	if e2eTenant != "" && strings.TrimSpace(tenantID) == e2eTenant {
		return 0
	}
	if days, err := strconv.Atoi(strings.TrimSpace(os.Getenv("HOMELAB_BACKUPSTORE_RETENTION_DAYS"))); err == nil && days >= 0 {
		return time.Duration(days) * 24 * time.Hour
	}
	return defaultBackupRetention
}

// backupQuietFor is how long a store rests after its access ended. The runtime
// E2E tenant holds nobody's data and needs its cleanup proof in the same job, so
// twice the minute the provider may still accept a revoked key is enough there.
func backupQuietFor(tenantID, e2eTenant string) time.Duration {
	if e2eTenant != "" && strings.TrimSpace(tenantID) == e2eTenant {
		return 2 * time.Minute
	}
	return backupstore.WriteQuiet
}

func (b *backupRetention) decommissioner() jobs.BackupDecommissioner {
	if b == nil {
		return nil
	}
	return func(ctx context.Context, tenantID, stackID, ownerID string) error {
		return b.retirer.DecommissionStack(ctx, tenantID, stackID, ownerID, b.retention(tenantID), b.quiet(tenantID))
	}
}

// Run sweeps stores past their stored deadline until the context ends.
func (b *backupRetention) Run(ctx context.Context) {
	if b == nil {
		return
	}
	b.retirer.Run(ctx, b.sweepInterval, b.lock, func(err error) {
		if b.log != nil {
			b.log.Warn("backup_wipe_sweep_blocked", "error", err)
		}
	})
}

// backupStoreReadback serves the cleanup readback's backup-store fact. Without
// encrypted custody it returns nil, and the readback never reports absence.
func backupStoreReadback(deps routeDeps) monthlyruntime.BackupStoreReadback {
	if custody := backupCustody(deps); custody != nil {
		return custody
	}
	return nil
}

// backupCustody is nil without a database or its encryption key.
func backupCustody(deps routeDeps) *backupstore.PostgresCustodyStore {
	if deps.v2 == nil || deps.v2.db == nil || deps.v2.db.DB == nil {
		return nil
	}
	custody, err := backupstore.NewPostgresCustodyStore(deps.v2.db.DB, storageauth.GetEncryptor())
	if err != nil {
		return nil
	}
	return custody
}
