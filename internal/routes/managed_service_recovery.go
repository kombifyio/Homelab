package routes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/signals"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// managedRestartSettleWindow is how long a restarted service may take until Guard
// measures it healthy. A service that still does not run then was not repaired.
const managedRestartSettleWindow = 5 * time.Minute

// ManagedServiceRecovery connects a server-owned failure to the same launcher
// as an explicit restart. No HTTP session or simulated owner approval is used.
type ManagedServiceRecovery struct {
	Store     *controlplane.PostgresStore
	Cards     *ServiceActionCards
	Outbox    *signals.PostgresOutbox
	Authorize func(context.Context, string, string, string) error
}

// Recover runs one attempt. Nil means that nothing is left to repair, and
// signals.ErrRepairSettling that the restart ran and is not measured yet. An
// episode that ends without a repair is signals.ErrRepairRefused or
// signals.ErrRepairIneffective with its cause. Any other error is tried again.
func (r ManagedServiceRecovery) Recover(ctx context.Context, claim signals.Claim) error {
	if r.Store == nil || r.Cards == nil || r.Cards.Authority == nil || r.Cards.Launcher == nil || r.Outbox == nil || r.Authorize == nil || r.Cards.Background == nil {
		return fmt.Errorf("managed recovery unavailable")
	}
	ctx = r.Cards.Background(ctx)
	e := claim.Envelope
	if e.ManagedFailure == nil || !actions.IsManagedRestart(e.ActionCardID) || e.UserID == "" || e.ServiceID == "" ||
		e.ActionCardID != "ril-action-card:"+e.SignalID || e.ConnectorID != "" || e.ConnectorGrantID != "" || len(e.RequiredScopes) != 0 {
		return signals.ErrInvalidSignal
	}
	begin := actions.ManagedRestartExecution(e.TenantID, e.UserID, e.SignalID, time.Now().UTC())
	if err := r.Authorize(ctx, e.TenantID, e.UserID, e.ServerID); err != nil {
		if errors.Is(err, ErrInventoryAccessDenied) {
			return r.refuse(ctx, claim)
		}
		return attemptFailed(claim, "permission", err)
	}
	if e.RepairRefusal != "" {
		// An earlier attempt was refused. The owner is permitted now.
		if err := r.Outbox.RecordRepairRefusal(ctx, claim, ""); err != nil {
			return attemptFailed(claim, "record", err)
		}
		claim.Envelope.RepairRefusal = ""
	}
	if !e.Actionable {
		err := r.bind(ctx, claim)
		if err != nil {
			// Checked first: executor-bound admission wraps the denial.
			if errors.Is(err, ErrInventoryAccessDenied) {
				return r.refuse(ctx, claim)
			}
			// Guard reported again while the repair was decided. The next
			// delivery measures the same episode again.
			if errors.Is(err, actions.ErrMeasurementMoved) {
				return attemptFailed(claim, "prepare", err)
			}
			// A refused target, stopped intent or exhausted budget stays a
			// measurement. Infrastructure failures retain the delivery retry.
			if errors.Is(err, actions.ErrExecutionAdmission) || errors.Is(err, controlplane.ErrNotFound) {
				return notAdmitted(claim, err)
			}
			return attemptFailed(claim, "prepare", err)
		}
	} else if e.RepairAction != "restart-service" {
		return signals.ErrInvalidSignal
	} else if _, err := r.Outbox.RemeasureManagedFailure(ctx, claim); err != nil {
		// The episode of a waiting card ended. Completing the claim retires it.
		if errors.Is(err, actions.ErrExecutionAdmission) && !errors.Is(err, actions.ErrMeasurementMoved) {
			return notAdmitted(claim, err)
		}
		return attemptFailed(claim, "measure", err)
	}
	card, err := r.Cards.Authority.Get(ctx, begin.TenantID, begin.OwnerSubjectID, begin.CardID)
	if err != nil {
		return attemptFailed(claim, "read_card", err)
	}
	if card.Status == "denied" {
		return notAdmitted(claim, errors.New("the restart was denied"))
	}
	if card.ServerID != e.ServerID || card.Template.EvidenceSinkRef != actions.ManagedEvidenceRef(e.SignalID) ||
		card.Template.Primitive.ID != "restart-service" || card.Template.StackID != e.ManagedFailure.StackID ||
		card.Template.ConnectorBinding != nil {
		return actions.ErrExecutionAdmission
	}
	if card.Status == "awaiting_approval" && (!card.OpenDefaultAllowed || card.RequiresHumanApproval || card.Approval != nil) {
		return notAdmitted(claim, actions.ErrApprovalRequired)
	}
	// Only a card from before the installation changed its command channel gets
	// here: bind prepares none. Trying again would not help either.
	if r.Cards.ChannelUnsupported && card.Status == "awaiting_approval" {
		return notAdmitted(claim, actions.ErrCommandChannelUnsupported)
	}
	begin.Now = time.Now().UTC()
	completed, err := r.Cards.Launcher.Execute(ctx, begin)
	// Completing the claim also retires a pending automatic card.
	if errors.Is(err, actions.ErrApprovalRequired) {
		return notAdmitted(claim, err)
	}
	if errors.Is(err, ErrInventoryAccessDenied) {
		return r.refuse(ctx, claim)
	}
	if err != nil {
		return attemptFailed(claim, "execute", err)
	}
	if completed == nil || completed.ID != begin.CardID || completed.ExecutionID != begin.ExecutionID ||
		completed.IdempotencyKey != begin.IdempotencyKey || completed.TraceID != begin.TraceID ||
		(completed.Status != "completed" && completed.Status != "failed") {
		return actions.ErrCardConflict
	}
	if completed.Status == "failed" {
		return fmt.Errorf("%w: the restart ended with %s", signals.ErrRepairRefused, completed.ErrorCode)
	}
	return r.measured(ctx, claim, completed)
}

// measured decides whether a restart that ran repaired the service. The card owns
// the command outcome; only subsequent Guard health ends the incident.
func (r ManagedServiceRecovery) measured(ctx context.Context, claim signals.Claim, card *actions.GovernedCard) error {
	open, err := r.Outbox.ManagedEpisodeOpen(ctx, claim)
	if err != nil {
		return attemptFailed(claim, "measure", err)
	}
	if !open {
		return nil
	}
	if card.CompletedAt != nil && time.Since(*card.CompletedAt) < managedRestartSettleWindow {
		return signals.ErrRepairSettling
	}
	return signals.ErrRepairIneffective
}

// attemptFailed names the step and the cause of an attempt that is tried again.
// The outbox stores and logs one fixed text for every failed delivery.
func attemptFailed(claim signals.Claim, step string, err error) error {
	class, detail := RepairCause(err)
	slog.Warn("managed_restart_attempt_failed", "server_id", claim.Envelope.ServerID, "signal_id", claim.Envelope.SignalID,
		"step", step, "cause_class", class, "error", detail)
	return err
}

// notAdmitted ends an episode whose restart a prerequisite refuses.
func notAdmitted(claim signals.Claim, err error) error {
	_, detail := RepairCause(err)
	slog.Warn("managed_restart_not_admitted", "server_id", claim.Envelope.ServerID, "signal_id", claim.Envelope.SignalID, "error", detail)
	return fmt.Errorf("%w: %w", signals.ErrRepairRefused, err)
}

// RepairCause is the class of the cause and its text for the log. A driver's
// connection error names the login and the host, so only its class is given.
func RepairCause(err error) (class, detail string) {
	if class = httpx.DependencyFailureClass(err); class != "connection" {
		detail = secrets.Redact(err.Error())
	}
	return class, detail
}

// refuse ends an episode the owner has no permission for and says so, in the
// log and on the failing service. A notice that cannot be stored is logged and
// does not change how the episode ends.
func (r ManagedServiceRecovery) refuse(ctx context.Context, claim signals.Claim) error {
	slog.Warn("managed_restart_refused", "reason", signals.RepairRefusedPermission,
		"server_id", claim.Envelope.ServerID, "signal_id", claim.Envelope.SignalID)
	if err := r.Outbox.RecordRepairRefusal(ctx, claim, signals.RepairRefusedPermission); err != nil {
		slog.Warn("managed_restart_refusal_not_recorded", "signal_id", claim.Envelope.SignalID, "error", err)
	}
	return fmt.Errorf("%w: %w", signals.ErrRepairRefused, ErrInventoryAccessDenied)
}

func (r ManagedServiceRecovery) bind(ctx context.Context, claim signals.Claim) error {
	claim, err := r.Outbox.RemeasureManagedFailure(ctx, claim)
	if err != nil {
		return err
	}
	e := claim.Envelope
	f := e.ManagedFailure
	authority, ok := r.Cards.Authority.(*actions.PostgresAuthority)
	if !ok {
		return fmt.Errorf("managed recovery requires transactional authority")
	}
	h := &serviceRuntimeHandlers{store: r.Store, stacks: r.Store, servers: r.Store, jobs: r.Store, actionCards: r.Cards, now: time.Now}
	stack, err := r.Store.GetStack(ctx, e.TenantID, f.StackID)
	if err != nil {
		return err
	}
	if stack.OwnerSubjectID != e.UserID || stack.TenantID != e.TenantID || stack.ID != f.StackID {
		return fmt.Errorf("%w: the homelab belongs to another owner now", actions.ErrExecutionAdmission)
	}
	server, err := r.Store.GetServerRuntime(ctx, e.TenantID, e.ServerID)
	if err != nil {
		return err
	}
	if server.OwnerSubjectID != e.UserID || server.StackID != f.StackID || server.WorkerID != f.WorkerID ||
		server.Generation != f.Generation {
		return fmt.Errorf("%w: the server was replaced or moved since the failure", actions.ErrExecutionAdmission)
	}
	service, err := h.serviceOnServer(ctx, e.TenantID, stack.ID, server, f.ServiceKey, true)
	if err != nil {
		return fmt.Errorf("managed control: %w", actions.RefuseAdmission(err))
	}
	// The control's HTTP endpoint can still answer when its daemon fails.
	// BindManagedRestart rechecks the measured ServiceID and both revisions
	// under lock before it creates the card.
	if service.ID != f.ControlID || service.ServiceKey != f.ServiceKey || service.DesiredState != "running" || adoptedApplication(service) {
		return fmt.Errorf("%w: the service has no control that an automatic restart may use", actions.ErrExecutionAdmission)
	}
	plan, err := r.Cards.Lifecycle.AppliedPlanHash(ctx, stack, server.WorkerID)
	if err != nil {
		return err
	}
	template, err := h.serviceActionCardTemplate(stack, service, serviceActionRestart, "", plan)
	if err != nil {
		return fmt.Errorf("%w: %w", actions.ErrExecutionAdmission, err)
	}
	template.EvidenceSinkRef = actions.ManagedEvidenceRef(e.SignalID)
	prepared, err := authority.PrepareCreate(ctx, actions.CreateGovernedCard{
		ID: e.ActionCardID, TenantID: e.TenantID, OwnerSubjectID: e.UserID, ServerID: e.ServerID,
		Title: "Restart " + service.ServiceKey, Severity: "high", Template: template,
	})
	if err != nil {
		return err
	}
	return r.Outbox.BindManagedRestart(ctx, claim, *prepared)
}
