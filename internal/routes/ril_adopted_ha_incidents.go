package routes

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/jobs"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/ril/signals"
)

const (
	adoptedHARestartPrimitiveID = "restart-service"

	adoptedHAGatewayTimeout    = 3 * time.Second
	adoptedHAEscalationTimeout = 5 * time.Second

	adoptedHAEscalationReasonFunctionalCheckFailed = "functional_check_failed"
	adoptedHAEscalationReasonRestartFailed         = "restart_failed"
	adoptedHAEscalationReasonIncidentRecurrence    = "incident_recurrence"
)

// AdoptedTargetResolver resolves whether a service-key-only restart request
// targets an adopted application in live inventory before card creation so
// K37/K39/K40 admission runs even when the caller omits application-ref.
type AdoptedTargetResolver interface {
	ResolveAdoptedApplicationTarget(ctx context.Context, tenantID, stackID, serverID, serviceKey string) (serviceID, serviceControlKey, containerID string, adopted bool, err error)
}

type storeAdoptedTargetResolver struct {
	store controlplane.ServiceRuntimeStore
}

// NewAdoptedTargetResolver builds an AdoptedTargetResolver backed by the
// canonical service runtime store.
func NewAdoptedTargetResolver(store controlplane.ServiceRuntimeStore) AdoptedTargetResolver {
	if store == nil {
		return nil
	}
	return storeAdoptedTargetResolver{store: store}
}

func (r storeAdoptedTargetResolver) ResolveAdoptedApplicationTarget(
	ctx context.Context,
	tenantID, stackID, serverID, serviceKey string,
) (serviceID, serviceControlKey, containerID string, adopted bool, err error) {
	serviceKey = strings.TrimSpace(serviceKey)
	if r.store == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(serverID) == "" || serviceKey == "" {
		return "", "", "", false, nil
	}
	rows, err := r.store.ListServiceRuntimes(ctx, strings.TrimSpace(tenantID), strings.TrimSpace(stackID), strings.TrimSpace(serverID))
	if err != nil {
		return "", "", "", false, err
	}
	for i := range rows {
		svc := &rows[i]
		if svc.ServerID != serverID {
			continue
		}
		controlKey := serviceActionControlKey(svc)
		cid := strings.TrimSpace(jobs.ApplicationContainerIdentity(svc))
		if svc.ServiceKey != serviceKey && controlKey != serviceKey && svc.ID != serviceKey && (cid == "" || cid != serviceKey) {
			continue
		}
		if !adoptedApplication(svc) {
			return svc.ID, controlKey, "", false, nil
		}
		return svc.ID, controlKey, cid, true, nil
	}
	return "", "", "", false, nil
}

// AdoptedRestartEligibilityChecker queries Gateway K40 managed-restart-eligibility
// with canonical adopted-application target identity.
type AdoptedRestartEligibilityChecker interface {
	AdoptedRestartEligible(ctx context.Context, owner, tenant string, target guardreach.AdoptedRestartEligibilityTarget) (bool, error)
}

// AdoptedHAEscalator dispatches idempotent adopted-HA incident escalations to
// Gateway K40 POST /v1/internal/ril/escalations.
type AdoptedHAEscalator interface {
	OpenRILIncidentEscalation(ctx context.Context, owner, tenant string, req guardreach.RILIncidentEscalationOpenRequest) (guardreach.RILIncidentEscalationOpenResult, error)
}

func safeAdoptedHAEscalationSummary(reason string) string {
	switch reason {
	case adoptedHAEscalationReasonFunctionalCheckFailed:
		return "Adopted Home Assistant post-restart functional check failed; human intervention required."
	case adoptedHAEscalationReasonRestartFailed:
		return "Adopted Home Assistant restart failed; human intervention required."
	case adoptedHAEscalationReasonIncidentRecurrence:
		return "Adopted Home Assistant incident recurred after prior recovery; human intervention required."
	default:
		return "Adopted Home Assistant incident requires human intervention."
	}
}

func boundedGatewayContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= adoptedHAGatewayTimeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, adoptedHAGatewayTimeout)
}

func buildAdoptedEligibilityTarget(
	serverID string,
	template actions.ActionTemplate,
	inc *incidents.Incident,
) guardreach.AdoptedRestartEligibilityTarget {
	target := guardreach.AdoptedRestartEligibilityTarget{
		ServerID:          strings.TrimSpace(serverID),
		ServiceControlKey: strings.TrimSpace(primitives.InputValue(template.Inputs, primitives.InputRuntimeInstanceRef)),
		ContainerID:       strings.TrimSpace(primitives.InputValue(template.Inputs, primitives.InputApplicationRef)),
	}
	if sink := strings.TrimSpace(template.EvidenceSinkRef); strings.HasPrefix(sink, "evidence:service-action/adopted-ha-") {
		target.EvidenceSinkRef = sink
	}
	if inc != nil {
		if sid := strings.TrimSpace(inc.ServiceID); sid != "" {
			target.ServiceID = sid
		}
		if key := strings.TrimSpace(inc.IncidentKey); key != "" {
			target.IncidentKey = key
			if target.EvidenceSinkRef == "" {
				target.EvidenceSinkRef = adoptedHAEvidenceSinkRef(key)
			}
		}
		if target.ContainerID == "" {
			target.ContainerID = strings.TrimSpace(inc.ContainerID)
		}
	}
	return target
}

func checkAdoptedRestartEligibility(
	ctx context.Context,
	checker AdoptedRestartEligibilityChecker,
	requireGateway bool,
	ownerID, tenantID string,
	target guardreach.AdoptedRestartEligibilityTarget,
) error {
	if !requireGateway && checker == nil {
		return nil
	}
	if checker == nil {
		return fmt.Errorf("%w: gateway adopted-HA eligibility authority unavailable", actions.ErrAdmissionUnavailable)
	}
	callCtx, cancel := boundedGatewayContext(ctx)
	defer cancel()
	eligible, err := checker.AdoptedRestartEligible(callCtx, ownerID, tenantID, target)
	if err != nil {
		var denial *guardreach.GatewayError
		if errors.As(err, &denial) {
			if denial.Status == http.StatusConflict {
				if denial.ReasonCode == "ril_escalation_ack_required" {
					return actions.ErrRetryInterlocked
				}
				return actions.ErrCardConflict
			}
			if denial.Status == http.StatusForbidden && denial.ReasonCode == "ril_recovery_owner_denied" {
				return ErrInventoryAccessDenied
			}
		}
		return fmt.Errorf("%w: gateway adopted-HA eligibility check failed: %w", actions.ErrAdmissionUnavailable, err)
	}
	if !eligible {
		// Gateway managed-restart-eligibility returns eligible=false for either
		// disabled self-healing policy OR an active escalation retry interlock.
		// Never mislabel a general eligibility refusal as retry_interlocked.
		return actions.ErrRestartNotEligible
	}
	return nil
}

func buildEscalationOpenRequest(
	inc *incidents.Incident,
	cardID, serviceControlKey, containerID, reason string,
) guardreach.RILIncidentEscalationOpenRequest {
	canonicalCardID := incidents.CanonicalEscalationActionCardID(inc, cardID)
	canonicalControlKey := incidents.CanonicalEscalationServiceControlKey(inc, serviceControlKey)
	return guardreach.RILIncidentEscalationOpenRequest{
		IncidentKey:       strings.TrimSpace(inc.IncidentKey),
		EpisodeID:         strings.TrimSpace(inc.EpisodeID),
		ServerID:          strings.TrimSpace(inc.ServerID),
		ServiceID:         strings.TrimSpace(inc.ServiceID),
		ServiceControlKey: canonicalControlKey,
		ContainerID:       firstNonEmptyString(strings.TrimSpace(inc.ContainerID), strings.TrimSpace(containerID)),
		ActionCardID:      canonicalCardID,
		Summary:           safeAdoptedHAEscalationSummary(reason),
	}
}

// dispatchAdoptedHAEscalation marks escalation pending durably (when incStore is
// configured) and dispatches the idempotent Gateway K40 escalation over a
// bounded detached context so caller cancellation never aborts escalation.
// Returns (dispatched, pendingPersisted).
func dispatchAdoptedHAEscalation(
	ctx context.Context,
	incStore incidents.Store,
	escalator AdoptedHAEscalator,
	requireGateway bool,
	ownerID, tenantID string,
	inc *incidents.Incident,
	cardID, serviceControlKey, containerID, reason string,
	now time.Time,
) (dispatched bool, pendingPersisted bool) {
	if (!requireGateway && escalator == nil) || inc == nil {
		return false, false
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoptedHAEscalationTimeout)
	defer cancel()

	owner := firstNonEmptyString(strings.TrimSpace(inc.OwnerSubjectID), strings.TrimSpace(ownerID))
	tenant := firstNonEmptyString(strings.TrimSpace(inc.TenantID), strings.TrimSpace(tenantID))
	req := buildEscalationOpenRequest(inc, cardID, serviceControlKey, containerID, reason)

	if incStore != nil && inc.Active() {
		if updated, markErr := incStore.MarkEscalationPending(callCtx, tenant, req.IncidentKey, incidents.EscalationPendingUpdate{
			EpisodeID:         req.EpisodeID,
			Reason:            reason,
			ActionCardID:      req.ActionCardID,
			ServiceControlKey: req.ServiceControlKey,
			ObservedAt:        now.UTC(),
		}); markErr == nil && updated != nil {
			pendingPersisted = true
			inc = updated
			req = buildEscalationOpenRequest(inc, cardID, serviceControlKey, containerID, reason)
		} else if markErr != nil {
			class, _ := RepairCause(markErr)
			slog.Warn("adopted_ha_escalation_pending_persist_failed",
				"incident_key", req.IncidentKey,
				"episode_id", req.EpisodeID,
				"reason", reason,
				"cause_class", class)
		}
	}
	if escalator == nil {
		return false, pendingPersisted
	}
	res, err := escalator.OpenRILIncidentEscalation(callCtx, owner, tenant, req)
	if err != nil {
		class, _ := RepairCause(err)
		slog.Warn("adopted_ha_escalation_dispatch_failed",
			"incident_key", req.IncidentKey,
			"episode_id", req.EpisodeID,
			"reason", reason,
			"cause_class", class)
		return false, pendingPersisted
	}
	if incStore != nil {
		if _, recErr := incStore.RecordEscalationDispatched(callCtx, tenant, req.IncidentKey, incidents.EscalationDispatchedUpdate{
			EpisodeID:         req.EpisodeID,
			EscalationID:      res.Escalation.EscalationID,
			ActionCardID:      req.ActionCardID,
			ServiceControlKey: req.ServiceControlKey,
			DispatchedAt:      now.UTC(),
		}); recErr != nil {
			class, _ := RepairCause(recErr)
			slog.Warn("adopted_ha_escalation_dispatched_persist_failed",
				"incident_key", req.IncidentKey,
				"episode_id", req.EpisodeID,
				"cause_class", class)
		}
	}
	return true, pendingPersisted
}

// adoptedEscalationUnconfirmed reports that Gateway has not confirmed the
// escalation this episode needs. A recurrence always needs one, also while the
// signal path could not record it (it dispatches inside the observing
// transaction).
func adoptedEscalationUnconfirmed(inc *incidents.Incident) bool {
	return inc.EscalationPending || (inc.RecurrenceCount > 0 && strings.TrimSpace(inc.EscalationID) == "")
}

// ensurePendingEscalationRecovered enforces fail-closed recovery whenever an
// active incident has an unconfirmed escalation (EscalationPending) or a
// recurrence episode without a recorded Gateway escalation receipt.
// If Gateway confirms the escalation and holds retry_interlocked=true, it
// returns ErrRetryInterlocked immediately; if Gateway fails, it fails closed
// with ErrAdmissionUnavailable so retries are never admitted without ack.
func ensurePendingEscalationRecovered(
	ctx context.Context,
	incStore incidents.Store,
	escalator AdoptedHAEscalator,
	requireGateway bool,
	ownerID, tenantID string,
	inc *incidents.Incident,
	serviceControlKey, containerID string,
	now time.Time,
) error {
	if inc == nil || !inc.Active() {
		return nil
	}
	if !adoptedEscalationUnconfirmed(inc) {
		return nil
	}
	if !requireGateway && escalator == nil {
		return nil
	}
	if escalator == nil {
		return fmt.Errorf("%w: gateway adopted-HA escalation authority unavailable", actions.ErrAdmissionUnavailable)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	reason := strings.TrimSpace(inc.EscalationReason)
	if reason == "" && inc.RecurrenceCount > 0 {
		reason = adoptedHAEscalationReasonIncidentRecurrence
	}
	owner := firstNonEmptyString(strings.TrimSpace(inc.OwnerSubjectID), strings.TrimSpace(ownerID))
	tenant := firstNonEmptyString(strings.TrimSpace(inc.TenantID), strings.TrimSpace(tenantID))
	req := buildEscalationOpenRequest(inc, "", serviceControlKey, containerID, reason)

	callCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), adoptedHAEscalationTimeout)
	defer cancel()
	res, err := escalator.OpenRILIncidentEscalation(callCtx, owner, tenant, req)
	if err != nil {
		return fmt.Errorf("%w: pending adopted-HA escalation dispatch failed: %w", actions.ErrAdmissionUnavailable, err)
	}
	if incStore != nil {
		_, _ = incStore.RecordEscalationDispatched(callCtx, tenant, req.IncidentKey, incidents.EscalationDispatchedUpdate{
			EpisodeID:         req.EpisodeID,
			EscalationID:      res.Escalation.EscalationID,
			ActionCardID:      req.ActionCardID,
			ServiceControlKey: req.ServiceControlKey,
			DispatchedAt:      now.UTC(),
		})
	}
	if res.Escalation.RetryInterlocked {
		return actions.ErrRetryInterlocked
	}
	return nil
}

// isAdoptedApplicationTemplate reports whether a governed card template targets
// an adopted application (carries an exact application-ref container identity).
func isAdoptedApplicationTemplate(template actions.ActionTemplate) bool {
	return strings.TrimSpace(primitives.InputValue(template.Inputs, primitives.InputApplicationRef)) != ""
}

// adoptedHAEvidenceSinkRef returns a contract-valid, colon-free evidence URI
// deterministically derived from the incident key (actioncontract forbids
// colons after the "evidence:" scheme).
func adoptedHAEvidenceSinkRef(incidentKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(incidentKey)))
	return serviceActionEvidenceSink("adopted-ha-" + hex.EncodeToString(sum[:16]))
}

func (h governedActionHandler) lookupAdoptedIncidentForCard(
	ctx context.Context,
	tenantID, ownerID, serverID, cardID, serviceID string,
	template actions.ActionTemplate,
) (*incidents.Incident, error) {
	if h.config.Incidents == nil {
		return nil, nil
	}
	containerID := strings.TrimSpace(primitives.InputValue(template.Inputs, primitives.InputApplicationRef))
	controlKey := strings.TrimSpace(primitives.InputValue(template.Inputs, primitives.InputRuntimeInstanceRef))
	target := incidents.LookupTarget{
		TenantID:          tenantID,
		OwnerSubjectID:    ownerID,
		ServerID:          serverID,
		ServiceID:         serviceID,
		ServiceControlKey: controlKey,
		ContainerID:       containerID,
	}
	if cardID != "" {
		inc, err := h.config.Incidents.FindByActionCard(ctx, tenantID, cardID)
		if err == nil && inc != nil {
			ok, matchErr := incidents.ValidateLookupTarget(inc, target)
			if matchErr != nil {
				return nil, matchErr
			}
			if ok {
				return inc, nil
			}
		}
		if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
			return nil, err
		}
	}
	if containerID != "" {
		inc, err := h.lookupAdoptedIncidentByServerRefs(ctx, target, []string{containerID})
		if err != nil || inc != nil {
			return inc, err
		}
	}
	fallbackTarget := target
	fallbackTarget.ByServiceFallback = true
	return h.lookupAdoptedIncidentByServerRefs(ctx, fallbackTarget, []string{controlKey})
}

func (h governedActionHandler) lookupAdoptedIncidentByActionCardOnly(
	ctx context.Context,
	tenantID, ownerID, serverID, cardID string,
	template actions.ActionTemplate,
) (*incidents.Incident, error) {
	if h.config.Incidents == nil || strings.TrimSpace(cardID) == "" {
		return nil, nil
	}
	inc, err := h.config.Incidents.FindByActionCard(ctx, tenantID, cardID)
	if errors.Is(err, incidents.ErrIncidentNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ok, matchErr := incidents.ValidateLookupTarget(inc, incidents.LookupTarget{
		TenantID:          tenantID,
		OwnerSubjectID:    ownerID,
		ServerID:          serverID,
		ServiceControlKey: primitives.InputValue(template.Inputs, primitives.InputRuntimeInstanceRef),
		ContainerID:       primitives.InputValue(template.Inputs, primitives.InputApplicationRef),
	})
	if matchErr != nil {
		return nil, matchErr
	}
	if !ok {
		return nil, nil
	}
	return inc, nil
}

func (h governedActionHandler) lookupAdoptedIncidentByServerRefs(
	ctx context.Context,
	target incidents.LookupTarget,
	refs []string,
) (*incidents.Incident, error) {
	if target.ServerID == "" {
		return nil, nil
	}
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		inc, err := h.config.Incidents.FindByServerService(ctx, target.TenantID, target.ServerID, ref)
		if err == nil && inc != nil {
			ok, matchErr := incidents.ValidateLookupTarget(inc, target)
			if matchErr != nil {
				return nil, matchErr
			}
			if ok {
				return inc, nil
			}
		}
		if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
			return nil, err
		}
	}
	return nil, nil
}

func setTemplateInput(inputs []rilaction.Input, id, value string) []rilaction.Input {
	value = strings.TrimSpace(value)
	if value == "" {
		return inputs
	}
	out := make([]rilaction.Input, len(inputs))
	copy(out, inputs)
	replacement := primitives.Input(id, value)
	for i := range out {
		if out[i].ID == id {
			out[i] = replacement
			return out
		}
	}
	return append(out, replacement)
}

func (h governedActionHandler) resolveAdoptedTemplate(
	ctx context.Context,
	tenantID, serverID string,
	template actions.ActionTemplate,
) (actions.ActionTemplate, string, bool, error) {
	alreadyAdopted := isAdoptedApplicationTemplate(template)
	if template.Primitive.ID != adoptedHARestartPrimitiveID || h.config.AdoptedTargetResolver == nil {
		return template, "", alreadyAdopted, nil
	}
	lookupKey := strings.TrimSpace(primitives.InputValue(template.Inputs, primitives.InputRuntimeInstanceRef))
	if lookupKey == "" {
		lookupKey = strings.TrimSpace(primitives.InputValue(template.Inputs, primitives.InputApplicationRef))
	}
	if lookupKey == "" {
		return template, "", alreadyAdopted, nil
	}
	serviceID, controlKey, containerID, adopted, err := h.config.AdoptedTargetResolver.ResolveAdoptedApplicationTarget(
		ctx, tenantID, template.StackID, serverID, lookupKey,
	)
	if err != nil {
		return template, "", false, fmt.Errorf("%w: resolve adopted target: %w", actions.ErrAdmissionUnavailable, err)
	}
	if !adopted {
		return template, "", alreadyAdopted, nil
	}
	resolved := template
	resolved.Inputs = append([]rilaction.Input{}, template.Inputs...)
	if containerID != "" {
		resolved.Inputs = setTemplateInput(resolved.Inputs, primitives.InputApplicationRef, containerID)
	}
	if controlKey != "" {
		// Always normalize to the canonical inventory serviceControlKey so a
		// caller passing a service ID alias never causes 409 conflict on replay.
		resolved.Inputs = setTemplateInput(resolved.Inputs, primitives.InputRuntimeInstanceRef, controlKey)
	}
	return resolved, serviceID, true, nil
}

// enforceAdoptedIncidentAdmission enforces pending escalation recovery, K39
// readback locks, Gateway K40 adopted-HA eligibility, and K37 deduplication
// before a governed card for an adopted HA service is created or executed.
// Service-key-only requests that target an adopted application are resolved
// and normalized against live inventory before card creation; native StackKits
// services bypass both incident DB and Gateway adopted-HA checks completely.
func (h governedActionHandler) enforceAdoptedIncidentAdmission(
	ctx context.Context,
	tenantID, ownerID, serverID, cardID string,
	preparedAt time.Time,
	template actions.ActionTemplate,
) error {
	resolvedTemplate, resolvedServiceID, adopted, err := h.resolveAdoptedTemplate(ctx, tenantID, serverID, template)
	if err != nil {
		return err
	}
	if !adopted {
		return nil
	}
	var inc *incidents.Incident
	if h.config.Incidents != nil {
		inc, err = h.lookupAdoptedIncidentForCard(ctx, tenantID, ownerID, serverID, cardID, resolvedServiceID, resolvedTemplate)
		if err != nil {
			return fmt.Errorf("%w: read adopted incident: %w", actions.ErrAdmissionUnavailable, err)
		}
		if inc == nil && resolvedServiceID != "" {
			inc, err = h.lookupAdoptedIncidentByServerRefs(ctx, incidents.LookupTarget{
				TenantID:          tenantID,
				OwnerSubjectID:    ownerID,
				ServerID:          serverID,
				ServiceID:         resolvedServiceID,
				ServiceControlKey: primitives.InputValue(resolvedTemplate.Inputs, primitives.InputRuntimeInstanceRef),
				ContainerID:       primitives.InputValue(resolvedTemplate.Inputs, primitives.InputApplicationRef),
				ByServiceFallback: true,
			}, []string{resolvedServiceID})
			if err != nil {
				return fmt.Errorf("%w: read adopted incident: %w", actions.ErrAdmissionUnavailable, err)
			}
		}
	}
	if resolvedTemplate.Primitive.ID == adoptedHARestartPrimitiveID {
		controlKey := strings.TrimSpace(primitives.InputValue(resolvedTemplate.Inputs, primitives.InputRuntimeInstanceRef))
		containerID := strings.TrimSpace(primitives.InputValue(resolvedTemplate.Inputs, primitives.InputApplicationRef))
		now := time.Now().UTC()
		if h.config.Now != nil {
			now = h.config.Now().UTC()
		}
		// 1. Recover any pending escalation BEFORE local execution_in_progress
		// checks so a bound card after a failed functional check never shadows
		// Gateway escalation recovery (503 / 409 retry_interlocked).
		if err := ensurePendingEscalationRecovered(
			ctx, h.config.Incidents, h.config.AdoptedEscalator, h.config.RequireGatewayAdoptedEligibility,
			ownerID, tenantID, inc, controlKey, containerID, now,
		); err != nil {
			return err
		}
	}
	// 2. Local K39 readback lock and K37 duplicate card dedup (execution_in_progress)
	// run immediately after pending-escalation recovery and BEFORE generic
	// Gateway eligibility so a bound first card still returns 409 even if
	// Gateway eligibility is momentarily unavailable.
	if incidents.RestartObsolete(inc, cardID, preparedAt) {
		return fmt.Errorf("%w: the case was resolved before this restart began", actions.ErrCardConflict)
	}
	if inc != nil && inc.Active() {
		checkErr := incidents.CheckInterventionAllowed(inc, cardID)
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
	// 3. Enforce generic Gateway K40 restart eligibility.
	if resolvedTemplate.Primitive.ID == adoptedHARestartPrimitiveID {
		target := buildAdoptedEligibilityTarget(serverID, resolvedTemplate, inc)
		if target.ServiceID == "" && resolvedServiceID != "" {
			target.ServiceID = resolvedServiceID
		}
		if target.IncidentKey == "" && target.ServiceID != "" && target.ContainerID != "" {
			if derivedKey := incidents.AdoptedHAIncidentKey(serverID, target.ServiceID, target.ContainerID); derivedKey != "" {
				target.IncidentKey = derivedKey
				if target.EvidenceSinkRef == "" {
					target.EvidenceSinkRef = adoptedHAEvidenceSinkRef(derivedKey)
				}
			}
		}
		if err := checkAdoptedRestartEligibility(ctx, h.config.AdoptedRestartEligibility, h.config.RequireGatewayAdoptedEligibility, ownerID, tenantID, target); err != nil {
			return err
		}
	}
	return nil
}

// NewObsoleteRestartRefusal is that refusal for the decision the Gateway asks
// for, which reaches the card without a route of this handler.
func NewObsoleteRestartRefusal(cfg GovernedActionRouteConfig) func(context.Context, *actions.GovernedCard) error {
	return governedActionHandler{config: cfg}.refuseObsoleteRestart
}

// refuseObsoleteRestart refuses to decide on a restart whose case has ended
// since it was prepared: nobody is asked to approve what can no longer run.
func (h governedActionHandler) refuseObsoleteRestart(ctx context.Context, card *actions.GovernedCard) error {
	if h.config.Incidents == nil || card.Template.Primitive.ID != adoptedHARestartPrimitiveID || !isAdoptedApplicationTemplate(card.Template) {
		return nil
	}
	inc, err := h.lookupAdoptedIncidentForCard(ctx, card.TenantID, card.OwnerSubjectID, card.ServerID, card.ID, "", card.Template)
	if err != nil {
		return fmt.Errorf("%w: read adopted incident: %w", actions.ErrAdmissionUnavailable, err)
	}
	if incidents.RestartObsolete(inc, card.ID, unstartedSince(card)) {
		return fmt.Errorf("%w: the case was resolved before this restart began", actions.ErrCardConflict)
	}
	return nil
}

// unstartedSince is when a card that never began was created. A card that began
// is only replayed here, so no later end of its case makes it obsolete.
func unstartedSince(card *actions.GovernedCard) time.Time {
	if card.ExecutionID != "" {
		return time.Time{}
	}
	return card.CreatedAt
}

func (h governedActionHandler) bindAdoptedIncidentAfterCreate(ctx context.Context, card *actions.GovernedCard) {
	if h.config.Incidents == nil || card == nil || !isAdoptedApplicationTemplate(card.Template) {
		return
	}
	inc, err := h.lookupAdoptedIncidentForCard(ctx, card.TenantID, card.OwnerSubjectID, card.ServerID, card.ID, "", card.Template)
	if err != nil || inc == nil || !inc.Active() || inc.ActionCardID != "" || incidents.RestartObsolete(inc, card.ID, card.CreatedAt) {
		return
	}
	_, _ = h.config.Incidents.BindActionCard(ctx, card.TenantID, inc.IncidentKey, inc.EpisodeID, card.ID, h.config.Now().UTC())
}

// reconcileAdoptedIncidentOnRead wires K39 readback settlement and K41
// post-restart functional verification into GET /v1/ril/action-cards/{cardId}:
//   - Looks up ONLY by card.ID (FindByActionCard) so an old applied card can
//     never settle a newly reopened unbound recurrence episode.
//   - When the card's bound incident is already closed with persisted passed
//     status, projects passed cleanly instead of reverting to pending.
//   - GuardOutcomeOpen locks the incident in awaiting_readback.
//   - GuardOutcomeApplied runs the bounded read-only functional check and
//     persists SettleReadback BEFORE projecting passed.
//   - Non-applied / failed / unverified Guard outcomes settle the readback lock
//     and leave the incident open.
//   - A completed restart whose incident is still awaiting_functional_check
//     re-probes read-only HA and persists ApplyFunctionalCheck BEFORE reporting
//     passed.
func (h governedActionHandler) reconcileAdoptedIncidentOnRead(
	ctx context.Context,
	card *actions.GovernedCard,
	view *governedCardView,
) {
	if card == nil || view == nil || card.Template.Primitive.ID != adoptedHARestartPrimitiveID || !isAdoptedApplicationTemplate(card.Template) {
		return
	}
	if h.config.Incidents == nil {
		return
	}
	inc, err := h.lookupAdoptedIncidentByActionCardOnly(ctx, card.TenantID, card.OwnerSubjectID, card.ServerID, card.ID, card.Template)
	if err != nil {
		// Fail closed on readback persistence lookup failure or ownership/target mismatch: never stamp passed.
		if (view.GuardOutcome != nil && view.GuardOutcome.State == actions.GuardOutcomeApplied) ||
			view.GovernedCard.FunctionalCheckStatus == incidents.FunctionalCheckPassed {
			stampViewFunctionalCheck(view, incidents.FunctionalCheckUnknown)
			if view.GuardOutcome != nil {
				if guidance := view.GuardOutcome.Guidance(view.GovernedCard); guidance != nil {
					view.UserGuidance = guidance
				}
			} else {
				view.UserGuidance = actions.GuidanceForCard(view.GovernedCard)
			}
		}
		return
	}
	// Never probe HA for an unbound or missing incident row; only the currently
	// bound active episode may probe and settle.
	if inc == nil {
		return
	}
	if inc.Active() && inc.EscalationPending && (h.config.RequireGatewayAdoptedEligibility || h.config.AdoptedEscalator != nil) {
		now := time.Now().UTC()
		if h.config.Now != nil {
			now = h.config.Now().UTC()
		}
		dispatched, _ := dispatchAdoptedHAEscalation(
			ctx,
			h.config.Incidents,
			h.config.AdoptedEscalator,
			h.config.RequireGatewayAdoptedEligibility,
			card.OwnerSubjectID,
			card.TenantID,
			inc,
			card.ID,
			primitives.InputValue(card.Template.Inputs, primitives.InputRuntimeInstanceRef),
			primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef),
			inc.EscalationReason,
			now,
		)
		if dispatched {
			if refreshed, refreshErr := h.config.Incidents.Get(ctx, card.TenantID, inc.IncidentKey); refreshErr == nil && refreshed != nil {
				inc = refreshed
			} else {
				inc.EscalationPending = false
			}
		}
	}
	if projectRecordedCardVerdict(card, inc, view) {
		return
	}
	// Historical card from a prior episode (recurrence replaced ActionCardID):
	// never probe HA or mutate the newer episode.
	if inc.ActionCardID != card.ID {
		return
	}
	if view.GuardOutcome != nil {
		h.reconcileAdoptedGuardOutcome(ctx, card, inc, view)
		return
	}
	h.reconcileAdoptedAwaitingFunctionalCheck(ctx, card, inc, view)
}

func projectRecordedCardVerdict(card *actions.GovernedCard, inc *incidents.Incident, view *governedCardView) bool {
	if inc == nil || card == nil {
		return false
	}
	if inc.ActionCardID != card.ID {
		return projectHistoricalCardVerdict(card, inc, view)
	}
	// A restart that never ran has no check of its own.
	if inc.Status != incidents.StatusClosed || incidents.RestartObsolete(inc, card.ID, time.Time{}) {
		return false
	}
	if card.ExecutionID != "" && inc.LastExecutionID != "" && inc.LastExecutionID != card.ExecutionID {
		return false
	}
	if inc.FunctionalCheckStatus != incidents.FunctionalCheckPassed {
		return false
	}
	applyProjectedVerdict(view, incidents.FunctionalCheckPassed)
	return true
}

func projectHistoricalCardVerdict(card *actions.GovernedCard, inc *incidents.Incident, view *governedCardView) bool {
	if inc.CardVerdicts == nil {
		return false
	}
	verdict := inc.CardVerdicts[card.ID]
	if verdict == nil || verdict.FunctionalCheckStatus == "" {
		return false
	}
	if card.ExecutionID != "" && verdict.ExecutionID != "" && verdict.ExecutionID != card.ExecutionID {
		return false
	}
	applyProjectedVerdict(view, verdict.FunctionalCheckStatus)
	return true
}

func applyProjectedVerdict(view *governedCardView, status string) {
	stampViewFunctionalCheck(view, status)
	if view.GuardOutcome != nil {
		view.UserGuidance = view.GuardOutcome.Guidance(view.GovernedCard)
	} else {
		view.UserGuidance = actions.GuidanceForCard(view.GovernedCard)
	}
}

func (h governedActionHandler) reconcileAdoptedGuardOutcome(
	ctx context.Context,
	card *actions.GovernedCard,
	inc *incidents.Incident,
	view *governedCardView,
) {
	switch view.GuardOutcome.State {
	case actions.GuardOutcomeOpen:
		h.lockAdoptedIncidentOnOpenOutcome(ctx, card, inc, h.config.Now().UTC())
	case actions.GuardOutcomeApplied:
		h.settleAppliedAdoptedGuardOutcome(ctx, card, inc, view)
	case actions.GuardOutcomeNotApplied, actions.GuardOutcomeFailed, actions.GuardOutcomeUnverified:
		h.settleNonAppliedAdoptedGuardOutcome(ctx, card, inc, view, h.config.Now().UTC())
	}
}

func (h governedActionHandler) lockAdoptedIncidentOnOpenOutcome(
	ctx context.Context,
	card *actions.GovernedCard,
	inc *incidents.Incident,
	now time.Time,
) {
	if h.config.Incidents == nil || inc == nil || !inc.Active() || inc.ReadbackRequired {
		return
	}
	_, _ = h.config.Incidents.RecordLostReply(ctx, card.TenantID, inc.IncidentKey, incidents.CardExecutionRef{
		EpisodeID: inc.EpisodeID, CardID: card.ID, ExecutionID: card.ExecutionID,
	}, serviceActionReasonUnresolved, now)
}

func (h governedActionHandler) settleAppliedAdoptedGuardOutcome(
	ctx context.Context,
	card *actions.GovernedCard,
	inc *incidents.Incident,
	view *governedCardView,
) {
	if inc == nil || !inc.Active() || inc.ActionCardID != card.ID {
		return
	}
	verdict := h.runAdoptedFunctionalCheck(ctx, card, inc)
	// Capture settlement/closure time AFTER the read-only probe completes.
	completedAt := h.nowUTC()
	checkedAt := verdict.CheckedAt
	if checkedAt.IsZero() {
		checkedAt = completedAt
	}
	if completedAt.Before(checkedAt) {
		completedAt = checkedAt
	}
	reportedStatus := verdict.Status
	if reportedStatus == incidents.FunctionalCheckFailed && (h.config.RequireGatewayAdoptedEligibility || h.config.AdoptedEscalator != nil) {
		dispatched, pendingPersisted := dispatchAdoptedHAEscalation(
			ctx,
			h.config.Incidents,
			h.config.AdoptedEscalator,
			h.config.RequireGatewayAdoptedEligibility,
			card.OwnerSubjectID,
			card.TenantID,
			inc,
			card.ID,
			primitives.InputValue(card.Template.Inputs, primitives.InputRuntimeInstanceRef),
			primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef),
			adoptedHAEscalationReasonFunctionalCheckFailed,
			completedAt,
		)
		// Fail closed: never clear ReadbackRequired if neither Gateway confirmed
		// the escalation nor pending-escalation state persisted durably.
		if !dispatched && !pendingPersisted {
			stampViewFunctionalCheck(view, reportedStatus)
			if guidance := view.GuardOutcome.Guidance(view.GovernedCard); guidance != nil {
				view.UserGuidance = guidance
			}
			return
		}
	}
	settledInc, settleErr := h.config.Incidents.SettleReadback(ctx, card.TenantID, inc.IncidentKey, incidents.ReadbackOutcome{
		EpisodeID:             inc.EpisodeID,
		GuardState:            incidents.ReadbackStateApplied,
		SettledCardID:         card.ID,
		ExecutionID:           card.ExecutionID,
		FunctionalCheckStatus: verdict.Status,
		FunctionalCheckedAt:   &checkedAt,
		ObservedAt:            view.GuardOutcome.SettledAt,
		Summary:               verdict.ReasonCode,
		Proof:                 verdict.Proof,
	}, completedAt)
	if reportedStatus == incidents.FunctionalCheckPassed &&
		(settleErr != nil || settledInc == nil || settledInc.EscalationPending ||
			settledInc.Status != incidents.StatusClosed || settledInc.FunctionalCheckStatus != incidents.FunctionalCheckPassed) {
		// Fail closed: never report passed/closed if durable settlement failed,
		// was superseded, or deferred closure while EscalationPending is unresolved.
		reportedStatus = incidents.FunctionalCheckUnknown
	}
	stampViewFunctionalCheck(view, reportedStatus)
	if guidance := view.GuardOutcome.Guidance(view.GovernedCard); guidance != nil {
		view.UserGuidance = guidance
	}
}

func (h governedActionHandler) settleNonAppliedAdoptedGuardOutcome(
	ctx context.Context,
	card *actions.GovernedCard,
	inc *incidents.Incident,
	view *governedCardView,
	now time.Time,
) {
	if h.config.Incidents == nil || inc == nil || !inc.Active() || !inc.ReadbackRequired {
		return
	}
	if view.GuardOutcome.State == actions.GuardOutcomeFailed && (h.config.RequireGatewayAdoptedEligibility || h.config.AdoptedEscalator != nil) {
		dispatched, pendingPersisted := dispatchAdoptedHAEscalation(
			ctx,
			h.config.Incidents,
			h.config.AdoptedEscalator,
			h.config.RequireGatewayAdoptedEligibility,
			card.OwnerSubjectID,
			card.TenantID,
			inc,
			card.ID,
			primitives.InputValue(card.Template.Inputs, primitives.InputRuntimeInstanceRef),
			primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef),
			adoptedHAEscalationReasonRestartFailed,
			now,
		)
		// Fail closed: never clear the local readback lock if neither Gateway
		// confirmed the escalation nor pending-escalation state persisted durably.
		if !dispatched && !pendingPersisted {
			return
		}
	}
	_, _ = h.config.Incidents.SettleReadback(ctx, card.TenantID, inc.IncidentKey, incidents.ReadbackOutcome{
		EpisodeID:     inc.EpisodeID,
		GuardState:    view.GuardOutcome.State,
		SettledCardID: card.ID,
		ExecutionID:   card.ExecutionID,
		ObservedAt:    view.GuardOutcome.SettledAt,
		Summary:       view.GuardOutcome.Reason,
	}, now)
}

func (h governedActionHandler) reconcileAdoptedAwaitingFunctionalCheck(
	ctx context.Context,
	card *actions.GovernedCard,
	inc *incidents.Incident,
	view *governedCardView,
) {
	if h.config.Incidents == nil || h.config.FunctionalChecker == nil || inc == nil || !inc.Active() {
		return
	}
	if card.Status != string(actions.StatusCompleted) || inc.Status != incidents.StatusAwaitingFunctionalCheck || inc.ActionCardID != card.ID {
		return
	}
	verdict := h.runAdoptedFunctionalCheck(ctx, card, inc)
	// Capture timestamp AFTER the probe finishes so ClosedAt is never earlier than probe completion.
	completedAt := h.nowUTC()
	checkedAt := verdict.CheckedAt
	if checkedAt.IsZero() {
		checkedAt = completedAt
	}
	reportedStatus := verdict.Status
	updatedInc, applyErr := h.config.Incidents.ApplyFunctionalCheck(ctx, card.TenantID, inc.IncidentKey, incidents.FunctionalCheckUpdate{
		EpisodeID:   inc.EpisodeID,
		CardID:      card.ID,
		ExecutionID: card.ExecutionID,
		Status:      verdict.Status,
		Summary:     verdict.ReasonCode,
		CheckedAt:   checkedAt,
		Proof:       verdict.Proof,
	})
	if reportedStatus == incidents.FunctionalCheckPassed &&
		(applyErr != nil || updatedInc == nil || updatedInc.EscalationPending ||
			updatedInc.Status != incidents.StatusClosed || updatedInc.FunctionalCheckStatus != incidents.FunctionalCheckPassed) {
		reportedStatus = incidents.FunctionalCheckUnknown
	}
	if reportedStatus == incidents.FunctionalCheckFailed {
		_, _ = dispatchAdoptedHAEscalation(
			ctx,
			h.config.Incidents,
			h.config.AdoptedEscalator,
			h.config.RequireGatewayAdoptedEligibility,
			card.OwnerSubjectID,
			card.TenantID,
			inc,
			card.ID,
			primitives.InputValue(card.Template.Inputs, primitives.InputRuntimeInstanceRef),
			primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef),
			adoptedHAEscalationReasonFunctionalCheckFailed,
			completedAt,
		)
	}
	stampViewFunctionalCheck(view, reportedStatus)
	view.UserGuidance = actions.GuidanceForCard(view.GovernedCard)
}

func (h governedActionHandler) nowUTC() time.Time {
	if h.config.Now != nil {
		return h.config.Now().UTC()
	}
	return time.Now().UTC()
}

func (h governedActionHandler) runAdoptedFunctionalCheck(ctx context.Context, card *actions.GovernedCard, inc *incidents.Incident) rilactionexecution.FunctionalCheckVerdict {
	startedAt := h.nowUTC()
	if h.config.FunctionalChecker == nil {
		return rilactionexecution.FunctionalCheckVerdict{
			Status:         incidents.FunctionalCheckNotRun,
			Classification: "not_configured",
			ReasonCode:     "read_only_connection_unavailable",
			CheckedAt:      startedAt,
		}
	}
	serviceRef := primitives.InputValue(card.Template.Inputs, primitives.InputRuntimeInstanceRef)
	serviceID := serviceRef
	containerID := strings.TrimSpace(primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef))
	if inc != nil {
		if sid := strings.TrimSpace(inc.ServiceID); sid != "" {
			serviceID = sid
		}
		if incContainer := strings.TrimSpace(inc.ContainerID); incContainer != "" && containerID != "" && incContainer != containerID {
			return rilactionexecution.FunctionalCheckVerdict{
				Status:         incidents.FunctionalCheckPending,
				Classification: "unproven",
				ReasonCode:     "home_assistant_instance_changed",
				CheckedAt:      startedAt,
			}
		}
	}
	verdict := h.config.FunctionalChecker.CheckAdoptedApplication(ctx, rilactionexecution.AdoptedApplicationTarget{
		TenantID:    card.TenantID,
		OwnerID:     card.OwnerSubjectID,
		StackID:     card.Template.StackID,
		ServerID:    card.ServerID,
		ServiceID:   serviceID,
		ServiceKey:  serviceRef,
		ContainerID: containerID,
		WorkerID:    card.Template.Target.RuntimeInstanceRef,
	})
	verdict.Status = normalizeRouteFunctionalStatus(verdict.Status)
	if verdict.Status == incidents.FunctionalCheckPassed && !verdict.CheckedAt.IsZero() && verdict.CheckedAt.Before(startedAt) {
		return rilactionexecution.FunctionalCheckVerdict{
			Status:         incidents.FunctionalCheckPending,
			Classification: "unproven",
			ReasonCode:     "stale_functional_check",
			CheckedAt:      h.nowUTC(),
		}
	}
	if verdict.CheckedAt.IsZero() {
		verdict.CheckedAt = h.nowUTC()
	}
	return verdict
}

func stampViewFunctionalCheck(view *governedCardView, status string) {
	if view == nil || view.GovernedCard == nil {
		return
	}
	cp := *view.GovernedCard
	cp.FunctionalCheckStatus = status
	cp.PostRestartFunctionalCheckStatus = status
	view.GovernedCard = &cp
}

func normalizeRouteFunctionalStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case incidents.FunctionalCheckNotRun,
		incidents.FunctionalCheckPending,
		incidents.FunctionalCheckRunning,
		incidents.FunctionalCheckPassed,
		incidents.FunctionalCheckFailed,
		incidents.FunctionalCheckUnknown:
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return incidents.FunctionalCheckUnknown
	}
}

// NewAdoptedHARemediationTemplate returns the production RIL signal outbox
// remediation policy for signals.AlertRuleAdoptedHAIncident. It fails closed
// whenever freshness, adoption identity, #7263 owner consent, mutation lock,
// incident deduplication/readback state, or StackKits release capability is
// unsatisfied, keeping the signal notification-only instead of creating a card.
func NewAdoptedHARemediationTemplate(cfg ServiceRuntimeRouteConfig) signals.RemediationTemplate {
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
	return func(ctx context.Context, _ *sql.Tx, subject signals.RemediationSubject) (actions.ActionTemplate, bool, error) {
		if subject.AlertRule != signals.AlertRuleAdoptedHAIncident || subject.RepairAction != adoptedHARestartPrimitiveID {
			return actions.ActionTemplate{}, false, nil
		}
		if h.stacks == nil || h.actionCards == nil || h.actionCards.Lifecycle == nil {
			return actions.ActionTemplate{}, false, nil
		}
		server, service, ok := resolveAdoptedHAServerAndService(ctx, h, subject)
		if !ok {
			return actions.ActionTemplate{}, false, nil
		}
		return buildAdoptedHARestartTemplate(ctx, h, subject, server, service)
	}
}

func (h *serviceRuntimeHandlers) lookupServiceAdoptedIncident(
	ctx context.Context,
	tenantID, ownerID, serverID, cardID, serviceID, controlKey, containerID string,
) (*incidents.Incident, error) {
	if h == nil || h.incidents == nil {
		return nil, nil
	}
	target := incidents.LookupTarget{
		TenantID:          tenantID,
		OwnerSubjectID:    ownerID,
		ServerID:          serverID,
		ServiceID:         serviceID,
		ServiceControlKey: controlKey,
		ContainerID:       containerID,
	}
	if cardID = strings.TrimSpace(cardID); cardID != "" {
		inc, err := h.incidents.FindByActionCard(ctx, tenantID, cardID)
		if err == nil && inc != nil {
			ok, matchErr := incidents.ValidateLookupTarget(inc, target)
			if matchErr != nil {
				return nil, matchErr
			}
			if ok {
				return inc, nil
			}
		}
		if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
			return nil, err
		}
	}
	if key := incidents.AdoptedHAIncidentKey(serverID, serviceID, containerID); key != "" {
		inc, err := h.incidents.Get(ctx, tenantID, key)
		if err == nil && inc != nil {
			ok, matchErr := incidents.ValidateLookupTarget(inc, target)
			if matchErr != nil {
				return nil, matchErr
			}
			if ok {
				return inc, nil
			}
		}
		if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
			return nil, err
		}
	}
	refs := []struct {
		ref               string
		byServiceFallback bool
	}{
		{ref: strings.TrimSpace(containerID), byServiceFallback: false},
		{ref: strings.TrimSpace(serviceID), byServiceFallback: true},
	}
	for _, entry := range refs {
		if entry.ref == "" {
			continue
		}
		inc, err := h.incidents.FindByServerService(ctx, tenantID, serverID, entry.ref)
		if err == nil && inc != nil {
			entryTarget := target
			entryTarget.ByServiceFallback = entry.byServiceFallback
			ok, matchErr := incidents.ValidateLookupTarget(inc, entryTarget)
			if matchErr != nil {
				return nil, matchErr
			}
			if ok {
				return inc, nil
			}
		}
		if err != nil && !errors.Is(err, incidents.ErrIncidentNotFound) {
			return nil, err
		}
	}
	return nil, nil
}

func resolveAdoptedHAServerAndService(
	ctx context.Context,
	h *serviceRuntimeHandlers,
	subject signals.RemediationSubject,
) (*controlplane.ServerRuntime, *controlplane.ServiceRuntime, bool) {
	server := resolveAdoptedHAServer(ctx, h, subject)
	if server == nil {
		return nil, nil, false
	}
	service := resolveAdoptedHAService(ctx, h, subject, server)
	if service == nil {
		return nil, nil, false
	}
	return server, service, true
}

func resolveAdoptedHAServer(
	ctx context.Context,
	h *serviceRuntimeHandlers,
	subject signals.RemediationSubject,
) *controlplane.ServerRuntime {
	server := subject.Server
	if server == nil && h.servers != nil {
		loaded, err := h.servers.GetServerRuntime(ctx, subject.TenantID, subject.ServerID)
		if err != nil {
			return nil
		}
		server = loaded
	}
	if server == nil || server.OwnerSubjectID != subject.OwnerSubjectID || strings.TrimSpace(server.WorkerID) == "" {
		return nil
	}
	return server
}

func resolveAdoptedHAService(
	ctx context.Context,
	h *serviceRuntimeHandlers,
	subject signals.RemediationSubject,
	server *controlplane.ServerRuntime,
) *controlplane.ServiceRuntime {
	if subject.Service != nil {
		if subject.Service.ServerID != server.ID {
			return nil
		}
		return subject.Service
	}
	if h.store == nil {
		return nil
	}
	rows, err := h.store.ListServiceRuntimes(ctx, subject.TenantID, server.StackID, server.ID)
	if err != nil {
		return nil
	}
	for i := range rows {
		if rows[i].ServerID == server.ID && (rows[i].ID == subject.ServiceID || (subject.ContainerID != "" && jobs.ApplicationContainerIdentity(&rows[i]) == subject.ContainerID)) {
			cp := rows[i]
			return &cp
		}
	}
	return nil
}

func validateAdoptedHARemediationEligibility(
	h *serviceRuntimeHandlers,
	subject signals.RemediationSubject,
	server *controlplane.ServerRuntime,
	service *controlplane.ServiceRuntime,
) (signals.AdoptedHAIdentity, bool) {
	identity, err := signals.ExtractAdoptedHAIdentity(service, subject.TenantID, subject.OwnerSubjectID)
	if err != nil || !identity.ConsentAllowsRestart || identity.ConsentDigest == "" {
		return signals.AdoptedHAIdentity{}, false
	}
	if service.MutationLock.Locked() || len(serviceGroupLockSources(*service)) != 0 {
		return signals.AdoptedHAIdentity{}, false
	}
	connStatus, freshness, _ := signals.EvaluateServerFreshness(server, service, h.now().UTC())
	if freshness != signals.FreshnessFresh || (connStatus != signals.ConnectionConnected && connStatus != signals.ConnectionDegraded) {
		return signals.AdoptedHAIdentity{}, false
	}
	if subject.Incident != nil && incidents.CheckInterventionAllowed(subject.Incident, "") != nil {
		return signals.AdoptedHAIdentity{}, false
	}
	return identity, true
}

func buildAdoptedHARestartTemplate(
	ctx context.Context,
	h *serviceRuntimeHandlers,
	subject signals.RemediationSubject,
	server *controlplane.ServerRuntime,
	service *controlplane.ServiceRuntime,
) (actions.ActionTemplate, bool, error) {
	identity, eligible := validateAdoptedHARemediationEligibility(h, subject, server, service)
	if !eligible {
		return actions.ActionTemplate{}, false, nil
	}
	stack, err := h.stacks.GetStack(ctx, subject.TenantID, server.StackID)
	if err != nil || stack == nil || stack.OwnerSubjectID != subject.OwnerSubjectID || stack.TenantID != subject.TenantID {
		return actions.ActionTemplate{}, false, nil
	}
	release, err := jobs.TargetStackKitReleaseForStack(ctx, subject.TenantID, stack.ID)
	if err != nil || release == nil || !release.RILPrimitiveSupported(adoptedHARestartPrimitiveID) {
		return actions.ActionTemplate{}, false, nil
	}
	plan, err := h.actionCards.Lifecycle.AppliedPlanHash(ctx, stack, server.WorkerID)
	if err != nil || !resolvedPlanHashPattern.MatchString(plan) {
		return actions.ActionTemplate{}, false, nil
	}
	nodeRef, err := h.serviceActionNodeRef(ctx, subject.TenantID, subject.OwnerSubjectID, stack.ID, server.WorkerID)
	if err != nil || nodeRef == "" {
		return actions.ActionTemplate{}, false, nil
	}
	profile, ok := primitives.Lookup(adoptedHARestartPrimitiveID)
	if !ok {
		return actions.ActionTemplate{}, false, nil
	}
	sinkRef := subject.IncidentKey
	if sinkRef == "" {
		sinkRef = incidents.AdoptedHAIncidentKey(server.ID, identity.ServiceID, identity.ContainerID)
	}
	controlKey := serviceActionControlKey(service)
	if subject.Incident != nil && subject.Incident.RecurrenceCount > 0 && (h.requireGatewayAdoptedEligibility || h.adoptedEscalator != nil) {
		// Inside emitTx's savepoint we pass nil incStore to avoid deadlocking the
		// outer ObserveFailureTx row lock; durable RecurrenceCount>0 && EscalationID==""
		// ensures subsequent admission fails closed and retries idempotent open if
		// this detached dispatch fails.
		_, _ = dispatchAdoptedHAEscalation(
			ctx,
			nil,
			h.adoptedEscalator,
			h.requireGatewayAdoptedEligibility,
			subject.OwnerSubjectID,
			subject.TenantID,
			subject.Incident,
			"",
			controlKey,
			identity.ContainerID,
			adoptedHAEscalationReasonIncidentRecurrence,
			h.now().UTC(),
		)
		return actions.ActionTemplate{}, false, nil
	}
	if subject.Incident != nil && subject.Incident.EscalationPending && (h.requireGatewayAdoptedEligibility || h.adoptedEscalator != nil) {
		_, _ = dispatchAdoptedHAEscalation(
			ctx,
			nil,
			h.adoptedEscalator,
			h.requireGatewayAdoptedEligibility,
			subject.OwnerSubjectID,
			subject.TenantID,
			subject.Incident,
			"",
			controlKey,
			identity.ContainerID,
			subject.Incident.EscalationReason,
			h.now().UTC(),
		)
		return actions.ActionTemplate{}, false, nil
	}
	evidenceSink := adoptedHAEvidenceSinkRef(sinkRef)
	if err := checkAdoptedRestartEligibility(
		ctx,
		h.adoptedEligibility,
		h.requireGatewayAdoptedEligibility,
		subject.OwnerSubjectID,
		subject.TenantID,
		guardreach.AdoptedRestartEligibilityTarget{
			ServerID:          server.ID,
			ServiceID:         identity.ServiceID,
			ServiceControlKey: controlKey,
			ContainerID:       identity.ContainerID,
			EvidenceSinkRef:   evidenceSink,
			IncidentKey:       sinkRef,
		},
	); err != nil {
		return actions.ActionTemplate{}, false, nil
	}
	template := actions.ActionTemplate{
		StackID: stack.ID,
		Primitive: rilaction.PrimitiveBinding{
			ID:             profile.ID,
			OperationClass: profile.OperationClass,
			ContractHash:   release.RILPrimitiveHash(profile.ID),
		},
		ResolvedPlanHash: plan,
		Target: rilaction.TargetBinding{
			Scope:               rilaction.TargetScopeRuntimeInstance,
			SiteRef:             server.ID,
			NodeRef:             nodeRef,
			RuntimeInstanceRef:  server.WorkerID,
			ExecutionChannelRef: server.WorkerID,
		},
		Inputs: []rilaction.Input{
			primitives.Input(primitives.InputApplicationRef, identity.ContainerID),
			primitives.Input(primitives.InputRuntimeInstanceRef, controlKey),
		},
		ConsentDigest:   identity.ConsentDigest,
		EvidenceSinkRef: evidenceSink,
	}
	return template, true, nil
}
