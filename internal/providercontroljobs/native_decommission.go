package providercontroljobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	providerexecutor "github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

const (
	nativeDecommissionSource      = "provider_control_decommission_intent"
	nativeDecommissionWaitReason  = "waiting_provider_decommission"
	nativeDecommissionResumeDelay = 5 * time.Second
	maxNativeDecommissionBatch    = 100

	// nativeDecommissionUnsettledDelay is how often an unclear create is read
	// again while its server may still appear.
	nativeDecommissionUnsettledDelay = time.Minute

	// nativeDecommissionReservedGuestWaitReason marks a failed customer-
	// substrate provision whose reserved guest is present or not readable;
	// a present guest needs an operator cleanup decision.
	nativeDecommissionReservedGuestWaitReason = "waiting_substrate_guest_absence"
	// A present guest changes only through an operator; an unknown answer is
	// read again sooner.
	nativeDecommissionReservedGuestPresentDelay = 15 * time.Minute
	nativeDecommissionReservedGuestUnknownDelay = time.Minute

	// maxNativeDecommissionAttempts bounds how many decommission operations one
	// resource generation may open within nativeDecommissionAttemptWindow.
	// Deleting an already-deleted resource is harmless -- the adapter reads
	// before it deletes and treats a provider 404 as absence -- but an unbounded
	// retry would let a stuck job open a new provider operation on every pass.
	// When the budget is exhausted the capacity slot stays reserved and the
	// recovery loop reports the lease: the provider has refused to confirm
	// absence repeatedly and a human has to look.
	maxNativeDecommissionAttempts = 4

	// nativeDecommissionAttemptWindow is how long a failed attempt counts
	// against the budget. A budget that never re-arms turns a fixed cause into a
	// permanently billing VM: lease-5a45844e exhausted four attempts on
	// 2026-08-31 against an adapter defect, and after the defect was fixed no
	// product path could ever try again. Every later attempt still re-reads the
	// provider and deletes only exact recorded handles, so re-arming after the
	// window costs at most one bounded batch of attempts per window.
	nativeDecommissionAttemptWindow = 24 * time.Hour
)

var (
	errNativeDecommissionPending = errors.New("provider-control decommission is still converging")
	errNativeDecommissionCustody = errors.New("provider-control decommission custody is incomplete")
	// ErrNativeDecommissionFailed reports a decommission operation that reached
	// a terminal failure. It must surface as a job error rather than another
	// wait: the operation will never advance again, and an at-most-once
	// idempotency key returns that same terminal record on every retry.
	ErrNativeDecommissionFailed = errors.New("provider-control decommission failed terminally")
	// ErrNativeDecommissionAttemptsExhausted reports a generation whose
	// decommission attempt budget is spent. It is deliberately distinct from
	// ErrNativeDecommissionFailed: the last operation failed, but the reason the
	// job stops now is the budget, and the capacity slot stays reserved.
	ErrNativeDecommissionAttemptsExhausted = errors.New("provider-control decommission attempts are exhausted")
)

// NativeDecommissionExhaustedError is the typed form of
// ErrNativeDecommissionAttemptsExhausted. It names the provider reason of the
// last failed attempt and, when known, the time the attempt budget re-arms,
// so the owner gets the repair instead of an opaque gateway error.
type NativeDecommissionExhaustedError struct {
	LeaseID        string
	Attempts       int
	LastReasonCode string
	BudgetRearmsAt time.Time
	// RetriesByItself is true when StaleCapacityRecovery sends the deletion
	// again once the budget re-arms, so nobody has to act.
	RetriesByItself bool
	// LastFailure is internal detail and never crosses remote custody.
	LastFailure string `json:"-"`
}

func (e *NativeDecommissionExhaustedError) Error() string {
	if e == nil {
		return ErrNativeDecommissionAttemptsExhausted.Error()
	}
	message := fmt.Sprintf(
		"%v: lease %s exhausted %d decommission attempts within %s without proving provider absence",
		ErrNativeDecommissionAttemptsExhausted, e.LeaseID, e.Attempts, nativeDecommissionAttemptWindow,
	)
	if e.LastReasonCode != "" {
		message += "; last reason: " + e.LastReasonCode
	}
	if e.RetriesByItself {
		// The app recognizes this state by these words (provider-errors.ts).
		message += "; Homelab sends the deletion again by itself"
	}
	if e.LastFailure != "" {
		message += "; last failure: " + e.LastFailure
	}
	return message
}

// Is also matches jobs.ErrProviderDeletionPending while the deletion is retried
// without anybody's help.
func (e *NativeDecommissionExhaustedError) Is(target error) bool {
	return target == ErrNativeDecommissionAttemptsExhausted ||
		target == jobs.ErrProviderDeletionPending && e != nil && e.RetriesByItself
}

// NativeDecommissionPendingError is returned only after the exact
// generation-bound provider operation is durable and can be resumed by the
// provider-control reconciler. Preparation deadlocks and retry-attempt
// failures deliberately remain plain JobWaitErrors so callers cannot mistake
// a timer suggestion for persisted teardown custody.
type NativeDecommissionPendingError struct {
	Wait *jobs.JobWaitError
}

func (e *NativeDecommissionPendingError) Error() string {
	if e == nil || e.Wait == nil {
		return "provider-control decommission is pending"
	}
	return e.Wait.Error()
}

func (e *NativeDecommissionPendingError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Wait
}

// NativeDecommissionConfig composes the durable provider-control teardown
// application. The same database and application instances used by Runtime
// are mandatory so teardown intent, operation claims, receipts, registry
// projection, and capacity release share one authority boundary.
type NativeDecommissionConfig struct {
	Database            *sql.DB
	Application         providercontrol.OperationApplication
	Ledger              *providercontrol.PostgresLedger
	ProvisionResolution providercontrol.ProvisionResolutionApplication
	ResolutionSubject   string
	// ReservedGuestAbsence reads the reserved guest of a failed customer-
	// substrate provision and records its definitive absence
	// (internal/substrateruntime).
	ReservedGuestAbsence ReservedGuestAbsenceObserver
}

// ReservedGuestAbsenceObserver records the observation migration 190
// terminalizes a failed, resource-free Proxmox provision on. Any error leaves
// the head waiting; a present guest is never deleted on this path.
type ReservedGuestAbsenceObserver interface {
	ObserveReservedGuestAbsence(context.Context, providercontrol.OperationRecord) error
}

// NativeDecommissioner turns a stack/lease destroy request into an exact
// provider-control decommission operation. It never treats desired state,
// local cancellation, a missing workspace, or a provider delete acceptance as
// success. Only a terminal provider receipt projected into the RuntimeServer
// tombstone and, for commercial capacity, the capacity-release ledger produces
// a proof; a customer substrate guest proves through its exact guest custody.
type NativeDecommissioner struct {
	database    *sql.DB
	application providercontrol.OperationApplication
	ledger      *providercontrol.PostgresLedger
	resolution  providercontrol.ProvisionResolutionApplication
	subject     string
	servers     *controlplane.PostgresStore
	guests      ReservedGuestAbsenceObserver
}

func NewNativeDecommissioner(cfg NativeDecommissionConfig) (*NativeDecommissioner, error) {
	cfg.ResolutionSubject = strings.TrimSpace(cfg.ResolutionSubject)
	if cfg.Database == nil || cfg.Application == nil || cfg.Ledger == nil || cfg.ProvisionResolution == nil || cfg.ResolutionSubject == "" || cfg.ReservedGuestAbsence == nil {
		return nil, fmt.Errorf("providercontroljobs: native decommission database, application, ledger, provision resolution, subject, and reserved guest observer are required")
	}
	return &NativeDecommissioner{
		database: cfg.Database, application: cfg.Application, ledger: cfg.Ledger, resolution: cfg.ProvisionResolution,
		subject: cfg.ResolutionSubject,
		servers: controlplane.NewPostgresStore(cfg.Database),
		guests:  cfg.ReservedGuestAbsence,
	}, nil
}

type nativeDecommissionCandidate struct {
	TenantID           string
	StackID            string
	LeaseID            string
	LeaseRevision      uint64
	ServerID           string
	ResourceGeneration string
	ResourceDigest     string
	ProviderID         string
	OwnerID            string
	CancelledAt        time.Time
	ServerRevision     int64
	ServerGeneration   int64
	ServerLifecycle    string
	ServerDesired      string
	ProvisionOperation string
	Targets            []providerexecutor.ResourceTarget
	ResourceFree       bool
	// FailedAttempts counts the decommission operations this generation has
	// already terminalized as failed. It is what makes a retry a new operation
	// instead of a replay of the old verdict.
	FailedAttempts int
	// RecentFailedAttempts counts only the failures inside
	// nativeDecommissionAttemptWindow; it alone is charged against the budget.
	RecentFailedAttempts int
	// RearmBasisAfterNextFailure dates the charged failure whose expiry
	// re-arms the budget if this attempt fails and spends it.
	RearmBasisAfterNextFailure time.Time
}

func (candidate nativeDecommissionCandidate) alreadyDecommissioned() bool {
	return candidate.ServerLifecycle == string(serverregistry.LifecycleDecommissioned)
}

// retriesByItself reports whether StaleCapacityRecovery takes this deletion up
// again. It follows capacity reservations of a homelab, which a guest on the
// owner's own Proxmox never holds, and a conflict waits for a person.
func (candidate nativeDecommissionCandidate) retriesByItself(reasonCode string) bool {
	return candidate.ProviderID != "proxmox" && candidate.StackID != "" &&
		reasonCode != providerexecutor.ReasonCodeProviderConflict
}

type lockedNativeDecommissionCandidate struct {
	candidate nativeDecommissionCandidate
	leaseJSON string
}
