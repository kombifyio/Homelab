package httpguard

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardcompat"
)

const (
	journalReopenEvery       = 30 * time.Second
	exclusionTimeout         = 15 * time.Second
	redeliveryTick           = time.Second
	redeliveryCap            = time.Minute
	serverFaultRedeliveryCap = 5 * time.Minute
	compactEvery             = 10 * time.Minute
	reconcileRetryEvery      = 10 * time.Minute
	ephemeralDeliveryRetries = 6
	// legacyAuthority is the execution window granted to a command from a
	// control plane that predates the binding contract.
	legacyAuthority = guardcompat.LegacyAuthorityLifetime
)

// Reconciler is the observation oracle for a command whose outcome is unknown.
// It must be read-only: it decides whether the desired state is observable, and
// it never runs the original action again. The one exception is an identity
// recovery command, which it first cleans up after.
type Reconciler interface {
	Reconcile(ctx context.Context, request ReconcileRequest) ReconcileOutcome
}

// ReconcileRequest names the command and the non-secret facts recorded in the
// journal when it was admitted.
type ReconcileRequest struct {
	CommandID string
	Operation string
	Hint      ReconcileHint
	// DispatchedAt is when the command started to change the server.
	DispatchedAt time.Time
	// OpenFor is how long this process has known the outcome as open, on a
	// clock nobody can set.
	OpenFor time.Duration
}

// ReconcileOutcome is the oracle's finding. Any resolution other than
// observed_converged or not_applied is an escalation to an operator.
type ReconcileOutcome struct {
	Resolution string
	Reason     string
	// RetryAfter is when an outcome that stayed open is tried again; zero
	// selects reconcileRetryEvery.
	RetryAfter time.Duration
}

// ReconcileHint is the non-secret subset of a command a reconciliation needs.
// Candidate specs, capabilities and credentials are never recorded.
// Household hints retain the member's username, the projection action and the
// app grant; email and display name are never recorded.
type ReconcileHint struct {
	WorkingDirectory  string                      `json:"working_directory,omitempty"`
	SpecPath          string                      `json:"spec_path,omitempty"`
	InstanceID        string                      `json:"stackkit_instance_id,omitempty"`
	Release           *agentpb.StackKitReleasePin `json:"release,omitempty"`
	Offline           bool                        `json:"offline,omitempty"`
	ConnectorServerID string                      `json:"connector_server_id,omitempty"`
	TargetRelease     string                      `json:"target_release,omitempty"`
	HouseholdUsername string                      `json:"household_username,omitempty"`
	HouseholdAction   string                      `json:"household_action,omitempty"`
	HouseholdAppsSet  bool                        `json:"household_apps_set,omitempty"`
	HouseholdApps     []string                    `json:"household_apps,omitempty"`
	// OwnApplicationOperation is the step of an own application, never its
	// document.
	OwnApplicationOperation string `json:"own_application_operation,omitempty"`
	// Run is set for a start, stop or restart only.
	Run *RunTarget `json:"run,omitempty"`
}

// ProcessRecord identifies a started executor process group.
type ProcessRecord struct {
	PID        int
	PGID       int
	StartTicks uint64
}

// DurableOptions enables the durable operation path of a Guard.
type DurableOptions struct {
	// Dir is the Guard state directory that holds the journal.
	Dir string
	// CustodyRoot binds every open and retry to admitted node custody. The caller
	// keeps it open until the client stops; each journal owns a separate clone.
	CustodyRoot *os.Root
	Journal     journal.Options
	// Reconciler resolves an outcome_unknown command by observation. Nil means
	// every mutating unknown is escalated to an operator.
	Reconciler Reconciler
	// ObserveRun reads a service or container right before its restart, so a
	// lost answer can be settled by comparing. Nil or an error leaves such an
	// outcome to the owner.
	ObserveRun func(ctx context.Context, target RunTarget) (ServiceRun, error)
	// ObserveProcess wraps the execution context so the executor reports its
	// process group right after it starts.
	ObserveProcess func(ctx context.Context, record func(ProcessRecord)) context.Context
	Now            func() time.Time
	// Monotonic reads a process-monotonic clock; it bounds a command's
	// authority independently of the wall clock. Nil uses time.Since of the
	// process-local start of durable operations.
	Monotonic func() time.Duration
}

type offeredCommand struct {
	raw     []byte
	command *agentpb.StackKitCommand
	binding *guardbinding.Binding
	// resolutions are operator resolution revisions for commands this Guard
	// still holds as unsettled. They carry no command.
	resolutions []guardbinding.OperatorResolutionNotice
	// predecessor is a recovery statement for held outcomes of an earlier
	// worker binding. It carries no command.
	predecessor *guardbinding.PredecessorRecovery
}

type durableRequest struct {
	controlRequest
	CommandID     string   `json:"command_id,omitempty"`
	KnownCommands []string `json:"known_commands,omitempty"`
	// JournalUnreadable: KnownCommands says nothing, because the journal could
	// not be read.
	JournalUnreadable bool                       `json:"journal_unreadable,omitempty"`
	Report            *guardbinding.ResultReport `json:"report,omitempty"`
	// HeldPredecessorCommands asks for a recovery statement for outcomes held
	// from an earlier worker binding of the same tenant.
	HeldPredecessorCommands []guardbinding.PredecessorCommand `json:"held_predecessor_commands,omitempty"`
	// PredecessorWorkerID and PredecessorRecovery deliver one such outcome.
	PredecessorWorkerID string                            `json:"predecessor_worker_id,omitempty"`
	PredecessorRecovery *guardbinding.PredecessorRecovery `json:"predecessor_recovery,omitempty"`
}

type durableOps struct {
	c    *Client
	opts DurableOptions

	mu           sync.Mutex
	store        *journal.Store
	openErr      error
	lastOpen     time.Time
	recoveredFor *journal.Store
	sensitive    map[string][]byte
	cleared      map[string]bool
	// reconciled is when an open outcome is tried again.
	reconciled map[string]time.Time
	// openSince is when this process first saw an outcome open (Monotonic).
	openSince   map[string]time.Duration
	backoff     map[string]*deliveryBackoff
	wake        chan struct{}
	lastCompact time.Time
	// predecessor is the verified recovery statement for outcomes held from an
	// earlier worker binding; it lives in memory only and expires on its own.
	predecessor      *guardbinding.PredecessorRecovery
	lastPredecessor  time.Time
	predecessorAsked map[string]time.Time
}

type deliveryBackoff struct {
	attempt int
	next    time.Time
}

// EnableDurableOperations switches the typed command path of this Guard to the
// journaled, bound and acknowledged protocol. It must be called before Run. A
// journal that cannot be opened does not stop the Guard: new mutations are
// denied with guidance and read-only diagnosis keeps working.
func (c *Client) EnableDurableOperations(opts DurableOptions) {
	if opts.Now == nil {
		opts.Now = func() time.Time { return time.Now().UTC() }
	}
	if opts.Monotonic == nil {
		anchor := time.Now()
		opts.Monotonic = func() time.Duration { return time.Since(anchor) }
	}
	d := &durableOps{
		c: c, opts: opts, sensitive: map[string][]byte{}, cleared: map[string]bool{},
		reconciled: map[string]time.Time{}, openSince: map[string]time.Duration{}, backoff: map[string]*deliveryBackoff{}, wake: make(chan struct{}, 1),
	}
	d.mu.Lock()
	d.openLocked()
	d.mu.Unlock()
	c.durable = d
}
