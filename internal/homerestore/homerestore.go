// Package homerestore brings a home back whose managed server is lost
// (D-2026-12-22-14, HOMELAB-IDENTITY-ACCESS-TARGET.md section 9). Its Owner
// starts it after a preview; the old server is cut off before anything else;
// the next deploy on the home's new server opens the copy once.
package homerestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/internal/managedstackkit"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Reasons why a home cannot be restored now. Clients show their own text.
const (
	ReasonOwnHardware          = "own_hardware"
	ReasonSeveralServers       = "several_servers"
	ReasonOldServerAnswers     = "old_server_answers"
	ReasonServerSwitchedOff    = "server_switched_off"
	ReasonServerRecentlySeen   = "server_recently_seen"
	ReasonNotReplaceable       = "server_not_replaceable"
	ReasonNoServerAvailable    = "no_server_available"
	ReasonServerStarting       = "server_starting"
	ReasonServerSetupRunning   = "server_setup_running"
	ReasonNoCopy               = "no_copy"
	ReasonCopyWithoutRecord    = "copy_without_home_record"
	ReasonOwnerHoldsKey        = "owner_holds_key"
	ReasonSubscriptionEnded    = "subscription_ended"
	ReasonSubscriptionPaused   = "subscription_paused"
	ReasonPlanTooSmall         = "plan_too_small"
	ReasonServerLimit          = "server_limit"
	ReasonPlanUnreadable       = "restore_state_unavailable"
	ReasonCopyChanged          = "copy_changed"
	ReasonCopyNotReadable      = "copy_not_readable"
	ReasonReleaseTooOld        = "stackkits_too_old"
	ReasonRestoreRunning       = "restore_running"
	ReasonRestoreNotConfigured = "restore_unavailable"
)

const (
	stateOpen = "open"
	// stateEnded: the copy went for good before the home was back.
	stateEnded = "ended"
	// oldStoreKept is how long the store of the lost server outlives the return
	// of the home.
	oldStoreKept = 30 * 24 * time.Hour
	// answersWithin counts a server as alive after its last sign, whatever its
	// connection state still says.
	answersWithin = 5 * time.Minute
	// lostAfter is the silence after which a server its provider still has may
	// be given up. A shorter outage is an outage, not a loss.
	lostAfter = time.Hour
	// bootTime is how long a server that was just started counts as living
	// without a sign.
	bootTime = 15 * time.Minute

	// StartLimit bounds one start: the check of the copy, then the cut-off. It
	// ends before a proxy in front of Homelab gives up (about 100 seconds).
	// Homelab continues a cut-off that needs longer.
	StartLimit    = copyCheckWait + cutOffWait
	copyCheckWait = 30 * time.Second
	cutOffWait    = 55 * time.Second
	// copyCheckLifetime ends the access of the check without Homelab.
	copyCheckLifetime = 10 * time.Minute

	noticeSourceApp = "homelab"
	noticeEventKey  = "home.restore.copy_opened"
	noticeTopic     = "jobs.completed"
)

// Refusal is a start the state of the home does not allow.
type Refusal struct{ Reason string }

func (r *Refusal) Error() string { return "this home cannot be restored now: " + r.Reason }

// Retryable: the same request may succeed later without anything the Owner does.
func (r *Refusal) Retryable() bool {
	switch r.Reason {
	case ReasonOldServerAnswers, ReasonServerRecentlySeen, ReasonServerSetupRunning, ReasonCopyNotReadable, ReasonReleaseTooOld,
		ReasonNoServerAvailable, ReasonServerStarting, ReasonPlanUnreadable, ReasonServerLimit,
		ReasonCopyRunning, ReasonServerUnreachable, ReasonFirstCopyPending, ReasonAccessJustMade:
		return true
	}
	return false
}

// Runtime is the managed-server side: it says whether kombify can order a
// server again, removes the lost one and says when its place is free.
type Runtime interface {
	Action(ctx context.Context, req monthlyruntime.ActionRequest) (*monthlyruntime.RuntimeResponse, error)
	CleanupStatus(ctx context.Context, tenantID, userID string, leaseID vmlease.LeaseID) (*monthlyruntime.CleanupReadback, error)
	ReplacementIntent(ctx context.Context, req monthlyruntime.RecreateRequest) (*monthlyruntime.RecreateIntent, error)
	PrepareRecreate(ctx context.Context, req monthlyruntime.RecreateRequest) (*monthlyruntime.RecreateIntent, error)
	// StartState says whether the server could be started now and when it was
	// started last.
	StartState(ctx context.Context, tenantID, userID string, leaseID vmlease.LeaseID) monthlyruntime.StartState
}

// Orders is how Homelab orders the new server: the same admission, provider
// choice and record of the provider as every other managed server.
type Orders struct {
	Actions jobs.RuntimeActions
	// RecordProvider writes the provider that takes an order over into the home.
	RecordProvider func(ctx context.Context, tenantID, stackID, provider string) error
	// Movable says whether the home can take a server of another provider.
	Movable func(ctx context.Context, tenantID, stackID string) (bool, error)
	// PlanState tells a paused plan from an ended one, as a reason; empty for a
	// plan that runs. It words a refusal and never decides about an order. It is
	// nil where no plan limits managed servers.
	PlanState func(ctx context.Context, tenantID, ownerID string) (reason string, err error)
}

// GuardAccess ends the credential of a server.
type GuardAccess interface {
	RevokeGuardAccess(ctx context.Context, tenantID, workerID string, now time.Time) error
}

// ReleaseReader names the StackKits release a deploy of this home would use.
// fresh reads it anew; otherwise a value from moments ago is enough.
type ReleaseReader func(ctx context.Context, tenantID, stackID string, fresh bool) (version string, err error)

// Service is the one authority for restores. Its database rows decide; the
// job, the routes and the store sweep only read and fill them.
type Service struct {
	db        *sql.DB
	encryptor *auth.SecretEncryptor
	provider  managedstackkit.ReadAccessIssuer
	outbox    notifications.ProductEventTxEnqueuer
	guards    GuardAccess
	runtime   Runtime
	release   ReleaseReader
	orders    Orders
	open      *openRestores
}

// New returns the restore authority. Every part is needed: a restore that could
// not tell the Owner or not cut off the old server must not start.
func New(db *sql.DB, encryptor *auth.SecretEncryptor, provider managedstackkit.ReadAccessIssuer, outbox notifications.ProductEventTxEnqueuer, guards GuardAccess) (*Service, error) {
	if db == nil || encryptor == nil || provider == nil || outbox == nil || guards == nil {
		return nil, errors.New("home restore: database, encryption key, store provider, notices and Guard access are required")
	}
	return &Service{db: db, encryptor: encryptor, provider: provider, outbox: outbox, guards: guards, open: &openRestores{homes: map[string]string{}, sending: make(chan struct{}, ordersAtOnce)}}, nil
}

// WithRuntime returns the service with the managed-server side, the release and
// the orders that the Owner routes and Sweep need. The deploy job works without
// them.
func (s *Service) WithRuntime(runtime Runtime, release ReleaseReader, orders Orders) *Service {
	if s == nil {
		return nil
	}
	bound := *s
	bound.runtime, bound.release, bound.orders = runtime, release, orders
	return &bound
}

func (s *Service) withTenant(ctx context.Context, tenantID string, fn func(*sql.Tx) error) error {
	tx, err := tenantcontext.Database(ctx, s.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		return fmt.Errorf("set tenant context: %w", err)
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

var _ jobs.HomeRestoreAuthority = (*Service)(nil)
