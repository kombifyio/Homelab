package httpguard

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// handleOffered admits, fences, records and runs one offered command. Nothing
// reaches the executor before its intent and its dispatched marker are durable.
func (d *durableOps) handleOffered(ctx context.Context, offered *offeredCommand) {
	c := d.c
	command := offered.command
	id := strings.TrimSpace(command.GetCommandId())
	// The authority clock starts when this process received the offer online.
	receivedAt, receivedMono := d.opts.Now(), d.opts.Monotonic()
	mutating := stackkitcommand.IsMutatingCommand(command)
	if c.revocationObserved() {
		d.rejectUnjournaled(ctx, id, guardbinding.Denyf(guardbinding.CodeAuthorityRevoked, "this Guard observed that its identity was revoked"))
		return
	}
	readable := d.readable()
	known := false
	if readable != nil {
		_, known = readable.Entry(id)
	}
	binding, denial := d.bindingFor(offered, readable, known)
	if denial != nil {
		c.log.Warn("guard_command_rejected", "command_id", id, "code", denial.Code, "reason", denial.Message)
		d.rejectUnjournaled(ctx, id, denial)
		return
	}
	if readable != nil {
		_ = readable.NoteGeneration(binding.CurrentGeneration)
	}
	// The executor re-checks this exact evidence at the side-effect boundary.
	ctx = guardbinding.WithAdmission(ctx, guardbinding.Admission{
		Binding: binding, Raw: offered.raw,
		Window: guardbinding.AuthorityWindow{ExpiresAt: binding.AuthorityExpiresAt, ReceivedAt: receivedAt, ReceivedMono: receivedMono},
	})
	store, unavailable := d.writable()
	if store == nil {
		if mutating || connectorObservation(command) || command.GetUpdateInspection() != nil {
			d.rejectUnjournaled(ctx, id, unavailable)
			return
		}
		// Read-only diagnosis stays available without a journal; nothing can
		// change, so nothing needs to be preserved.
		d.runUnjournaled(ctx, command, id)
		return
	}
	entry, existing, err := store.Admit(d.intentFor(ctx, command, binding, mutating))
	switch {
	case errors.Is(err, journal.ErrTombstoned):
		c.log.Info("guard_command_already_completed", "command_id", id)
		return
	case errors.Is(err, journal.ErrDigestConflict):
		d.rejectUnjournaled(ctx, id, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "command identity is known with a different payload"))
		return
	case err != nil:
		if mutating || connectorObservation(command) || command.GetUpdateInspection() != nil {
			d.rejectUnjournaled(ctx, id, guardbinding.Denyf(guardbinding.CodeJournalUnavailable, "cannot record intent: %v", err))
		} else {
			d.runUnjournaled(ctx, command, id)
		}
		return
	}
	if existing && entry.State != journal.StateIntent {
		// Already dispatched, uncertain or awaiting acknowledgement: continue
		// from the journal, never execute again.
		d.recoverInterrupted()
		d.kick()
		return
	}
	d.execute(ctx, store, entry, command)
}

func (d *durableOps) bindingFor(offered *offeredCommand, store *journal.Store, known bool) (guardbinding.Binding, *guardbinding.Denial) {
	c := d.c
	command := offered.command
	if command.GetUpdateInspection() != nil {
		endpoint, err := url.Parse(c.cfg.CommandURL)
		if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || offered.binding == nil || offered.binding.ContractVersion != guardbinding.ContractVersion || c.cfg.ServerID == "" || offered.binding.ServerID != c.cfg.ServerID || len(c.cfg.BindingSigningKeys) == 0 {
			return guardbinding.Binding{}, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "inspection requires HTTPS and a pinned server binding")
		}
	}
	if command.GetReleaseObservation() != nil && (offered.binding == nil || offered.binding.ContractVersion != guardbinding.ContractVersion || c.cfg.ServerID == "" || offered.binding.ServerID != c.cfg.ServerID || len(c.cfg.BindingSigningKeys) == 0) {
		return guardbinding.Binding{}, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "release observation requires a pinned server binding")
	}
	if offered.binding == nil && len(c.cfg.BindingSigningKeys) > 0 {
		// A Guard that pins the control plane's key takes no unsigned offer,
		// not even an observation.
		return guardbinding.Binding{}, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "an offer without a signed binding is refused once the control plane's key is pinned")
	}
	if offered.binding == nil {
		// A control plane that predates the contract: an observation is still
		// journaled, digested and fenced locally, flagged legacy. A mutation
		// without a binding is refused: nothing but the offer would vouch for it,
		// and an offer can come over the private LAN channel in clear text.
		if stackkitcommand.IsMutatingCommand(command) {
			return guardbinding.Binding{}, guardbinding.Denyf(guardbinding.CodeContractUnsupported, "a mutating command needs a control-plane binding")
		}
		digest, err := guardbinding.CanonicalDigest(offered.raw)
		if err != nil {
			return guardbinding.Binding{}, guardbinding.Denyf(guardbinding.CodeDigestMismatch, "command payload is not canonical JSON")
		}
		var generation int64
		if store != nil {
			generation = store.HighestGeneration()
		}
		return guardbinding.Binding{
			CommandID: command.GetCommandId(), TenantID: c.cfg.TenantID, WorkerID: c.cfg.RuntimeAgentID,
			Operation: command.Operation.String(), PayloadDigest: digest, WorkerGeneration: generation, CurrentGeneration: generation,
			AuthorityExpiresAt: d.opts.Now().Add(legacyAuthority), ContractVersion: guardbinding.LegacyContractVersion,
		}, nil
	}
	expect := guardbinding.Expectation{TenantID: c.cfg.TenantID, WorkerID: c.cfg.RuntimeAgentID, ServerID: c.cfg.ServerID, Known: known}
	if store != nil {
		expect.HighestGeneration = store.HighestGeneration()
	}
	binding := *offered.binding
	if strings.TrimSpace(binding.CommandID) != strings.TrimSpace(command.GetCommandId()) {
		return binding, guardbinding.Denyf(guardbinding.CodeBindingMismatch, "binding names another command")
	}
	if denial := binding.Validate(offered.raw, command.Operation.String(), expect, d.opts.Now()); denial != nil {
		return binding, denial
	}
	if denial := binding.VerifySignature(c.cfg.BindingSigningKeys); denial != nil {
		return binding, denial
	}
	return binding, nil
}

func (d *durableOps) intentFor(ctx context.Context, command *agentpb.StackKitCommand, binding guardbinding.Binding, mutating bool) journal.Intent {
	hint, _ := json.Marshal(ReconcileHint{
		WorkingDirectory: command.WorkingDirectory, SpecPath: command.SpecPath, InstanceID: command.StackkitInstanceId, Release: command.Release,
		Offline: command.Offline, ConnectorServerID: d.connectorServer(binding, command), TargetRelease: command.TargetRelease,
		HouseholdUsername: command.HouseholdUsername, HouseholdAction: command.HouseholdProjectionAction,
		HouseholdAppsSet: command.HouseholdAppsSet, HouseholdApps: command.HouseholdApps,
		OwnApplicationOperation: command.OwnApplicationOperation,
		Run:                     d.runBefore(ctx, command),
	})
	return journal.Intent{
		CommandID: command.GetCommandId(), TenantID: binding.TenantID, WorkerID: binding.WorkerID,
		Operation: binding.Operation, Mutating: mutating, Generation: binding.WorkerGeneration,
		PayloadDigest: binding.PayloadDigest, AuthorityExpiresAt: binding.AuthorityExpiresAt.UTC(),
		ContractVersion: binding.ContractVersion, ResourceKey: binding.TenantID + "/" + binding.WorkerID, Hint: hint,
	}
}

// runBefore is the target of a start, stop or restart and, for a restart, how
// its containers run now.
func (d *durableOps) runBefore(ctx context.Context, command *agentpb.StackKitCommand) *RunTarget {
	target := runTargetOf(command)
	if target == nil || target.Action != stackkitcommand.HostActionRestart || target.Unit != "" || d.opts.ObserveRun == nil {
		return target
	}
	run, err := d.opts.ObserveRun(ctx, *target)
	if err != nil {
		return target
	}
	target.StartedBefore = make(map[string]string, len(run.Starts))
	for id, start := range run.Starts {
		target.StartedBefore[id] = start.At
	}
	return target
}

func (d *durableOps) checkBeforeEffect(ctx context.Context, store *journal.Store, entry journal.Entry) *guardbinding.Denial {
	admission, ok := guardbinding.AdmissionFrom(ctx)
	if !ok {
		return guardbinding.Denyf(guardbinding.CodeRevalidationRequired, "the command has no admission received by this process")
	}
	c := d.c
	return admission.CheckBeforeEffect(guardbinding.JournaledIntent{
		CommandID: entry.Intent.CommandID, TenantID: entry.Intent.TenantID,
		WorkerID: entry.Intent.WorkerID, PayloadDigest: entry.Intent.PayloadDigest,
	}, guardbinding.EffectState{
		Expect: guardbinding.Expectation{
			TenantID: c.cfg.TenantID, WorkerID: c.cfg.RuntimeAgentID, ServerID: c.cfg.ServerID,
			HighestGeneration: store.HighestGeneration(),
		},
		Revoked: c.revocationObserved(), Now: d.opts.Now(), Mono: d.opts.Monotonic(),
	})
}

// ownsBinding reports whether a journaled command was admitted under this
// Guard's current tenant and worker. Only such a command is listed to, or
// reported to, the control plane under the current credential. A command of a
// predecessor binding (the server was rebound to another tenant or worker)
// keeps its unacknowledged evidence in the journal: posting it under the new
// identity would hand a prior tenant's payload to the new binding, and the
// refusal that follows would be recorded as permanent and let the evidence be
// pruned. It stays held, and still fences conflicting work, until a governed
// predecessor recovery or handoff takes it. An older credential generation of
// the same tenant and worker is not a predecessor: its reports converge under
// the current credential.
func (c *Client) ownsBinding(intent journal.Intent) bool {
	return intent.TenantID == c.cfg.TenantID && intent.WorkerID == c.cfg.RuntimeAgentID
}

// unsettledMutations is the execution fence of this server: every mutation
// whose outcome is not settled, including one admitted under a predecessor
// binding (another tenant, worker or generation). A rebind or a newer
// generation cannot make an in-flight effect disappear; it blocks conflicting
// work until reconciliation or a governed handoff settles it.
func unsettledMutations(store *journal.Store, exceptID string) []journal.Entry {
	return store.Entries(func(e journal.Entry) bool {
		return e.Intent.Mutating && e.Intent.CommandID != exceptID &&
			(e.State == journal.StateDispatched || e.State == journal.StateOutcomeUnknown)
	})
}
