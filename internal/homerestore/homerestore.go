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
	ReasonPhotosNotCopied      = "photos_not_copied"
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
		ReasonArchiveUpload, ReasonHomeChanging, ReasonCopyRunning, ReasonServerUnreachable, ReasonFirstCopyPending, ReasonAccessJustMade:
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
	// SetUp starts the set-up of the home on its new server, admitted like the
	// Owner's own request. While a set-up runs it starts no second one.
	SetUp func(ctx context.Context, tenantID, ownerID, stackID string) error
}

// GuardAccess ends the credential of a server.
type GuardAccess interface {
	RevokeGuardAccess(ctx context.Context, tenantID, workerID string, now time.Time) error
}

// ReleaseReader names the StackKits release a deploy of this home would use.
// fresh reads it anew; otherwise a value from moments ago is enough.
type ReleaseReader func(ctx context.Context, tenantID, stackID string, fresh bool) (version string, err error)

// CopyProvider issues temporary access and checks the stores that a change
// of key would retire. Checking can only list protected copies and uploads.
type CopyProvider interface {
	managedstackkit.ReadAccessIssuer
	CheckKeyChange(ctx context.Context, stackID, bucket, endpoint string) error
}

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

	checkKeyChange func(context.Context, string, string, string) error
}

// New returns the restore authority. Every part is needed: a restore that could
// not tell the Owner or not cut off the old server must not start.
func New(db *sql.DB, encryptor *auth.SecretEncryptor, provider CopyProvider, outbox notifications.ProductEventTxEnqueuer, guards GuardAccess) (*Service, error) {
	if db == nil || encryptor == nil || provider == nil || outbox == nil || guards == nil {
		return nil, errors.New("home restore: database, encryption key, store provider, notices and Guard access are required")
	}
	return &Service{db: db, encryptor: encryptor, provider: provider, checkKeyChange: provider.CheckKeyChange, outbox: outbox, guards: guards, open: &openRestores{homes: map[string]string{}, sending: make(chan struct{}, ordersAtOnce)}}, nil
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

// Stop is what a failed set-up means for the restore that brings a home back.
type Stop struct {
	// Restore is the open restore, empty when there is none.
	Restore string
	// Stopped: bringing the data back failed, or the next set-up is an hour or
	// more away.
	Stopped bool
	// Continues: the page of the home offers the Owner to continue right now.
	// It does not while the server takes no set-up or the plan does not carry it.
	Continues bool
}

// StoppedRestore says what the failed set-up jobID means for the restore of its
// home.
func StoppedRestore(ctx context.Context, db *sql.DB, tenantID, stackID, jobID string) (stop Stop, err error) {
	err = (&Service{db: db}).withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		home := Home{TenantID: tenantID, StackID: stackID}
		err := tx.QueryRowContext(ctx, `
			SELECT s.owner_subject_id FROM stack_home_restores r JOIN stacks s ON s.tenant_id = r.tenant_id AND s.id = r.stack_id
			WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.state = 'open' AND s.deleted_at IS NULL
		`, tenantID, stackID).Scan(&home.OwnerID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		f, err := readFacts(ctx, tx, home)
		if err != nil || f.run == nil || f.run.state != stateOpen {
			return err
		}
		// As in setUp, a failure counts only for the server it happened on.
		next, since, dataFailed := f.newServer(), time.Time{}, f.run.lastError != ""
		if next != nil {
			since, dataFailed = next.created, dataFailed && f.run.serverID == next.id
		}
		stop = Stop{
			Restore: f.run.id, Stopped: dataFailed || setUpStops(f.failedSetUps, jobID, since),
			Continues: next != nil && next.takesSetUp(time.Now()) && f.unpaid() == "",
		}
		return nil
	})
	return stop, err
}

// setUpStops counts the job that just failed, whether or not its row says so
// yet, and the ones after since, when the new server was created.
func setUpStops(failed []failedSetUp, jobID string, since time.Time) bool {
	count := 1
	for _, one := range failed {
		if one.jobID != jobID && one.at.After(processStarted) && one.at.After(since) {
			count++
		}
	}
	return count >= len(retryPauses)
}

// SetUpKey is the key of the next set-up of an open restore, empty without one.
// It changes only when a set-up ends, so the sweep, a page and another replica
// that ask at the same time get one job.
func (s *Service) SetUpKey(ctx context.Context, tenantID, stackID string) (key string, err error) {
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var restore, ended string
		err := tx.QueryRowContext(ctx, `
			SELECT r.id, COALESCE((SELECT j.id FROM jobs j WHERE j.tenant_id = r.tenant_id AND j.stack_id = r.stack_id AND j.type = 'deploy'
				AND j.state IN ('completed', 'failed', 'cancelled') ORDER BY j.created_at DESC, j.id DESC LIMIT 1), 'first')
			FROM stack_home_restores r WHERE r.tenant_id = $1 AND r.stack_id = $2 AND r.state = 'open'
		`, tenantID, stackID).Scan(&restore, &ended)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		key = "home-restore-" + restore + "-after-" + ended
		return nil
	})
	return key, err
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
