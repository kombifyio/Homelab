package agentcontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardcompat"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// reofferAfter throttles re-offering a dispatched command that the Guard did
	// not list as known.
	reofferAfter = guardcompat.ReofferAfter
	// maxPollCandidates bounds the queued commands examined in one poll.
	maxPollCandidates = 16
	// durableCommandRecheck is how often a waiting durable poll reads the
	// database again for a command another replica queued; a command queued on
	// this process wakes it at once.
	durableCommandRecheck = 5 * time.Second
	// durablePollCommitHeadroom stops starting another poll pass when too little
	// time remains before the poll deadline to safely commit a dispatch.
	durablePollCommitHeadroom = time.Second
)

func stackKitWakeKey(tenantID, agentID string) string {
	return "stackkit\x00" + tenantID + "\x00" + agentID
}

// PollOptions describes one Guard poll.
type PollOptions struct {
	skipApplicationReads bool
	// AutomaticServerID comes only from a key-bound poll with a known
	// credential generation. Ordinary reads and legacy polls do not need it.
	AutomaticServerID string
	TenantID          string
	AgentID           string
	Capabilities      []string
	// CurrentGeneration is the credential generation the Guard authenticated
	// with; dispatch binds the command to it.
	CurrentGeneration int64
	// KnownCommands are the command IDs the Guard holds in its durable journal
	// without an acknowledged terminal outcome. They are never re-offered.
	KnownCommands []string
	// JournalUnreadable: the Guard could not read its journal. Nothing is offered
	// again or ended on the ground that it does not name a command.
	JournalUnreadable bool
	// ObserveOnly withholds mutating commands: the Guard authenticated with a
	// bearer credential alone (no key-bound identity) and may only observe.
	ObserveOnly bool
}

// Offer is one command handed to a Guard together with its admission binding.
type Offer struct {
	Command *agentpb.StackKitCommand
	// Binding is nil for a legacy dispatch to a Guard that does not advertise
	// guardbinding.Capability.
	Binding *guardbinding.Binding
	Legacy  bool
}

// ReportRequest is one outcome revision delivered by a Guard.
type ReportRequest struct {
	// AutomaticServerID is supplied only by the authenticated host key route.
	AutomaticServerID string
	TenantID          string
	AgentID           string
	CommandID         string
	// Generation is the credential generation that authenticated the report.
	Generation int64
	// GenerationUnknown marks a report whose worker credential state could not
	// be read: it proves no binding and leaves no round trip.
	GenerationUnknown bool
	Report            guardbinding.ResultReport
	// Result is required for a terminal report and ignored otherwise.
	Result *agentpb.StackKitResult
	// PredecessorAgentID, when set, delivers the held outcome of a command the
	// control plane offered to that earlier worker of the same tenant and
	// server. The caller has verified the predecessor recovery statement and
	// the shared server. The revision is committed under the command's own
	// dispatch generation and never counts as this worker's round trip.
	PredecessorAgentID string
}

// inMemoryAuthority is how long a command offered by the in-memory hub may
// start; the database hub uses the command's own expiry.
const inMemoryAuthority = 10 * time.Minute

// PollBoundForTenant is the binding-aware poll. A Guard that advertises
// guardbinding.Capability receives the command with its binding, and a command
// already dispatched to it that it does not know is offered again under the same
// identity so a restarted Guard can reconcile from its journal. Conflicting
// mutating work is withheld while an earlier mutating command on the same
// worker has an unsettled outcome.
func (h *Hub) PollBoundForTenant(ctx context.Context, opts PollOptions) (*Offer, bool, error) {
	if h == nil {
		return nil, false, nil
	}
	if h.db == nil {
		command, found, err := h.pollInMemory(ctx, opts.AgentID, opts.Capabilities, opts.ObserveOnly)
		if err != nil || !found {
			return nil, false, err
		}
		if !containsCapability(opts.Capabilities, guardbinding.Capability) {
			return &Offer{Command: command, Legacy: true}, true, nil
		}
		// A bound Guard refuses a mutation without a binding, so the in-memory
		// hub binds what it offers too.
		digest, err := guardbinding.DigestOf(command)
		if err != nil {
			return nil, false, err
		}
		return &Offer{Command: command, Binding: &guardbinding.Binding{
			CommandID: command.GetCommandId(), TenantID: strings.TrimSpace(opts.TenantID), WorkerID: strings.TrimSpace(opts.AgentID),
			Operation: command.Operation.String(), PayloadDigest: digest,
			WorkerGeneration: opts.CurrentGeneration, CurrentGeneration: opts.CurrentGeneration,
			AuthorityExpiresAt: time.Now().UTC().Add(inMemoryAuthority), ContractVersion: guardbinding.ContractVersion,
		}}, true, nil
	}
	opts.TenantID, opts.AgentID = strings.TrimSpace(opts.TenantID), strings.TrimSpace(opts.AgentID)
	if opts.TenantID == "" || opts.AgentID == "" {
		return nil, false, ErrCommandNotPending
	}
	if len(opts.KnownCommands) > guardbinding.MaxKnownCommands {
		opts.KnownCommands = opts.KnownCommands[:guardbinding.MaxKnownCommands]
	}
	bound := containsCapability(opts.Capabilities, guardbinding.Capability)
	key := stackKitWakeKey(opts.TenantID, opts.AgentID)
	deadline, hasDeadline := ctx.Deadline()
	first := true
	for {
		if !first && hasDeadline && time.Until(deadline) <= durablePollCommitHeadroom {
			select {
			case <-ctx.Done():
			case <-httpx.Draining(ctx):
			}
			return nil, false, nil
		}
		first = false
		h.mu.Lock()
		wake := h.notifyChannelLocked(key)
		h.mu.Unlock()
		offer, err := h.pollBoundWithRetries(ctx, opts, bound)
		opts.skipApplicationReads = true // at most one application read lookup per long poll
		if err != nil {
			if ctx.Err() != nil && offer == nil {
				return nil, false, nil
			}
			return nil, false, err
		}
		if offer != nil {
			return offer, true, nil
		}
		if !hasDeadline {
			return nil, false, nil
		}
		recheck := time.NewTimer(durableCommandRecheck)
		select {
		case <-ctx.Done():
			recheck.Stop()
			return nil, false, nil
		case <-httpx.Draining(ctx):
			recheck.Stop()
			return nil, false, nil
		case <-wake:
			recheck.Stop()
		case <-recheck.C:
		}
	}
}

func (h *Hub) pollBoundWithRetries(ctx context.Context, opts PollOptions, bound bool) (*Offer, error) {
	approvals := &handOutApprovals{read: map[string]error{}, confirm: map[string]ConfirmHandOut{}}
	for attempt := 0; attempt < 8; attempt++ {
		offer, retry, err := h.pollBoundOnce(ctx, opts, bound, approvals)
		if err == nil && approvals.ask != "" {
			// Read outside the dispatch transaction: it holds a connection and
			// the lock of this worker.
			h.readApproval(ctx, opts, approvals)
			continue
		}
		if err != nil || offer != nil || !retry {
			return offer, err
		}
	}
	return nil, nil
}

// handOutApprovals holds the approvals read during one pass over the queue.
type handOutApprovals struct {
	read    map[string]error
	confirm map[string]ConfirmHandOut
	// A dispatched command may still return its original result even
	// if the current Guard can no longer safely receive another copy.
	withheld []string
	// ask names the command whose approval must be read before the pass goes on.
	ask string
}

// requiresHandOutApproval reports operations that control an adopted or host
// container and must pass transactional hand-out approval before forwarding.
func requiresHandOutApproval(command *agentpb.StackKitCommand) bool {
	if command == nil {
		return false
	}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONTROL, agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_CONTAINER_ACTION:
		return true
	default:
		return false
	}
}

// known reports whether the approval behind this command was read, and asks for
// it otherwise. A command that acts on no container needs none.
func (a *handOutApprovals) known(id string, command *agentpb.StackKitCommand) (bool, error) {
	if !requiresHandOutApproval(command) {
		return true, nil
	}
	err, read := a.read[id]
	if !read {
		a.ask = id
	}
	return read, err
}

// holds locks the approval that was read until the dispatch transaction ends,
// and asks for it again when it changed since or something else holds it.
func (a *handOutApprovals) holds(ctx context.Context, tx *sql.Tx, id string) bool {
	confirm := a.confirm[id]
	if confirm == nil {
		return true
	}
	held, err := confirm(ctx, tx)
	if err == nil && held {
		return true
	}
	if err != nil {
		slog.Warn("typed_command_approval_not_held", "command_id", id, "error", secrets.Redact(err.Error()))
	}
	a.ask = id
	return false
}

func (h *Hub) readApproval(ctx context.Context, opts PollOptions, approvals *handOutApprovals) {
	h.mu.Lock()
	admit := h.admitHandOut
	h.mu.Unlock()
	id := approvals.ask
	approvals.ask = ""
	err := errors.New("no approval authority is configured")
	var confirm ConfirmHandOut
	if admit != nil {
		confirm, err = admit(ctx, opts.TenantID, opts.AgentID, id)
	}
	if err == nil && confirm == nil {
		err = errors.New("the approval cannot be held")
	}
	if err != nil && !errors.Is(err, ErrApprovalEnded) {
		slog.Warn("typed_command_approval_unread", "command_id", id, "error", secrets.Redact(err.Error()))
	}
	approvals.read[id], approvals.confirm[id] = err, confirm
}

func (h *Hub) pollBoundOnce(ctx context.Context, opts PollOptions, bound bool, approvals *handOutApprovals) (*Offer, bool, error) {
	tx, err := h.tenantTx(ctx, opts.TenantID)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = tx.Rollback() }()
	// One dispatcher per worker at a time: the conflict fence below reads
	// committed state, so two overlapping polls (an old and a restarted Guard)
	// must not both dispatch mutating work.
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "typed-agent-dispatch/"+opts.TenantID+"/"+opts.AgentID); err != nil {
		return nil, false, err
	}

	if bound && !opts.ObserveOnly && !opts.JournalUnreadable {
		offer, retry, reofferErr := h.reofferUnknownDispatched(ctx, tx, opts, approvals)
		if reofferErr != nil {
			return nil, false, reofferErr
		}
		if approvals.ask != "" {
			return nil, true, nil
		}
		if offer != nil || retry {
			if err := tx.Commit(); err != nil {
				return nil, false, err
			}
			return offer, retry, nil
		}
	}

	// Expired encrypted bearer material is removed on each worker poll.
	if _, err := tx.ExecContext(ctx, `UPDATE typed_agent_commands SET ril_proof_ciphertext=NULL, ril_proof_expires_at=NULL WHERE tenant_id=$1 AND agent_id=$2 AND ril_proof_expires_at<=clock_timestamp()`, opts.TenantID, opts.AgentID); err != nil {
		return nil, false, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT command_id, command_json, expires_at, ril_proof_ciphertext, ril_proof_expires_at
		FROM typed_agent_commands
		WHERE tenant_id = $1 AND agent_id = $2 AND command_family = 'stackkit' AND state = 'queued' AND expires_at > now()
		ORDER BY created_at
		FOR UPDATE SKIP LOCKED
		LIMIT $3
	`, opts.TenantID, opts.AgentID, maxPollCandidates)
	if err != nil {
		return nil, false, err
	}
	type candidate struct {
		id          string
		payload     []byte
		expires     time.Time
		ciphertext  []byte
		proofExpiry sql.NullTime
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.payload, &c.expires, &c.ciphertext, &c.proofExpiry); err != nil {
			_ = rows.Close()
			return nil, false, err
		}
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, err
	}
	_ = rows.Close()

	fencedChecked, fenced := false, false
	for _, c := range candidates {
		command := &agentpb.StackKitCommand{}
		if err := protojson.Unmarshal(c.payload, command); err != nil {
			return nil, false, err
		}
		// During an upgrade a stored command can still carry bare area
		// ids. Never forward such a request to an older Guard and CLI.
		if stackkitcommand.IsHomeGraphSyncOperation(command.Operation) {
			if _, _, err := stackkitcommand.DecodeHomeGraphSyncRequest(command.HomeGraphSyncRequest); err != nil {
				if _, err := tx.ExecContext(ctx, `
					UPDATE typed_agent_commands SET state = 'failed', completed_at = now(),
					    error = 'home graph request needs a new projection',
					    ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL
					WHERE command_id = $1 AND state = 'queued'`, c.id); err != nil {
					return nil, false, err
				}
				continue
			}
		}
		if command.UpdateInspection != nil || command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE {
			// Inspections originate only from an authenticated idle poll. Retire
			// an invalid queued row without blocking unrelated work on this host.
			if _, err := tx.ExecContext(ctx, `
				UPDATE typed_agent_commands SET state = 'failed', completed_at = now(),
				    error = 'inspection cannot be sent from a generic queue',
				    ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL
				WHERE command_id = $1 AND state = 'queued'`, c.id); err != nil {
				return nil, false, err
			}
			continue
		}
		if placeholder := command.RilExecutionProof; placeholder != nil {
			if !bound || opts.ObserveOnly || !containsCapability(opts.Capabilities, stackkitcommand.RILExecutionProofCapability) || !c.proofExpiry.Valid || len(c.ciphertext) == 0 {
				continue
			}
			key, err := rilQueueKey()
			if err != nil {
				return nil, false, err
			}
			proof, err := openRILProof(key, opts.TenantID, opts.AgentID, command.CommandId, placeholder.ProofDigest, c.proofExpiry.Time.Unix(), time.Now().UTC(), c.ciphertext)
			clear(key)
			if err != nil {
				return nil, false, err
			}
			command.RilExecutionProof = proof
			if err := stackkitcommand.ValidateCommand(command); err != nil {
				return nil, false, err
			}
		}

		for _, capability := range stackkitcommand.RequiredAgentCapabilities(command) {
			if !containsCapability(opts.Capabilities, capability) {
				// Stored in the one form readDurableOutcome reads back as a
				// *MissingCapabilityError (stackkitcommand.FormatMissingCapability).
				message := stackkitcommand.FormatMissingCapability(opts.AgentID, capability)
				if command.AutomaticPolicyAuthorized {
					message = cancelledBeforeDispatchPrefix + message
				}
				if _, err := tx.ExecContext(ctx, `UPDATE typed_agent_commands SET state = 'failed', error = $2, completed_at = now(), ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL WHERE command_id = $1`, c.id, message); err != nil {
					return nil, false, err
				}
				if err := tx.Commit(); err != nil {
					return nil, false, err
				}
				return nil, false, errors.New(message)
			}
		}
		mutating := stackkitcommand.IsMutatingCommand(command)
		if mutating && opts.ObserveOnly {
			// Left queued: it is offered once the Guard holds a key-bound identity,
			// or expires.
			continue
		}
		if mutating {
			if denial := guardbinding.AdmitMutatingDispatch(opts.Capabilities); denial != nil {
				// Mixed versions fail closed: a Guard that does not speak the binding
				// contract stays observe-only, and the sender learns why at once.
				if _, err := tx.ExecContext(ctx, `
					UPDATE typed_agent_commands SET state = 'failed', error = $2, completed_at = now()
					WHERE command_id = $1 AND state = 'queued'
				`, c.id, denial.Error()+". "+denial.Guidance); err != nil {
					return nil, false, err
				}
				if err := tx.Commit(); err != nil {
					return nil, false, err
				}
				return nil, true, nil
			}
		}
		if mutating {
			if !fencedChecked {
				// All candidates have state = 'queued' and this transaction holds the
				// per-worker advisory lock, so whether an earlier mutating command is
				// still unsettled is invariant across the candidate loop.
				if err := tx.QueryRowContext(ctx, `
					SELECT EXISTS (
						SELECT 1 FROM typed_agent_commands
						WHERE tenant_id = $1 AND agent_id = $2 AND command_family = 'stackkit' AND mutating
						  AND state IN ('dispatched', 'outcome_unknown'))
				`, opts.TenantID, opts.AgentID).Scan(&fenced); err != nil {
					return nil, false, err
				}
				fencedChecked = true
			}
			if fenced {
				// An earlier mutating command on this worker has no settled
				// outcome; this one waits, observation-only commands do not.
				continue
			}
		}
		if read, approvalErr := approvals.known(c.id, command); !read {
			return nil, true, nil
		} else if errors.Is(approvalErr, ErrApprovalEnded) {
			if _, err := tx.ExecContext(ctx, `
				UPDATE typed_agent_commands SET state = 'failed', error = $4, completed_at = now(),
				    ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL
				WHERE tenant_id = $1 AND agent_id = $2 AND command_id = $3 AND state = 'queued'
			`, opts.TenantID, opts.AgentID, c.id, cancelledBeforeDispatchPrefix+approvalEndedMarker+ErrApprovalEnded.Error()); err != nil {
				return nil, false, err
			}
			if err := tx.Commit(); err != nil {
				return nil, false, err
			}
			return nil, true, nil
		} else if approvalErr != nil {
			// Unread is no answer: the command stays queued until its expiry.
			continue
		}
		if !approvals.holds(ctx, tx, c.id) {
			return nil, true, nil
		}
		digest, err := guardbinding.DigestOf(command)
		if err != nil {
			return nil, false, err
		}
		contract := guardbinding.LegacyContractVersion
		if bound {
			contract = guardbinding.ContractVersion
		}
		if command.AutomaticPolicyAuthorized {
			if !bound || opts.ObserveOnly || opts.AutomaticServerID == "" {
				continue
			}
			var checkErr error
			if command.CommandId != c.id || stackkitcommand.ValidateCommand(command) != nil {
				checkErr = controlplane.ErrAutomaticDispatchMismatch
			} else {
				_, checkErr = controlplane.BindAutomaticUpdateTx(ctx, tx, opts.TenantID, opts.AgentID, command, &controlplane.AutomaticOffer{
					ServerID: opts.AutomaticServerID, Generation: opts.CurrentGeneration, AuthorityExpiresAt: c.expires,
				})
			}
			if checkErr != nil {
				// Contradictory evidence is not proof of nonexecution. Leave the
				// policy hold to the outcome handler, without blocking other polls.
				message := "automatic update binding unavailable"
				switch {
				case errors.Is(checkErr, controlplane.ErrAutomaticReleaseSuperseded):
					// This queued row is locked and was never offered.
					message = cancelledBeforeDispatchPrefix + checkErr.Error()
				case !errors.Is(checkErr, sql.ErrNoRows) && !errors.Is(checkErr, controlplane.ErrAutomaticDispatchMismatch):
					return nil, false, checkErr
				}
				if _, err := tx.ExecContext(ctx, `UPDATE typed_agent_commands SET state='failed',error=$4,completed_at=clock_timestamp()
     WHERE tenant_id=$1 AND agent_id=$2 AND command_id=$3 AND state='queued'`, opts.TenantID, opts.AgentID, c.id, message); err != nil {
					return nil, false, err
				}
				if err := tx.Commit(); err != nil {
					return nil, false, err
				}
				return nil, true, nil
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE typed_agent_commands
			SET state = 'dispatched', dispatched_at = now(), last_offered_at = now(),
			    payload_digest = $2, worker_generation = $3, authority_expires_at = expires_at,
			    contract_version = $4, mutating = $5, ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL
			WHERE command_id = $1
		`, c.id, digest, opts.CurrentGeneration, contract, bound && mutating); err != nil {
			return nil, false, err
		}
		if err := tx.Commit(); err != nil {
			return nil, false, err
		}
		offer := &Offer{Command: command, Legacy: !bound}
		if bound {
			offer.Binding = &guardbinding.Binding{
				CommandID: c.id, TenantID: opts.TenantID, WorkerID: opts.AgentID,
				Operation: command.Operation.String(), PayloadDigest: digest,
				WorkerGeneration: opts.CurrentGeneration, CurrentGeneration: opts.CurrentGeneration,
				AuthorityExpiresAt: c.expires.UTC(), ContractVersion: guardbinding.ContractVersion,
			}
		}
		return offer, false, nil
	}
	if bound && !opts.ObserveOnly && !opts.skipApplicationReads && opts.AutomaticServerID != "" &&
		containsCapability(opts.Capabilities, stackkitcommand.WorkspaceInstanceCapability) {
		read, err := offerApplicationRead(ctx, tx, opts)
		if err != nil {
			return nil, false, err
		}
		if read != nil {
			if err := tx.Commit(); err != nil {
				return nil, false, err
			}
			return read, false, nil
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	return nil, false, nil
}

// A read is created only for an authenticated compatible poll. The issued
// attempt and its binding commit together, before the route signs a response.
// No arbitrary typed sender can queue an observation.
func offerApplicationRead(ctx context.Context, tx *sql.Tx, opts PollOptions) (*Offer, error) {
	var cmd *agentpb.StackKitCommand
	var expires time.Time
	var err error
	// Resolving an uncertain prior operation takes precedence over a fresh read.
	if containsCapability(opts.Capabilities, stackkitcommand.ReleaseObservationCapability) {
		cmd, expires, err = controlplane.OfferReleaseReadTx(ctx, tx, opts.TenantID, opts.AgentID, opts.AutomaticServerID, opts.CurrentGeneration)
	}
	if err == nil && cmd == nil && containsCapability(opts.Capabilities, stackkitcommand.UpdateInspectionCapability) {
		cmd, expires, err = controlplane.OfferUpdateInspectionTx(ctx, tx, opts.TenantID, opts.AgentID, opts.AutomaticServerID, opts.CurrentGeneration)
	}
	if err != nil || cmd == nil {
		return nil, err
	}
	raw, err := protojson.Marshal(cmd)
	if err != nil {
		return nil, err
	}
	digest, err := guardbinding.DigestOf(cmd)
	if err != nil {
		return nil, err
	}
	b := &guardbinding.Binding{
		CommandID: cmd.CommandId, TenantID: opts.TenantID, WorkerID: opts.AgentID, ServerID: opts.AutomaticServerID,
		Operation: cmd.Operation.String(), PayloadDigest: digest, WorkerGeneration: opts.CurrentGeneration,
		CurrentGeneration: opts.CurrentGeneration, AuthorityExpiresAt: expires.UTC(), ContractVersion: guardbinding.ContractVersion,
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO typed_agent_commands
  (command_id,tenant_id,agent_id,command_json,state,dispatched_at,last_offered_at,expires_at,authority_expires_at,
   worker_generation,payload_digest,contract_version,mutating)
  VALUES($1,$2,$3,$4::jsonb,'dispatched',clock_timestamp(),clock_timestamp(),$5,$5,$6,$7,$8,false)`,
		cmd.CommandId, opts.TenantID, opts.AgentID, raw, expires, opts.CurrentGeneration, digest, guardbinding.ContractVersion)
	if err != nil {
		return nil, err
	}
	return &Offer{Command: cmd, Binding: b}, nil
}

// reofferUnknownDispatched handles a command dispatched to this worker that the
// Guard does not hold in its journal. The Guard persists intent before any
// effect, so nothing can have started: within its authority it is offered again
// under the same identity, after it the command fails without an effect. The
// retry result tells the caller to look again after a state change. Automatic
// updates are single use. A replacement Guard with an empty journal cannot
// establish that the previous Guard did nothing. Keep the original dispatch
// available for its result and never offer it again. A command whose approval
// ended is not offered again either: the first offer can still arrive, so it
// keeps its state until its authority expires.
func (h *Hub) reofferUnknownDispatched(ctx context.Context, tx *sql.Tx, opts PollOptions, approvals *handOutApprovals) (*Offer, bool, error) {
	skip := append([]string{}, opts.KnownCommands...)
	skip = append(skip, approvals.withheld...)
	for id, approvalErr := range approvals.read {
		if approvalErr != nil {
			skip = append(skip, id)
		}
	}
	known, err := json.Marshal(skip)
	if err != nil {
		return nil, false, err
	}
	var id, digest string
	var payload []byte
	var expires time.Time
	var expired bool
	err = tx.QueryRowContext(ctx, `
		SELECT command_id, command_json, COALESCE(payload_digest, ''), authority_expires_at, authority_expires_at <= now()
		FROM typed_agent_commands
		WHERE tenant_id = $1 AND agent_id = $2 AND command_family = 'stackkit' AND state = 'dispatched'
		  AND contract_version = $3 AND authority_expires_at IS NOT NULL
		  -- The proof of a governed command is gone once it was handed out, so it is
		  -- never offered again. It only ends here, well after its authority: a start
		  -- at the last moment is in the journal by then.
		  AND (NOT (command_json ? 'rilExecutionProof') OR authority_expires_at <= now() - interval '2 minutes')
		  AND NOT (command_json ? 'automaticPolicyAuthorized')
    AND NOT (command_json ? 'releaseObservation')
    AND NOT (command_json ? 'updateInspection')
		  AND NOT (command_id = ANY(SELECT jsonb_array_elements_text($4::jsonb)))
		  AND COALESCE(last_offered_at, dispatched_at) < now() - make_interval(secs => $5)
		ORDER BY created_at
		FOR UPDATE SKIP LOCKED
		LIMIT 1
	`, opts.TenantID, opts.AgentID, guardbinding.ContractVersion, string(known), reofferAfter.Seconds()).Scan(&id, &payload, &digest, &expires, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if expired {
		if _, err := tx.ExecContext(ctx, `
			UPDATE typed_agent_commands
			SET state = 'failed', completed_at = now(), mutating = false,
			    error = 'authority_expired_before_start: the Guard never journaled this command and its authority expired; nothing ran'
			WHERE command_id = $1 AND state = 'dispatched'
		`, id); err != nil {
			return nil, false, err
		}
		return nil, true, nil
	}
	command := &agentpb.StackKitCommand{}
	if err := protojson.Unmarshal(payload, command); err != nil {
		return nil, false, err
	}
	if stackkitcommand.IsHomeGraphSyncOperation(command.Operation) {
		// The first dispatch can still arrive. Keep its outcome fence
		// until the normal expiry, but never resend an obsolete request
		// or send references to a downgraded Guard.
		_, _, err := stackkitcommand.DecodeHomeGraphSyncRequest(command.HomeGraphSyncRequest)
		if err != nil || !containsCapability(opts.Capabilities, stackkitcommand.HomeGraphInstallationCapability) ||
			(stackkitcommand.HomeGraphSyncNeedsAreaRemoval(command.HomeGraphSyncRequest) &&
				!containsCapability(opts.Capabilities, stackkitcommand.HomeGraphAreaRemovalCapability)) {
			approvals.withheld = append(approvals.withheld, id)
			return nil, true, nil
		}
	}
	if read, approvalErr := approvals.known(id, command); !read || approvalErr != nil || !approvals.holds(ctx, tx, id) {
		return nil, true, nil
	}
	if digest == "" {
		if digest, err = guardbinding.DigestOf(command); err != nil {
			return nil, false, err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE typed_agent_commands SET worker_generation = $2, last_offered_at = now(), payload_digest = $3
		WHERE command_id = $1
	`, id, opts.CurrentGeneration, digest); err != nil {
		return nil, false, err
	}
	return &Offer{Command: command, Binding: &guardbinding.Binding{
		CommandID: id, TenantID: opts.TenantID, WorkerID: opts.AgentID,
		Operation: command.Operation.String(), PayloadDigest: digest,
		WorkerGeneration: opts.CurrentGeneration, CurrentGeneration: opts.CurrentGeneration,
		AuthorityExpiresAt: expires.UTC(), ContractVersion: guardbinding.ContractVersion, Reoffer: true,
	}}, false, nil
}

// SubmitReportForTenant commits one immutable outcome revision. The
// acknowledgement is returned only after the transaction that stores it has
// committed. An identical repeat of a committed revision is acknowledged again;
// a different record for the same revision is refused.
func (h *Hub) SubmitReportForTenant(ctx context.Context, req ReportRequest) (guardbinding.Acknowledgement, error) {
	req.TenantID, req.AgentID, req.CommandID = strings.TrimSpace(req.TenantID), strings.TrimSpace(req.AgentID), strings.TrimSpace(req.CommandID)
	req.PredecessorAgentID = strings.TrimSpace(req.PredecessorAgentID)
	if h == nil || req.TenantID == "" || req.AgentID == "" || req.CommandID == "" || req.PredecessorAgentID == req.AgentID {
		return guardbinding.Acknowledgement{}, ErrResultRejected
	}
	if req.PredecessorAgentID != "" && h.db == nil {
		// Predecessor recovery needs the durable command record.
		return guardbinding.Acknowledgement{}, ErrResultRejected
	}
	req.Report.Reason = truncateText(req.Report.Reason, guardbinding.MaxReasonBytes)
	req.Report.Resolution = truncateText(req.Report.Resolution, guardbinding.MaxReasonBytes)
	if h.db == nil {
		if req.Report.State == guardbinding.ReportRejected {
			if err := h.rejectInMemory(req.AgentID, req.CommandID, req.Report.Reason); err != nil {
				return guardbinding.Acknowledgement{}, err
			}
			return guardbinding.Acknowledgement{CommandID: req.CommandID, Revision: req.Report.Revision, Digest: req.Report.Digest, Accepted: true, Acknowledged: true}, nil
		}
		if req.Result == nil || req.Report.State != guardbinding.ReportTerminal {
			return guardbinding.Acknowledgement{}, ErrResultRejected
		}
		if err := h.submitResultInMemory(req.AgentID, req.Result); err != nil {
			return guardbinding.Acknowledgement{}, err
		}
		return guardbinding.Acknowledgement{CommandID: req.CommandID, Revision: req.Report.Revision, Digest: req.Report.Digest, Accepted: true, Acknowledged: true}, nil
	}
	return h.submitReportDurable(ctx, req)
}

func (h *Hub) submitReportDurable(ctx context.Context, req ReportRequest) (guardbinding.Acknowledgement, error) {
	commandID, report := req.CommandID, req.Report
	if req.Result != nil && strings.TrimSpace(req.Result.GetCommandId()) != commandID {
		return guardbinding.Acknowledgement{}, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "result names another command")
	}
	var result *agentpb.StackKitResult
	if report.State == guardbinding.ReportTerminal {
		result = req.Result
	}
	if denial := report.Check(commandID, result); denial != nil {
		return guardbinding.Acknowledgement{}, denial
	}

	tx, err := h.tenantTx(ctx, req.TenantID)
	if err != nil {
		return guardbinding.Acknowledgement{}, err
	}
	defer func() { _ = tx.Rollback() }()
	var payload []byte
	var state string
	var contract, priorDigest sql.NullString
	var dispatchGeneration sql.NullInt64
	var authority sql.NullTime
	var currentRevision int
	commandAgent := req.AgentID
	if req.PredecessorAgentID != "" {
		commandAgent = req.PredecessorAgentID
	}
	err = tx.QueryRowContext(ctx, `
		SELECT command_json, state, contract_version, worker_generation, authority_expires_at, result_revision, result_digest
		FROM typed_agent_commands
		WHERE tenant_id = $1 AND agent_id = $2 AND command_id = $3 AND command_family = 'stackkit'
		FOR UPDATE
	`, req.TenantID, commandAgent, commandID).Scan(&payload, &state, &contract, &dispatchGeneration, &authority, &currentRevision, &priorDigest)
	if errors.Is(err, sql.ErrNoRows) {
		return guardbinding.Acknowledgement{}, ErrCommandNotPending
	}
	if err != nil {
		return guardbinding.Acknowledgement{}, err
	}
	if contract.String != guardbinding.ContractVersion {
		return guardbinding.Acknowledgement{}, guardbinding.Denyf(guardbinding.CodeResultRejected, "command was not dispatched under the binding contract")
	}

	// Identical repeat: acknowledged again. Conflicting record: refused.
	var sameRevision string
	err = tx.QueryRowContext(ctx, `SELECT digest FROM typed_agent_command_revisions WHERE command_id = $1 AND revision = $2`, commandID, report.Revision).Scan(&sameRevision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return guardbinding.Acknowledgement{}, err
	}
	stored := guardbinding.Committed{State: state, Revision: int64(currentRevision), Digest: priorDigest.String, SameRevisionDigest: sameRevision}
	if dispatchGeneration.Valid {
		stored.DispatchGeneration = dispatchGeneration.Int64
	}
	if authority.Valid {
		stored.AuthorityExpiresAt = authority.Time
	}
	if req.PredecessorAgentID != "" {
		// The outcome was produced under the earlier worker's credential, whose
		// generation the current worker cannot vouch for. It is committed under
		// the command's own dispatch generation, and only an open outcome can be
		// recovered this way.
		if !dispatchGeneration.Valid {
			return guardbinding.Acknowledgement{}, ErrCommandNotPending
		}
		req.Generation = dispatchGeneration.Int64
	}
	submission := guardbinding.Submission{Report: report, Generation: req.Generation}
	if started := req.Result.GetStartedAtUnix(); report.State == guardbinding.ReportTerminal && started > 0 {
		submission.StartedAt = time.Unix(started, 0)
	}
	duplicate, denial := guardbinding.AcceptRevision(stored, submission)
	switch {
	case duplicate:
		// An identical repeat is acknowledged again before any state check: a
		// recovered predecessor result whose acknowledgement was lost settles the
		// command, and refusing the retry would leave the Guard holding it forever.
		return guardbinding.Acknowledgement{CommandID: commandID, Revision: report.Revision, Digest: report.Digest, Accepted: true, Acknowledged: true, Duplicate: true}, nil
	case req.PredecessorAgentID != "" && state != "dispatched" && state != "outcome_unknown":
		// Only an open outcome can be recovered with a new revision.
		return guardbinding.Acknowledgement{}, ErrCommandNotPending
	case denial != nil && denial.Code == guardbinding.CodeCommandNotPending:
		return guardbinding.Acknowledgement{}, ErrCommandNotPending
	case denial != nil:
		return guardbinding.Acknowledgement{}, denial
	}

	command := &agentpb.StackKitCommand{}
	if err := protojson.Unmarshal(payload, command); err != nil {
		return guardbinding.Acknowledgement{}, err
	}
	var resultPayload []byte
	rejectedResult := ""
	if report.State == guardbinding.ReportTerminal {
		if validateErr := validateReceivedResult(result, command); validateErr != nil {
			rejectedResult = "typed StackKits result rejected: " + validateErr.Error()
		} else {
			result = receivedStackKitResult(command, result)
			if resultPayload, err = protojson.Marshal(durableStackKitResult(result)); err != nil {
				return guardbinding.Acknowledgement{}, err
			}
		}
	}
	if stackkitcommand.IsOwnerRecoveryOperation(command.Operation) {
		// The revision keeps the digest of what the Guard sent, not its words.
		report.Reason, report.Resolution = ownerRecoveryReason(report.Reason), ownerRecoveryResolution(report.Resolution)
		if report.Revision == 1 {
			// A first outcome supersedes nothing; a later one was compared above.
			report.PriorDigest = ""
		}
	}

	if command.UpdateInspection != nil {
		if req.AutomaticServerID == "" || req.GenerationUnknown || req.PredecessorAgentID != "" || !dispatchGeneration.Valid || req.Generation != dispatchGeneration.Int64 {
			return guardbinding.Acknowledgement{}, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "inspection requires the authenticated host")
		}
		// The revision keeps the digest. Only the closed projection is persisted,
		// never stdout, stderr or arbitrary extra result fields.
		resultPayload = nil
		if rejectedResult == "" && result.GetSuccess() {
			readErr := controlplane.RecordUpdateInspectionTx(ctx, tx, req.TenantID, req.AgentID, req.AutomaticServerID, req.Generation, command, report, result)
			if errors.Is(readErr, controlplane.ErrInspectionMismatch) {
				rejectedResult = "application inspection no longer matches the verified installation"
			} else if readErr != nil {
				return guardbinding.Acknowledgement{}, readErr
			}
		}
	}
	if command.ReleaseObservation != nil {
		if req.AutomaticServerID == "" || req.GenerationUnknown || req.PredecessorAgentID != "" {
			return guardbinding.Acknowledgement{}, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "observation requires the authenticated host")
		}
		if rejectedResult == "" && result.GetSuccess() {
			readErr := controlplane.RecordReleaseReadTx(ctx, tx, req.TenantID, req.AgentID, req.AutomaticServerID, req.Generation, command, report, result)
			if errors.Is(readErr, controlplane.ErrAutomaticDispatchMismatch) {
				rejectedResult = "release observation does not match the held update"
				resultPayload = nil
			} else if readErr != nil {
				return guardbinding.Acknowledgement{}, readErr
			}
		}
	}
	next, nextError := nextCommandState(report, rejectedResult)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO typed_agent_command_revisions
			(command_id, revision, tenant_id, state, digest, prior_digest, reason, resolution, truncated, worker_generation, result_json)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), $7, $8, $9, $10, $11::jsonb)
	`, commandID, report.Revision, req.TenantID, report.State, report.Digest, report.PriorDigest, report.Reason, report.Resolution, report.Truncated, req.Generation, nullableJSON(resultPayload)); err != nil {
		return guardbinding.Acknowledgement{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE typed_agent_commands
		SET state = $2, error = $3, result_json = COALESCE($4::jsonb, result_json),
		    completed_at = CASE WHEN $2 = 'outcome_unknown' THEN completed_at ELSE now() END,
		    result_revision = $5, result_digest = $6, result_generation = $7, acked_at = now(),
		    mutating = mutating AND $8
		WHERE command_id = $1
	`, commandID, next, nullableText(nextError), nullableJSON(resultPayload), report.Revision, report.Digest, req.Generation, next == "outcome_unknown"); err != nil {
		return guardbinding.Acknowledgement{}, err
	}
	if next == "completed" && req.PredecessorAgentID == "" {
		// A recovered predecessor outcome is not evidence that the current
		// worker completed a round trip.
		if err := recordRoundTrip(ctx, tx, req); err != nil {
			return guardbinding.Acknowledgement{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return guardbinding.Acknowledgement{}, err
	}
	if rejectedResult != "" {
		return guardbinding.Acknowledgement{}, guardbinding.Denyf(guardbinding.CodeResultRejected, "%s", rejectedResult)
	}
	// The original bearer result reaches only the still-waiting exact sender,
	// after its public outcome and binding revision have committed. Duplicate
	// reports return above and cannot re-deliver a consumed capability.
	if req.PredecessorAgentID == "" {
		h.deliverTransientIdentity(req.TenantID, req.AgentID, command, result)
	}
	if report.State == guardbinding.ReportResolved && next == "failed" {
		h.mu.Lock()
		settled := h.settled
		h.mu.Unlock()
		if settled != nil {
			settled(context.WithoutCancel(ctx), req.TenantID, commandID, command, nextError)
		}
	}
	return guardbinding.Acknowledgement{CommandID: commandID, Revision: report.Revision, Digest: report.Digest, Accepted: true, Acknowledged: true}, nil
}

// nextCommandState maps a committed report to the command state and its stored
// error text. Only a terminal result or a resolving revision ends the command;
// outcome_unknown (and an escalation) keep it fencing.
func nextCommandState(report guardbinding.ResultReport, rejectedResult string) (state, message string) {
	switch report.State {
	case guardbinding.ReportTerminal:
		if rejectedResult != "" {
			return "failed", rejectedResult
		}
		return "completed", ""
	case guardbinding.ReportOutcomeUnknown:
		return "outcome_unknown", "outcome_unknown: " + report.Reason
	case guardbinding.ReportRejected:
		return "failed", "guard_rejected: " + report.Reason
	default:
		switch report.Resolution {
		case guardbinding.ResolutionNotApplied:
			return "failed", "outcome_resolved_not_applied: " + report.Reason
		case guardbinding.ResolutionObservedConverged:
			return "failed", "outcome_resolved_observed_converged: " + report.Reason + "; the desired state was observed, refresh the StackKits evidence"
		default:
			return "outcome_unknown", "outcome_escalated: " + report.Reason
		}
	}
}

func nullableJSON(payload []byte) any {
	if len(payload) == 0 {
		return nil
	}
	return string(payload)
}

func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func truncateText(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		return strings.ToValidUTF8(value[:limit], "")
	}
	return value
}
