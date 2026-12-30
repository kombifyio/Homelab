// Package agentcontrol provides the typed command rendezvous used by outbound
// HTTPS Guard agents when the dedicated mTLS gRPC listener is unavailable.
package agentcontrol

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/ril/nodeproof"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

var (
	ErrCommandNotPending = errors.New("agent control command is not pending")
	ErrResultRejected    = errors.New("agent control result was rejected")
	// ErrCommandCancelledBeforeDispatch reports a durable command whose sender
	// gave up before any agent received it: nothing ran on the host.
	ErrCommandCancelledBeforeDispatch = errors.New("agent control command was cancelled before an agent received it")
	// ErrCommandWithheldByMutatingFence reports a mutating command that stayed
	// queued because an earlier mutating command on the same worker still has an
	// unsettled outcome (dispatched or outcome_unknown).
	ErrCommandWithheldByMutatingFence = errors.New("agent control command was withheld by an unsettled mutating command on this worker")
	// ErrAgentObserveOnly reports a mutating command that stayed queued because
	// the worker's identity is not bound for mutating work (observe-only legacy
	// bearer, upgrade_pending, or revoked).
	ErrAgentObserveOnly = errors.New("agent control command was withheld because the worker identity is not bound for mutating work")
	// ErrApprovalEnded reports a queued command whose approval was taken back or
	// replaced before its server fetched it.
	ErrApprovalEnded = errors.New("the approval of this command ended before its server fetched it")
	// ErrCommandExists reports a durable command whose command_id was sent
	// before: nothing new was queued. A caller with a deterministic id reads
	// it as "already sent".
	ErrCommandExists = errors.New("typed HTTPS StackKits command_id already exists")
)

// CommandAuthorityLifetime is how long a durable typed command stays
// dispatchable. Each command carries its own window from its enqueue, and the
// Guard checks it when the effect starts, so a caller's per-command execution
// budget plus its result grace must end well inside it.
const CommandAuthorityLifetime = guardcompat.CommandAuthorityLifetime

// cancelledBeforeDispatchPrefix marks the stored error of a command failed
// while still queued, so a re-attaching reader can tell it from a real
// failure.
const (
	cancelledBeforeDispatchPrefix = "cancelled_before_dispatch: "
	withheldByMutatingFenceMarker = "withheld_by_mutating_fence: "
	withheldObserveOnlyMarker     = "withheld_observe_only: "
	approvalEndedMarker           = "approval_ended: "
)

// MissingCapabilityError refuses a command to an agent that does not
// advertise a capability the command requires.
type MissingCapabilityError struct {
	AgentID    string
	Capability string
}

func (e *MissingCapabilityError) Error() string {
	return fmt.Sprintf("agent %q does not advertise %s", e.AgentID, e.Capability)
}

type pendingCommand struct {
	agentID    string
	command    *agentpb.StackKitCommand
	dispatched bool
	outcome    chan commandOutcome
}

type commandOutcome struct {
	result *agentpb.StackKitResult
	err    error
}

// Hub is an authenticated, typed rendezvous. Authentication and tenant/owner
// binding happen in the HTTP route before Poll or SubmitResult is reached.
// The Hub never accepts argv, environment variables, or generic shell input.
type Hub struct {
	mu      sync.Mutex
	pending map[string][]*pendingCommand
	notify  map[string]chan struct{}
	db      *sql.DB
	// transientIdentity holds capabilities only for their original synchronous
	// sender. Durable outcomes never contain these bytes.
	transientIdentity  map[transientIdentityKey]*transientIdentityWaiter
	householdRelay     *HouseholdRelayClient
	householdReplica   string
	householdRelaySeen map[transientIdentityKey]time.Time
	// needsOperatorAfter is the policy time after which an unresolved outcome is
	// shown as needing an operator; zero selects DefaultNeedsOperatorAfter.
	needsOperatorAfter time.Duration
	// settled is told of a command that ended without a result (OnSettled).
	settled func(ctx context.Context, tenantID, commandID string, command *agentpb.StackKitCommand, reason string)
	// admitHandOut reads the approval behind a queued command (AdmitHandOut).
	admitHandOut func(ctx context.Context, tenantID, agentID, commandID string) (ConfirmHandOut, error)
	// fenceChecker decides an ExecutionFence on the memory path.
	fenceChecker FenceChecker
}

func NewHub(databases ...*sql.DB) *Hub {
	hub := &Hub{
		pending: make(map[string][]*pendingCommand),
		notify:  make(map[string]chan struct{}),
	}
	if len(databases) > 0 {
		hub.db = databases[0]
	}
	return hub
}

// OnSettled installs what is told of every cut-off command its Guard settled,
// after the outcome is committed. The sender may have stopped waiting for it.
func (h *Hub) OnSettled(observe func(ctx context.Context, tenantID, commandID string, command *agentpb.StackKitCommand, reason string)) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.settled = observe
	h.mu.Unlock()
}

// ConfirmHandOut locks, inside the dispatch transaction, everything the
// approval was read from and reports whether it is still what was read. It must
// not wait for another transaction: false or an error means read again. What
// takes the approval back is then committed either before the hand-out, which it
// stops, or after it.
type ConfirmHandOut func(ctx context.Context, tx *sql.Tx) (bool, error)

// AdmitHandOut installs what reads the approval behind a command that acts on a
// container, right before a server receives it: the command can have waited in
// the queue since it was sent. ErrApprovalEnded ends the command; any other
// error leaves it queued. Without it no such command is handed out.
func (h *Hub) AdmitHandOut(admit func(ctx context.Context, tenantID, agentID, commandID string) (ConfirmHandOut, error)) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.admitHandOut = admit
	h.mu.Unlock()
}

// SendStackKitCommand implements the jobs.StackKitCommandSender seam.
func (h *Hub) SendStackKitCommand(ctx context.Context, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if h != nil && h.db != nil {
		return nil, fmt.Errorf("typed HTTPS StackKits command requires tenant-scoped dispatch")
	}
	return h.sendInMemory(ctx, "", agentID, command)
}

// SendStackKitCommandForTenant persists the rendezvous before an agent can
// observe it. Every SaaS replica therefore polls and completes the same command.
func (h *Hub) SendStackKitCommandForTenant(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if h == nil || h.db == nil {
		return h.sendInMemory(ctx, tenantID, agentID, command)
	}
	return h.sendDurable(ctx, tenantID, agentID, command)
}

func (h *Hub) sendInMemory(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if command.GetReleaseObservation() != nil || command.GetUpdateInspection() != nil || command.GetAutomaticPolicyAuthorized() {
		return nil, fmt.Errorf("%w: automatic updates and observations require the durable tenant Hub", ErrCommandCancelledBeforeDispatch)
	}
	if requiresHandOutApproval(command) {
		return nil, fmt.Errorf("%w: container control actions require the durable tenant Hub", ErrCommandCancelledBeforeDispatch)
	}
	if h == nil {
		return nil, fmt.Errorf("typed HTTPS StackKits command path is not initialized")
	}
	agentID = strings.TrimSpace(agentID)
	if agentID == "" || command == nil || strings.TrimSpace(command.GetCommandId()) == "" {
		return nil, fmt.Errorf("typed HTTPS StackKits command requires agent and command ids")
	}
	command = proto.Clone(command).(*agentpb.StackKitCommand)
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, err
	}
	if err := h.checkExecutionFenceInMemory(ctx, tenantID); err != nil {
		return nil, err
	}
	entry := &pendingCommand{
		agentID: agentID,
		command: command,
		outcome: make(chan commandOutcome, 1),
	}
	h.mu.Lock()
	for _, entries := range h.pending {
		for _, pending := range entries {
			if pending.command.GetCommandId() == command.GetCommandId() {
				h.mu.Unlock()
				return nil, fmt.Errorf("typed HTTPS StackKits command_id %q is already pending", command.GetCommandId())
			}
		}
	}
	h.pending[agentID] = append(h.pending[agentID], entry)
	h.signalLocked(agentID)
	h.mu.Unlock()

	select {
	case outcome := <-entry.outcome:
		h.remove(entry)
		return outcome.result, outcome.err
	case <-ctx.Done():
		h.remove(entry)
		return nil, ctx.Err()
	}
}

// Poll returns the next undispatched typed command for this exact agent. A
// command is dispatched once; a lost response fails closed rather than
// replaying an apply operation after an ambiguous transport failure.
func (h *Hub) Poll(ctx context.Context, agentID string, capabilities []string) (*agentpb.StackKitCommand, bool, error) {
	if h != nil && h.db != nil {
		return nil, false, fmt.Errorf("typed HTTPS StackKits poll requires tenant scope")
	}
	return h.pollInMemory(ctx, agentID, capabilities, false)
}

func (h *Hub) PollForTenant(ctx context.Context, tenantID, agentID string, capabilities []string) (*agentpb.StackKitCommand, bool, error) {
	if h == nil || h.db == nil {
		return h.pollInMemory(ctx, agentID, capabilities, false)
	}
	return h.pollDurable(ctx, tenantID, agentID, capabilities)
}

// pollInMemory hands out the next command. observeOnly withholds every
// mutating command: a worker that authenticates with a bearer credential alone
// may observe but never be made to change its host. A mutating command is
// refused to a worker that does not advertise the binding contract.
func (h *Hub) pollInMemory(ctx context.Context, agentID string, capabilities []string, observeOnly bool) (*agentpb.StackKitCommand, bool, error) {
	if h == nil {
		return nil, false, nil
	}
	agentID = strings.TrimSpace(agentID)
	for {
		h.mu.Lock()
		for _, entry := range h.pending[agentID] {
			if entry.dispatched || (observeOnly && stackkitcommand.IsMutatingCommand(entry.command)) {
				continue
			}
			if requiresHandOutApproval(entry.command) {
				// Container control actions require transactional hand-out
				// approval and must never forward through the in-memory Hub.
				entry.dispatched = true
				select {
				case entry.outcome <- commandOutcome{err: fmt.Errorf("%w: %w", ErrCommandCancelledBeforeDispatch, ErrApprovalEnded)}:
				default:
				}
				continue
			}
			for _, capability := range stackkitcommand.RequiredAgentCapabilities(entry.command) {
				if !containsCapability(capabilities, capability) {
					entry.dispatched = true
					h.mu.Unlock()
					err := &MissingCapabilityError{AgentID: agentID, Capability: capability}
					entry.outcome <- commandOutcome{err: err}
					return nil, false, err
				}
			}
			if stackkitcommand.IsMutatingCommand(entry.command) {
				if denial := guardbinding.AdmitMutatingDispatch(capabilities); denial != nil {
					// Mixed versions fail closed: no unbound mutation path.
					entry.dispatched = true
					select {
					case entry.outcome <- commandOutcome{err: denial}:
					default:
					}
					continue
				}
			}
			entry.dispatched = true
			command := proto.Clone(entry.command).(*agentpb.StackKitCommand)
			h.mu.Unlock()
			return command, true, nil
		}
		notify := h.notifyChannelLocked(agentID)
		h.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, nil
		case <-httpx.Draining(ctx):
			return nil, false, nil
		case <-notify:
		}
	}
}

func (h *Hub) SubmitResult(agentID string, result *agentpb.StackKitResult) error {
	if h != nil && h.db != nil {
		return fmt.Errorf("typed HTTPS StackKits result requires tenant scope")
	}
	return h.submitResultInMemory(agentID, result)
}

func (h *Hub) SubmitResultForTenant(ctx context.Context, tenantID, agentID string, result *agentpb.StackKitResult) error {
	if h == nil || h.db == nil {
		return h.submitResultInMemory(agentID, result)
	}
	return h.submitResultDurable(ctx, tenantID, agentID, result)
}

func (h *Hub) submitResultInMemory(agentID string, result *agentpb.StackKitResult) error {
	if h == nil || result == nil {
		return ErrResultRejected
	}
	result = proto.Clone(result).(*agentpb.StackKitResult)
	agentID = strings.TrimSpace(agentID)
	commandID := strings.TrimSpace(result.GetCommandId())
	if agentID == "" || commandID == "" {
		return ErrResultRejected
	}
	h.mu.Lock()
	var target *pendingCommand
	for _, entry := range h.pending[agentID] {
		if entry.command.GetCommandId() != commandID || !entry.dispatched {
			continue
		}
		target = entry
		break
	}
	h.mu.Unlock()
	if target == nil {
		return ErrCommandNotPending
	}
	if err := validateReceivedResult(result, target.command); err != nil {
		select {
		case target.outcome <- commandOutcome{err: fmt.Errorf("typed StackKits result rejected: %w", err)}:
		default:
		}
		return fmt.Errorf("%w: %v", ErrResultRejected, err)
	}

	result = receivedStackKitResult(target.command, result)

	h.mu.Lock()
	defer h.mu.Unlock()
	for _, entry := range h.pending[agentID] {
		if entry != target || !entry.dispatched {
			continue
		}
		select {
		case entry.outcome <- commandOutcome{result: proto.Clone(result).(*agentpb.StackKitResult)}:
			return nil
		default:
			return ErrResultRejected
		}
	}
	return ErrCommandNotPending
}

func (h *Hub) sendDurable(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if command.GetReleaseObservation() != nil || command.GetUpdateInspection() != nil {
		return nil, fmt.Errorf("%w: application reads require an authenticated idle poll", ErrCommandCancelledBeforeDispatch)
	}
	if _, fenced := ExecutionFenceFromContext(ctx); fenced && command.GetAutomaticPolicyAuthorized() {
		// The fence locks jobs first in the enqueue transaction. An
		// automatic-policy command then locks the update breaker and claim
		// tables and its job FOR UPDATE, the reverse of the automatic reclaim's
		// order, so the two never travel together.
		return nil, fmt.Errorf("%w: %w", ErrExecutionFenceUnavailable, ErrCommandCancelledBeforeDispatch)
	}
	tenantID = strings.TrimSpace(tenantID)
	agentID = strings.TrimSpace(agentID)
	if tenantID == "" || agentID == "" || command == nil || strings.TrimSpace(command.GetCommandId()) == "" {
		return nil, fmt.Errorf("typed HTTPS StackKits command requires tenant, agent, and command ids")
	}
	command = proto.Clone(command).(*agentpb.StackKitCommand)
	if err := stackkitcommand.ValidateCommand(command); err != nil {
		return nil, err
	}
	var transient *transientIdentityWaiter
	if stackkitcommand.CarriesTransientIdentityResult(command) {
		// Bound the capability's lifetime even when a caller omitted a deadline.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, transientIdentityLifetime)
		defer cancel()
		var err error
		transient, err = h.registerTransientIdentity(ctx, tenantID, agentID, command)
		if err != nil {
			return nil, err
		}
		defer h.removeTransientIdentity(tenantID, agentID, command.CommandId, transient)
		h.mu.Lock()
		relay := h.householdRelay
		h.mu.Unlock()
		if relay != nil && command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_PROJECT {
			stream, err := relay.register(ctx, tenantID, agentID, command)
			if err != nil {
				return nil, err
			}
			defer stream.body.Close()
			go func() {
				result, err := stream.receive()
				if err != nil {
					return
				}
				defer clear(result.SensitiveResultJson)
				if stackkitcommand.ValidateResult(result, command) == nil {
					h.deliverTransientIdentity(tenantID, agentID, command, result)
				}
			}()
		}
	}
	grantExpiry, err := authorityDeadline(ctx)
	if err != nil {
		return nil, err
	}
	persistedCommand := command
	authoritySeconds := CommandAuthorityLifetime.Seconds()
	var sealedProof []byte
	var proofExpires int64
	if proof := command.GetRilExecutionProof(); proof != nil {
		facts, err := nodeproof.InspectTransport(proof)
		if err != nil {
			return nil, err
		}
		now := time.Now().UTC()
		proofExpires, err = rilQueueProofExpiry(ctx, facts.Exp, now)
		if err != nil {
			return nil, err
		}
		remaining := time.Unix(proofExpires, 0).Sub(now).Seconds()
		if remaining <= 0 {
			return nil, fmt.Errorf("RIL claim expired before enqueue")
		}
		if remaining < authoritySeconds {
			authoritySeconds = remaining
		}
		key, err := rilQueueKey()
		if err != nil {
			return nil, err
		}
		sealedProof, err = sealRILProof(key, tenantID, agentID, command.CommandId, proof, proofExpires, now)
		clear(key)
		if err != nil {
			return nil, err
		}
		persistedCommand = proto.Clone(command).(*agentpb.StackKitCommand)
		persistedCommand.RilExecutionProof = &agentpb.RILExecutionProof{ProofDigest: proof.ProofDigest}
	}
	payload, err := protojson.Marshal(persistedCommand)
	if err != nil {
		return nil, fmt.Errorf("encode typed StackKits command: %w", err)
	}
	tx, err := h.tenantTx(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	if stackkitcommand.IsMutatingCommand(command) {
		// The lock the hand-out takes: nothing that changes the home gets
		// between a restart's last look at the queue and its insert.
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "typed-agent-dispatch/"+tenantID+"/"+agentID); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	if observation, guarded := ctx.Value(unchangedSinceKey{}).(HostObservation); guarded {
		activity, err := hostActivitySinceTx(ctx, tx, tenantID, agentID, observation)
		if err == nil && activity.Changing {
			err = ErrHostChangedSinceObservation
		}
		if err != nil {
			_ = tx.Rollback()
			return nil, fmt.Errorf("%w: %w", ErrCommandCancelledBeforeDispatch, err)
		}
	}
	if fence, fenced := ExecutionFenceFromContext(ctx); fenced {
		if fenceErr := lockExecutionFenceTx(ctx, tx, tenantID, fence); fenceErr != nil {
			_ = tx.Rollback()
			return nil, fenceErr
		}
	}
	if err := checkHouseholdEnqueueIntent(ctx, tx, tenantID, agentID, command, payload); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if command.AutomaticPolicyAuthorized {
		expires, bindErr := controlplane.BindAutomaticUpdateTx(ctx, tx, tenantID, agentID, command, nil)
		if errors.Is(bindErr, controlplane.ErrAutomaticReleaseSuperseded) {
			// The job records its dispatch with the command, so without that
			// record no attempt ever queued one.
			var recorded bool
			if err := tx.QueryRowContext(ctx, `SELECT payload_json ? 'automatic_update_dispatch' FROM jobs WHERE tenant_id=$1 AND id=$2`,
				tenantID, command.CommandId).Scan(&recorded); err == nil && !recorded {
				bindErr = fmt.Errorf("%w: %w", ErrCommandCancelledBeforeDispatch, bindErr)
			}
		}
		if bindErr != nil {
			_ = tx.Rollback()
			// A previous attempt could already have committed. No replay or
			// pre-dispatch cancellation can be inferred from a failed binding.
			return nil, fmt.Errorf("bind automatic update: %w", bindErr)
		}
		if grantExpiry == nil || expires.Before(*grantExpiry) {
			grantExpiry = &expires
		}
	}
	// The hand-out goes by created_at. The time of the insert, not of the
	// transaction's start, keeps the order in which changes took the lock.
	// Retention counts from the settlement when that came after the authority:
	// a person may settle an unknown outcome days later, and whoever waits for
	// it still has to read the decision.
	result, err := tx.ExecContext(ctx, `
		WITH cleanup AS (
			DELETE FROM typed_agent_commands
			WHERE tenant_id = $2 AND command_family = 'stackkit' AND state IN ('completed', 'failed') AND GREATEST(expires_at, completed_at) < now() - make_interval(secs => $6)
		)
		INSERT INTO typed_agent_commands (command_id, tenant_id, agent_id, command_json, created_at, expires_at, ril_proof_ciphertext, ril_proof_expires_at)
        VALUES ($1, $2, $3, $4::jsonb, clock_timestamp(), LEAST(now() + make_interval(secs => $5), CASE WHEN $8 = 0 THEN NULL ELSE to_timestamp($8) END, $9::timestamptz), $7, CASE WHEN $8 = 0 THEN NULL ELSE to_timestamp($8) END)
		ON CONFLICT (command_id) DO NOTHING
	`, command.GetCommandId(), tenantID, agentID, payload, authoritySeconds, guardcompat.SettledCommandRetention.Seconds(), sealedProof, proofExpires, grantExpiry)
	if err == nil {
		var inserted int64
		inserted, err = result.RowsAffected()
		if err == nil && inserted == 0 {
			err = fmt.Errorf("%w: %q", ErrCommandExists, command.GetCommandId())
		}
	}
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.signalLocked(stackKitWakeKey(tenantID, agentID))
	h.mu.Unlock()
	if proofExpires > 0 {
		h.scheduleRILProofExpiry(tenantID, command.CommandId, proofExpires)
	}

	outcome, err := h.awaitDurable(ctx, tenantID, command.GetCommandId(), transient)
	if err != nil && ctx.Err() != nil {
		// Only a command no agent has received yet is withdrawn. A dispatched
		// command keeps running on the host; its durable outcome stays readable
		// through AwaitStackKitCommandForTenant. A restarted caller can
		// re-attach, but a one-time identity capability cannot be recovered.
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		withdrawn, withdrawErr := h.withdrawQueued(cleanupCtx, tenantID, agentID, command.GetCommandId(), stackkitcommand.IsMutatingCommand(command), ctx.Err())
		cancel()
		if withdrawn {
			// Nothing ran on the host: either it never polled, or a mutating
			// fence / non-bound worker identity withheld the command.
			return nil, withdrawErr
		}
		return nil, ctx.Err()
	}
	if err == nil && outcome != nil && outcome.Success && transient != nil {
		return transient.attach(ctx, outcome)
	}
	return outcome, err
}

// AwaitStackKitCommandForTenant waits for the durable outcome of a command
// sent earlier, by this or another process, without sending anything.
// Successful capability-bearing identity results require their original
// synchronous waiter and return ErrTransientIdentityResultUnavailable here.
func (h *Hub) AwaitStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (*agentpb.StackKitResult, error) {
	if h == nil || h.db == nil {
		return nil, fmt.Errorf("typed HTTPS StackKits re-attach requires the durable command store")
	}
	tenantID, commandID = strings.TrimSpace(tenantID), strings.TrimSpace(commandID)
	if tenantID == "" || commandID == "" {
		return nil, fmt.Errorf("typed HTTPS StackKits re-attach requires tenant and command ids")
	}
	return h.awaitDurable(ctx, tenantID, commandID, nil)
}

// Durable command states reported by InspectStackKitCommandForTenant.
const (
	CommandStateQueued         = "queued"
	CommandStateDispatched     = "dispatched"
	CommandStateCompleted      = "completed"
	CommandStateFailed         = "failed"
	CommandStateOutcomeUnknown = "outcome_unknown"
)

// CommandInspection is one read of a durable StackKits command row.
type CommandInspection struct {
	// Found is false when no StackKits command with the id exists: it was
	// never enqueued or retention removed it.
	Found bool
	// State is one of the CommandState constants.
	State string
	// Result is the stored result, if any, without SensitiveResultJson.
	Result *agentpb.StackKitResult
	// Error is the stored error text of a failed command.
	Error string
	// Command is the command as it was enqueued, AgentID its addressee.
	Command *agentpb.StackKitCommand
	AgentID string
	// Revision is the last committed revision, zero while there is none.
	// RevisionState and Resolution are what it reported, and SettledByOperator
	// says that a person committed it instead of the Guard.
	Revision                  int64
	RevisionState, Resolution string
	SettledByOperator         bool
	// CreatedAt and ExpiresAt bound the command's authority; DispatchedAt is
	// zero until an agent received it, CompletedAt until the command ended.
	CreatedAt, ExpiresAt, DispatchedAt, CompletedAt time.Time
	// Mutating is the row's fence flag: true while a command that may change
	// its host is dispatched or its outcome is unknown, false while it is
	// queued and after a terminal outcome.
	Mutating bool
}

// InspectStackKitCommandForTenant reads a durable command row once, without
// waiting and without changing it. Unlike AwaitStackKitCommandForTenant it
// reports queued and dispatched commands, their authority window and the
// stored command. A missing row is Found = false with a nil error; any other
// read failure is an error. Successful capability-bearing identity results
// return ErrTransientIdentityResultUnavailable, as on re-attach.
func (h *Hub) InspectStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (CommandInspection, error) {
	if h == nil || h.db == nil {
		return CommandInspection{}, fmt.Errorf("typed HTTPS StackKits inspection requires the durable command store")
	}
	tenantID, commandID = strings.TrimSpace(tenantID), strings.TrimSpace(commandID)
	if tenantID == "" || commandID == "" {
		return CommandInspection{}, fmt.Errorf("typed HTTPS StackKits inspection requires tenant and command ids")
	}
	tx, err := h.tenantTx(ctx, tenantID)
	if err != nil {
		return CommandInspection{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var (
		inspection     CommandInspection
		resultPayload  []byte
		commandPayload []byte
		commandError   sql.NullString
		dispatchedAt   sql.NullTime
		completedAt    sql.NullTime
	)
	err = tx.QueryRowContext(ctx, `
		SELECT c.state, c.result_json, c.error, c.command_json, c.created_at, c.expires_at, c.dispatched_at, c.completed_at, c.mutating,
		       c.agent_id, COALESCE(r.revision, 0), COALESCE(r.state, ''), COALESCE(r.resolution, ''), COALESCE(r.actor_kind = 'operator', false)
		FROM typed_agent_commands c
		LEFT JOIN typed_agent_command_revisions r ON r.command_id = c.command_id AND r.revision = c.result_revision
		WHERE c.tenant_id = $1 AND c.command_id = $2 AND c.command_family = 'stackkit'
	`, tenantID, commandID).Scan(&inspection.State, &resultPayload, &commandError, &commandPayload,
		&inspection.CreatedAt, &inspection.ExpiresAt, &dispatchedAt, &completedAt, &inspection.Mutating,
		&inspection.AgentID, &inspection.Revision, &inspection.RevisionState, &inspection.Resolution, &inspection.SettledByOperator)
	if errors.Is(err, sql.ErrNoRows) {
		return CommandInspection{}, nil
	}
	if err != nil {
		return CommandInspection{}, err
	}
	inspection.Found = true
	inspection.Error = commandError.String
	if dispatchedAt.Valid {
		inspection.DispatchedAt = dispatchedAt.Time
	}
	if completedAt.Valid {
		inspection.CompletedAt = completedAt.Time
	}
	if err := inspection.decode(commandID, commandPayload, resultPayload); err != nil {
		return CommandInspection{}, err
	}
	return inspection, nil
}

// decode fills Command and Result from the stored JSON.
func (inspection *CommandInspection) decode(commandID string, commandPayload, resultPayload []byte) error {
	command := &agentpb.StackKitCommand{}
	if err := protojson.Unmarshal(commandPayload, command); err != nil {
		return fmt.Errorf("decode stored StackKits command %s: %w", commandID, err)
	}
	inspection.Command = command
	if len(resultPayload) == 0 || string(resultPayload) == "null" {
		return nil
	}
	result := &agentpb.StackKitResult{}
	if err := protojson.Unmarshal(resultPayload, result); err != nil {
		return fmt.Errorf("decode stored StackKits result %s: %w", commandID, err)
	}
	// History is public-only; never reconstruct a capability from it.
	clear(result.SensitiveResultJson)
	result.SensitiveResultJson = nil
	if inspection.State == CommandStateCompleted && result.Success && stackkitcommand.CarriesTransientIdentityResult(command) {
		return ErrTransientIdentityResultUnavailable
	}
	inspection.Result = result
	return nil
}

// awaitDurable polls the command's outcome. Each read is a short tenant
// transaction on the shared pool, so the interval starts at 200 ms and grows
// to one second within about two seconds, and to two seconds once the command
// has run for five minutes. A Guard needs at least a poll cycle to pick a
// command up, so a faster loop only spends pooled connections.
func (h *Hub) awaitDurable(ctx context.Context, tenantID, commandID string, transient *transientIdentityWaiter) (*agentpb.StackKitResult, error) {
	started := time.Now()
	interval := 200 * time.Millisecond
	for {
		result, done, err := h.readDurableOutcome(ctx, tenantID, commandID, transient)
		if err != nil || done {
			return result, err
		}
		if time.Since(started) > 5*time.Minute {
			interval = 2 * time.Second
		} else if interval = interval * 3 / 2; interval > time.Second {
			interval = time.Second
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func (h *Hub) pollDurable(ctx context.Context, tenantID, agentID string, capabilities []string) (*agentpb.StackKitCommand, bool, error) {
	// A caller that goes through the plain poll cannot carry a binding: it is a
	// legacy dispatch, flagged as such in the durable record.
	legacy := make([]string, 0, len(capabilities))
	for _, capability := range capabilities {
		if !strings.EqualFold(strings.TrimSpace(capability), guardbinding.Capability) {
			legacy = append(legacy, capability)
		}
	}
	offer, found, err := h.PollBoundForTenant(ctx, PollOptions{TenantID: tenantID, AgentID: agentID, Capabilities: legacy})
	if err != nil || !found {
		return nil, false, err
	}
	return offer.Command, true, nil
}

func (h *Hub) submitResultDurable(ctx context.Context, tenantID, agentID string, result *agentpb.StackKitResult) error {
	if result == nil {
		return ErrResultRejected
	}
	tenantID = strings.TrimSpace(tenantID)
	agentID = strings.TrimSpace(agentID)
	commandID := strings.TrimSpace(result.GetCommandId())
	if tenantID == "" || agentID == "" || commandID == "" {
		return ErrResultRejected
	}
	tx, err := h.tenantTx(ctx, tenantID)
	if err != nil {
		return err
	}
	var payload []byte
	var state string
	var contract sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT command_json, state, contract_version FROM typed_agent_commands
		WHERE tenant_id = $1 AND agent_id = $2 AND command_id = $3
		FOR UPDATE
	`, tenantID, agentID, commandID).Scan(&payload, &state, &contract)
	if errors.Is(err, sql.ErrNoRows) || state != "dispatched" {
		_ = tx.Rollback()
		return ErrCommandNotPending
	}
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if contract.String == guardbinding.ContractVersion {
		// A bound command is settled only by a revisioned, digest-checked
		// report; a bare result would bypass the idempotency and ack contract.
		_ = tx.Rollback()
		return guardbinding.Denyf(guardbinding.CodeResultRejected, "command was dispatched under the binding contract and requires a revisioned report")
	}
	command := &agentpb.StackKitCommand{}
	if err := protojson.Unmarshal(payload, command); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := validateReceivedResult(result, command); err != nil {
		message := "typed StackKits result rejected: " + err.Error()
		if _, updateErr := tx.ExecContext(ctx, `
			UPDATE typed_agent_commands
			SET state = 'failed', error = $2, completed_at = now()
			WHERE command_id = $1 AND state = 'dispatched'
		`, commandID, message); updateErr != nil {
			_ = tx.Rollback()
			return updateErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		return fmt.Errorf("%w: %v", ErrResultRejected, err)
	}
	result = receivedStackKitResult(command, result)
	resultPayload, err := protojson.Marshal(durableStackKitResult(result))
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE typed_agent_commands
		SET state = 'completed', result_json = $2::jsonb, completed_at = now(), error = NULL
		WHERE command_id = $1
	`, commandID, resultPayload); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	h.deliverTransientIdentity(tenantID, agentID, command, result)
	return nil
}

func (h *Hub) readDurableOutcome(ctx context.Context, tenantID, commandID string, transient *transientIdentityWaiter) (*agentpb.StackKitResult, bool, error) {
	tx, err := h.tenantTx(ctx, tenantID)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var state string
	var payload, commandPayload []byte
	var commandError sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT state, COALESCE(result_json, '{}'::jsonb), error, command_json
		FROM typed_agent_commands WHERE tenant_id = $1 AND command_id = $2
	`, tenantID, commandID).Scan(&state, &payload, &commandError, &commandPayload)
	if err != nil {
		return nil, false, err
	}
	switch state {
	case "completed":
		result := &agentpb.StackKitResult{}
		if err := protojson.Unmarshal(payload, result); err != nil {
			return nil, true, err
		}
		// History is public-only even if it predates the transient handoff.
		// Never reconstruct an enrollment capability from a persisted result.
		clear(result.SensitiveResultJson)
		result.SensitiveResultJson = nil
		if result.Success {
			command := &agentpb.StackKitCommand{}
			if err := protojson.Unmarshal(commandPayload, command); err != nil {
				return nil, true, err
			}
			if stackkitcommand.CarriesTransientIdentityResult(command) && (transient == nil || !proto.Equal(transient.command, command)) {
				return nil, true, ErrTransientIdentityResultUnavailable
			}
		}
		return result, true, nil
	case "failed":
		if strings.HasPrefix(commandError.String, cancelledBeforeDispatchPrefix) {
			rest := strings.TrimPrefix(commandError.String, cancelledBeforeDispatchPrefix)
			return nil, true, decodeCancelledBeforeDispatch(rest)
		}
		// A late missing capability reads the same on every transport.
		if agentID, capability, ok := stackkitcommand.ParseMissingCapability(commandError.String); ok {
			return nil, true, &MissingCapabilityError{AgentID: agentID, Capability: capability}
		}
		return nil, true, errors.New(commandError.String)
	default:
		return nil, false, nil
	}
}

// CommandWithdrawal reports what withdrawing a command found.
type CommandWithdrawal struct {
	// Withdrawn is true when the command was still queued and will now never
	// reach an agent.
	Withdrawn bool
	// InFlight is true when an agent received the command and no outcome is
	// recorded yet: it may still run on the host.
	InFlight bool
}

// WithdrawQueuedStackKitCommandForTenant fails a command that no agent has
// received yet, so a caller that gives up on it (for example an expired
// maintenance job releasing its node) cannot have it run later. A command
// that already reached an agent is reported, never altered.
func (h *Hub) WithdrawQueuedStackKitCommandForTenant(ctx context.Context, tenantID, commandID string) (CommandWithdrawal, error) {
	if h == nil {
		return CommandWithdrawal{}, fmt.Errorf("typed HTTPS StackKits command path is not initialized")
	}
	tenantID, commandID = strings.TrimSpace(tenantID), strings.TrimSpace(commandID)
	if commandID == "" {
		return CommandWithdrawal{}, fmt.Errorf("typed HTTPS StackKits withdrawal requires a command id")
	}
	if h.db == nil {
		return h.withdrawInMemory(commandID), nil
	}
	if tenantID == "" {
		return CommandWithdrawal{}, fmt.Errorf("typed HTTPS StackKits withdrawal requires a tenant id")
	}
	tx, err := h.tenantTx(ctx, tenantID)
	if err != nil {
		return CommandWithdrawal{}, err
	}
	defer tx.Rollback()
	var state string
	err = tx.QueryRowContext(ctx, `
		UPDATE typed_agent_commands SET state = 'failed', error = $3, completed_at = now(), ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL
		WHERE tenant_id = $1 AND command_id = $2 AND state = 'queued'
		RETURNING state
	`, tenantID, commandID, cancelledBeforeDispatchPrefix+"withdrawn by its caller").Scan(&state)
	if err == nil {
		return CommandWithdrawal{Withdrawn: true}, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return CommandWithdrawal{}, err
	}
	err = tx.QueryRowContext(ctx, `SELECT state FROM typed_agent_commands WHERE tenant_id = $1 AND command_id = $2`, tenantID, commandID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return CommandWithdrawal{}, nil
	}
	if err != nil {
		return CommandWithdrawal{}, err
	}
	return CommandWithdrawal{InFlight: state == "dispatched" || state == "outcome_unknown"}, nil
}

func (h *Hub) withdrawInMemory(commandID string) CommandWithdrawal {
	h.mu.Lock()
	defer h.mu.Unlock()
	for agentID, entries := range h.pending {
		for index, entry := range entries {
			if entry.command.GetCommandId() != commandID {
				continue
			}
			if entry.dispatched {
				return CommandWithdrawal{InFlight: true}
			}
			h.pending[agentID] = append(entries[:index], entries[index+1:]...)
			if len(h.pending[agentID]) == 0 {
				delete(h.pending, agentID)
			}
			entry.outcome <- commandOutcome{err: fmt.Errorf("%w: withdrawn by its caller", ErrCommandCancelledBeforeDispatch)}
			return CommandWithdrawal{Withdrawn: true}
		}
	}
	return CommandWithdrawal{}
}

func decodeCancelledBeforeDispatch(rest string) error {
	if agentID, capability, ok := stackkitcommand.ParseMissingCapability(rest); ok {
		return fmt.Errorf("%w: %w", ErrCommandCancelledBeforeDispatch, &MissingCapabilityError{AgentID: agentID, Capability: capability})
	}
	if detail, ok := strings.CutPrefix(rest, withheldByMutatingFenceMarker); ok {
		return fmt.Errorf("%w: %w: %s", ErrCommandCancelledBeforeDispatch, ErrCommandWithheldByMutatingFence, detail)
	}
	if detail, ok := strings.CutPrefix(rest, withheldObserveOnlyMarker); ok {
		return fmt.Errorf("%w: %w: %s", ErrCommandCancelledBeforeDispatch, ErrAgentObserveOnly, detail)
	}
	if _, ok := strings.CutPrefix(rest, approvalEndedMarker); ok {
		return fmt.Errorf("%w: %w", ErrCommandCancelledBeforeDispatch, ErrApprovalEnded)
	}
	return fmt.Errorf("%w: %s", ErrCommandCancelledBeforeDispatch, rest)
}

// withdrawQueued fails a command that no agent has received yet and reports
// whether there was one. When a mutating command is withdrawn, it inspects the
// same tenant transaction for an unsettled mutating fence or observe-only
// worker identity so callers can distinguish a blocked online server from an
// offline one.
func (h *Hub) withdrawQueued(ctx context.Context, tenantID, agentID, commandID string, mutating bool, cause error) (bool, error) {
	tx, err := h.tenantTx(ctx, tenantID)
	if err != nil {
		return false, err
	}
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE typed_agent_commands SET state = 'failed', error = $3, completed_at = now(), ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL
		WHERE tenant_id = $1 AND command_id = $2 AND state = 'queued'
	`, tenantID, commandID, cancelledBeforeDispatchPrefix+message)
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	withdrawn, err := result.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	var diagErr error
	var diagDetail string
	if withdrawn > 0 && mutating && agentID != "" {
		var storedMarker string
		diagErr, diagDetail, storedMarker = diagnoseMutatingWithdrawTx(ctx, tx, tenantID, agentID)
		if diagErr != nil {
			stored := cancelledBeforeDispatchPrefix + storedMarker + diagDetail
			if message != "" {
				stored += ": " + message
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE typed_agent_commands SET error = $3
				WHERE tenant_id = $1 AND command_id = $2
			`, tenantID, commandID, stored); err != nil {
				_ = tx.Rollback()
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		// Still queued as far as anybody knows: the server may take it.
		return false, err
	}
	if withdrawn == 0 {
		return false, nil
	}
	if diagErr != nil {
		if cause != nil {
			return true, fmt.Errorf("%w: %w (%s): %w", ErrCommandCancelledBeforeDispatch, diagErr, diagDetail, cause)
		}
		return true, fmt.Errorf("%w: %w (%s)", ErrCommandCancelledBeforeDispatch, diagErr, diagDetail)
	}
	if cause != nil {
		return true, fmt.Errorf("%w: %w", ErrCommandCancelledBeforeDispatch, cause)
	}
	return true, ErrCommandCancelledBeforeDispatch
}

// diagnoseMutatingWithdrawTx checks best-effort inside a savepoint whether a
// withdrawn mutating command on an ONLINE worker was held back by a non-bound
// (observe-only) worker identity or an unsettled mutating fence, matching the
// check order in PollBoundForTenant. Offline workers return no diagnosis so
// callers keep treating them as unreachable. Savepoint isolation guarantees a
// diagnostic query failure can never abort the command withdrawal.
func diagnoseMutatingWithdrawTx(ctx context.Context, tx *sql.Tx, tenantID, agentID string) (sentinel error, detail, marker string) {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT withdraw_diag`); err != nil {
		return nil, "", ""
	}
	rollbackSavepoint := func() {
		_, _ = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT withdraw_diag`)
		_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT withdraw_diag`)
	}
	// First confirm the worker is online (heartbeated within StaleAfter) and
	// read its recorded identity binding + host-key identity state together.
	var identityBinding, identityState string
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(btrim(w.capabilities_json->>'identity_binding'), ''), COALESCE(wi.state, '')
		FROM workers w
		LEFT JOIN worker_identities wi ON wi.tenant_id = w.tenant_id AND wi.worker_id = w.id
		WHERE w.tenant_id = $1
		  AND COALESCE(NULLIF(btrim(w.capabilities_json->>'runtime_agent_id'), ''), w.id) = $2
		  AND w.approved
		  AND lower(w.status) NOT IN ('revoked', 'rejected')
		  AND w.last_seen_at > now() - make_interval(secs => $3)
		ORDER BY w.last_seen_at DESC
		LIMIT 1
	`, tenantID, agentID, guardcompat.StaleAfter.Seconds()).Scan(&identityBinding, &identityState)
	if errors.Is(err, sql.ErrNoRows) {
		_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT withdraw_diag`)
		return nil, "", ""
	}
	if err != nil {
		rollbackSavepoint()
		return nil, "", ""
	}
	if identityBinding != controlplane.IdentityBindingHostKey || identityState != controlplane.WorkerIdentityBound {
		_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT withdraw_diag`)
		reason := "legacy bearer worker without host-key identity"
		switch {
		case identityState != "" && identityState != controlplane.WorkerIdentityBound:
			reason = fmt.Sprintf("worker identity state is %s", identityState)
		case identityBinding != "" && identityBinding != controlplane.IdentityBindingHostKey:
			reason = fmt.Sprintf("worker identity binding is %s", identityBinding)
		}
		return ErrAgentObserveOnly, reason, withheldObserveOnlyMarker
	}
	var blockingID, blockingState string
	err = tx.QueryRowContext(ctx, `
		SELECT command_id, state
		FROM typed_agent_commands
		WHERE tenant_id = $1 AND agent_id = $2 AND command_family = 'stackkit' AND mutating
		  AND state IN ('dispatched', 'outcome_unknown')
		ORDER BY created_at
		LIMIT 1
	`, tenantID, agentID).Scan(&blockingID, &blockingState)
	if err == nil && blockingID != "" {
		_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT withdraw_diag`)
		return ErrCommandWithheldByMutatingFence, fmt.Sprintf("blocked by command %s (%s)", blockingID, blockingState), withheldByMutatingFenceMarker
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		rollbackSavepoint()
		return nil, "", ""
	}
	_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT withdraw_diag`)
	return nil, "", ""
}

func (h *Hub) tenantTx(ctx context.Context, tenantID string) (*sql.Tx, error) {
	tx, err := tenantcontext.Database(ctx, h.db).BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := tenantcontext.ApplyTenant(ctx, tx, tenantID); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return tx, nil
}

func containsCapability(capabilities []string, expected string) bool {
	for _, capability := range capabilities {
		if strings.EqualFold(strings.TrimSpace(capability), expected) {
			return true
		}
	}
	return false
}

func (h *Hub) remove(target *pendingCommand) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entries := h.pending[target.agentID]
	for index, entry := range entries {
		if entry != target {
			continue
		}
		entries = append(entries[:index], entries[index+1:]...)
		break
	}
	if len(entries) == 0 {
		delete(h.pending, target.agentID)
	} else {
		h.pending[target.agentID] = entries
	}
}

func (h *Hub) notifyChannelLocked(agentID string) chan struct{} {
	ch := h.notify[agentID]
	if ch == nil {
		ch = make(chan struct{})
		h.notify[agentID] = ch
	}
	return ch
}

func (h *Hub) signalLocked(agentID string) {
	ch := h.notifyChannelLocked(agentID)
	close(ch)
	h.notify[agentID] = make(chan struct{})
}

// rejectInMemory ends a dispatched in-memory command that the Guard refused to
// run, so its caller gets the refusal instead of waiting for its deadline.
func (h *Hub) rejectInMemory(agentID, commandID, reason string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, entry := range h.pending[agentID] {
		if entry.command.GetCommandId() != commandID || !entry.dispatched {
			continue
		}
		select {
		case entry.outcome <- commandOutcome{err: fmt.Errorf("%w: the Guard refused the command: %s", ErrResultRejected, reason)}:
			return nil
		default:
			return ErrResultRejected
		}
	}
	return ErrCommandNotPending
}
