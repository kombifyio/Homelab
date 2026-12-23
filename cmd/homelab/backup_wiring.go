package main

import (
	"time"

	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// composeBackupScanner builds the loop that starts due remote copies, admitted
// by the terms the reconciler last read from the owner's plan. It returns nil
// when this process does not own them.
func composeBackupScanner(deps *routeDeps) *backupjobs.Scanner {
	boot, orch, log := deps.v2, deps.orch, deps.log
	if boot == nil || boot.db == nil || boot.db.DB == nil || orch == nil {
		return nil
	}
	schedules, err := backupjobs.NewStore(boot.db.DB)
	if err != nil {
		if log != nil {
			log.Warn("backup_scanner_unavailable", "reason", "schedule_store_invalid", "error", err)
		}
		return nil
	}
	owner := scheduledBackupOwner(deps.startup.cfg)
	if log != nil && owner != backupOwnerNative {
		log.Info("scheduled_backup_owner", "owner", owner)
	}
	if owner == backupOwnerPrivateWorker {
		// Scheduled work and backup execution belong to the private worker
		// principal, which the HTTP process never receives.
		return nil
	}
	scanner, err := backupjobs.NewScanner(backupjobs.ScannerConfig{
		Store:     schedules,
		Admission: schedules.AdmitRemoteCopy(time.Now),
		Enqueuer:  orch,
		Lock:      boot.backgroundLock,
		OnError: func(scanErr error) {
			if log != nil {
				log.Warn("backup_scan_pass_blocked", "error", scanErr)
			}
		},
		OnDenied: func(due backupjobs.Due, decision jobs.BackupAdmissionDecision) {
			if log == nil {
				return
			}
			// A denial is expected operation, not a fault: it is how an
			// ended plan is meant to end. Backups are retention-limited, never
			// size-limited.
			log.Info("backup_scan_denied",
				"tenant_id", due.TenantID, "stack_id", due.StackID,
				"reason_code", decision.Details["reason_code"])
		},
	})
	if err != nil {
		if log != nil {
			log.Warn("backup_scanner_unavailable", "reason", "scanner_invalid", "error", err)
		}
		return nil
	}
	return scanner
}
