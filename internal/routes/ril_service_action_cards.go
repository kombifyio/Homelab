package routes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	commonobservability "github.com/kombifyio/homelab/internal/gocommon/observability"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// ServiceActionCards is the governed action-card path that every mutating
// managed service action enters (run_managed_service_action `start`, `stop`,
// `restart`, `update`, `backup`, adopted applications included): the same
// card, Decision, lease, dispatcher and evidence as /v1/ril/action-cards, with
// the managed route's exact replay semantics. It is the only write path of
// these actions.
type ServiceActionCards struct {
	Authority actions.Authority
	Launcher  ServiceActionCardLauncher
	// Lifecycle binds a lifecycle request to canonical stack, agent and node
	// authority (the orchestrator), so a card names the node the managed
	// command addresses.
	Lifecycle ServiceActionLifecycle
	// Background turns the admitted request's context into Homelab system
	// work for the execution that outlives the request (the Edge-signed
	// database context of a request is never reused after it).
	Background func(context.Context) context.Context
	// OwnerDecides is true on a self-hosted Homelab that is set up without the
	// kombify Gateway: there the Owner's own click approves the one card it
	// creates (actions.ConfigureOwnerDecision).
	OwnerDecides bool
	// ChannelUnsupported is true on an installation whose command channel
	// carries no governed action (rilactionexecution.GovernedCommandsSupported).
	// Nothing that needs a card is offered there, and none is created.
	ChannelUnsupported bool
}

type ServiceActionCardLauncher interface {
	Admit(context.Context, actions.BeginExecution) (*actions.GovernedCard, bool, error)
	Execute(context.Context, actions.BeginExecution) (*actions.GovernedCard, error)
}

type ServiceActionLifecycle interface {
	PrepareStackKitLifecycleCommand(context.Context, jobs.StackKitLifecycleRequest) (jobs.StackKitLifecycleRequest, error)
	// AppliedPlanHash is the plan the stack's server reported as applied, or
	// empty when it reported none.
	AppliedPlanHash(ctx context.Context, stack *controlplane.Stack, agentID string) (string, error)
}

// serviceActionCardRunBudget bounds one background card execution: an update
// runs its target and automatic rollback budget, a restart its verify.
const serviceActionCardRunBudget = 45 * time.Minute

var resolvedPlanHashPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

// serviceActionPrimitives maps every mutating managed service action to its
// executor-bound RIL primitive. An adopted application's start, stop or
// restart is the same primitive; its card names the application's exact
// container (application-ref) and the node runs application control.
var serviceActionPrimitives = map[string]string{
	serviceActionStart: "start-service", serviceActionStop: "stop-service", serviceActionRestart: "restart-service",
	serviceActionUpdate: "update-service", serviceActionBackup: "run-backup",
}

// reasonCommandChannelUnsupported names a governed action that this
// installation cannot send to its servers.
const reasonCommandChannelUnsupported = "command_channel_unsupported"

// refuseCommandChannel answers before any card, Decision or lease exists.
func refuseCommandChannel(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "This Homelab reaches its servers over gRPC, which carries no governed action. Connect the servers over HTTPS.",
		map[string]any{inventoryReasonCodeField: reasonCommandChannelUnsupported})
}

func (h *serviceRuntimeHandlers) channelUnsupported() bool {
	return h.commandChannelUnsupported || (h.actionCards != nil && h.actionCards.ChannelUnsupported)
}

// Why a managed action did not start, for the sentence a client shows.
const (
	serviceActionReasonActive        = "service_action_active"
	serviceActionReasonUnresolved    = "service_action_unresolved"
	serviceActionReasonServerOffline = "service_server_offline"
	serviceActionReasonChanged       = actions.InventoryRevisionStaleCode
)

// serviceActionUsesCard reports the managed actions that run as a governed
// action card: every agent-executed mutation. `logs` is a read job of the
// separate log request (requestLogs), and
// freeze/unfreeze are control-plane guardrails that never reach the node.
func serviceActionUsesCard(action string) bool {
	_, ok := serviceActionPrimitives[action]
	return ok
}

func serviceActionPrimitive(action string) primitives.Profile {
	profile, _ := primitives.Lookup(serviceActionPrimitives[action])
	return profile
}

// serviceActionCardIdentity derives the card and its one execution from the
// tenant, principal and Idempotency-Key, exactly like the managed durable job
// identity; the raw key is never persisted.
type serviceActionCardIdentity struct {
	card, execution, trace, idempotency string
}

func serviceActionCardIdentityFor(tenantID, ownerID, idempotencyKey string) serviceActionCardIdentity {
	card := jobs.StackKitServiceActionJobID(tenantID, ownerID, idempotencyKey)
	suffix := strings.TrimPrefix(card, controlplane.ServiceActionReservationIDPrefix)
	return serviceActionCardIdentity{
		card: card, execution: "exec-stackkit-service-" + suffix,
		trace: "trace-stackkit-service-" + suffix, idempotency: "idem-stackkit-service-" + suffix,
	}
}

func (id serviceActionCardIdentity) begin(tenantID, ownerID string, now time.Time) actions.BeginExecution {
	return actions.BeginExecution{TenantID: tenantID, OwnerSubjectID: ownerID, CardID: id.card, ExecutionID: id.execution, TraceID: id.trace, IdempotencyKey: id.idempotency, Now: now.UTC()}
}

// serviceActionEvidenceSink binds the card to the request fingerprint, so a
// different body under the same Idempotency-Key is a conflict.
func serviceActionEvidenceSink(digest string) string { return "evidence:service-action/" + digest }

func serviceActionCardStatus(status string) string {
	switch status {
	case "executing", "verifying":
		return "running"
	case "completed":
		return "completed"
	case "failed":
		return "failed"
	case "denied":
		return "cancelled"
	default:
		return "queued"
	}
}

// replayServiceActionCard answers a retry from the existing card before any
// target validation, like the job receipt replay. A card that was never
// admitted (still awaiting its Decision) falls through to the validated path,
// which admits that same card again.
func (h *serviceRuntimeHandlers) replayServiceActionCard(e *httpx.Event, tenantID, ownerID, idempotencyKey, digest string, service *controlplane.ServiceRuntime, action string) (bool, error) {
	if h.actionCards == nil || h.actionCards.Authority == nil || h.actionCards.Launcher == nil || h.actionCards.Background == nil {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Governed service actions are unavailable", nil)
	}
	identity := serviceActionCardIdentityFor(tenantID, ownerID, idempotencyKey)
	card, err := h.actionCards.Authority.Get(e.Request.Context(), tenantID, ownerID, identity.card)
	if errors.Is(err, actions.ErrCardNotFound) {
		return false, nil
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	if card.Template.EvidenceSinkRef != serviceActionEvidenceSink(digest) || card.Template.Primitive.ID != serviceActionPrimitive(action).ID {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
	}
	if card.Status == "denied" && card.ErrorCode == serviceActionReasonChanged {
		return true, writeGovernedActionError(e, actions.ErrInventoryRevisionStale)
	}
	if card.Status == "awaiting_approval" {
		return false, nil
	}
	if card.Status == "executing" || card.Status == "verifying" {
		// A same-key retry resumes an admitted execution whose background run
		// was lost (for example to a restart between admission and the
		// workflow start). The run identity is deterministic and
		// StartOrResumeRun adopts an existing run; a run still advancing in
		// this process holds its run lock, so the resume only waits for it.
		// The execution is still sent at most once: the ledger reservation
		// of this exact request is never taken over after its window (the
		// takeover window is the same request's own validity), and the
		// Gateway claim of the execution is one-use, so a resumed run after
		// a sent command reads back the reservation and never sends again.
		h.runServiceActionCard(e.Request.Context(), identity.begin(tenantID, ownerID, h.now()))
	}
	return true, serviceActionCardAccepted(e, service, action, identity, card)
}

// runServiceActionCard runs the admitted card through the launcher in the
// background, as Homelab system work that outlives the request.
func (h *serviceRuntimeHandlers) runServiceActionCard(ctx context.Context, input actions.BeginExecution) {
	h.actionCards.run(ctx, input)
}

// run executes the admitted card through the launcher in the background, as
// Homelab system work that outlives the request. Every governed entry (the
// managed service actions and the host actions) uses it.
func (c *ServiceActionCards) run(ctx context.Context, input actions.BeginExecution) {
	launcher := c.Launcher
	run := c.Background(context.WithoutCancel(ctx))
	go func() {
		runCtx, cancel := context.WithTimeout(run, serviceActionCardRunBudget)
		defer cancel()
		// The card holds the durable result; the launcher records any
		// failure on it. The cause the card does not carry goes to the log.
		if _, err := launcher.Execute(runCtx, input); err != nil {
			reportServiceActionFailure(input.CardID, err)
		}
	}()
}

// reportServiceActionFailure names why an action a person started could not be
// carried out and reports it, because the person is told that the cause is on
// kombify's side and that nobody has to write to us.
func reportServiceActionFailure(cardID string, err error) {
	class, detail := RepairCause(err)
	slog.Warn("service_action_run_failed", "action_card_id", cardID, "cause_class", class, "error", detail)
	_ = commonobservability.CaptureErr(context.Background(), fmt.Errorf("service action not carried out (%s): %s", class, detail))
}

// refuseServiceAction answers an action that did not start. Whatever kept it
// from starting is ours, except another change that reached the service first
// and an approval the household has not given.
func refuseServiceAction(e *httpx.Event, cardID string, err error) error {
	if !errors.Is(err, actions.ErrCardConflict) && !errors.Is(err, actions.ErrExecutionInProgress) && !errors.Is(err, actions.ErrOutcomeUnresolved) && !errors.Is(err, actions.ErrRetryInterlocked) && !errors.Is(err, actions.ErrRestartNotEligible) && !errors.Is(err, actions.ErrCommandChannelUnsupported) && !errors.Is(err, actions.ErrInventoryRevisionStale) && adoptionConsentReason(err) == "" {
		reportServiceActionFailure(cardID, err)
		httpx.MarkSentryCaptured(e)
	}
	return writeGovernedActionError(e, err)
}

// serviceMutationConflict is the action-card half of the managed service
// concurrency guard: an executing or verifying start, stop or restart card of
// this service key, an update or backup card anywhere on the stack, or a card
// whose outcome on this server is not known yet. An empty serviceKey (an update
// or backup) matches every mutating card of the stack.
func (h *serviceRuntimeHandlers) serviceMutationConflict(ctx context.Context, tenantID, stackID, serverID, serviceKey, excludeCardID string) (actions.MutationConflict, error) {
	return h.actionCards.mutationConflict(ctx, tenantID, stackID, serverID, serviceKey, excludeCardID)
}

// mutationConflict asks the card authority for the card that holds this service
// key or, with an empty key, this stack, or this server.
func (c *ServiceActionCards) mutationConflict(ctx context.Context, tenantID, stackID, serverID, serviceKey, excludeCardID string) (actions.MutationConflict, error) {
	if c == nil || c.Authority == nil {
		return actions.MutationConflict{}, errors.New("governed action cards are unavailable")
	}
	finder, ok := c.Authority.(interface {
		ServiceMutationConflict(context.Context, string, string, string, string, string) (actions.MutationConflict, error)
	})
	if !ok {
		return actions.MutationConflict{}, errors.New("governed action-card concurrency authority is unavailable")
	}
	return finder.ServiceMutationConflict(ctx, tenantID, stackID, serverID, serviceKey, excludeCardID)
}

// mutationConflictError answers a change that another card keeps from starting
// and names that card. busy is the sentence for a card that still runs.
func mutationConflictError(e *httpx.Event, conflict actions.MutationConflict, busy string) error {
	reason := serviceActionReasonActive
	if conflict.Unresolved {
		reason, busy = serviceActionReasonUnresolved, "This server has not reported yet whether an earlier change took effect"
	}
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, busy, map[string]any{inventoryReasonCodeField: reason, actionCardIDField: conflict.CardID})
}

func serviceActionCardAccepted(e *httpx.Event, service *controlplane.ServiceRuntime, action string, identity serviceActionCardIdentity, card *actions.GovernedCard) error {
	return httpx.Success(e, http.StatusAccepted, serviceActionResponse{
		JobID: identity.execution, ActionCardID: card.ID, ServiceID: service.ID, Action: action, Status: serviceActionCardStatus(card.Status),
	})
}

// executeServiceActionCard derives the governed card of the managed action,
// creates it idempotently, admits it (the Gateway Decision answered by the
// acting agent's equipment, the lease and the fenced admission, or the Owner's
// own approval where OwnerDecides) and runs it
// through the same launcher as /v1/ril/action-cards in the background. The
// managed route's checks (lock, maintenance, freshness, allowed actions) ran
// before; the card's own admission repeats the protected-target refusals.
func (h *serviceRuntimeHandlers) executeServiceActionCard(e *httpx.Event, tenantID, ownerID, idempotencyKey, digest string, service *controlplane.ServiceRuntime, stack *controlplane.Stack, server *controlplane.ServerRuntime, action string, expectedInventoryRevision int64) error {
	ctx := e.Request.Context()
	identity := serviceActionCardIdentityFor(tenantID, ownerID, idempotencyKey)
	if conflictID, err := h.activeServiceActionJob(ctx, tenantID, stack.ID, service.ID, ""); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
	} else if conflictID != "" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A service action is already active", map[string]any{inventoryReasonCodeField: serviceActionReasonActive, "job_id": conflictID})
	}
	if conflict, err := h.serviceMutationConflict(ctx, tenantID, stack.ID, server.ID, serviceActionCardGuardKey(service, action), identity.card); err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
	} else if conflict.CardID != "" {
		return mutationConflictError(e, conflict, "A service action is already active")
	}
	if adoptedApplication(service) && action == serviceActionRestart {
		containerID := strings.TrimSpace(jobs.ApplicationContainerIdentity(service))
		controlKey := serviceActionControlKey(service)
		incKey := incidents.AdoptedHAIncidentKey(server.ID, service.ID, containerID)
		evidenceSink := ""
		if incKey != "" {
			evidenceSink = adoptedHAEvidenceSinkRef(incKey)
		}
		if h.incidents != nil {
			inc, incErr := h.lookupServiceAdoptedIncident(ctx, tenantID, ownerID, server.ID, identity.card, service.ID, controlKey, containerID)
			if incErr != nil {
				return refuseServiceAction(e, identity.card, fmt.Errorf("%w: read adopted incident: %w", actions.ErrAdmissionUnavailable, incErr))
			}
			if inc != nil && inc.Active() {
				if err := ensurePendingEscalationRecovered(
					ctx, h.incidents, h.adoptedEscalator, h.requireGatewayAdoptedEligibility,
					ownerID, tenantID, inc, controlKey, containerID, h.now().UTC(),
				); err != nil {
					return refuseServiceAction(e, identity.card, err)
				}
			}
		}
		if err := checkAdoptedRestartEligibility(
			ctx,
			h.adoptedEligibility,
			h.requireGatewayAdoptedEligibility,
			ownerID,
			tenantID,
			guardreach.AdoptedRestartEligibilityTarget{
				ServerID:          server.ID,
				ServiceID:         service.ID,
				ServiceControlKey: controlKey,
				ContainerID:       containerID,
				EvidenceSinkRef:   evidenceSink,
				IncidentKey:       incKey,
			},
		); err != nil {
			return refuseServiceAction(e, identity.card, err)
		}
	}
	card, err := h.actionCards.Authority.Get(ctx, tenantID, ownerID, identity.card)
	if errors.Is(err, actions.ErrCardNotFound) {
		if action == serviceActionBackup {
			// A kit whose backups are in managed custody refuses here with
			// its guidance, before any card, Decision or lease exists.
			if _, prepareErr := h.actionCards.Lifecycle.PrepareStackKitLifecycleCommand(ctx, jobs.StackKitLifecycleRequest{
				StackID: stack.ID, TenantID: tenantID, OwnerID: ownerID, AgentID: server.WorkerID, Operation: jobs.StackKitLifecycleBackupRun, OwnerApproved: true,
			}); errors.Is(prepareErr, orchestrator.ErrStackKitBackupCustodyManaged) {
				return managedBackupCustodyError(e)
			}
		}
		plan, planErr := h.actionCards.Lifecycle.AppliedPlanHash(ctx, stack, server.WorkerID)
		if planErr != nil {
			httpx.RecordDependencyFailure(e, "services.action.applied_plan", planErr)
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the plan this server runs", nil)
		}
		template, templateErr := h.serviceActionCardTemplate(stack, service, action, digest, plan)
		if templateErr != nil {
			reportServiceActionFailure(identity.card, templateErr)
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Service action target is unavailable", map[string]any{"reason_code": "service_action_target_unavailable"})
		}
		card, err = h.actionCards.Authority.Create(ctx, actions.CreateGovernedCard{
			ID: identity.card, TenantID: tenantID, OwnerSubjectID: ownerID, ServerID: server.ID,
			Title: fmt.Sprintf("%s %s", action, firstNonEmptyString(service.Name, serviceActionControlKey(service))), Severity: "info", Template: template,
			ExpectedInventoryRevision: expectedInventoryRevision,
		})
		if err != nil {
			// A concurrent exact retry may have created the same card.
			existing, getErr := h.actionCards.Authority.Get(ctx, tenantID, ownerID, identity.card)
			if getErr != nil {
				return refuseServiceAction(e, identity.card, err)
			}
			card = existing
		}
	} else if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect service action replay", nil)
	}
	if card.Template.EvidenceSinkRef != serviceActionEvidenceSink(digest) || card.Template.Primitive.ID != serviceActionPrimitive(action).ID {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different request", nil)
	}
	input := identity.begin(tenantID, ownerID, h.now())
	input.OwnerApproved = h.approvedByOwner(e, ownerID, stack)
	admitted, _, err := h.actionCards.Launcher.Admit(ctx, input)
	if err != nil {
		return refuseServiceAction(e, identity.card, err)
	}
	if admitted.Status == "executing" || admitted.Status == "verifying" {
		h.runServiceActionCard(ctx, input)
	}
	return serviceActionCardAccepted(e, service, action, identity, admitted)
}

// approvedByOwner reports that the Owner of this self-hosted Homelab pressed
// the action themselves, signed in to this Homelab. As through the Gateway, a
// signed-in app on the Owner's own device is that person too. Everybody and
// everything else is refused: a member of the home, another administrator, an
// assistant or a tool call, a bearer token, a session token without its sign-in
// and a request that came through the Gateway.
func (h *serviceRuntimeHandlers) approvedByOwner(e *httpx.Event, ownerID string, stack *controlplane.Stack) bool {
	if !h.actionCards.OwnerDecides || stack == nil || middleware.IsEdgeAuthenticated(e.Request.Context()) {
		return false
	}
	subject, instanceOwner, ok := authenticatedUser(e)
	return ok && instanceOwner && subject == ownerID && stack.OwnerSubjectID == ownerID &&
		inventoryOwnerInPersonFor(e, stack.TenantID, ownerID)
}

// serviceActionCardGuardKey is the service key a managed action's card
// conflicts on: the service itself for a start, stop or restart, the whole
// stack ("") for an update, which rewrites every service of the stack, or a
// backup, which snapshots all of them.
func serviceActionCardGuardKey(service *controlplane.ServiceRuntime, action string) string {
	if action == serviceActionUpdate || action == serviceActionBackup {
		return ""
	}
	return serviceActionControlKey(service)
}

// managedBackupCustodyError refuses a backup of a kit whose server backs
// itself up.
func managedBackupCustodyError(e *httpx.Event) error {
	return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
		"This server backs itself up every night",
		map[string]any{
			"reason_code": "managed_backup_custody",
			"retryable":   false,
			"user_guidance": map[string]any{
				"title":      "This server backs itself up",
				"body":       "It makes a backup every night by itself, so there is nothing to start here.",
				"next_steps": []string{"See the backups of this server for its newest one."},
			},
		})
}

// serviceActionCardTemplate is the card of one managed action as a caller
// names it: the runtime-instance scope and the service key the managed
// command carries, or for a backup the stack's backup contract. Card creation
// derives every target ref, an adopted application's exact container and the
// update's target release from fresh inventory (deriveExecutorBoundTarget),
// exactly as for a card created through /v1/ril/action-cards. The plan is the
// one the stack's server reported as applied (AppliedPlanHash); the approval is
// bound to it.
func (h *serviceRuntimeHandlers) serviceActionCardTemplate(stack *controlplane.Stack, service *controlplane.ServiceRuntime, action, digest, plan string) (actions.ActionTemplate, error) {
	profile := serviceActionPrimitive(action)
	if !resolvedPlanHashPattern.MatchString(plan) {
		return actions.ActionTemplate{}, fmt.Errorf("stack has no applied resolved plan")
	}
	template := actions.ActionTemplate{
		StackID:          stack.ID,
		Primitive:        rilaction.PrimitiveBinding{ID: profile.ID, OperationClass: profile.OperationClass},
		ResolvedPlanHash: plan,
		Target:           rilaction.TargetBinding{Scope: profile.TargetScope},
		Inputs:           []rilaction.Input{primitives.Input(primitives.InputRuntimeInstanceRef, serviceActionControlKey(service))},
		EvidenceSinkRef:  serviceActionEvidenceSink(digest),
	}
	if profile.TargetScope == rilaction.TargetScopeModuleInstance {
		template.Inputs = []rilaction.Input{primitives.Input(primitives.InputBackupContractRef, stack.ID)}
	}
	return template, nil
}

// serviceActionNodeRef is the StackKits node the managed command addresses for
// this worker: the canonical lifecycle binding's node of the stack's kit.
func (h *serviceRuntimeHandlers) serviceActionNodeRef(ctx context.Context, tenantID, ownerID, stackID, workerID string) (string, error) {
	if h.actionCards == nil || h.actionCards.Lifecycle == nil {
		return "", fmt.Errorf("lifecycle authority unavailable")
	}
	request := jobs.StackKitLifecycleRequest{StackID: stackID, TenantID: tenantID, OwnerID: ownerID, AgentID: workerID, Operation: jobs.StackKitLifecycleVerify}
	prepared, err := h.actionCards.Lifecycle.PrepareStackKitLifecycleCommand(ctx, request)
	if err != nil {
		return "", err
	}
	if prepared.AgentID != workerID {
		return "", fmt.Errorf("lifecycle authority addresses another agent")
	}
	return jobs.StackKitNodeRefForAgent(prepared.StackKit, prepared.NodeRef)
}

// NewRILExecutorBoundInventory returns the fresh-inventory derivation and
// admission of an executor-bound card (actions.ExecutorBoundAdmission.Derive,
// .Target and .Consent): derive fills a new card's target refs and derived inputs
// through either entry; admit validates them when the card is created and
// again when it begins.
func NewRILExecutorBoundInventory(cfg ServiceRuntimeRouteConfig) (
	derive func(context.Context, actions.ExecutorBoundTarget) (rilaction.TargetBinding, []rilaction.Input, error),
	admit func(context.Context, actions.ExecutorBoundTarget) error,
	consent func(context.Context, actions.ExecutorBoundTarget) (string, error),
) {
	if cfg.Store == nil || cfg.Stacks == nil || cfg.Servers == nil || cfg.ActionCards == nil || cfg.HostEligibility == nil {
		panic("NewRILExecutorBoundInventory: service, stack and server stores, the action-card path and the host eligibility required")
	}
	h := &serviceRuntimeHandlers{
		store:                            cfg.Store,
		stacks:                           cfg.Stacks,
		servers:                          cfg.Servers,
		jobs:                             cfg.Jobs,
		now:                              cfg.Now,
		actionCards:                      cfg.ActionCards,
		stackKitRelease:                  cfg.StackKitReleaseVersion,
		hostEligibility:                  cfg.HostEligibility,
		incidents:                        cfg.Incidents,
		adoptedEligibility:               cfg.AdoptedRestartEligibility,
		requireGatewayAdoptedEligibility: cfg.RequireGatewayAdoptedEligibility,
		adoptedEscalator:                 cfg.AdoptedEscalator,
	}
	if h.now == nil {
		h.now = func() time.Time { return time.Now().UTC() }
	}
	if h.stackKitRelease == nil {
		h.stackKitRelease = pinnedStackKitRelease()
	}
	return h.deriveExecutorBoundTarget, h.admitExecutorBoundTarget, h.executorBoundConsent
}

// executorBoundServer is the owner's connected server of the card's stack.
func (h *serviceRuntimeHandlers) executorBoundServer(ctx context.Context, card actions.ExecutorBoundTarget) (*controlplane.ServerRuntime, error) {
	server, err := h.servers.GetServerRuntime(ctx, card.TenantID, card.ServerID)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return nil, fmt.Errorf("%w: read server: %w", actions.ErrAdmissionUnavailable, err)
	}
	if err != nil || server == nil || server.ID != card.ServerID || server.OwnerSubjectID != card.OwnerSubjectID || server.StackID != card.Template.StackID {
		return nil, fmt.Errorf("server is not the owner's server of this stack")
	}
	reachable := server.ConnectionState == string(serverregistry.ConnectionConnected) ||
		card.ManagedRestart && server.ConnectionState == string(serverregistry.ConnectionDegraded)
	if !reachable || strings.TrimSpace(server.WorkerID) == "" {
		return nil, fmt.Errorf("server agent is not connected")
	}
	return server, nil
}

// deriveExecutorBoundTarget derives a new card's target and inputs from fresh
// inventory; a caller selects only the service (runtime-instance-ref) of a
// runtime-instance primitive. stack: no narrower field. module-instance
// (check-backup, run-backup): the server and the stack's backup contract.
// runtime-instance: the server, the StackKits node its agent owns (the node
// the managed command addresses), its current worker as runtime instance and
// execution channel, the service key, for an adopted application its exact
// container (application-ref), and for an update the exact release the
// managed update targets.
func (h *serviceRuntimeHandlers) deriveExecutorBoundTarget(ctx context.Context, card actions.ExecutorBoundTarget) (rilaction.TargetBinding, []rilaction.Input, error) {
	server, err := h.executorBoundServer(ctx, card)
	if err != nil {
		return rilaction.TargetBinding{}, nil, err
	}
	stackID := card.Template.StackID
	if card.Profile.IsHost() {
		return h.deriveHostTarget(ctx, card, server)
	}
	switch card.Profile.TargetScope {
	case rilaction.TargetScopeStack:
		return rilaction.TargetBinding{Scope: rilaction.TargetScopeStack}, []rilaction.Input{}, nil
	case rilaction.TargetScopeModuleInstance:
		return rilaction.TargetBinding{Scope: rilaction.TargetScopeModuleInstance, SiteRef: server.ID, ModuleInstanceRef: primitives.BackupModuleInstanceRef(stackID)},
			[]rilaction.Input{primitives.Input(primitives.InputBackupContractRef, stackID)}, nil
	case rilaction.TargetScopeRuntimeInstance:
	default:
		return rilaction.TargetBinding{}, nil, fmt.Errorf("unsupported target scope")
	}
	service, err := h.serviceOnServer(ctx, card.TenantID, stackID, server, primitives.InputValue(card.Template.Inputs, primitives.InputRuntimeInstanceRef), card.ManagedRestart)
	if err != nil {
		return rilaction.TargetBinding{}, nil, err
	}
	nodeRef, err := h.serviceActionNodeRef(ctx, card.TenantID, card.OwnerSubjectID, stackID, server.WorkerID)
	if err != nil {
		return rilaction.TargetBinding{}, nil, err
	}
	inputs := []rilaction.Input{primitives.Input(primitives.InputRuntimeInstanceRef, serviceActionControlKey(service))}
	if card.Profile.ApplicationAction != "" && adoptedApplication(service) {
		inputs = []rilaction.Input{primitives.Input(primitives.InputApplicationRef, jobs.ApplicationContainerIdentity(service)), inputs[0]}
	}
	if card.Profile.ID == "update-service" {
		release := upgradeTargetRelease(h.stackKitRelease())
		if release == "" || release == "latest" {
			return rilaction.TargetBinding{}, nil, fmt.Errorf("the managed update release is unavailable")
		}
		inputs = append(inputs, primitives.Input(primitives.InputTargetReleaseRef, release))
	}
	return rilaction.TargetBinding{
		Scope: rilaction.TargetScopeRuntimeInstance, SiteRef: server.ID, NodeRef: nodeRef,
		RuntimeInstanceRef: server.WorkerID, ExecutionChannelRef: server.WorkerID,
	}, inputs, nil
}

// admitExecutorBoundTarget validates a card's target and inputs against fresh
// inventory. No host-level operation is reachable: a runtime-instance target
// is one service of the stack on this server, addressed through its current
// worker, and an adopted application is named by its exact container; a
// locked service, a locked application group, a locked stack (for an update)
// and an active server maintenance refuse, exactly as on the managed service
// route. A backup run refuses a managed-custody kit, an active maintenance
// and any other running mutation of the stack.
func (h *serviceRuntimeHandlers) admitExecutorBoundTarget(ctx context.Context, card actions.ExecutorBoundTarget) error {
	server, err := h.executorBoundServer(ctx, card)
	if err != nil {
		return err
	}
	if card.Profile.IsHost() {
		return h.admitHostTarget(ctx, card, server)
	}
	target, inputs := card.Template.Target, card.Template.Inputs
	switch card.Profile.TargetScope {
	case rilaction.TargetScopeStack:
		return nil
	case rilaction.TargetScopeModuleInstance:
		if target.SiteRef != server.ID || target.ModuleInstanceRef != primitives.BackupModuleInstanceRef(card.Template.StackID) ||
			primitives.InputValue(inputs, primitives.InputBackupContractRef) != card.Template.StackID {
			return fmt.Errorf("backup contract target differs from this stack on this server")
		}
		// A kit whose backups are in managed custody refuses the backup read
		// and run at dispatch (orchestrator ErrStackKitBackupCustodyManaged).
		// Prepare the exact lifecycle command the dispatcher sends now, so
		// such a card is refused before any Decision, lease or claim is issued.
		if h.actionCards == nil || h.actionCards.Lifecycle == nil {
			return fmt.Errorf("lifecycle authority unavailable")
		}
		operation := jobs.StackKitLifecycleBackupStatus
		if card.Profile.Mutation {
			operation = jobs.StackKitLifecycleBackupRun
		}
		prepared, err := h.actionCards.Lifecycle.PrepareStackKitLifecycleCommand(ctx, jobs.StackKitLifecycleRequest{
			StackID: card.Template.StackID, TenantID: card.TenantID, OwnerID: card.OwnerSubjectID, AgentID: server.WorkerID,
			Operation: operation, OwnerApproved: card.Profile.Mutation,
		})
		if err != nil {
			return fmt.Errorf("the backup %s is not admitted for this stack: %w", card.Profile.ID, err)
		}
		if prepared.AgentID != server.WorkerID {
			return fmt.Errorf("lifecycle authority addresses another agent")
		}
		if !card.Profile.Mutation {
			return nil
		}
		// One stack mutation at a time: a running update or service card of
		// this stack refuses the backup run, as does server maintenance.
		if conflict, err := h.serviceMutationConflict(ctx, card.TenantID, card.Template.StackID, server.ID, "", card.CardID); err != nil || conflict.CardID != "" {
			return refuseMutationConflict(conflict, err)
		}
		return h.refuseExecutorBoundMaintenance(ctx, card.TenantID, server)
	case rilaction.TargetScopeRuntimeInstance:
	default:
		return fmt.Errorf("unsupported target scope")
	}
	if target.SiteRef != server.ID || target.RuntimeInstanceRef != server.WorkerID || target.ExecutionChannelRef != server.WorkerID {
		return fmt.Errorf("runtime target is not this server's current worker")
	}
	nodeRef, err := h.serviceActionNodeRef(ctx, card.TenantID, card.OwnerSubjectID, card.Template.StackID, server.WorkerID)
	if err != nil {
		return fmt.Errorf("runtime target node is unavailable: %w", err)
	}
	if nodeRef != target.NodeRef {
		return fmt.Errorf("runtime target node is not the node the agent owns")
	}
	service, err := h.serviceOnServer(ctx, card.TenantID, card.Template.StackID, server, primitives.InputValue(inputs, primitives.InputRuntimeInstanceRef), card.ManagedRestart)
	if err != nil {
		return err
	}
	// An adopted application is named by its exact container on exactly
	// the power primitives; a managed service never carries one.
	adopted := adoptedApplication(service)
	container := primitives.InputValue(inputs, primitives.InputApplicationRef)
	if adopted != (container != "") || (adopted && (card.Profile.ApplicationAction == "" || container != jobs.ApplicationContainerIdentity(service))) {
		return fmt.Errorf("adopted application identity differs from the card")
	}
	if adopted && card.Profile.ID == adoptedHARestartPrimitiveID {
		controlKey := serviceActionControlKey(service)
		var inc *incidents.Incident
		if h.incidents != nil {
			var incErr error
			inc, incErr = h.lookupServiceAdoptedIncident(ctx, card.TenantID, card.OwnerSubjectID, server.ID, card.CardID, service.ID, controlKey, container)
			if incErr != nil {
				return fmt.Errorf("%w: read adopted incident: %w", actions.ErrAdmissionUnavailable, incErr)
			}
			// 1. Recover pending escalation BEFORE local execution_in_progress
			// so a bound card after a failed functional check never shadows
			// Gateway escalation recovery (503 / 409 retry_interlocked).
			if err := ensurePendingEscalationRecovered(
				ctx, h.incidents, h.adoptedEscalator, h.requireGatewayAdoptedEligibility,
				card.OwnerSubjectID, card.TenantID, inc, controlKey, container, h.now().UTC(),
			); err != nil {
				return err
			}
			// 2. Local K39 readback lock and K37 duplicate card dedup run
			// immediately after pending-escalation recovery and BEFORE generic
			// Gateway eligibility.
			if incidents.RestartObsolete(inc, card.CardID, card.PreparedAt) {
				return fmt.Errorf("%w: the case was resolved before this restart began", actions.ErrCardConflict)
			}
			if inc != nil && inc.Active() {
				checkErr := incidents.CheckInterventionAllowed(inc, card.CardID)
				switch {
				case checkErr == nil, errors.Is(checkErr, incidents.ErrIncidentClosed):
				case errors.Is(checkErr, incidents.ErrReadbackRequired):
					return actions.ErrOutcomeUnresolved
				case errors.Is(checkErr, incidents.ErrActionCardAlreadyBound):
					return actions.ErrExecutionInProgress
				default:
					return fmt.Errorf("%w: %w", actions.ErrExecutionAdmission, checkErr)
				}
			}
		}
		// 3. Enforce generic Gateway K40 restart eligibility.
		target := buildAdoptedEligibilityTarget(server.ID, card.Template, inc)
		if target.ServiceID == "" {
			target.ServiceID = service.ID
		}
		if controlKey != "" {
			target.ServiceControlKey = controlKey
		}
		if target.ContainerID == "" {
			target.ContainerID = container
		}
		if target.IncidentKey == "" {
			if derivedKey := incidents.AdoptedHAIncidentKey(server.ID, service.ID, container); derivedKey != "" {
				target.IncidentKey = derivedKey
				if target.EvidenceSinkRef == "" {
					target.EvidenceSinkRef = adoptedHAEvidenceSinkRef(derivedKey)
				}
			}
		}
		if err := checkAdoptedRestartEligibility(ctx, h.adoptedEligibility, h.requireGatewayAdoptedEligibility, card.OwnerSubjectID, card.TenantID, target); err != nil {
			return err
		}
	}
	if service.MutationLock.Locked() || len(serviceGroupLockSources(*service)) != 0 {
		return fmt.Errorf("service is locked")
	}
	if service.ObservedAt == nil || h.now().UTC().Sub(service.ObservedAt.UTC()) > runtimehealth.FreshHeartbeatWindow {
		return fmt.Errorf("service observation is stale")
	}
	// One service action at a time, across both paths: an unresolved managed
	// job of this service, or another executing restart of this service or
	// update of this stack, refuses.
	if conflictID, err := h.activeServiceActionJob(ctx, card.TenantID, card.Template.StackID, service.ID, ""); err != nil || conflictID != "" {
		return refuseActiveServiceAction(err)
	}
	guardKey := serviceActionControlKey(service)
	if card.Profile.ID == "update-service" {
		guardKey = ""
	}
	if conflict, err := h.serviceMutationConflict(ctx, card.TenantID, card.Template.StackID, server.ID, guardKey, card.CardID); err != nil || conflict.CardID != "" {
		return refuseMutationConflict(conflict, err)
	}
	switch card.Profile.ID {
	case "start-service", "stop-service", "restart-service":
		if !containsString(serviceRuntimeAllowedActions(service.Capabilities, false), card.Profile.ApplicationAction) {
			return fmt.Errorf("service does not allow %s", card.Profile.ApplicationAction)
		}
	case "update-service":
		if controlplane.StackKitsUpdatesOnHold {
			return jobs.ErrStackKitsUpdatesOnHold
		}
		release := upgradeTargetRelease(h.stackKitRelease())
		if release == "latest" || primitives.InputValue(inputs, primitives.InputTargetReleaseRef) != release {
			return fmt.Errorf("update target is not the managed update release")
		}
		rows, listErr := h.store.ListServiceRuntimes(ctx, card.TenantID, card.Template.StackID, "")
		if listErr != nil {
			return listErr
		}
		for i := range rows {
			if rows[i].MutationLock.Locked() {
				return fmt.Errorf("stack contains locked services")
			}
		}
	}
	return h.refuseExecutorBoundMaintenance(ctx, card.TenantID, server)
}

// refuseActiveServiceAction refuses a second action, or reports that the
// lookup for one failed.
func refuseActiveServiceAction(lookup error) error {
	if lookup != nil {
		return fmt.Errorf("%w: read active service actions: %w", actions.ErrAdmissionUnavailable, lookup)
	}
	return fmt.Errorf("a service action is already active")
}

// refuseMutationConflict is refuseActiveServiceAction for a conflicting card.
func refuseMutationConflict(conflict actions.MutationConflict, lookup error) error {
	if lookup == nil && conflict.Unresolved {
		return actions.ErrOutcomeUnresolved
	}
	return refuseActiveServiceAction(lookup)
}

// refuseExecutorBoundMaintenance refuses a mutating card while the server is
// being rebooted or updated.
func (h *serviceRuntimeHandlers) refuseExecutorBoundMaintenance(ctx context.Context, tenantID string, server *controlplane.ServerRuntime) error {
	maintenance, ok := h.servers.(controlplane.ServerMaintenanceStore)
	if !ok {
		return fmt.Errorf("server maintenance state is unavailable")
	}
	if _, err := maintenance.ActiveServerMaintenanceJob(ctx, tenantID, controlplane.ServerMaintenanceScope{ServerID: server.ID, AgentID: server.WorkerID}); !errors.Is(err, controlplane.ErrNotFound) {
		if err != nil {
			return fmt.Errorf("%w: read server maintenance: %w", actions.ErrAdmissionUnavailable, err)
		}
		return fmt.Errorf("server maintenance is active")
	}
	return nil
}

// serviceOnServer is the one projected, server-bound service of the stack on
// this server whose control key is key.
func (h *serviceRuntimeHandlers) serviceOnServer(ctx context.Context, tenantID, stackID string, server *controlplane.ServerRuntime, key string, managedRestart bool) (*controlplane.ServiceRuntime, error) {
	if key == "" {
		return nil, fmt.Errorf("service key missing")
	}
	rows, err := h.store.ListServiceRuntimes(ctx, tenantID, stackID, "")
	if err != nil {
		return nil, fmt.Errorf("%w: read services: %w", actions.ErrAdmissionUnavailable, err)
	}
	servers, err := h.servers.ListServerRuntimesByTenant(ctx, tenantID, stackID)
	if err != nil {
		return nil, fmt.Errorf("%w: read servers: %w", actions.ErrAdmissionUnavailable, err)
	}
	serverMap := map[string]*controlplane.ServerRuntime{}
	for i := range servers {
		serverMap[servers[i].ID] = &servers[i]
		if servers[i].NodeID != "" {
			serverMap[servers[i].NodeID] = &servers[i]
		}
	}
	var found *controlplane.ServiceRuntime
	var componentControlID string
	for _, projected := range projectDeclaredServiceControls(rows, serverMap) {
		placement := serviceregistry.NormalizePlacement(projected.ServerID, projected.Placement)
		if projected.ServerID != server.ID || placement.TargetKind != serviceregistry.TargetKindServer || serviceActionControlKey(&projected) != key {
			continue
		}
		// The projected component inherits its control's capabilities for
		// display. It is never a second command target. A managed restart may
		// resolve only one such pair, never a wider group.
		if controlID := stringFromAnyMap(projected.Metadata, serviceControlID); controlID != "" {
			if componentControlID != "" && (managedRestart || componentControlID != controlID) || projected.ID == controlID || projected.ServiceKey == key {
				return nil, fmt.Errorf("managed service component is ambiguous")
			}
			componentControlID = controlID
			continue
		}
		if found != nil {
			return nil, fmt.Errorf("service key is ambiguous on this server")
		}
		copy := projected
		found = &copy
	}
	if found == nil || (componentControlID != "" && componentControlID != found.ID) {
		return nil, fmt.Errorf("service is not on this server")
	}
	return found, nil
}
