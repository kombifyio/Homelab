package routes

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/signals"
)

// ManagedServiceRecovery connects a server-owned failure to the same launcher
// as an explicit restart. No HTTP session or simulated owner approval is used.
type ManagedServiceRecovery struct {
	Store     *controlplane.PostgresStore
	Cards     *ServiceActionCards
	Outbox    *signals.PostgresOutbox
	Authorize func(context.Context, string, string, string) error
}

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
			return nil
		}
		return err
	}
	if !e.Actionable {
		if err := r.bind(ctx, claim); err != nil {
			// A refused target, stopped intent or exhausted budget stays a
			// measurement. Infrastructure failures retain the delivery retry.
			if errors.Is(err, actions.ErrExecutionAdmission) || errors.Is(err, controlplane.ErrNotFound) {
				return nil
			}
			return err
		}
	} else if e.RepairAction != "restart-service" {
		return signals.ErrInvalidSignal
	}
	card, err := r.Cards.Authority.Get(ctx, begin.TenantID, begin.OwnerSubjectID, begin.CardID)
	if err != nil {
		return err
	}
	if card.Status == "denied" {
		return nil
	}
	if card.ServerID != e.ServerID || card.Template.EvidenceSinkRef != actions.ManagedEvidenceRef(e.SignalID) ||
		card.Template.Primitive.ID != "restart-service" || card.Template.StackID != e.ManagedFailure.StackID ||
		card.Template.ConnectorBinding != nil {
		return actions.ErrExecutionAdmission
	}
	if card.Status == "awaiting_approval" && (!card.OpenDefaultAllowed || card.RequiresHumanApproval || card.Approval != nil) {
		return nil
	}
	begin.Now = time.Now().UTC()
	completed, err := r.Cards.Launcher.Execute(ctx, begin)
	if errors.Is(err, actions.ErrApprovalRequired) || errors.Is(err, ErrInventoryAccessDenied) {
		// Completing the claim also retires a pending automatic card.
		return nil
	}
	if err != nil {
		return err
	}
	if completed == nil || completed.ID != begin.CardID || completed.ExecutionID != begin.ExecutionID ||
		completed.IdempotencyKey != begin.IdempotencyKey || completed.TraceID != begin.TraceID ||
		(completed.Status != "completed" && completed.Status != "failed") {
		return actions.ErrCardConflict
	}
	// The card owns the command outcome. Only subsequent Guard health can
	// resolve the incident in the Companion feed.
	return nil
}

func (r ManagedServiceRecovery) bind(ctx context.Context, claim signals.Claim) error {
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
		return actions.ErrExecutionAdmission
	}
	server, err := r.Store.GetServerRuntime(ctx, e.TenantID, e.ServerID)
	if err != nil {
		return err
	}
	if server.OwnerSubjectID != e.UserID || server.StackID != f.StackID || server.WorkerID != f.WorkerID ||
		server.Generation != f.Generation || server.InventoryRevision != f.InventoryRevision {
		return actions.ErrExecutionAdmission
	}
	service, err := h.serviceOnServer(ctx, e.TenantID, stack.ID, server, f.ServiceKey)
	if err != nil {
		return fmt.Errorf("%w: managed control is unavailable or ambiguous", actions.ErrExecutionAdmission)
	}
	if service.ID != e.ServiceID || service.ServiceKey != f.ServiceKey || service.DesiredState != "running" ||
		service.HealthState != "unhealthy" || adoptedApplication(service) {
		return actions.ErrExecutionAdmission
	}
	template, err := h.serviceActionCardTemplate(stack, service, serviceActionRestart, "")
	if err != nil {
		return actions.ErrExecutionAdmission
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
