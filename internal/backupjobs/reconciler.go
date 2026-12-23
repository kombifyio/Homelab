package backupjobs

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

const (
	reconcilerLock     = "backupjobs/remote-copy-terms"
	reconcileInterval  = 10 * time.Minute
	termsRefresh       = time.Hour
	reconcilePage      = 100
	reconcilePassLimit = 10 * time.Minute
)

// TermsReader asks for the current terms of an owner's plan. An error means
// that nobody answered, and changes nothing.
type TermsReader func(ctx context.Context, tenantID, ownerID string) (Terms, error)

// ReconcilerConfig wires the reconciler.
type ReconcilerConfig struct {
	Store *Store
	Terms TermsReader
	// Immediately starts the first copy of a tenant's homes at once instead of
	// in the next night. Only the runtime test lane needs it.
	Immediately func(tenantID string) bool
	Lock        *backgroundlock.Locker
	OnError     func(tenantID, stackID string, err error)
}

// Reconciler keeps every home's remote copy at what its owner's plan promises.
// A new home gets its copy after its setup, a running home when its owner
// takes a plan, and a changed plan changes it. The setup of a home never waits
// for it.
type Reconciler struct {
	cfg ReconcilerConfig
	now func() time.Time
}

func NewReconciler(cfg ReconcilerConfig) (*Reconciler, error) {
	if cfg.Store == nil || cfg.Terms == nil {
		return nil, errors.New("backupjobs: the remote copy needs the schedule store and the plan's terms")
	}
	return &Reconciler{cfg: cfg, now: func() time.Time { return time.Now().UTC() }}, nil
}

// Run reconciles on an interval until the context ends.
func (r *Reconciler) Run(ctx context.Context) {
	if r == nil {
		return
	}
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()
	for {
		if _, err := r.cfg.Lock.Run(ctx, reconcilerLock, r.pass); err != nil && ctx.Err() == nil {
			r.report("", "", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (r *Reconciler) pass(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, reconcilePassLimit)
	defer cancel()
	for after := ""; ; {
		tenants, err := r.cfg.Store.tenantsWithHomes(ctx, after, reconcilePage)
		if err != nil {
			r.report("", "", err)
			return
		}
		for _, tenant := range tenants {
			after = tenant
			if ctx.Err() != nil {
				return
			}
			// The other release channel runs this tenant's work (pkg/releasechannel).
			if releasechannel.OwnsTenant(tenant) {
				r.tenant(ctx, tenant)
			}
		}
		if len(tenants) < reconcilePage {
			return
		}
	}
}

func (r *Reconciler) tenant(ctx context.Context, tenantID string) {
	for after := ""; ; {
		homes, err := r.cfg.Store.homesWithoutFreshTerms(ctx, tenantID, r.now().Add(-termsRefresh), after, reconcilePage)
		if err != nil {
			r.report(tenantID, "", err)
			return
		}
		for _, home := range homes {
			after = home.StackID
			if err := r.home(ctx, home); err != nil && !errors.Is(err, ErrScheduleNotYetAvailable) {
				r.report(tenantID, home.StackID, err)
			}
		}
		if len(homes) < reconcilePage {
			return
		}
	}
}

func (r *Reconciler) home(ctx context.Context, home Home) error {
	terms, err := r.cfg.Terms(ctx, home.TenantID, home.OwnerID)
	if err != nil {
		return fmt.Errorf("read the plan's remote copy: %w", err)
	}
	immediately := r.cfg.Immediately != nil && r.cfg.Immediately(home.TenantID)
	return r.cfg.Store.applyTerms(ctx, home, terms, r.now(), immediately)
}

func (r *Reconciler) report(tenantID, stackID string, err error) {
	if r.cfg.OnError != nil && !errors.Is(err, context.Canceled) {
		r.cfg.OnError(tenantID, stackID, err)
	}
}
