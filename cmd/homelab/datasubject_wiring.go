package main

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/datasubject"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// registerDataSubjectRoute mounts the Cloud data-subject participant route. It
// answers 503 unless HOMELAB_DATASUBJECT_ENABLED, SERVICE_AUTH_ED25519_PUBLIC_KEYS
// and a valid HOMELAB_DATASUBJECT_SIGNING_KEY are all set; an enabled endpoint with
// a malformed key stays closed and logs why. The subject directory (migration
// 156) resolves opaque refs across tenants; while it is absent an enabled
// endpoint answers blocked receipts (homelab_subject_directory_unwired)
// instead of claiming that nothing is held.
func registerDataSubjectRoute(router *httpx.Router, deps routeDeps) {
	handler := datasubject.Unavailable()
	if envBoolDefault("HOMELAB_DATASUBJECT_ENABLED", false) {
		seed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(os.Getenv("HOMELAB_DATASUBJECT_SIGNING_KEY")))
		switch {
		case err != nil || len(seed) != ed25519.SeedSize:
			deps.log.Error("datasubject_disabled", "reason", "HOMELAB_DATASUBJECT_SIGNING_KEY must be a base64 32-byte Ed25519 seed")
		default:
			var retention time.Duration
			if raw := strings.TrimSpace(os.Getenv("HOMELAB_DATASUBJECT_EVIDENCE_RETENTION")); raw != "" {
				if d, perr := time.ParseDuration(raw); perr == nil {
					retention = d
				} else {
					deps.log.Error("datasubject_evidence_retention_invalid", "error", perr)
				}
			}
			handler = datasubject.NewHandler(datasubject.Config{
				Enabled:    true,
				SigningKey: ed25519.NewKeyFromSeed(seed),
				Executor:   dataSubjectExecutor(deps, retention),
			})
		}
	}
	router.POST(datasubject.Path, func(e *httpx.Event) error {
		handler.ServeHTTP(e.Response, e.Request)
		return nil
	})
}

func dataSubjectExecutor(deps routeDeps, retention time.Duration) datasubject.Executor {
	exec := &datasubject.StoreExecutor{EvidenceRetention: retention}
	if deps.governedDecommission != nil {
		// Erasure decommissions the subject's managed leases before it erases.
		exec.Decommissioner = deps.governedDecommission
	}
	if deps.v2 != nil && deps.v2.db != nil && deps.v2.db.DB != nil {
		if deps.governedDecommission != nil && deps.v2.systemDB != nil {
			deps.governedDecommission.bindDatabase(deps.v2.db.DB)
		}
		exec.Store = &datasubject.SQLStore{DB: deps.v2.db.DB}
		// Migration 156 owns the cross-tenant subject directory. Until it is
		// applied the lookup fails and requests answer blocked
		// (homelab_subject_directory_unwired), never "nothing held".
		exec.Directory = &datasubject.SQLDirectory{DB: deps.v2.db.DB}
	}
	return exec
}

// dataSubjectGovernedActor names the account-erasure cascade in the lease
// journal: the Gateway-delivered data-subject request is its authority.
const dataSubjectGovernedActor = "service:gateway/datasubject"

// governedDecommissionBinding hands the monthly-runtime service to the
// data-subject participant, which is registered before the service exists.
// Until it is bound, erasure stays blocked on live resources.
//
// It also holds the removal of each provider-app module that is switched on, by
// placement. An app of a module that is switched off keeps the erasure open.
type governedDecommissionBinding struct {
	mu   sync.RWMutex
	svc  *monthlyruntime.Service
	apps map[string]erasedAppRemoval
	db   *sql.DB
	// stores holds the copies the person's homes were restored from.
	stores *backupstore.PostgresCustodyStore
}

type erasedAppRemoval func(context.Context, providercontrol.ManagedAppIdentity, providercontrol.HeldManagedApp) error

func (b *governedDecommissionBinding) bindApps(placement string, remove erasedAppRemoval) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.apps == nil {
		b.apps = map[string]erasedAppRemoval{}
	}
	b.apps[placement] = remove
}

func (b *governedDecommissionBinding) bind(svc *monthlyruntime.Service, stores *backupstore.PostgresCustodyStore) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.svc, b.stores = svc, stores
}

// bindDatabase names the custody of the provider apps. Only the hosted service
// has it; a native Local installation runs no app at a provider for a person.
func (b *governedDecommissionBinding) bindDatabase(database *sql.DB) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.db = database
}

// DecommissionErasedSubject admits the governed decommission of the erased
// subject's managed leases in one tenant and starts the removal of the apps that
// still run for them at a provider. The stores of lost servers their homes were
// restored from are due at once: the hourly sweep empties them, and the erasure
// waits for that. A refusal of the one never holds back the other.
func (b *governedDecommissionBinding) DecommissionErasedSubject(ctx context.Context, p datasubject.Principal, requestID string) ([]string, error) {
	if b == nil {
		return nil, errors.New("governed decommission is not wired")
	}
	b.mu.RLock()
	svc, stores := b.svc, b.stores
	b.mu.RUnlock()
	var storeErr error
	if stores != nil {
		storeErr = stores.RetireFormerStoresOfOwner(ctx, p.TenantID, p.Subject)
	}
	var admitted []string
	leaseErr := errors.New("governed decommission is not wired")
	if svc != nil {
		admitted, leaseErr = svc.DecommissionErasedSubjectLeases(ctx, p.TenantID, p.Subject, dataSubjectGovernedActor, requestID)
	}
	started, appErr := b.removeErasedApps(ctx, p, requestID)
	return append(admitted, started...), errors.Join(storeErr, leaseErr, appErr)
}

// removeErasedApps starts the removal and does not wait for the provider: the
// erasure stays blocked while the custody counts an app as live, and Cloud
// delivers it again. A removal that a restart cuts off, or that the provider does
// not confirm, is taken up by that next delivery. The custody admits one command
// per generation at a time, so overlapping deliveries cannot remove twice.
func (b *governedDecommissionBinding) removeErasedApps(ctx context.Context, p datasubject.Principal, requestID string) ([]string, error) {
	b.mu.RLock()
	database, removals := b.db, maps.Clone(b.apps)
	b.mu.RUnlock()
	if database == nil {
		return nil, nil
	}
	identity := providercontrol.ManagedAppIdentity{TenantID: p.TenantID, SubjectID: p.Subject}
	held, err := providercontrol.ListHeldManagedApps(ctx, database, identity)
	if err != nil {
		return nil, err
	}
	var started []string
	var queue []providercontrol.HeldManagedApp
	var refusals []error
	for _, app := range held {
		if removals[app.Placement] == nil {
			refusals = append(refusals, &providercontrol.ManagedAppRefusal{Code: "app_module_unavailable", Repair: "switch the module of this placement on until its apps are removed"})
			continue
		}
		queue, started = append(queue, app), append(started, app.GenerationID)
	}
	if len(queue) > 0 {
		background := context.WithoutCancel(ctx)
		go func() {
			for _, app := range queue {
				removeErasedApp(background, removals[app.Placement], identity, app, requestID)
			}
		}()
	}
	return started, errors.Join(refusals...)
}

func removeErasedApp(ctx context.Context, remove erasedAppRemoval, identity providercontrol.ManagedAppIdentity, app providercontrol.HeldManagedApp, requestID string) {
	defer func() {
		if recover() != nil {
			slog.Error("datasubject_erase_app_removal_failed", "request_id", requestID, "placement", app.Placement, "reason", "panic")
		}
	}()
	err := remove(ctx, identity, app)
	if err == nil {
		slog.Info("datasubject_erase_app_removed", "request_id", requestID, "placement", app.Placement)
		return
	}
	// Only the fixed code or the error's type: a provider error can name the app,
	// and a personal tenant id embeds the subject.
	reason := fmt.Sprintf("%T", err)
	var refusal *providercontrol.ManagedAppRefusal
	if errors.As(err, &refusal) {
		reason = refusal.Code
	}
	slog.Error("datasubject_erase_app_removal_failed", "request_id", requestID, "placement", app.Placement, "reason", reason)
}
