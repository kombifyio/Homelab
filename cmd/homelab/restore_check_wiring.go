package main

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/kombifyio/homelab/internal/backupjobs"
	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// repeatRestoreTests starts the loop below. It stays off until every server it
// tests runs a StackKits release whose failed restore test abandons its own
// restore operation: up to v0.70.7 a failed test leaves that operation open, and
// StackKits then refuses every later backup of the home
// (internal/backuplifecycle/retention_admission.go). Without the loop no
// schedule exists, and the verdict names no next test (platform-7rni.10.99.5).
const repeatRestoreTests = false

// composeRestoreChecker builds the loop that has every home prove again about
// every four weeks that its backup can be restored. It returns nil while
// repeatRestoreTests is off, and on an installation that cannot run the restore
// test at all: without a database, or without the issuer of its capability.
func composeRestoreChecker(boot *v2Boot, orch *orchestrator.Orchestrator, outbox *productnotifications.Outbox, canIssue bool, log *logger.Logger) *backupjobs.RestoreChecker {
	if !repeatRestoreTests || orch == nil || !canIssue {
		return nil
	}
	store := remoteCopyLedger(boot, log)
	if store == nil {
		return nil
	}
	cfg := backupjobs.RestoreCheckerConfig{
		Store: store, Start: orch.StartRestoreCheck, Lock: boot.backgroundLock,
		OnError: func(tenantID, stackID string, err error) {
			if log != nil {
				log.Warn("restore_check_blocked", "tenant_id", tenantID, "stack_id", stackID, "error", err)
			}
		},
	}
	if outbox != nil {
		cfg.Notify = restoreCheckNotifier(outbox)
	}
	checker, err := backupjobs.NewRestoreChecker(cfg)
	if err != nil {
		if log != nil {
			log.Warn("restore_check_unavailable", "error", err)
		}
		return nil
	}
	return checker
}

// composeOpenDrillCloser builds the loop that closes what a restore test of
// Homelab's own left open on a server that cannot back itself up because of it.
func composeOpenDrillCloser(boot *v2Boot, orch *orchestrator.Orchestrator, log *logger.Logger) *backupjobs.OpenDrillCloser {
	if orch == nil {
		return nil
	}
	store := remoteCopyLedger(boot, log)
	if store == nil {
		return nil
	}
	closer, err := backupjobs.NewOpenDrillCloser(backupjobs.OpenDrillCloserConfig{
		Store: store, Lock: boot.backgroundLock,
		Close: func(ctx context.Context, drill backupjobs.OpenDrill, jobID string) error {
			return orch.CloseRestoreDrill(ctx, drill.TenantID, drill.OwnerID, drill.StackID, drill.NodeRef, drill.AgentID, jobID, drill.CommandID)
		},
		OnError: func(tenantID, stackID string, err error) {
			if log != nil {
				log.Warn("open_restore_test_not_closed", "tenant_id", tenantID, "stack_id", stackID, "error", err)
			}
		},
	})
	if err != nil {
		if log != nil {
			log.Warn("open_restore_test_closer_unavailable", "error", err)
		}
		return nil
	}
	return closer
}

// restoreCheckNotifier writes the lines of a settled test into the outbox, in
// the transaction that settled it.
func restoreCheckNotifier(outbox *productnotifications.Outbox) backupjobs.RestoreCheckNotifier {
	return func(ctx context.Context, tx *sql.Tx, notice backupjobs.RestoreCheckNotice) error {
		name, err := outbox.ServerNameTx(ctx, tx, notice.TenantID, notice.ServerID)
		if err != nil {
			return fmt.Errorf("read the server name of a restore test: %w", err)
		}
		line := productnotifications.RestoreCheckNotice{TenantID: notice.TenantID, OwnerID: notice.OwnerID, ServerID: notice.ServerID,
			ServerName: name, JobID: notice.JobID, ClosesJob: notice.ClosesJob}
		switch {
		case notice.Quiet:
		case notice.Passed:
			line.MessageID = productnotifications.MessageRestoreCheckPassed
		case notice.Code == jobs.RestoreCheckBackupUnreadable:
			line.MessageID = productnotifications.MessageRestoreCheckBackup
		case notice.Code == jobs.RestoreCheckAppsNotReady:
			line.MessageID = productnotifications.MessageRestoreCheckApps
		default:
			line.MessageID = productnotifications.MessageRestoreCheckUnfinished
		}
		for _, event := range line.Events() {
			if err := outbox.EnqueueTx(ctx, tx, event); err != nil {
				return fmt.Errorf("enqueue the notice of a restore test: %w", err)
			}
		}
		return nil
	}
}
