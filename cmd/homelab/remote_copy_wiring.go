package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/backupjobs"
	productnotifications "github.com/kombifyio/homelab/internal/notifications"
	storageauth "github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const remoteCopyTermsScope = "entitlements.remote-copy:read"

// remoteCopyTerms reads Cloud's answer about the remote copy in one person's
// plan. Cloud alone knows the plan; Homelab carries out what it says.
func (r *managedAppBudgetReader) remoteCopyTerms(ctx context.Context, tenantID, ownerID string) (backupjobs.Terms, error) {
	var answer backupjobs.RemoteCopyTermsPayload
	requestID, err := r.read(ctx, remoteCopyTermsScope, ownerID, tenantID, &answer)
	if err != nil {
		return backupjobs.Terms{}, err
	}
	if answer.Subject != ownerID || answer.RequestedTenantID != tenantID || answer.RequestID != requestID {
		return backupjobs.Terms{}, errors.New("cloud answered for another person or organization")
	}
	return answer.ToTerms()
}

// testLaneRemoteCopyTerms gives the runtime test lane's own tenant what a Pro
// customer has, so the lane tests what a customer orders without a Cloud.
func testLaneRemoteCopyTerms(laneTenant string) backupjobs.TermsReader {
	return func(_ context.Context, tenantID, _ string) (backupjobs.Terms, error) {
		if strings.TrimSpace(tenantID) != laneTenant {
			return backupjobs.Terms{State: backupjobs.PlanNone}, nil
		}
		return backupjobs.Terms{State: backupjobs.PlanIncluded, Cadence: backupjobs.CadenceDaily, KeepDaily: 7, KeepWeekly: 13}, nil
	}
}

// remoteCopyLedger is the record of every home's remote copy, or nil without a
// control-plane database.
func remoteCopyLedger(boot *v2Boot, log *logger.Logger) *backupjobs.Store {
	if boot == nil || boot.db == nil || boot.db.DB == nil {
		return nil
	}
	store, err := backupjobs.NewStore(boot.db.DB)
	if err != nil {
		if log != nil {
			log.Warn("remote_copy_ledger_unavailable", "error", err)
		}
		return nil
	}
	if provider := homeCopyProvider(); provider != nil {
		store.WithKeyChangeCheck(provider.CheckKeyChange)
	}
	return store
}

// composeRemoteCopyReconciler builds the loop that keeps every home's remote
// copy at what its owner's plan promises. It returns nil on an installation
// that has no Cloud plans to follow, such as a self-hosted Homelab.
func composeRemoteCopyReconciler(boot *v2Boot, outbox *productnotifications.Outbox, log *logger.Logger) *backupjobs.Reconciler {
	store := remoteCopyLedger(boot, log)
	if store == nil {
		return nil
	}
	unavailable := func(reason string, err error) *backupjobs.Reconciler {
		if log != nil {
			log.Warn("remote_copy_unavailable", "reason", reason, "error", err)
		}
		return nil
	}
	laneTenant := monthlyruntime.LocalRuntimeE2EBackupGrantTenant(boot.saasMode)
	var terms backupjobs.TermsReader
	switch {
	case laneTenant != "":
		terms = testLaneRemoteCopyTerms(laneTenant)
	case boot.saasMode:
		reader, err := newManagedAppBudgetReader()
		if err != nil {
			return unavailable("plan_reader_invalid", err)
		}
		terms = reader.remoteCopyTerms
	default:
		return nil
	}
	cfg := backupjobs.ReconcilerConfig{
		Store: store, Terms: terms, Lock: boot.backgroundLock,
		Immediately: func(tenantID string) bool { return laneTenant != "" && tenantID == laneTenant },
		OnError: func(tenantID, stackID string, err error) {
			if log != nil {
				log.Warn("remote_copy_terms_blocked", "tenant_id", tenantID, "stack_id", stackID, "error", err)
			}
		},
	}
	// Only real hosted Cloud terms with storage encryption custody drive
	// personal advance warnings; synthetic local E2E lane terms stay silent.
	if encryptor := storageauth.GetEncryptor(); boot.saasMode && laneTenant == "" && outbox != nil && encryptor != nil {
		cfg.NotifyCopiesWarning = copiesWarningNotifier(outbox)
		cfg.CopiesWarningEncryptor = encryptor
	}
	reconciler, err := backupjobs.NewReconciler(cfg)
	if err != nil {
		return unavailable("reconciler_invalid", err)
	}
	return reconciler
}

// copiesWarningNotifier enqueues eligible personal advance warnings inside a
// separate tenant-scoped transaction after the home's remote-copy schedule has
// committed.
func copiesWarningNotifier(outbox *productnotifications.Outbox) backupjobs.CopiesWarningNotifier {
	return func(ctx context.Context, tx *sql.Tx, notice backupjobs.CopiesWarningNotice) error {
		events := productnotifications.CopiesExpiringNotice{Target: notice.Target}.Events()
		for _, event := range events {
			if err := outbox.EnqueueTx(ctx, tx, event); err != nil {
				return fmt.Errorf("enqueue expiring managed copy warning: %w", err)
			}
		}
		return nil
	}
}
