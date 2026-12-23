package main

import (
	"context"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

const remoteCopyTermsScope = "entitlements.remote-copy:read"

// remoteCopyTerms is Cloud's answer about the remote copy in one person's
// plan. Cloud alone knows the plan; Homelab carries out what it says.
type remoteCopyTerms struct {
	Subject           string `json:"subject"`
	RequestedTenantID string `json:"requested_tenant_id"`
	RequestID         string `json:"request_id"`
	State             string `json:"state"`
	Copy              *struct {
		Cadence     string `json:"cadence"`
		KeepDaily   int    `json:"keep_daily"`
		KeepWeekly  int    `json:"keep_weekly"`
		KeepMonthly int    `json:"keep_monthly"`
		KeepYearly  int    `json:"keep_yearly"`
		Photos      bool   `json:"photos"`
	} `json:"copy"`
}

func (r *managedAppBudgetReader) remoteCopyTerms(ctx context.Context, tenantID, ownerID string) (backupjobs.Terms, error) {
	var answer remoteCopyTerms
	requestID, err := r.read(ctx, remoteCopyTermsScope, ownerID, tenantID, &answer)
	if err != nil {
		return backupjobs.Terms{}, err
	}
	if answer.Subject != ownerID || answer.RequestedTenantID != tenantID || answer.RequestID != requestID {
		return backupjobs.Terms{}, errors.New("cloud answered for another person or organization")
	}
	terms := backupjobs.Terms{State: backupjobs.PlanState(answer.State)}
	if terms.State != backupjobs.PlanIncluded {
		return terms, nil
	}
	if answer.Copy == nil {
		return backupjobs.Terms{}, errors.New("cloud names no terms for the included remote copy")
	}
	terms.Cadence, terms.Photos = backupjobs.Cadence(answer.Copy.Cadence), answer.Copy.Photos
	terms.KeepDaily, terms.KeepWeekly, terms.KeepMonthly, terms.KeepYearly = answer.Copy.KeepDaily, answer.Copy.KeepWeekly, answer.Copy.KeepMonthly, answer.Copy.KeepYearly
	return terms, nil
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
	return store
}

// composeRemoteCopyReconciler builds the loop that keeps every home's remote
// copy at what its owner's plan promises. It returns nil on an installation
// that has no Cloud plans to follow, such as a self-hosted Homelab.
func composeRemoteCopyReconciler(boot *v2Boot, log *logger.Logger) *backupjobs.Reconciler {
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
	reconciler, err := backupjobs.NewReconciler(backupjobs.ReconcilerConfig{
		Store: store, Terms: terms, Lock: boot.backgroundLock,
		Immediately: func(tenantID string) bool { return laneTenant != "" && tenantID == laneTenant },
		OnError: func(tenantID, stackID string, err error) {
			if log != nil {
				log.Warn("remote_copy_terms_blocked", "tenant_id", tenantID, "stack_id", stackID, "error", err)
			}
		},
	})
	if err != nil {
		return unavailable("reconciler_invalid", err)
	}
	return reconciler
}
