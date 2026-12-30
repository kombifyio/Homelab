package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/servermaintenance"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// HostOperationEligibility is the one answer to "may a Guard host operation
// run on this server now". The owner's host routes (first line) and the
// executor-bound card admission of the six host primitives (second line, at
// card creation and again when the card begins) use the same rules: the node
// must be a connected, current Guard that is not the control plane or a
// protected demo or substrate node, and must advertise the capability the
// operation needs.
type HostOperationEligibility struct {
	// Workers reads the Guard facts: the capabilities the agent advertised.
	Workers controlplane.WorkerStore
	// ControlPlaneMachineIDDigest is servermaintenance.MachineIDDigest of this
	// control plane's own host; "" when unknown.
	ControlPlaneMachineIDDigest string
	// Entitlements gates host actions: the Edge-signed
	// `homelab.servers.maintenance` grant of the request that creates the
	// card, whichever entry (the owner's host route or /v1/ril/action-cards)
	// creates it. Nil is the fail-closed hosted gate.
	Entitlements EntitlementGate
}

// Reason is "" when eligible, otherwise the stable refusal reason.
func (e *HostOperationEligibility) Reason(ctx context.Context, server controlplane.ServerRuntime, now time.Time, capability string) (string, error) {
	if e == nil || e.Workers == nil {
		return "", errors.New("host operation eligibility is unavailable")
	}
	switch {
	case stringFromAnyMap(server.Metadata, "server_node_role") == "substrate", demoguard.IsProtectedLease(server.LeaseID), e.isControlPlaneHost(server):
		return hostOpsReasonNodeProtected, nil
	case serverregistry.LifecycleState(strings.TrimSpace(server.LifecycleState)) != serverregistry.LifecycleActive ||
		strings.TrimSpace(server.WorkerID) == "" || !serverregistry.MutationsAllowed(server.ConnectionState):
		return hostOpsReasonNotConnected, nil
	case server.LastHeartbeatAt == nil || now.Sub(server.LastHeartbeatAt.UTC()) > runtimehealth.FreshHeartbeatWindow:
		return hostOpsReasonHeartbeatStale, nil
	}
	worker, err := e.Workers.GetWorker(ctx, server.TenantID, strings.TrimSpace(server.WorkerID))
	if errors.Is(err, controlplane.ErrNotFound) {
		return hostOpsReasonNotConnected, nil
	}
	if err != nil {
		return "", err
	}
	if !containsString(serverCapabilitiesFromWorker(*worker).stackKitCapabilities, capability) {
		return hostOpsReasonCapabilityMissing, nil
	}
	return "", nil
}

// isControlPlaneHost compares the agent-reported machine-id digest with this
// control plane's own. Either side unknown is not a match.
func (e *HostOperationEligibility) isControlPlaneHost(server controlplane.ServerRuntime) bool {
	reported := strings.TrimSpace(stringFromAnyMap(server.Metadata, servermaintenance.MetadataMachineIDDigest))
	configured := strings.TrimSpace(e.ControlPlaneMachineIDDigest)
	return configured != "" && reported != "" && reported == configured
}

// hostObject is the validated object of a host primitive: a container name or
// id, or one .service unit. A protected container or unit is never valid, so
// no card, Decision or lease exists for it.
func hostObject(profile primitives.Profile, object string) (string, error) {
	switch profile.HostObject {
	case "container":
		if !stackkitcommand.ValidHostContainerRef(object) || stackkitcommand.ProtectedHostContainer(object) {
			return "", fmt.Errorf("the container is not an admitted host target")
		}
	case "unit":
		if !stackkitcommand.ValidHostUnit(object) || stackkitcommand.ProtectedHostUnit(object) {
			return "", fmt.Errorf("the unit is not an admitted host target")
		}
	default:
		return "", fmt.Errorf("not a host primitive")
	}
	return object, nil
}

// deriveHostTarget is the card target of a host primitive: the server, the
// StackKits node its agent owns and its current worker as runtime instance and
// execution channel (the node the Guard command addresses), and the one
// object the caller names, validated. Nothing about the object is invented:
// the Guard resolves a container to its full id and refuses a managed or
// protected target again before it acts.
func (h *serviceRuntimeHandlers) deriveHostTarget(ctx context.Context, card actions.ExecutorBoundTarget, server *controlplane.ServerRuntime) (rilaction.TargetBinding, []rilaction.Input, error) {
	object, err := hostObject(card.Profile, primitives.InputValue(card.Template.Inputs, card.Profile.HostInput()))
	if err != nil {
		return rilaction.TargetBinding{}, nil, err
	}
	// The commercial grant is a per-request Edge decision: it is checked where
	// the card is created, with the request that creates it. A card that began
	// later runs as system work and carries no request grant to re-check.
	if !entitlementGateOrHosted(h.hostEligibility.Entitlements).SignedGrant(ctx, ServerMaintenanceEntitlement) {
		return rilaction.TargetBinding{}, nil, fmt.Errorf("host operations need the %s entitlement", ServerMaintenanceEntitlement)
	}
	if err := h.hostEligible(ctx, server, card.Profile, object); err != nil {
		return rilaction.TargetBinding{}, nil, err
	}
	nodeRef, err := h.serviceActionNodeRef(ctx, card.TenantID, card.OwnerSubjectID, card.Template.StackID, server.WorkerID)
	if err != nil {
		return rilaction.TargetBinding{}, nil, err
	}
	return rilaction.TargetBinding{
		Scope: rilaction.TargetScopeRuntimeInstance, SiteRef: server.ID, NodeRef: nodeRef,
		RuntimeInstanceRef: server.WorkerID, ExecutionChannelRef: server.WorkerID,
	}, []rilaction.Input{
		primitives.Input(card.Profile.HostInput(), object),
	}, nil
}

// admitHostTarget validates a host card's target and input against fresh
// inventory when the card is created and again when it begins: the server's
// current worker and node, the validated unprotected object, the node's
// eligibility and capability, no active server maintenance and no other
// running mutation of the stack.
func (h *serviceRuntimeHandlers) admitHostTarget(ctx context.Context, card actions.ExecutorBoundTarget, server *controlplane.ServerRuntime) error {
	target, inputs := card.Template.Target, card.Template.Inputs
	if target.SiteRef != server.ID || target.RuntimeInstanceRef != server.WorkerID || target.ExecutionChannelRef != server.WorkerID {
		return fmt.Errorf("runtime target is not this server's current worker")
	}
	object, err := hostObject(card.Profile, primitives.InputValue(inputs, card.Profile.HostInput()))
	if err != nil {
		return err
	}
	if err := h.hostEligible(ctx, server, card.Profile, object); err != nil {
		return err
	}
	nodeRef, err := h.serviceActionNodeRef(ctx, card.TenantID, card.OwnerSubjectID, card.Template.StackID, server.WorkerID)
	if err != nil {
		return fmt.Errorf("runtime target node is unavailable: %w", err)
	}
	if nodeRef != target.NodeRef {
		return fmt.Errorf("runtime target node is not the node the agent owns")
	}
	if conflict, err := h.serviceMutationConflict(ctx, card.TenantID, card.Template.StackID, server.ID, "", card.CardID); err != nil || conflict.CardID != "" {
		return refuseMutationConflict(conflict, err)
	}
	return h.refuseExecutorBoundMaintenance(ctx, card.TenantID, server)
}

func (h *serviceRuntimeHandlers) hostEligible(ctx context.Context, server *controlplane.ServerRuntime, profile primitives.Profile, object string) error {
	for _, capability := range stackkitcommand.HostActionCapabilities(object, profile.HostObject == "unit") {
		reason, err := h.hostEligibility.Reason(ctx, *server, h.now().UTC(), capability)
		if err != nil {
			return fmt.Errorf("%w: host operation eligibility: %w", actions.ErrAdmissionUnavailable, err)
		}
		if reason != "" {
			return fmt.Errorf("host operations are not available on this server: %s (%s)", reason, capability)
		}
	}
	return nil
}

// hostActionDigest binds a host card to its exact request, so a different
// server, verb, object or undone card under the same Idempotency-Key is a
// conflict.
func hostActionDigest(serverID, primitiveID, object, undoOf string) string {
	parts := []string{"server-host-action/v1", serverID, primitiveID, object}
	if undoOf != "" {
		parts = append(parts, undoOf)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

type serverHostActionResponse struct {
	ServerID     string `json:"server_id"`
	ActionCardID string `json:"action_card_id"`
	// JobID is the card's execution identity, as for the managed service
	// actions; the result is the card's evidence (get_action_card).
	JobID     string `json:"job_id"`
	Operation string `json:"operation"`
	Primitive string `json:"primitive"`
	Action    string `json:"action"`
	Target    string `json:"target"`
	Status    string `json:"status"`
	// UndoOf is the card this action undoes; only an undo has one.
	UndoOf string `json:"undo_of,omitempty"`
}

// executeHostActionCard derives the governed card of one host action, creates
// it idempotently, admits it (the Gateway Decision answered by the acting
// agent's equipment, the lease and the fenced admission) and runs it through
// the same launcher as /v1/ril/action-cards and the managed service actions
// in the background. It is the only write path of a host action. undoOf is the
// card an undo reverses, "" for every other action.
func (h serverRuntimeHandlers) executeHostActionCard(e *httpx.Event, target *hostOpsTarget, operation string, profile primitives.Profile, object, idempotencyKey, undoOf string) error {
	ops := h.hostOps
	cards := ops.actionCards
	if cards == nil || cards.Authority == nil || cards.Launcher == nil || cards.Background == nil || ops.stacks == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Governed host actions are unavailable", map[string]any{"reason_code": hostOpsReasonUnavailable})
	}
	ctx := e.Request.Context()
	server := target.server
	identity := serviceActionCardIdentityFor(target.tenantID, target.ownerID, idempotencyKey)
	digest := hostActionDigest(server.ID, profile.ID, object, undoOf)
	accepted := func(status string) error {
		return httpx.Success(e, http.StatusAccepted, serverHostActionResponse{
			ServerID: server.ID, ActionCardID: identity.card, JobID: identity.execution, Operation: operation,
			Primitive: profile.ID, Action: profile.HostAction, Target: object, Status: status, UndoOf: undoOf,
		})
	}
	card, err := cards.Authority.Get(ctx, target.tenantID, target.ownerID, identity.card)
	switch {
	case errors.Is(err, actions.ErrCardNotFound):
		// The routes checked the server for host actions; a unit name an earlier
		// Guard cannot read needs one more capability, and its own answer.
		for _, capability := range stackkitcommand.HostActionCapabilities(object, profile.HostObject == "unit")[1:] {
			reason, reasonErr := ops.hostOpsEligibility(ctx, server, h.now().UTC(), capability)
			if reasonErr != nil {
				return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server host operations are unavailable", map[string]any{"reason_code": hostOpsReasonUnavailable})
			}
			if reason == hostOpsReasonCapabilityMissing {
				return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server's Guard is too old to act on a unit whose name holds \"@\", \":\" or \"\\\". Update the Guard, then try again. Nothing was changed.",
					map[string]any{"reason_code": reason, "capability": capability})
			}
		}
		stack, stackErr := ops.stacks.GetStack(ctx, target.tenantID, server.StackID)
		if stackErr != nil || stack == nil {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server has no stack to govern a host action", map[string]any{"reason_code": "host_action_stack_unavailable"})
		}
		if cards.Lifecycle == nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Governed host actions are unavailable", map[string]any{"reason_code": hostOpsReasonUnavailable})
		}
		plan, planErr := cards.Lifecycle.AppliedPlanHash(ctx, stack, server.WorkerID)
		if planErr != nil {
			httpx.RecordDependencyFailure(e, "servers.host_action.applied_plan", planErr)
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the plan this server runs", nil)
		}
		if !resolvedPlanHashPattern.MatchString(plan) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server's stack has no applied plan to govern a host action", map[string]any{"reason_code": "host_action_plan_unavailable"})
		}
		title := profile.HostAction + " " + object
		if undoOf != "" {
			title += " (undo)"
		}
		card, err = cards.Authority.Create(ctx, actions.CreateGovernedCard{
			ID: identity.card, TenantID: target.tenantID, OwnerSubjectID: target.ownerID, ServerID: server.ID,
			Title: title, Severity: "info",
			Template: actions.ActionTemplate{
				StackID: stack.ID, Primitive: rilaction.PrimitiveBinding{ID: profile.ID, OperationClass: profile.OperationClass},
				ResolvedPlanHash: plan, Target: rilaction.TargetBinding{Scope: profile.TargetScope},
				Inputs:          []rilaction.Input{primitives.Input(profile.HostInput(), object)},
				EvidenceSinkRef: serviceActionEvidenceSink(digest), UndoOf: undoOf,
			},
		})
		if err != nil {
			// A concurrent exact retry may have created the same card.
			existing, getErr := cards.Authority.Get(ctx, target.tenantID, target.ownerID, identity.card)
			if getErr != nil {
				return writeGovernedActionError(e, err)
			}
			card = existing
		}
	case err != nil:
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect host action replay", nil)
	}
	if card.Template.EvidenceSinkRef != serviceActionEvidenceSink(digest) || card.Template.Primitive.ID != profile.ID {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
	}
	input := identity.begin(target.tenantID, target.ownerID, h.now())
	if card.Status != "awaiting_approval" {
		// An exact retry of a card that already ran or is running. A still
		// executing one resumes its run; it is never sent a second time (the
		// ledger reservation and the one-use claim).
		if card.Status == "executing" || card.Status == "verifying" {
			cards.run(ctx, input)
		}
		return accepted(serviceActionCardStatus(card.Status))
	}
	admitted, _, err := cards.Launcher.Admit(ctx, input)
	if err != nil {
		return writeHostActionAdmissionError(e, err)
	}
	if admitted.Status == "executing" || admitted.Status == "verifying" {
		cards.run(ctx, input)
	}
	return accepted(serviceActionCardStatus(admitted.Status))
}

// writeHostActionAdmissionError maps an admission refusal; a missing agent
// capability keeps its stable reason.
func writeHostActionAdmissionError(e *httpx.Event, err error) error {
	var missing *agentcontrol.MissingCapabilityError
	if errors.As(err, &missing) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The server agent does not support this host operation", map[string]any{"reason_code": hostOpsReasonCapabilityMissing})
	}
	return writeGovernedActionError(e, err)
}

// Stable answers of the undo route. The first two come with the status
// nothing_to_undo and are no refusal.
const (
	hostUndoStatusNothing         = "nothing_to_undo"
	hostUndoReasonRestart         = "restart_has_no_undo"
	hostUndoReasonNoChange        = "host_action_changed_nothing"
	hostUndoReasonNotHostAction   = "not_a_host_action"
	hostUndoReasonNotCompleted    = "host_action_not_completed"
	hostUndoReasonRunning         = "host_action_undo_running"
	hostUndoReasonAlreadyUndone   = "host_action_already_undone"
	hostUndoReasonStateUnrecorded = "host_action_state_not_recorded"
	hostUndoReasonNotRestorable   = "host_action_state_not_restorable"
	hostUndoReasonStateChanged    = "host_action_state_changed"
	hostUndoReasonServerReplaced  = "host_action_server_replaced"
	// hostObjectStateAbsent is the current state of a container that is gone.
	hostObjectStateAbsent = "not-found"
)

// serverHostActionNothingToUndo answers an undo that has nothing to reverse.
type serverHostActionNothingToUndo struct {
	ServerID     string `json:"server_id"`
	UndoOf       string `json:"undo_of"`
	Operation    string `json:"operation"`
	Target       string `json:"target"`
	Status       string `json:"status"`
	ReasonCode   string `json:"reason_code"`
	CurrentState string `json:"current_state"`
}

// hostActionUndo runs the inverse of one completed start or stop as its own
// governed card. Ownership, entitlement, operate grant, capability, Decision
// and the protected-target rules are those of the action itself: the inverse
// is one of the same primitives on the same path.
func (h serverRuntimeHandlers) hostActionUndo(e *httpx.Event) error {
	target, err := h.hostOpsServer(e, true, stackkitcommand.HostOperateCapability)
	if err != nil || target == nil {
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(e.Request.Body, 1025))
	var request struct {
		CardID string `json:"card_id"`
	}
	if err != nil || len(raw) > 1024 || !exactJSONObjectKeys(raw, map[string]bool{"card_id": true}) ||
		json.Unmarshal(raw, &request) != nil || strings.TrimSpace(request.CardID) == "" {
		return httpx.BadRequest(e, "Send card_id, the action card to undo", nil)
	}
	idempotencyKey, err := hostActionIdempotencyKey(e)
	if err != nil {
		return err
	}
	cards := h.hostOps.actionCards
	if cards == nil || cards.Authority == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Governed host actions are unavailable", map[string]any{"reason_code": hostOpsReasonUnavailable})
	}
	ctx := e.Request.Context()
	unavailable := func(cause error) error {
		httpx.RecordDependencyFailure(e, "servers.host_action.undo", cause)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the action cards", map[string]any{"reason_code": hostOpsReasonUnavailable})
	}
	original, err := cards.Authority.Get(ctx, target.tenantID, target.ownerID, strings.TrimSpace(request.CardID))
	if errors.Is(err, actions.ErrCardNotFound) || (err == nil && original.ServerID != target.server.ID) {
		return httpx.NotFound(e, "Action card not found")
	}
	if err != nil {
		return unavailable(err)
	}
	refuse := func(reason, message string, details map[string]any) error {
		if details == nil {
			details = map[string]any{}
		}
		details["reason_code"] = reason
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, message, details)
	}
	done, ok := primitives.For(original.Template.Primitive)
	if !ok || !done.IsHost() {
		return refuse(hostUndoReasonNotHostAction, "This card is no action on a unit or container of the server", nil)
	}
	if original.Status != string(actions.StatusCompleted) || original.Evidence == nil {
		return refuse(hostUndoReasonNotCompleted, "This action did not complete, so there is no completed change to undo", map[string]any{"card_status": original.Status})
	}
	object, operation := primitives.InputValue(original.Template.Inputs, done.HostInput()), agentOperationContainer
	if done.HostObject == "unit" {
		operation = agentOperationSystemd
	}
	nothing := func(reason, state string) error {
		return httpx.Success(e, http.StatusOK, serverHostActionNothingToUndo{ServerID: target.server.ID, UndoOf: original.ID, Operation: operation,
			Target: object, Status: hostUndoStatusNothing, ReasonCode: reason, CurrentState: state})
	}
	verb := stackkitcommand.HostActionStart
	switch done.HostAction {
	case stackkitcommand.HostActionRestart:
		state, _, stateErr := h.hostObjectState(ctx, target, done, object)
		if stateErr != nil {
			state = stackkitcommand.HostStateUnknown
		}
		return nothing(hostUndoReasonRestart, state)
	case stackkitcommand.HostActionStart:
		verb = stackkitcommand.HostActionStop
	}
	inverse, ok := primitives.ForHost(done.HostObject, verb)
	if !ok {
		return unavailable(fmt.Errorf("no inverse of %s", done.ID))
	}
	run := func() error {
		slog.InfoContext(ctx, "server_host_action_undo_card", "server_id", target.server.ID, "tenant_id", target.tenantID,
			"owner_subject_id", target.ownerID, "primitive", inverse.ID, "target", object, "undo_of", original.ID)
		return h.executeHostActionCard(e, target, operation, inverse, object, idempotencyKey, original.ID)
	}
	// A retry of an undo that was admitted reads that undo back: the state it
	// changed itself is no reason to refuse it.
	retry, err := cards.Authority.Get(ctx, target.tenantID, target.ownerID, serviceActionCardIdentityFor(target.tenantID, target.ownerID, idempotencyKey).card)
	if err == nil && retry.Status != "awaiting_approval" {
		return run()
	}
	if err != nil && !errors.Is(err, actions.ErrCardNotFound) {
		return unavailable(err)
	}
	// The object name says nothing about the machine: a server that was enrolled
	// again has another worker, and the action ran on the one before.
	if original.Template.Target.RuntimeInstanceRef != target.server.WorkerID {
		return refuse(hostUndoReasonServerReplaced, "This server was connected again since this action, so it may be another machine; nothing was changed", nil)
	}
	owned, err := cards.Authority.List(ctx, target.tenantID, target.ownerID)
	if err != nil {
		return unavailable(err)
	}
	var newer []actions.GovernedCard
	for _, card := range owned {
		if card.Template.UndoOf != original.ID {
			if changedHostObjectAfter(card, original, done.HostObject) {
				newer = append(newer, card)
			}
			continue
		}
		switch card.Status {
		case string(actions.StatusCompleted):
			return refuse(hostUndoReasonAlreadyUndone, "This action was already undone", map[string]any{"action_card_id": card.ID})
		case "executing", "verifying":
			return refuse(hostUndoReasonRunning, "An undo of this action is running", map[string]any{"action_card_id": card.ID})
		}
	}
	before, after, recorded := stackkitcommand.HostStatesFromCodes(original.Evidence.SummaryCodes)
	if !recorded {
		return refuse(hostUndoReasonStateUnrecorded, "This card does not record the state before and after the action", nil)
	}
	ranBefore, beforeKnown := stackkitcommand.HostStateRuns(before)
	runsAfter, afterKnown := stackkitcommand.HostStateRuns(after)
	if !beforeKnown || !afterKnown {
		return refuse(hostUndoReasonNotRestorable, "Neither a start nor a stop restores the state before this action", map[string]any{"state_before": before, "state_after": after})
	}
	current, names, err := h.hostObjectState(ctx, target, done, object)
	if err != nil {
		return writeHostUndoStateError(e, err)
	}
	// A unit that was still starting when the action ended is up by now.
	if current != after && (after != "activating" || current != "active") {
		return refuse(hostUndoReasonStateChanged, "The state changed since this action, so undoing it could reverse another change",
			map[string]any{"state_after": after, "current_state": current})
	}
	if ranBefore == runsAfter {
		return nothing(hostUndoReasonNoChange, current)
	}
	// The same state again can be a newer decision: stopped, started and
	// stopped once more on purpose. The undo belongs to the newest action only.
	for _, card := range newer {
		if names(primitives.InputValue(card.Template.Inputs, done.HostInput())) {
			return refuse(hostUndoReasonStateChanged, "A newer action changed the state since this one, so undoing it could reverse that action",
				map[string]any{"state_after": after, "current_state": current, "action_card_id": card.ID})
		}
	}
	return run()
}

// changedHostObjectAfter reports whether a card is a completed host action on
// the same server and kind of object that ended after the original and left
// another run state than it found. States a card does not tell count as a
// change. The caller compares the object itself.
func changedHostObjectAfter(card actions.GovernedCard, original *actions.GovernedCard, kind string) bool {
	profile, ok := primitives.For(card.Template.Primitive)
	if !ok || !profile.IsHost() || profile.HostObject != kind || card.ID == original.ID || card.ServerID != original.ServerID ||
		card.Status != string(actions.StatusCompleted) || !hostCardEnded(card).After(hostCardEnded(*original)) {
		return false
	}
	if card.Evidence == nil {
		return true
	}
	before, after, recorded := stackkitcommand.HostStatesFromCodes(card.Evidence.SummaryCodes)
	ranBefore, beforeKnown := stackkitcommand.HostStateRuns(before)
	runsAfter, afterKnown := stackkitcommand.HostStateRuns(after)
	return !recorded || !beforeKnown || !afterKnown || ranBefore != runsAfter
}

// hostCardEnded is when a card completed, or was created when it does not say.
func hostCardEnded(card actions.GovernedCard) time.Time {
	if card.CompletedAt != nil {
		return *card.CompletedAt
	}
	return card.CreatedAt
}

// writeHostUndoStateError answers an undo whose state read failed. The read is
// all that was tried, so the answer says that the server was not changed.
func writeHostUndoStateError(e *httpx.Event, err error) error {
	var refusal *jobs.HostOperationRefusal
	var missing *agentcontrol.MissingCapabilityError
	if errors.As(err, &refusal) || errors.As(err, &missing) {
		return writeHostOpsError(e, err)
	}
	status, code, reason := http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, hostOpsReasonFailed
	var failure *jobs.HostOperationFailure
	switch {
	case errors.As(err, &failure):
		status, code, reason = http.StatusConflict, ksapi.ErrCodeConflict, failure.Code
	case errors.Is(err, jobs.ErrHostOperationsUnavailable):
		reason = hostOpsReasonUnavailable
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		reason = hostOpsReasonNotConnected
	}
	return httpx.Error(e, status, code, "The current state could not be read, so the undo was not started and nothing was changed on the server", map[string]any{"reason_code": reason})
}

// hostObjectState reads the current state of one unit or container through the
// existing Guard reads: the unit's state in its journal read, the container's
// row in the container list. names reports whether a reference is this object:
// a card can name a container by its name and another by its id.
func (h serverRuntimeHandlers) hostObjectState(ctx context.Context, target *hostOpsTarget, profile primitives.Profile, object string) (state string, names func(string) bool, err error) {
	names = func(ref string) bool { return ref == object }
	node, capability := jobs.HostOperationTarget{TenantID: target.tenantID, AgentID: target.server.WorkerID}, stackkitcommand.HostInspectCapability
	if profile.HostObject == "unit" {
		capability = stackkitcommand.HostUnitJournalCapability
	}
	reason, err := h.hostOps.hostOpsEligibility(ctx, target.server, h.now().UTC(), capability)
	if err != nil {
		return "", nil, err
	}
	if reason != "" {
		return "", nil, &jobs.HostOperationRefusal{Code: reason, Message: "The server's Guard cannot report the current state, so nothing was changed"}
	}
	if profile.HostObject == "unit" {
		// Only the state is wanted, so one entry of one minute.
		data, readErr := h.hostOps.dispatcher.ReadUnitJournal(ctx, node, object, 1, 1)
		if readErr != nil {
			return "", nil, readErr
		}
		if data.Journal == nil {
			return "", nil, errors.New("the Guard returned no unit state")
		}
		return stackkitcommand.ClosedHostState(data.Journal.ActiveState), names, nil
	}
	data, err := h.hostOps.dispatcher.ListContainers(ctx, node, stackkitcommand.HostListMaxLimit)
	if err != nil {
		return "", nil, err
	}
	// As Docker resolves a reference: the full id or the name, then an id prefix.
	found := slices.IndexFunc(data.Containers, func(c stackkitcommand.HostContainer) bool { return c.ID == object || c.Name == object })
	if found < 0 {
		found = slices.IndexFunc(data.Containers, func(c stackkitcommand.HostContainer) bool { return strings.HasPrefix(c.ID, object) })
	}
	if found >= 0 {
		container := data.Containers[found]
		return stackkitcommand.ClosedHostState(container.State), func(ref string) bool {
			return ref == object || ref == container.Name || (ref != "" && strings.HasPrefix(container.ID, ref))
		}, nil
	}
	if data.Truncated {
		return "", nil, errors.New("the container list does not reach this container")
	}
	return hostObjectStateAbsent, names, nil
}
