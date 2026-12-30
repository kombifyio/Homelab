package homerestore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/backupstore"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/releasechannel"
)

// Homelab brings every open restore on by itself: it finishes the cut-off,
// orders the new server once the old one is gone, orders another one when a
// provider turns the order down or the new server never comes up, and sets the
// server up once it answers.
const (
	// stepLease keeps a restore with one process while it takes a step.
	stepLease = 2 * time.Minute
	// waitShort is for a provider that is working, waitAgain for a cut-off that
	// failed or a server that has reported, waitRetry for an order or a set-up
	// that did not go through.
	waitShort = 15 * time.Second
	waitAgain = time.Minute
	waitRetry = 10 * time.Minute
	// waitLimit is the longest pause between two orders that a limit of new
	// servers holds back.
	waitLimit = time.Hour
	// orderWait bounds one order. The admission asks Administration and Cloud
	// while the home is locked, so other work on it waits seconds at most.
	orderWait = 8 * time.Second
	// rediscover is how often a process looks for restores another one began.
	rediscover    = 5 * time.Minute
	tenantPage    = 100
	ordersPerStep = 3
	// ordersAtOnce is how many orders one process sends at the same time. Each
	// keeps a database connection until its answer is there, and writes the order
	// down on a second one; the hosted pool has six for everything.
	ordersAtOnce = 2
)

var errNoServer = errors.New("no provider has a server for this home right now")

// openRestores are the open restores this process knows of, by home.
type openRestores struct {
	mu       sync.Mutex
	homes    map[string]string // stack → tenant
	searched time.Time
	sweeping sync.Mutex
	// sending holds a place for every order under way. All copies of the service
	// share it.
	sending chan struct{}
}

func (o *openRestores) add(home Home) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.homes[home.StackID] = home.TenantID
}

// order is the new server of a restore as Homelab ordered it.
type order struct {
	Request *jobs.ManagedLeaseRequest `json:"request,omitempty"`
	// First is the order as the lost server had it. Every provider is chosen for
	// what it asks, not for what another provider made of it.
	First *jobs.ManagedLeaseRequest `json:"first,omitempty"`
	// LeaseID is the server the request became.
	LeaseID string `json:"lease_id,omitempty"`
	// Failed are the providers that turned this order down.
	Failed []string `json:"failed,omitempty"`
	// Releasing: LeaseID has to be gone before the next server is ordered.
	Releasing bool `json:"releasing,omitempty"`
	// Waiting names what the plan or a limit of the account did not allow when
	// the order was sent last.
	Waiting string `json:"waiting,omitempty"`
}

// attempt is one step of an open restore. saved is the order as the database
// has it: whoever finds another one there has been overtaken.
type attempt struct {
	order
	home         Home
	runID, saved string
}

func readOrder(raw []byte) order {
	var o order
	_ = json.Unmarshal(raw, &o)
	return o
}

// Sweep brings the open restores on. A worker that runs anyway calls it.
func (s *Service) Sweep(ctx context.Context) {
	if s == nil || s.runtime == nil || !s.open.sweeping.TryLock() {
		return
	}
	defer s.open.sweeping.Unlock()
	if err := s.search(ctx); err != nil {
		slog.WarnContext(ctx, "home_restore_search_failed", "error", err)
	}
	s.open.mu.Lock()
	homes := make([]Home, 0, len(s.open.homes))
	for stack, tenant := range s.open.homes {
		homes = append(homes, Home{TenantID: tenant, StackID: stack})
	}
	s.open.mu.Unlock()
	for _, home := range homes {
		if ctx.Err() != nil {
			return
		}
		// The other release channel runs this tenant's work.
		if !releasechannel.OwnsTenant(home.TenantID) {
			continue
		}
		step, cancel := context.WithTimeout(ctx, cutOffWait)
		if err := s.advance(step, home.TenantID, home.StackID, false); err != nil {
			slog.WarnContext(ctx, "home_restore_step_failed", "stack_id", home.StackID, "error", err)
		}
		cancel()
	}
}

// search finds the open restores of every home, at the start and then every
// few minutes.
func (s *Service) search(ctx context.Context) error {
	if time.Since(s.open.searched) < rediscover {
		return nil
	}
	found := map[string]string{}
	for after := ""; ; {
		tenants, err := s.tenants(ctx, after)
		if err != nil {
			return err
		}
		for _, tenant := range tenants {
			after = tenant
			if err := s.withTenant(ctx, tenant, func(tx *sql.Tx) error {
				rows, err := tx.QueryContext(ctx, `SELECT stack_id FROM stack_home_restores WHERE tenant_id = $1 AND state = 'open'`, tenant)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var stack string
					if err := rows.Scan(&stack); err != nil {
						return err
					}
					found[stack] = tenant
				}
				return rows.Err()
			}); err != nil {
				return fmt.Errorf("read the open restores: %w", err)
			}
		}
		if len(tenants) < tenantPage {
			break
		}
	}
	s.open.mu.Lock()
	defer s.open.mu.Unlock()
	for stack, tenant := range found {
		s.open.homes[stack] = tenant
	}
	s.open.searched = time.Now()
	return nil
}

func (s *Service) tenants(ctx context.Context, after string) ([]string, error) {
	rows, err := tenantcontext.Database(ctx, s.db).QueryContext(ctx,
		`SELECT tenant_id FROM public.techstack_list_stack_tenant_ids($1, $2)`, after, tenantPage)
	if err != nil {
		return nil, fmt.Errorf("list the tenants with homes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var tenants []string
	for rows.Next() {
		var tenant string
		if err := rows.Scan(&tenant); err != nil {
			return nil, err
		}
		tenants = append(tenants, tenant)
	}
	return tenants, rows.Err()
}

// advance takes the next step of one open restore when it is due; asked takes it
// now. Every step may be repeated: an order is written down before it is sent,
// and the provider side answers a repeated one with the server it already made.
func (s *Service) advance(ctx context.Context, tenantID, stackID string, asked bool) error {
	home := Home{TenantID: tenantID, StackID: stackID}
	var f *facts
	stays := false
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) (err error) {
		err = tx.QueryRowContext(ctx, `
			UPDATE stack_home_restores r SET new_server_next_at = now() + make_interval(secs => $4)
			FROM stacks s
			WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.state = 'open'
				AND ($3 OR r.new_server_next_at IS NULL OR r.new_server_next_at <= now())
				AND s.tenant_id = r.tenant_id AND s.id = r.stack_id AND s.deleted_at IS NULL AND s.status <> 'stopping'
			RETURNING s.owner_subject_id
		`, tenantID, stackID, asked, stepLease.Seconds()).Scan(&home.OwnerID)
		if errors.Is(err, sql.ErrNoRows) {
			return tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM stack_home_restores WHERE tenant_id = $1 AND stack_id = $2 AND state = 'open')`,
				tenantID, stackID).Scan(&stays)
		}
		if err != nil {
			return err
		}
		f, err = readFacts(ctx, tx, home)
		return err
	})
	if err != nil {
		return err
	}
	if f == nil {
		if !stays { // the home is back or was removed
			s.open.mu.Lock()
			delete(s.open.homes, stackID)
			s.open.mu.Unlock()
		}
		return nil
	}
	if asked {
		s.withStart(ctx, home, f)
	}
	a := &attempt{order: readOrder(f.run.order), home: home, runID: f.run.id, saved: string(f.run.order)}
	wait, stepErr := s.step(ctx, f, a, asked)
	if errors.Is(stepErr, errSuperseded) {
		return nil // a step another request took in the meantime counts
	}
	if stepErr != nil {
		slog.WarnContext(ctx, "home_restore_new_server_not_ordered", "stack_id", stackID, "error", stepErr)
	}
	raw, err := json.Marshal(a.order)
	if err != nil {
		return err
	}
	return s.withTenant(context.WithoutCancel(ctx), tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE stack_home_restores SET new_server = $3::jsonb, new_server_error = $4, new_server_next_at = now() + make_interval(secs => $5)
			WHERE tenant_id = $1 AND id = $2 AND state = 'open' AND new_server = $6::jsonb
		`, tenantID, a.runID, string(raw), errorText(stepErr), wait.Seconds(), a.saved)
		return err
	})
}

// save writes the order down before the provider side hears of the next step,
// so a restart knows which server is meant and which providers failed.
func (s *Service) save(ctx context.Context, a *attempt) error {
	return s.write(ctx, a, `
		UPDATE stack_home_restores r SET new_server = $3::jsonb
		WHERE r.tenant_id = $1 AND r.id = $2 AND r.state = 'open' AND r.new_server = $4::jsonb`)
}

func (s *Service) write(ctx context.Context, a *attempt, statement string) error {
	raw, err := json.Marshal(a.order)
	if err != nil {
		return err
	}
	if err := s.withTenant(ctx, a.home.TenantID, func(tx *sql.Tx) error {
		return exactlyOne(tx.ExecContext(ctx, statement, a.home.TenantID, a.runID, string(raw), a.saved))
	}); err != nil {
		return err
	}
	a.saved = string(raw)
	return nil
}

// step does what is due and says when to look again. An error is what the Owner
// reads; Homelab tries again all the same.
func (s *Service) step(ctx context.Context, f *facts, a *attempt, asked bool) (time.Duration, error) {
	if !f.run.closed.Valid {
		if closed, err := s.cutOff(ctx, a.home, f.run); err != nil || !closed {
			return waitAgain, err
		}
		return waitShort, nil
	}
	if f.busy {
		return waitShort, nil
	}
	now, next := time.Now(), f.newServer()
	if planStops(f.copyState) != "" && (asked || next != nil) {
		if err := s.renewed(ctx, a.home); err != nil {
			slog.WarnContext(ctx, "home_restore_plan_not_readable", "stack_id", a.home.StackID, "error", err)
		}
	}
	if failed := f.failedServer(); failed != nil && !a.Releasing {
		a.LeaseID, a.Releasing = failed.lease, true
		if a.Request != nil {
			a.Failed = append(a.Failed, a.Request.Provider)
		}
	} else if next != nil && !a.Releasing {
		own := f.ordered(next)
		if !own {
			a.Request, a.First = nil, nil // the Owner ordered it on the page of the servers
		}
		if a.LeaseID != next.lease {
			a.LeaseID, a.Waiting = next.lease, ""
		}
		// The Owner gives a server up that this restore ordered and that never
		// came up or went silent. One that answers or that they added stays.
		if !asked || !own || next.answers(now) || next.off || next.held || f.starting(now) || next.silentFor(now) < lostAfter {
			switch {
			case planStops(f.copyState) != "":
				return waitAgain, nil // asks for the plan again
			case next.takesSetUp(now) && f.unpaid() == "":
				// The home comes back with every page closed. asked is the Owner's
				// Continue, which starts a set-up at once.
				if due, _, _ := f.setUp(next, now); !due && !asked {
					return waitAgain, nil
				}
				if s.orders.SetUp == nil {
					return waitShort, nil
				}
				if err := s.orders.SetUp(context.WithoutCancel(ctx), a.home.TenantID, a.home.OwnerID, a.home.StackID); err != nil {
					return waitRetry, fmt.Errorf("start the set-up of the restored home: %w", err)
				}
				return waitShort, nil
			case next.seen.Valid:
				return waitAgain, nil
			}
			return waitShort, nil
		}
		a.Releasing, a.Failed = true, nil
	} else if a.LeaseID != "" && !a.Releasing && slices.ContainsFunc(f.servers, func(s server) bool { return s.lease == a.LeaseID }) {
		// The server that was ordered is gone again or on its way out.
		a.Releasing, a.Failed = true, nil
	}
	for range ordersPerStep {
		if a.Releasing {
			if wait, err := s.freePlace(ctx, a); wait != 0 {
				return wait, err
			}
		}
		if a.Request == nil {
			if wait, err := s.firstOrder(ctx, f, a); wait != 0 {
				return wait, err
			}
		}
		if wait, err := s.place(ctx, a); wait != 0 {
			return wait, err
		}
	}
	return waitShort, nil
}

// firstOrder turns the lost server into the order of the new one as soon as its
// provider has proven that it is gone.
func (s *Service) firstOrder(ctx context.Context, f *facts, a *attempt) (time.Duration, error) {
	lease := vmlease.LeaseID(f.run.oldLease)
	intent, err := s.runtime.PrepareRecreate(ctx, monthlyruntime.RecreateRequest{TenantID: a.home.TenantID, UserID: a.home.OwnerID,
		LeaseID: lease, Confirmed: true})
	switch {
	case err == nil:
		request := orderFor(a.home, f.name, intent)
		request.Metadata[vmlease.MetadataHomeRestoreID] = a.runID
		a.Request, a.First, a.LeaseID, a.Failed = &request, &request, "", nil
		return 0, nil
	case errors.Is(err, monthlyruntime.ErrRecreateNotReady):
		status, err := s.runtime.CleanupStatus(ctx, a.home.TenantID, a.home.OwnerID, lease)
		if err != nil {
			return waitShort, fmt.Errorf("read the state of the old server: %w", err)
		}
		failure := removalFailure(status)
		if failure == "" {
			return waitShort, nil
		}
		if err := s.closeOldServer(ctx, a.home, f.run); err != nil {
			return waitRetry, err
		}
		return waitRetry, errors.New("the provider did not remove the old server: " + failure)
	case errors.Is(err, monthlyruntime.ErrBillingSuspended):
		a.Waiting = ReasonSubscriptionPaused
		return waitRetry, nil
	default:
		return waitRetry, fmt.Errorf("read what to order: %w", err)
	}
}

// orderFor is the order of a server like the one of the lease, the same one
// POST /api/v1/monthly-runtimes/{lease}/recreate places.
func orderFor(home Home, name string, intent *monthlyruntime.RecreateIntent) jobs.ManagedLeaseRequest {
	// A recorded region the catalog no longer names is ordered as the default.
	region, _ := monthlyruntime.CanonicalOrderRegion(intent.ProviderID, intent.ProviderRegion)
	if intent.ProviderID == providercatalog.ProviderIONOS {
		region = monthlyruntime.NormalizeIONOSDatacenter(intent.ProviderRegion)
	}
	metadata := map[string]string{"runtime_offering_id": intent.RuntimeOfferingID, "provider_region": region}
	if intent.ProviderPackage != "" {
		metadata[monthlyruntime.MetadataKeyProviderPackage] = intent.ProviderPackage
	}
	services := append([]string{}, intent.Services...)
	sort.Strings(services)
	if name == "" {
		name = home.StackID
	}
	return jobs.ManagedLeaseRequest{
		StackID: home.StackID, StackName: name, StackKit: intent.StackKit, TenantID: home.TenantID, OwnerID: home.OwnerID,
		Provider: intent.ProviderID, OperationKey: uuid.NewString(), RuntimeSlotKey: intent.RuntimeSlotKey,
		RuntimeSlotGeneration: intent.PreviousGenerationOrdinal + 1, NodeRole: intent.NodeRole,
		Services: slices.Compact(services), Metadata: metadata,
		// Nobody's request stands behind it, so the admission reads the plan itself.
		OwnOrder: true,
	}
}

// freePlace waits until the ordered server is proven gone and prepares the order
// of the next one: at the next provider when this one failed.
func (s *Service) freePlace(ctx context.Context, a *attempt) (time.Duration, error) {
	if s.orders.Actions.LeaseDecommissioner == nil {
		return waitRetry, errors.New("managed servers cannot be released here")
	}
	if err := s.save(ctx, a); err != nil {
		return waitShort, err
	}
	err := s.giveBack(ctx, a)
	var pending *jobs.JobWaitError
	if errors.As(err, &pending) {
		return waitShort, nil
	}
	if err != nil {
		return waitRetry, fmt.Errorf("remove the new server that did not come up: %w", err)
	}
	a.Releasing, a.LeaseID = false, ""
	if a.Request == nil {
		return 0, nil // the Owner's server is gone: the order follows the lost one
	}
	next := *a.Request
	next.RuntimeSlotGeneration++
	a.Request = &next
	if slices.Contains(a.Failed, next.Provider) && !s.move(ctx, a) {
		return waitRetry, errNoServer
	}
	return 0, nil
}

func (s *Service) giveBack(ctx context.Context, a *attempt) error {
	_, err := s.orders.Actions.LeaseDecommissioner.DecommissionManagedLeases(ctx, jobs.ManagedLeaseDecommissionRequest{
		StackID: a.home.StackID, TenantID: a.home.TenantID, OwnerID: a.home.OwnerID, LeaseID: a.LeaseID,
	})
	return err
}

// move addresses the order to the next provider and records it in the home.
// When nobody else can take it, the order starts again where it began, later.
func (s *Service) move(ctx context.Context, a *attempt) bool {
	first := a.First
	if first == nil {
		first = a.Request
	}
	provider := jobs.NextManagedProvider(ctx, s.orders.Actions, *first, a.Failed)
	moved := provider != "" && s.orders.RecordProvider != nil
	if !moved {
		a.Failed, provider = nil, first.Provider
	}
	if provider != a.Request.Provider && s.orders.RecordProvider != nil {
		if err := s.orders.RecordProvider(ctx, first.TenantID, first.StackID, provider); err != nil {
			slog.WarnContext(ctx, "home_restore_provider_not_recorded", "stack_id", first.StackID, "provider", provider, "error", err)
			a.Failed = nil
			return false
		}
	}
	next := *first
	if provider != first.Provider {
		next = jobs.MoveManagedOrder(*first, provider)
	}
	next.RuntimeSlotGeneration = a.Request.RuntimeSlotGeneration
	a.Request = &next
	return moved
}

// place sends the order, if it may be sent now.
func (s *Service) place(ctx context.Context, a *attempt) (time.Duration, error) {
	if s.orders.Actions.LeaseManager == nil {
		return waitRetry, errors.New("managed servers cannot be ordered here")
	}
	if s.orders.Actions.NextManagedProvider != nil && !s.available(ctx, a) {
		return waitRetry, errNoServer
	}
	var result *jobs.ManagedLeaseResult
	var err error
	if refusal := s.mayOrder(ctx, a, func(ordering context.Context) error {
		result, err = s.orders.Actions.LeaseManager.CreateOrBindLease(ordering, *a.Request)
		return err
	}); refusal != nil {
		return waitAgain, refusal
	}
	var refused *jobs.ManagedProvisionRefusedError
	switch {
	case err == nil:
		a.LeaseID = result.LeaseID
		return waitShort, s.stillWanted(ctx, a)
	case errors.As(err, &refused) && refused.LeaseID != "":
		slog.WarnContext(ctx, "home_restore_provider_refused", "stack_id", a.home.StackID, "provider", a.Request.Provider, "error", err)
		a.LeaseID, a.Releasing, a.Failed = refused.LeaseID, true, append(a.Failed, a.Request.Provider)
		return 0, nil
	case jobs.RefusedByPlan(err):
		reason, wait := s.lacks(ctx, a.home, err)
		if reason == ReasonNoServerAvailable {
			return wait, errNoServer
		}
		a.Waiting = reason
		return wait, nil
	case jobs.RefusedAtProvider(err):
		// Written down first: another process that still means this provider is
		// overtaken before the home names the next one.
		a.Failed = append(a.Failed, a.Request.Provider)
		if err := s.save(ctx, a); err != nil {
			return waitShort, err
		}
		if s.move(ctx, a) {
			return 0, nil
		}
		return waitRetry, err
	case errors.Is(err, providercontrol.ErrNativeAdmissionConflict):
		return s.adopt(ctx, a, err)
	case errors.Is(err, providercontrol.ErrManagedRuntimeCapacityPolicyUnavailable):
		return waitAgain, fmt.Errorf("read what the plan carries today: %w", err)
	case errors.Is(err, context.DeadlineExceeded):
		return waitAgain, fmt.Errorf("the order got no answer in time and is sent again: %w", err)
	default:
		return waitRetry, fmt.Errorf("order the new server: %w", err)
	}
}

// lacks names what the plan or a limit of the account did not allow, and when to
// send the order again. The order is decided already; this only words it.
func (s *Service) lacks(ctx context.Context, home Home, refusal error) (reason string, wait time.Duration) {
	var limit *providercontrol.ManagedRuntimeAbuseGuardrailError
	var denied *monthlyruntime.CapacityPolicyDenialError
	switch {
	case errors.As(refusal, &limit) && !limit.Retryable():
		return ReasonNoServerAvailable, waitRetry
	case errors.As(refusal, &limit):
		return ReasonServerLimit, min(max(time.Until(limit.RetryAt), waitAgain), waitLimit)
	case errors.As(refusal, &denied):
		// The admission says no without saying why; the terms of the copy tell a
		// paused plan from an ended one.
		state, err := s.planState(ctx, home)
		if err != nil {
			slog.WarnContext(ctx, "home_restore_plan_not_readable", "stack_id", home.StackID, "error", err)
		}
		if state != "" {
			return state, waitRetry
		}
	}
	return ReasonPlanTooSmall, waitRetry
}

func (s *Service) planState(ctx context.Context, home Home) (string, error) {
	if s.orders.PlanState == nil {
		return "", nil
	}
	return s.orders.PlanState(ctx, home.TenantID, home.OwnerID)
}

// mayOrder is the one place that sends an order. It runs for every order and
// every repeat. In the statement that writes the order down it requires that the
// restore is open and its copy there, that the home stays, and that no job, no
// other server and no other step works on it. From that statement until the
// order is in, the home is locked: a second pass waits and then finds the
// server, and so does a job that was about to begin. Whether the plan and the
// limits of the account allow the order, the admission decides like for every
// order that Homelab sends itself.
//
// The order is committed before it is sent, on a connection of its own, while
// the lock keeps the first one. So an order waits for its turn before it takes
// any connection.
func (s *Service) mayOrder(ctx context.Context, a *attempt, send func(ordering context.Context) error) error {
	select {
	case s.open.sending <- struct{}{}:
		defer func() { <-s.open.sending }()
	case <-ctx.Done():
		return fmt.Errorf("wait for the orders of other homes: %w", ctx.Err())
	}
	return s.withTenant(ctx, a.home.TenantID, func(tx *sql.Tx) error {
		if err := controlplane.LockStackJobsTx(ctx, tx, a.home.TenantID, a.home.StackID); err != nil {
			return fmt.Errorf("wait for other work on the home: %w", err)
		}
		if err := s.admit(ctx, a); err != nil {
			return err
		}
		ordering, cancel := context.WithTimeout(ctx, orderWait)
		defer cancel()
		if send(ordering) != nil {
			return nil // the caller judges it
		}
		// An order that went through proves the plan: it takes back the end that
		// the copy was given for later, and the set-up need not wait for the
		// hourly look at the plan.
		// The row of the copies comes first, as in everything that locks both.
		if _, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET terms_checked_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND copy_state <> 'included'`, a.home.TenantID, a.home.StackID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE stack_home_restores SET store_wipe_after = NULL, `+backupstore.ClearCopyRelease+`, store_given_up = false
			WHERE tenant_id = $1 AND id = $2 AND state = 'open' AND store_wiped_at IS NULL`, a.home.TenantID, a.runID)
		return err
	})
}

// admit writes the order down before it is sent, if nothing stands against it.
func (s *Service) admit(ctx context.Context, a *attempt) error {
	a.Waiting = ""
	return s.write(ctx, a, `
		UPDATE stack_home_restores r SET new_server = $3::jsonb
		FROM stacks s
		WHERE r.tenant_id = $1 AND r.id = $2 AND r.state = 'open' AND r.new_server = $4::jsonb
			AND r.store_wiped_at IS NULL AND (r.store_wipe_after IS NULL OR r.store_wipe_after > now() + interval '5 minutes')
			AND s.tenant_id = r.tenant_id AND s.id = r.stack_id AND s.deleted_at IS NULL AND s.status <> 'stopping'
			AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.tenant_id = r.tenant_id AND j.stack_id = r.stack_id
				AND j.type IN ('deploy', 'provision', 'destroy') AND j.state NOT IN ('completed', 'failed', 'cancelled'))
			AND NOT EXISTS (SELECT 1 FROM servers v WHERE v.tenant_id = r.tenant_id AND v.stack_id = r.stack_id AND v.id <> r.old_server_id
				AND COALESCE(v.lease_id, '') <> '' AND v.decommissioned_at IS NULL AND v.lifecycle_state <> 'decommissioned')`)
}

// renewed asks for a plan that lacked the restore when it was read last. Once it
// is back, the set-up goes on at once instead of after the hourly look.
func (s *Service) renewed(ctx context.Context, home Home) error {
	if s.orders.PlanState == nil {
		return nil
	}
	if state, err := s.planState(ctx, home); err != nil || state != "" {
		return err
	}
	return s.withTenant(ctx, home.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE stack_backup_schedules SET terms_checked_at = NULL
			WHERE tenant_id = $1 AND stack_id = $2 AND copy_state <> 'included'`, home.TenantID, home.StackID)
		return err
	})
}

// available reports whether some provider has a server for this home now.
func (s *Service) available(ctx context.Context, a *attempt) bool {
	request := a.Request
	if a.First != nil {
		request = a.First
	}
	return jobs.NextManagedProvider(ctx, s.orders.Actions, *request, nil) != ""
}

// adopt takes the server that already has the place of the lost one, for
// example one the Owner ordered on the page of the servers, or orders for the
// place that is free now.
func (s *Service) adopt(ctx context.Context, a *attempt, cause error) (time.Duration, error) {
	resolver, ok := s.orders.Actions.LeaseManager.(jobs.ManagedRuntimeSlotGenerationResolver)
	if !ok {
		return waitRetry, cause
	}
	slot, err := resolver.ResolveManagedRuntimeSlotGeneration(ctx, jobs.ManagedRuntimeSlotGenerationRequest{
		TenantID: a.home.TenantID, StackID: a.home.StackID, RuntimeSlotKey: a.Request.RuntimeSlotKey})
	if err != nil {
		return waitRetry, fmt.Errorf("read the place of the new server: %w", err)
	}
	f, err := s.facts(ctx, a.home)
	if err != nil {
		return waitRetry, err
	}
	next := f.newServer()
	switch {
	case slot.ExistingUnreleased && next != nil:
		if !f.ordered(next) {
			a.Request, a.First = nil, nil
		}
		a.LeaseID = next.lease
		return waitShort, nil
	case !slot.ExistingUnreleased && slot.GenerationOrdinal != a.Request.RuntimeSlotGeneration:
		moved := *a.Request
		moved.RuntimeSlotGeneration = slot.GenerationOrdinal
		a.Request = &moved
		return waitShort, nil
	}
	return waitRetry, cause
}

// stillWanted takes a server back whose restore ended, or whose home was
// removed, while it was ordered.
func (s *Service) stillWanted(ctx context.Context, a *attempt) error {
	wanted := false
	if err := s.withTenant(ctx, a.home.TenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM stacks s JOIN stack_home_restores r ON r.tenant_id = s.tenant_id AND r.stack_id = s.id
			WHERE s.tenant_id = $1 AND s.id = $2 AND s.deleted_at IS NULL AND s.status <> 'stopping' AND r.state = 'open')`, a.home.TenantID, a.home.StackID).Scan(&wanted)
	}); err != nil || wanted {
		return err
	}
	a.Releasing = true
	return s.giveBack(ctx, a)
}

// orderable proves, before anything of the lost server is given up, that a new
// one can be ordered: a provider that this home can take has one, and the
// admission would take the order today, counted without the lost server. It is
// the same check that decides when the order is sent.
func (s *Service) orderable(ctx context.Context, home Home, f *facts, lost *server) error {
	intent, err := s.runtime.ReplacementIntent(ctx, monthlyruntime.RecreateRequest{TenantID: home.TenantID, UserID: home.OwnerID, LeaseID: vmlease.LeaseID(lost.lease)})
	if err != nil {
		return fmt.Errorf("read what to order: %w", err)
	}
	preflight, ok := s.orders.Actions.LeaseManager.(jobs.ManagedLeaseAdmissionPreflighter)
	if !ok || s.orders.Actions.LeaseDecommissioner == nil {
		return &Refusal{Reason: ReasonRestoreNotConfigured}
	}
	first := orderFor(home, f.name, intent)
	// Also a lost server that is gone already: a restore that has to wait for the
	// limit of new servers waits by itself, once it has begun.
	first.Replaces = lost.lease
	if s.orders.Actions.NextManagedProvider != nil && jobs.NextManagedProvider(ctx, s.orders.Actions, first, nil) == "" {
		return &Refusal{Reason: ReasonNoServerAvailable}
	}
	tried := []string{}
	for request := first; ; {
		err := preflight.PreflightCreateOrBindLease(ctx, request)
		if err == nil {
			return nil
		}
		slog.WarnContext(ctx, "home_restore_server_not_orderable", "stack_id", home.StackID, "provider", request.Provider, "error", err)
		tried = append(tried, request.Provider)
		switch {
		case jobs.RefusedByPlan(err):
			reason, _ := s.lacks(ctx, home, err)
			return &Refusal{Reason: reason}
		case jobs.RefusedAtProvider(err) && s.movable(ctx, home):
		case errors.Is(err, providercontrol.ErrManagedRuntimeCapacityPolicyUnavailable):
			return &Refusal{Reason: ReasonPlanUnreadable}
		default:
			return &Refusal{Reason: ReasonNoServerAvailable}
		}
		provider := jobs.NextManagedProvider(ctx, s.orders.Actions, first, tried)
		if provider == "" {
			return &Refusal{Reason: ReasonNoServerAvailable}
		}
		request = jobs.MoveManagedOrder(first, provider)
	}
}

// movable says whether move could address the order of this home elsewhere.
func (s *Service) movable(ctx context.Context, home Home) bool {
	if s.orders.RecordProvider == nil || s.orders.Movable == nil {
		return false
	}
	movable, err := s.orders.Movable(ctx, home.TenantID, home.StackID)
	if err != nil {
		slog.WarnContext(ctx, "home_restore_provider_change_unknown", "stack_id", home.StackID, "error", err)
	}
	return err == nil && movable
}
