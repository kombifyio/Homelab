package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/denial"
	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

type GovernedActionWorkflow interface {
	Execute(context.Context, actions.BeginExecution) (*actions.GovernedCard, error)
}

type GovernedOperationWorkflow interface {
	ExecuteOperation(context.Context, actions.BeginExecution, string) (*actions.GovernedCard, error)
}

type RILDecisionAuthority interface {
	RILAuthority(context.Context, string, string, string, string, string, string, string) (guardreach.RILAuthorityResult, error)
}

type GovernedActionRouteConfig struct {
	DecisionAuthority RILDecisionAuthority
	Authority         actions.Authority
	Workflow          GovernedActionWorkflow
	Policy            InventoryPolicy
	// Servers is the owner-scoped server read: the card owner executes on
	// their own server without a per-server grant (authorizeOwnerServerOperate).
	Servers interface {
		GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
	}
	// HomeUpdates tells an update that brings a security fix from every
	// other one; nil knows none.
	HomeUpdates homeUpdatesWithoutPlan
	Now         func() time.Time
	// ChannelUnsupported: see ServiceActionCards.ChannelUnsupported.
	ChannelUnsupported bool
	// Background turns the request's context into Homelab system work, so
	// an executor-bound execution outlives a cancelled request (an update runs
	// up to its rollback budget) instead of recording a false failure while
	// the node completes it.
	Background func(context.Context) context.Context
	// Incidents tracks deduplicated adopted-HA episodes and K39 readback locks.
	Incidents incidents.Store
	// FunctionalChecker runs the bounded read-only adopted HA functional check
	// after Guard readback settles or while an incident awaits verification.
	FunctionalChecker rilactionexecution.FunctionalChecker
	// AdoptedRestartEligibility enforces Gateway K40 retry interlock checks for
	// adopted-application restarts without affecting native StackKits callers.
	AdoptedRestartEligibility AdoptedRestartEligibilityChecker
	// RequireGatewayAdoptedEligibility fails closed when hosted mode requires
	// Gateway K40 eligibility and AdoptedRestartEligibility is unconfigured.
	RequireGatewayAdoptedEligibility bool
	// AdoptedEscalator dispatches idempotent adopted-HA escalations to Gateway
	// K40 POST /v1/internal/ril/escalations. Nil keeps self-hosted mode local.
	AdoptedEscalator AdoptedHAEscalator
	// AdoptedTargetResolver resolves service-key-only restart requests against
	// live inventory before card creation so adopted applications cannot bypass
	// K37/K39/K40 admission by omitting application-ref.
	AdoptedTargetResolver AdoptedTargetResolver
}

type governedActionHandler struct{ config GovernedActionRouteConfig }

func RegisterGovernedActionRoutes(r *httpx.Router, config GovernedActionRouteConfig) {
	if config.Authority == nil || config.Workflow == nil || config.Policy == nil || config.Servers == nil {
		panic("RegisterGovernedActionRoutes: authority, workflow, inventory policy, and server store required")
	}
	if config.Now == nil {
		config.Now = func() time.Time { return time.Now().UTC() }
	}
	h := governedActionHandler{config: config}
	r.POST("/v1/ril/action-cards", h.newCardNeedsChannel(h.create))
	r.GET("/v1/ril/action-cards", h.list)
	r.GET("/v1/ril/action-cards/{cardId}", h.get)
	r.GET("/v1/ril/action-cards/{cardId}/receipt", h.receipt)
	r.POST("/v1/ril/action-cards/{cardId}/decision", h.cardNeedsChannel(h.requestDecision))
	r.POST("/v1/ril/action-cards/{cardId}/approve", h.cardNeedsChannel(h.approve))
	r.POST("/v1/ril/action-cards/{cardId}/deny", h.deny)
	r.POST("/v1/ril/action-cards/{cardId}/execute", h.cardNeedsChannel(h.execute))
}

type createGovernedActionRequest struct {
	ID       string                 `json:"id,omitempty"`
	ServerID string                 `json:"server_id"`
	Title    string                 `json:"title"`
	Severity string                 `json:"severity,omitempty"`
	Action   actions.ActionTemplate `json:"action"`
}

func (h governedActionHandler) create(e *httpx.Event) error {
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	var body createGovernedActionRequest
	if decodeErr := decodeGovernedActionJSON(e, &body); decodeErr != nil {
		return writeGovernedActionError(e, decodeErr)
	}
	if body.Action.UndoOf != "" || body.Action.ConsentDigest != "" {
		// Only the undo route records what a card undoes, and only Homelab
		// which approval a card was prepared under.
		return writeGovernedActionError(e, errGovernedActionRequest)
	}
	// An agent creates an executor-bound card through its exact connector
	// binding for this card (execute requires that binding to carry the
	// primitive's grant scope); the managed service route creates its cards
	// without one. Either way the caller names only the target scope and the
	// input that selects the target: Create derives every target ref and the
	// derived inputs from fresh inventory and refuses a supplied one that
	// differs.
	if primitives.IsExecutorBound(body.Action.Primitive.ID) && body.Action.ConnectorBinding == nil {
		return writeGovernedActionError(e, actions.ErrExecutionAdmission)
	}
	if admitErr := h.enforceAdoptedIncidentAdmission(e.Request.Context(), scope.tenantID, scope.ownerID, body.ServerID, body.ID, time.Time{}, body.Action); admitErr != nil {
		return writeGovernedActionError(e, admitErr)
	}
	card, err := h.config.Authority.Create(e.Request.Context(), actions.CreateGovernedCard{ID: body.ID, TenantID: scope.tenantID, OwnerSubjectID: scope.ownerID, ServerID: body.ServerID, Title: body.Title, Severity: body.Severity, Template: body.Action})
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	h.bindAdoptedIncidentAfterCreate(e.Request.Context(), card)
	return httpx.Success(e, http.StatusCreated, card)
}

func (h governedActionHandler) list(e *httpx.Event) error {
	if len(e.Request.URL.Query()) != 0 {
		return writeGovernedActionError(e, errGovernedActionRequest)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	cards, err := h.config.Authority.List(e.Request.Context(), scope.tenantID, scope.ownerID)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	return httpx.Success(e, http.StatusOK, cards)
}

func (h governedActionHandler) get(e *httpx.Event) error {
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	card, err := h.config.Authority.Get(e.Request.Context(), scope.tenantID, scope.ownerID, e.Request.PathValue("cardId"))
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	card.StampCardProjections()
	view := governedCardView{
		GovernedCard: card, UserGuidance: actions.GuidanceForCard(card),
	}
	applied := card.Status == string(actions.StatusCompleted)
	if reader, ok := h.config.Authority.(actions.GuardOutcomeReader); ok {
		outcome, outcomeErr := reader.GuardOutcome(e.Request.Context(), card)
		if outcomeErr != nil {
			return writeGovernedActionError(e, fmt.Errorf("%w: %w", actions.ErrAdmissionUnavailable, outcomeErr))
		}
		view.GuardOutcome = outcome
		applied = applied || (outcome != nil && outcome.State == actions.GuardOutcomeApplied)
		if guidance := view.GuardOutcome.Guidance(card); guidance != nil {
			view.UserGuidance = guidance
		}
	}
	h.reconcileAdoptedIncidentOnRead(e.Request.Context(), card, &view)
	view.ServerReported = applied && h.serverReported(e.Request.Context(), card)
	return httpx.Success(e, http.StatusOK, view)
}

// measuredAfterCommandsKey is the server metadata that names the changing
// commands the server had finished before it began its latest measurement.
const measuredAfterCommandsKey = "measured_after_commands"

// serverReported says whether the stored state of the card's server was
// measured after the server had finished the card's command. The Guard that
// ran the command says so itself, so no clock and no other server decides it.
func (h governedActionHandler) serverReported(ctx context.Context, card *actions.GovernedCard) bool {
	if card.ExecutionID == "" {
		return false
	}
	server, err := h.config.Servers.GetServerRuntime(ctx, card.TenantID, card.ServerID)
	if err != nil || server == nil {
		return false
	}
	var finished []string
	return roundTrip(server.Metadata[measuredAfterCommandsKey], &finished) && slices.Contains(finished, card.ExecutionID)
}

// receipt returns the typed step receipt of a terminal card: exactly one
// execution and its verification readback, cross-linked to the AI Platform
// approval receipt and Decision id. The Journey D evidence task reads it.
func (h governedActionHandler) receipt(e *httpx.Event) error {
	if len(e.Request.URL.Query()) != 0 {
		return writeGovernedActionError(e, errGovernedActionRequest)
	}
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	reader, ok := h.config.Authority.(actions.StepReceiptReader)
	if !ok {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Action receipt unavailable", nil)
	}
	receipt, err := reader.StepReceipt(e.Request.Context(), scope.tenantID, scope.ownerID, e.Request.PathValue("cardId"))
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, receipt)
}

// requestDecision files the card's one Gateway Decision ahead of execution;
// the Gateway answers it at once by the acting agent's equipment. Execute
// files the same Decision itself, so this call is never required. It never
// interprets request-body approval or identity as authority.
func (h governedActionHandler) requestDecision(e *httpx.Event) error {
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	if h.config.DecisionAuthority == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Decision authority unavailable", nil)
	}
	cardID := strings.TrimSpace(e.Request.PathValue("cardId"))
	card, err := h.config.Authority.Get(e.Request.Context(), scope.tenantID, scope.ownerID, cardID)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	if err = h.authorizeCard(e.Request.Context(), scope, card); err != nil {
		return writeGovernedActionError(e, err)
	}
	if err = h.refuseObsoleteRestart(e.Request.Context(), card); err != nil {
		return writeGovernedActionError(e, err)
	}
	result, err := h.config.DecisionAuthority.RILAuthority(e.Request.Context(), scope.ownerID, scope.tenantID, "prepare", cardID, "", "", "")
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Decision authority unavailable", nil)
	}
	return httpx.Success(e, http.StatusAccepted, result)
}

// authorizeCard is the owner gate of one card. A backup of the server
// (workspace D-2026-12-21-17) and an update of the home that brings a security
// fix for this server are part of no plan.
func (h governedActionHandler) authorizeCard(ctx context.Context, scope inventoryScope, card *actions.GovernedCard) error {
	switch card.Template.Primitive.ID {
	case serviceActionPrimitives[serviceActionBackup], "check-backup":
		return authorizeOwnerServerWithoutPlan(ctx, h.config.Policy, h.config.Servers, scope, card.ServerID)
	case serviceActionPrimitives[serviceActionUpdate]:
		if homeUpdateWithoutPlan(ctx, h.config.HomeUpdates, h.config.Servers, scope.tenantID, scope.ownerID, card.ServerID) {
			return authorizeOwnerServerWithoutPlan(ctx, h.config.Policy, h.config.Servers, scope, card.ServerID)
		}
	}
	return authorizeOwnerServerOperate(ctx, h.config.Policy, h.config.Servers, scope, card.ServerID)
}

type actionDecisionRequest struct {
	AuditCorrelationID string `json:"audit_correlation_id"`
	// ExpectedCardRevision, when supplied, binds the approval to the card
	// revision the caller read: a card whose governed template changed since
	// then is refused with 409 instead of approving an effect the caller never
	// saw. An absent value keeps the previous behaviour exactly.
	ExpectedCardRevision *int64 `json:"expected_card_revision,omitempty"`
}

func (h governedActionHandler) approve(e *httpx.Event) error { return h.decision(e, true) }
func (h governedActionHandler) deny(e *httpx.Event) error    { return h.decision(e, false) }

func (h governedActionHandler) decision(e *httpx.Event, approve bool) error {
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	var body actionDecisionRequest
	if decodeErr := decodeGovernedActionJSON(e, &body); decodeErr != nil {
		return writeGovernedActionError(e, decodeErr)
	}
	// A revision precondition is a fact about an approval of the card's
	// current effect; a deny is never bound to one and never ignores a stated
	// one.
	if !approve && body.ExpectedCardRevision != nil {
		return writeGovernedActionError(e, errGovernedActionRequest)
	}
	cardID := e.Request.PathValue("cardId")
	var card *actions.GovernedCard
	if approve && h.config.Incidents != nil {
		if card, err = h.config.Authority.Get(e.Request.Context(), scope.tenantID, scope.ownerID, cardID); err != nil {
			return writeGovernedActionError(e, err)
		}
		if err = h.refuseObsoleteRestart(e.Request.Context(), card); err != nil {
			return writeGovernedActionError(e, err)
		}
	}
	switch {
	case approve && body.ExpectedCardRevision != nil:
		guarded, ok := h.config.Authority.(actions.RevisionGuardedApprover)
		if !ok {
			return writeGovernedActionError(e, actions.ErrCardConflict)
		}
		card, err = guarded.ApproveAtRevision(e.Request.Context(), scope.tenantID, scope.ownerID, cardID, body.AuditCorrelationID, *body.ExpectedCardRevision, h.config.Now())
	case approve:
		card, err = h.config.Authority.Approve(e.Request.Context(), scope.tenantID, scope.ownerID, cardID, body.AuditCorrelationID, h.config.Now())
	default:
		card, err = h.config.Authority.Deny(e.Request.Context(), scope.tenantID, scope.ownerID, cardID, body.AuditCorrelationID, h.config.Now())
	}
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	return httpx.Success(e, http.StatusOK, card)
}

type executeGovernedActionRequest struct {
	CompensationCardID string `json:"compensation_card_id,omitempty"`
	ExecutionID        string `json:"execution_id"`
	TraceID            string `json:"trace_id"`
	IdempotencyKey     string `json:"idempotency_key"`
}

func (h governedActionHandler) execute(e *httpx.Event) error {
	scope, err := inventoryScopeFromEvent(e)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	cardID := strings.TrimSpace(e.Request.PathValue("cardId"))
	card, err := h.config.Authority.Get(e.Request.Context(), scope.tenantID, scope.ownerID, cardID)
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	if err = h.authorizeCard(e.Request.Context(), scope, card); err != nil {
		return writeGovernedActionError(e, err)
	}
	if admitErr := h.enforceAdoptedIncidentAdmission(e.Request.Context(), scope.tenantID, scope.ownerID, card.ServerID, cardID, unstartedSince(card), card.Template); admitErr != nil {
		return writeGovernedActionError(e, admitErr)
	}
	var body executeGovernedActionRequest
	if decodeErr := decodeGovernedActionJSON(e, &body); decodeErr != nil {
		return writeGovernedActionError(e, decodeErr)
	}
	// A restart waits for its turn and then for the restarted app to be healthy
	// again, longer than the server-wide limit for an answer.
	_ = httpx.ExtendWriteDeadline(e.Response, serviceActionCardRunBudget+30*time.Second)
	input := actions.BeginExecution{TenantID: scope.tenantID, OwnerSubjectID: scope.ownerID, CardID: cardID, ExecutionID: body.ExecutionID, TraceID: body.TraceID, IdempotencyKey: body.IdempotencyKey, Now: h.config.Now(), ConnectorProjection: connectorProjectionFromEvent(e)}
	if card.Template.Primitive.OperationClass == "drift-correction" {
		operational, ok := h.config.Workflow.(GovernedOperationWorkflow)
		if !ok || strings.TrimSpace(body.CompensationCardID) == "" {
			return writeGovernedActionError(e, actions.ErrApprovalRequired)
		}
		card, err = operational.ExecuteOperation(e.Request.Context(), input, body.CompensationCardID)
	} else {
		if body.CompensationCardID != "" {
			return writeGovernedActionError(e, errGovernedActionRequest)
		}
		card, err = h.executeDetached(e.Request.Context(), card, input)
	}
	if err != nil {
		return writeGovernedActionError(e, err)
	}
	return httpx.Success(e, http.StatusOK, cardView(card))
}

// executeDetached runs an executor-bound card as system work bounded by the
// card run budget: the request waits for the result, but its cancellation
// never cancels the admitted execution, whose durable result stays on the card.
func (h governedActionHandler) executeDetached(ctx context.Context, card *actions.GovernedCard, input actions.BeginExecution) (*actions.GovernedCard, error) {
	if _, executorBound := primitives.For(card.Template.Primitive); !executorBound || h.config.Background == nil {
		return h.config.Workflow.Execute(ctx, input)
	}
	type result struct {
		card *actions.GovernedCard
		err  error
	}
	done := make(chan result, 1)
	run := h.config.Background(context.WithoutCancel(ctx))
	go func() {
		runCtx, cancel := context.WithTimeout(run, serviceActionCardRunBudget)
		defer cancel()
		executed, err := h.config.Workflow.Execute(runCtx, input)
		done <- result{card: executed, err: err}
	}()
	select {
	case out := <-done:
		return out.card, out.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var errGovernedActionRequest = errors.New("invalid governed action request")

func decodeGovernedActionJSON(e *httpx.Event, destination any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, rilaction.MaxRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return errGovernedActionRequest
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errGovernedActionRequest
	}
	return nil
}

func writeGovernedActionError(e *httpx.Event, err error) error {
	if errors.Is(err, actions.ErrCommandChannelUnsupported) {
		return refuseCommandChannel(e)
	}
	var notReadable *jobs.BackupNotReadableError
	switch {
	case errors.Is(err, actions.ErrCardNotFound):
		return httpx.NotFound(e, "Action card not found")
	case errors.Is(err, actions.ErrGrantRequired), errors.Is(err, actions.ErrConnectorBindingRequired), errors.Is(err, actions.ErrConnectorGrantInsufficient):
		return writeGovernedActionEntitlementDenial(e, err)
	case errors.As(err, &notReadable):
		return backupNotReadableError(e, notReadable)
	case errors.Is(err, actions.ErrInventoryRevisionStale):
		details := map[string]any{inventoryReasonCodeField: serviceActionReasonChanged}
		var stale *actions.InventoryRevisionStaleError
		if errors.As(err, &stale) && stale.Current > 0 {
			details["current_inventory_revision"] = stale.Current
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Inventory revision is stale", details)
	case errors.Is(err, actions.ErrReservationConflict):
		return idempotencyKeyReused(e)
	case errors.Is(err, actions.ErrApprovalRequired), errors.Is(err, actions.ErrExecutionAdmission), errors.Is(err, actions.ErrCardConflict), errors.Is(err, actions.ErrExecutionInProgress), errors.Is(err, actions.ErrOutcomeUnresolved):
		if errors.Is(err, actions.ErrExecutionAdmission) && adoptionConsentReason(err) == "" && !errors.Is(err, actions.ErrRetryInterlocked) && !errors.Is(err, actions.ErrRestartNotEligible) {
			// The person reads a plain sentence; the log keeps which
			// prerequisite of the action is missing.
			httpx.RecordDependencyFailure(e, "ril.governed_action", err)
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Action cannot transition", map[string]any{inventoryReasonCodeField: governedActionReason(err)})
	case errors.Is(err, actions.ErrAdmissionUnavailable):
		httpx.RecordDependencyFailure(e, "ril.governed_action", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Governed action unavailable", map[string]any{inventoryReasonCodeField: "governed_action_unavailable"})
	case errors.Is(err, errGovernedActionRequest):
		return httpx.BadRequest(e, "Invalid governed action request", map[string]any{inventoryReasonCodeField: "invalid_request"})
	default:
		if _, ok := err.(*inventoryError); ok {
			return writeInventoryHTTPError(e, err)
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return refusal
		}
		// The answer stays generic; the log names what actually failed.
		httpx.RecordDependencyFailure(e, "ril.governed_action", err)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Governed action unavailable", map[string]any{inventoryReasonCodeField: "governed_action_unavailable"})
	}
}

// governedCardView is a card read with the person-facing guidance of a failed
// backup check (what is missing and how to set it up). The guidance is derived
// from the closed codes of the card's public evidence on every read; it is not
// stored and takes no part in any decision.
type governedCardView struct {
	*actions.GovernedCard
	UserGuidance *actions.UserGuidance `json:"user_guidance,omitempty"`
	// ServerReported: the server has measured its services after it had finished
	// this action, and that state is what a read now returns.
	ServerReported bool `json:"server_reported,omitempty"`
	// GuardOutcome is what the server found out about this action after the card
	// had ended without knowing whether it took effect.
	GuardOutcome *actions.GuardOutcome `json:"guard_outcome,omitempty"`
}

func cardView(card *actions.GovernedCard) any {
	if card != nil {
		card.StampCardProjections()
	}
	if guidance := actions.GuidanceForCard(card); guidance != nil {
		return governedCardView{GovernedCard: card, UserGuidance: guidance}
	}
	return card
}

// backupNotReadableError refuses a backup check addressed to a server that
// makes no backup of its own, before any Decision, lease or claim exists. It
// names the server that does.
func backupNotReadableError(e *httpx.Event, refusal *jobs.BackupNotReadableError) error {
	title, body, nextSteps := refusal.Guidance()
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server keeps no backup to check",
		map[string]any{
			inventoryReasonCodeField: refusal.ReasonCode(),
			"retryable":              false,
			"user_guidance":          map[string]any{"title": title, "body": body, "next_steps": nextSteps},
		})
}

func writeGovernedActionEntitlementDenial(e *httpx.Event, err error) error {
	reason := governedActionReason(err)
	env := denial.Envelope{
		ErrorCode:        reason,
		ReasonCode:       reason,
		Capability:       "homelab.ril.execute",
		RequiredFeatures: []string{"homelab.ril.execute"},
		MissingFeatures:  []string{"homelab.ril.grant"},
		Retryable:        false,
		UserGuidance: denial.UserGuidance{
			Title: "This RIL action cannot run yet",
			Body:  "Homelab Runtime stopped before starting the durable workflow because the required execution grant is missing, expired, or insufficient.",
			NextSteps: []string{
				"Approve the action card with a live delegated grant.",
				"Retry only after the grant and connector binding are present.",
			},
		},
	}
	if errors.Is(err, actions.ErrConnectorBindingRequired) || errors.Is(err, actions.ErrConnectorGrantInsufficient) {
		env.MissingFeatures = []string{"homelab.ril.connector_binding"}
		env.UserGuidance.Title = "This RIL action needs a connector binding"
		env.UserGuidance.Body = "Homelab Runtime stopped before starting the durable workflow because the exact connector binding is missing or cannot mutate."
		env.UserGuidance.NextSteps = []string{
			"Bind the action card to an active connector grant.",
			"Retry the execute request through Gateway so the signed connector projection is present.",
		}
	}
	if validateErr := env.Validate(); validateErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Governed action unavailable", map[string]any{inventoryReasonCodeField: "governed_action_unavailable"})
	}
	raw, marshalErr := json.Marshal(env)
	if marshalErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Governed action unavailable", map[string]any{inventoryReasonCodeField: "governed_action_unavailable"})
	}
	var payload map[string]any
	if unmarshalErr := json.Unmarshal(raw, &payload); unmarshalErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Governed action unavailable", map[string]any{inventoryReasonCodeField: "governed_action_unavailable"})
	}
	payload["error"] = map[string]any{"code": env.ErrorCode, "message": env.UserGuidance.Body}
	return e.JSON(http.StatusForbidden, payload)
}

func governedActionReason(err error) string {
	if reason := adoptionConsentReason(err); reason != "" {
		return reason
	}
	switch {
	case errors.Is(err, actions.ErrOutcomeUnresolved):
		return serviceActionReasonUnresolved
	case errors.Is(err, actions.ErrCardRevisionMismatch):
		return "card_revision_mismatch"
	case errors.Is(err, actions.ErrApprovalRequired):
		return "approval_required"
	case errors.Is(err, actions.ErrGrantRequired):
		return "grant_required"
	case errors.Is(err, actions.ErrConnectorBindingRequired):
		return "connector_binding_required"
	case errors.Is(err, actions.ErrConnectorGrantInsufficient):
		return "connector_grant_insufficient"
	case errors.Is(err, actions.ErrRetryInterlocked):
		return "retry_interlocked"
	case errors.Is(err, actions.ErrRestartNotEligible):
		return "restart_not_eligible"
	case errors.Is(err, actions.ErrExecutionInProgress):
		return "execution_in_progress"
	case errors.Is(err, actions.ErrInventoryRevisionStale):
		return serviceActionReasonChanged
	case errors.Is(err, actions.ErrExecutionAdmission):
		return "execution_admission_rejected"
	default:
		return "state_conflict"
	}
}

func connectorProjectionFromEvent(e *httpx.Event) *actions.ConnectorBindingProjection {
	if e == nil || e.Request == nil || !middleware.IsEdgeAuthenticated(e.Request.Context()) {
		return nil
	}
	header := e.Request.Header.Get
	grantID := header("X-Kombify-Connector-Grant-ID")
	bindingID := header("X-Kombify-Connector-Binding-ID")
	if grantID == "" && bindingID == "" {
		return nil
	}
	projection := &actions.ConnectorBindingProjection{
		GrantID:      grantID,
		BindingID:    bindingID,
		BindingHash:  header("X-Kombify-Connector-Binding-Hash"),
		ConnectorID:  header("X-Kombify-Connector-ID"),
		BindingScope: header("X-Kombify-Connector-Binding-Scope"),
		ResourceID:   header("X-Kombify-Connector-Resource-ID"),
		ServerID:     header("X-Kombify-Connector-Server-ID"),
		Status:       header("X-Kombify-Connector-Binding-Status"),
	}
	if rawScopes := strings.TrimSpace(header("X-Kombify-Connector-Scopes")); rawScopes != "" {
		projection.Scopes = strings.Split(rawScopes, ",")
	}
	return projection
}
