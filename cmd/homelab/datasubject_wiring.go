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
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/originca"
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
		exec.Withdrawer = deps.governedDecommission
	}
	if deps.v2 != nil && deps.v2.db != nil && deps.v2.db.DB != nil {
		if deps.governedDecommission != nil {
			var release addressRelease
			if deps.orch != nil {
				release = deps.orch.ReleaseAddress
			}
			deps.governedDecommission.bindPublished(deps.v2.db.DB, composeOriginCertificates(deps.v2, nil), release)
			if deps.v2.systemDB != nil {
				deps.governedDecommission.bindDatabase(deps.v2.db.DB)
			}
		}
		exec.Store = &datasubject.SQLStore{DB: deps.v2.db.DB}
		// Migration 156 owns the cross-tenant subject directory. Until it is
		// applied the lookup fails and requests answer blocked
		// (homelab_subject_directory_unwired), never "nothing held".
		exec.Directory = &datasubject.SQLDirectory{DB: deps.v2.db.DB}
	}
	return exec
}

// dataSubjectGovernedActor names service decommissions in the lease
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
	apps map[string]subjectAppRemoval
	db   *sql.DB
	// stores holds the off-site copies of the person's homes, also those a home
	// was restored from.
	stores *backupstore.PostgresCustodyStore
	// provider ends at once what a person may still read of them; nil without one.
	provider *backupstore.Client
	// homes names the person's homes, certificates holds what was issued for them
	// and release gives up the address a home enrolled itself.
	homes        *sql.DB
	certificates *originca.Service
	release      addressRelease
}

type addressRelease func(ctx context.Context, tenantID, ownerID, stackID string) error

type subjectAppRemoval func(context.Context, providercontrol.ManagedAppIdentity, providercontrol.HeldManagedApp, bool) error

func (b *governedDecommissionBinding) bindApps(placement string, remove subjectAppRemoval) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.apps == nil {
		b.apps = map[string]subjectAppRemoval{}
	}
	b.apps[placement] = remove
}

func (b *governedDecommissionBinding) bind(svc *monthlyruntime.Service, stores *backupstore.PostgresCustodyStore, provider *backupstore.Client) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.svc, b.stores, b.provider = svc, stores, provider
}

// bindDatabase names the custody of the provider apps. Only the hosted service
// has it; a native Local installation runs no app at a provider for a person.
func (b *governedDecommissionBinding) bindDatabase(database *sql.DB) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.db = database
}

// bindPublished names where the person's homes and their certificates are kept.
func (b *governedDecommissionBinding) bindPublished(homes *sql.DB, certificates *originca.Service, release addressRelease) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.homes, b.certificates, b.release = homes, certificates, release
}

// WithdrawErasedSubject takes back every kombify.me address of the person's homes
// and revokes the origin certificates issued for them. A managed server's teardown
// does this for its own addresses only; a home on the person's own server ends
// here. One home that fails never holds back the others.
func (b *governedDecommissionBinding) WithdrawErasedSubject(ctx context.Context, p datasubject.Principal) error {
	if b == nil {
		return errors.New("withdrawal of addresses is not wired")
	}
	b.mu.RLock()
	homes, certificates, release := b.homes, b.certificates, b.release
	b.mu.RUnlock()
	if homes == nil {
		return errors.New("withdrawal of addresses is not wired")
	}
	stackIDs, err := homesOfSubject(ctx, homes, p)
	if err != nil {
		return err
	}
	var failures []error
	for _, stackID := range stackIDs {
		_, addressErr := jobs.DeregisterManagedAddresses(ctx, jobs.ManagedAddressDeregistration{TenantID: p.TenantID, OwnerID: p.Subject, StackID: stackID})
		failures = append(failures, addressErr, certificates.Decommission(ctx, p.TenantID, stackID))
		if release != nil {
			failures = append(failures, release(ctx, p.TenantID, p.Subject, stackID))
		}
	}
	return errors.Join(failures...)
}

func homesOfSubject(ctx context.Context, database *sql.DB, p datasubject.Principal) ([]string, error) {
	tx, err := db.BeginTenantTransaction(ctx, database, p.TenantID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, `SELECT id FROM stacks WHERE tenant_id = $1 AND owner_subject_id = $2 ORDER BY id`, p.TenantID, p.Subject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DecommissionSubject admits managed resource removal for both requests.
// Only a confirmed account erasure ends storage access. A reset may be
// refused or leave a server running, so it cannot establish a home end.
// The home and contract paths set their own download deadlines.
func (b *governedDecommissionBinding) DecommissionSubject(ctx context.Context, p datasubject.Principal, requestID string, accountEnds bool) ([]string, error) {
	if b == nil {
		return nil, errors.New("governed decommission is not wired")
	}
	b.mu.RLock()
	svc, stores, provider := b.svc, b.stores, b.provider
	b.mu.RUnlock()
	var storeErr error
	if accountEnds && stores != nil {
		storeErr = stores.RetireStoresOfOwner(ctx, p.TenantID, p.Subject)
		if storeErr == nil {
			storeErr = stores.ReleaseCopiesOfErased(ctx, p.TenantID, p.Subject, requestID)
		}
		// A nil provider is only harmless when no access is left. Do not box
		// a nil *Client as a non-nil revoker.
		var revoker backupstore.TokenRevoker
		if provider != nil {
			revoker = provider
		}
		storeErr = errors.Join(storeErr, stores.CloseStoresOfOwner(ctx, revoker, p.TenantID, p.Subject))
	}
	var admitted []string
	leaseErr := errors.New("governed decommission is not wired")
	if svc != nil {
		if accountEnds {
			admitted, leaseErr = svc.DecommissionErasedSubjectLeases(ctx, p.TenantID, p.Subject, dataSubjectGovernedActor, requestID)
		} else {
			admitted, leaseErr = svc.DecommissionResetSubjectLeases(ctx, p.TenantID, p.Subject, dataSubjectGovernedActor, requestID)
		}
	}
	started, appErr := b.removeSubjectApps(ctx, p, requestID, accountEnds)
	return append(admitted, started...), errors.Join(storeErr, leaseErr, appErr)
}

// removeSubjectApps starts the removal and does not wait for the provider: the
// request stays blocked while the custody counts an app as live, and Cloud
// delivers it again. A removal that a restart cuts off, or that the provider does
// not confirm, is taken up by that next delivery. The custody admits one command
// per generation at a time, so overlapping deliveries cannot remove twice.
func (b *governedDecommissionBinding) removeSubjectApps(ctx context.Context, p datasubject.Principal, requestID string, accountEnds bool) ([]string, error) {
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
				removeSubjectApp(background, removals[app.Placement], identity, app, requestID, accountEnds)
			}
		}()
	}
	return started, errors.Join(refusals...)
}

func removeSubjectApp(ctx context.Context, remove subjectAppRemoval, identity providercontrol.ManagedAppIdentity, app providercontrol.HeldManagedApp, requestID string, accountEnds bool) {
	event := "datasubject_reset_app_"
	if accountEnds {
		event = "datasubject_erase_app_"
	}
	defer func() {
		if recover() != nil {
			slog.Error(event+"removal_failed", "request_id", requestID, "placement", app.Placement, "reason", "panic")
		}
	}()
	err := remove(ctx, identity, app, accountEnds)
	if err == nil {
		slog.Info(event+"removed", "request_id", requestID, "placement", app.Placement)
		return
	}
	// Only the fixed code or the error's type: a provider error can name the app,
	// and a personal tenant id embeds the subject.
	reason := fmt.Sprintf("%T", err)
	var refusal *providercontrol.ManagedAppRefusal
	if errors.As(err, &refusal) {
		reason = refusal.Code
	}
	slog.Error(event+"removal_failed", "request_id", requestID, "placement", app.Placement, "reason", reason)
}
