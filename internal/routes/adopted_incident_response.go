package routes

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"

	"github.com/kombifyio/homelab/internal/rilactionexecution"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/ril/signals"
)

const (
	// adoptedIncidentNone: no case is on record; causes may still name what is
	// wrong right now.
	adoptedIncidentNone = "none"
	// adoptedIncidentResolved: the last case ended with a passed functional check.
	adoptedIncidentResolved = "resolved"
	// adoptedIncidentUnconfirmed: the last case is closed, but nothing proves
	// that the installation works now.
	adoptedIncidentUnconfirmed = "unconfirmed"
	// adoptedIncidentEarlierOpen: a case of an earlier container, source revision
	// or adoption is still open. It is no fault of the current one, but its lock
	// still holds: the restart admission finds it by the same service.
	adoptedIncidentEarlierOpen = "earlier_open"
	// adoptedIncidentUnavailable: the record could not be read. It never means
	// that there is no problem.
	adoptedIncidentUnavailable = "unavailable"

	adoptedIncidentStepRestart         = "restart"
	adoptedIncidentStepReviewConsent   = "review_consent"
	adoptedIncidentStepReconnectServer = "reconnect_server"
	adoptedIncidentStepCheckAgain      = "check_again"
	adoptedIncidentStepAwaitEscalation = "await_escalation"
	adoptedIncidentStepRepairPrepared  = "repair_prepared"
	// adoptedIncidentStepNameEffect: nobody said what proves that this
	// installation works, so no check can close the case.
	adoptedIncidentStepNameEffect = "name_expected_effect"
	// adoptedIncidentStepTriggerEffect: the starting point is on record, so the
	// household may now trigger its automation and check again.
	adoptedIncidentStepTriggerEffect = "trigger_expected_effect"

	adoptedIncidentEscalationPending = "pending"
	adoptedIncidentEscalationSent    = "sent"
)

// adoptedIncidentResponse is the read projection of one ril_incidents row. It
// carries codes and times only, never the stored free text.
type adoptedIncidentResponse struct {
	State string `json:"state"`
	// EpisodeID names the case; a recurrence is a new one.
	EpisodeID string `json:"episode_id,omitempty"`
	// EarlierInstallation: the case was recorded for another container, source
	// revision or adoption of this service and says nothing about this one.
	EarlierInstallation   bool       `json:"earlier_installation,omitempty"`
	OpenedAt              *time.Time `json:"opened_at,omitempty"`
	ResolvedAt            *time.Time `json:"resolved_at,omitempty"`
	FunctionalCheckStatus string     `json:"functional_check_status,omitempty"`
	FunctionalCheckedAt   *time.Time `json:"functional_checked_at,omitempty"`
	// CheckReasonCode says why the last functional check left the case open.
	CheckReasonCode string `json:"check_reason_code,omitempty"`
	// Causes are all that apply now, each on its own.
	Causes []adoptedIncidentCause `json:"causes"`
	// NextStep is the one thing that is permitted and helps now. It grants
	// nothing: the action route decides again.
	NextStep string `json:"next_step,omitempty"`
	// ActionCardID is the governed restart bound to the active case. Reading
	// it continues a pending readback or functional check.
	ActionCardID    string                   `json:"action_card_id,omitempty"`
	Escalation      string                   `json:"escalation,omitempty"`
	RecurrenceCount int                      `json:"recurrence_count"`
	History         []adoptedIncidentEpisode `json:"history,omitempty"`
}

type adoptedIncidentCause struct {
	Class      string `json:"class"`
	ReasonCode string `json:"reason_code"`
}

type adoptedIncidentEpisode struct {
	EpisodeID             string `json:"episode_id"`
	OpenedAt              string `json:"opened_at,omitempty"`
	ResolvedAt            string `json:"resolved_at,omitempty"`
	CauseClass            string `json:"cause_class,omitempty"`
	RestartAttempted      bool   `json:"restart_attempted"`
	FunctionalCheckStatus string `json:"functional_check_status,omitempty"`
}

type adoptedIncidentKey struct{}

// withAdoptedIncident asks a read of one service or application for the
// problem case; lists stay without the extra query.
func withAdoptedIncident(ctx context.Context) context.Context {
	return context.WithValue(ctx, adoptedIncidentKey{}, true)
}

type adoptedRecoveryCheckKey struct{}

// withAdoptedRecoveryCheck lets a read of exactly one service also run the
// read-only functional check of a case that recovered without a restart.
func withAdoptedRecoveryCheck(ctx context.Context) context.Context {
	return context.WithValue(ctx, adoptedRecoveryCheckKey{}, true)
}

// adoptedRecoveryCheckTimeout bounds how long that read may wait for Home Assistant.
const adoptedRecoveryCheckTimeout = 5 * time.Second

// adoptedIncidentForRequest answers the problem case of an adopted Home
// Assistant installation for the signed-in owner of its server. An operator, a
// member or another household gets none.
func (h *serviceRuntimeHandlers) adoptedIncidentForRequest(ctx context.Context) func(controlplane.ServiceRuntime, *controlplane.ServerRuntime, []string) *adoptedIncidentResponse {
	ownerID := ""
	if subject := identity.FromContext(ctx); subject != nil && subject.IsAuthenticated() {
		ownerID = subject.UserID
	}
	wanted := h.incidents != nil && ownerID != "" && ctx.Value(adoptedIncidentKey{}) != nil
	return func(service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, allowed []string) *adoptedIncidentResponse {
		if !wanted || server == nil || service.TenantID != server.TenantID || !serviceOnOwnedServer(service, server, ownerID) {
			return nil
		}
		adopted, err := signals.ExtractAdoptedHAIdentity(&service, server.TenantID, ownerID)
		if err != nil {
			return nil
		}
		incident, err := h.readAdoptedIncident(ctx, server.TenantID, ownerID, adopted)
		if err != nil {
			slog.Warn("adopted_incident_unavailable", "service_id", service.ID, "error", err)
			return &adoptedIncidentResponse{State: adoptedIncidentUnavailable, Causes: []adoptedIncidentCause{}}
		}
		if ctx.Value(adoptedRecoveryCheckKey{}) != nil && h.adoptedRecoveryCheckable(&service, server, adopted, incident) {
			var reason string
			incident, reason = h.resolveAdoptedSelfRecovery(ctx, &service, server, adopted, incident)
			result := h.adoptedIncidentProjection(&service, server, adopted, incident, allowed)
			result.CheckReasonCode = shownCheckReason(reason)
			return result
		}
		return h.adoptedIncidentProjection(&service, server, adopted, incident, allowed)
	}
}

func adoptedIncidentIsEarlier(incident *incidents.Incident, adopted signals.AdoptedHAIdentity) bool {
	return incident.ContainerID != adopted.ContainerID ||
		incident.SourceRevision != adopted.SourceRevision || incident.AdoptionID != adopted.AdoptionID
}

// adoptedRecoveryCheckable reports that only a passed functional check is
// missing to close the case: the installation of the case is measured healthy
// or, without a health check of its own, running again, no restart began, and
// neither a readback nor an escalation holds it.
func (h *serviceRuntimeHandlers) adoptedRecoveryCheckable(service *controlplane.ServiceRuntime, server *controlplane.ServerRuntime, adopted signals.AdoptedHAIdentity, incident *incidents.Incident) bool {
	return h.functionalChecker != nil && incidents.CheckSelfRecoveryAllowed(incident) == nil && !adoptedIncidentIsEarlier(incident, adopted) &&
		(!h.adoptedEscalationRequired() || !adoptedEscalationUnconfirmed(incident)) &&
		signals.AdoptedHAReportedRecovered(server, service, incident.ObservedAt, h.now().UTC())
}

// resolveAdoptedSelfRecovery runs the existing read-only functional check over
// the owner's existing connection to exactly this installation (K41). Only a
// check that ran now and passed closes the case; anything else, also a missing
// connection, leaves it untouched. It never restarts and never escalates.
func (h *serviceRuntimeHandlers) resolveAdoptedSelfRecovery(ctx context.Context, service *controlplane.ServiceRuntime, server *controlplane.ServerRuntime, adopted signals.AdoptedHAIdentity, incident *incidents.Incident) (*incidents.Incident, string) {
	startedAt := h.now().UTC()
	checkCtx, cancel := context.WithTimeout(ctx, adoptedRecoveryCheckTimeout)
	defer cancel()
	verdict := h.functionalChecker.CheckAdoptedApplication(checkCtx, rilactionexecution.AdoptedApplicationTarget{
		TenantID: server.TenantID, OwnerID: incident.OwnerSubjectID, StackID: service.StackID, ServerID: adopted.ServerID,
		ServiceID: adopted.ServiceID, ServiceKey: service.ServiceKey, ContainerID: adopted.ContainerID, WorkerID: server.WorkerID,
	})
	// stillOpen answers the case as it is now: the check may just have recorded
	// where it starts, or a change may have ended that.
	stillOpen := func(reason string) (*incidents.Incident, string) {
		if current, err := h.incidents.Get(ctx, server.TenantID, incident.IncidentKey); err == nil {
			return current, reason
		}
		return incident, reason
	}
	if verdict.Status != incidents.FunctionalCheckPassed || verdict.CheckedAt.Before(startedAt) {
		return stillOpen(verdict.ReasonCode)
	}
	resolved, err := h.incidents.ResolveSelfRecovery(ctx, server.TenantID, incident.IncidentKey, incidents.SelfRecoveryCheck{
		EpisodeID: incident.EpisodeID, ContainerID: adopted.ContainerID, SourceRevision: adopted.SourceRevision, AdoptionID: adopted.AdoptionID,
		FailureObservedAt: incident.ObservedAt, Status: verdict.Status, Summary: verdict.ReasonCode, CheckedAt: verdict.CheckedAt,
		Proof: verdict.Proof,
	})
	if errors.Is(err, incidents.ErrProofLapsed) || errors.Is(err, incidents.ErrStaleEvidence) {
		return stillOpen(reasonExpectedEffectChanged)
	}
	if err != nil {
		slog.Warn("adopted_incident_self_recovery_not_recorded", "service_id", service.ID, "error", err)
		return incident, ""
	}
	return resolved, ""
}

// readAdoptedIncident finds the case by the exact server, service and
// container, else the latest one of this service before its container was
// replaced. It never looks by name.
func (h *serviceRuntimeHandlers) readAdoptedIncident(ctx context.Context, tenantID, ownerID string, adopted signals.AdoptedHAIdentity) (*incidents.Incident, error) {
	incident, err := h.incidents.Get(ctx, tenantID, incidents.AdoptedHAIncidentKey(adopted.ServerID, adopted.ServiceID, adopted.ContainerID))
	if errors.Is(err, incidents.ErrIncidentNotFound) {
		incident, err = h.incidents.FindByServerService(ctx, tenantID, adopted.ServerID, adopted.ServiceID)
	}
	if errors.Is(err, incidents.ErrIncidentNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if incident == nil || incident.TenantID != tenantID || incident.OwnerSubjectID != ownerID ||
		incident.ServerID != adopted.ServerID || incident.ServiceID != adopted.ServiceID {
		return nil, nil
	}
	return incident, nil
}

// adoptedIncidentProjection separates what a case says from what it locks. An
// earlier installation's case says nothing about the current one, while its
// open readback, bound restart or escalation still refuses a restart.
func (h *serviceRuntimeHandlers) adoptedIncidentProjection(service *controlplane.ServiceRuntime, server *controlplane.ServerRuntime, adopted signals.AdoptedHAIdentity, incident *incidents.Incident, allowed []string) *adoptedIncidentResponse {
	result := &adoptedIncidentResponse{State: adoptedIncidentNone, Causes: []adoptedIncidentCause{}}
	var active *incidents.Incident
	if incident != nil {
		result.EarlierInstallation = adoptedIncidentIsEarlier(incident, adopted)
		if incident.Active() {
			active = incident
		}
	}
	assessed := active
	if active != nil && result.EarlierInstallation {
		// Its functional check measured another installation.
		assessed = active.Clone()
		assessed.FunctionalCheckStatus = incidents.FunctionalCheckNotRun
	}
	for _, cause := range signals.AssessAdoptedHACauses(server, service, adopted, assessed, h.now().UTC()) {
		result.Causes = append(result.Causes, adoptedIncidentCause(cause))
	}
	if incident != nil {
		projectAdoptedIncidentRecord(result, incident)
	}
	if active != nil {
		result.ActionCardID = active.ActionCardID
		switch {
		case active.EscalationPending || (h.adoptedEscalationRequired() && adoptedEscalationUnconfirmed(active)):
			result.Escalation = adoptedIncidentEscalationPending
		case strings.TrimSpace(active.EscalationID) != "":
			result.Escalation = adoptedIncidentEscalationSent
		}
	}
	recovered := active != nil && h.adoptedRecoveryCheckable(service, server, adopted, active)
	result.NextStep = adoptedIncidentNextStep(result, active, allowed)
	if recovered {
		result.NextStep = adoptedIncidentStepCheckAgain
	}
	awaitsCheck := active != nil && !result.EarlierInstallation && active.Status == incidents.StatusAwaitingFunctionalCheck
	if awaitsCheck {
		result.CheckReasonCode = shownCheckReason(active.Summary)
	}
	if result.NextStep == adoptedIncidentStepCheckAgain && (recovered || awaitsCheck) && h.effects != nil {
		named, start := jobs.ServiceExpectedEffect(service, server.TenantID, incident.OwnerSubjectID), active.EffectStart
		switch {
		case !jobs.ApplicationConsentAllows(service, server.TenantID, incident.OwnerSubjectID, "verify"):
			result.NextStep = adoptedIncidentStepReviewConsent
		case named == nil:
			result.NextStep = adoptedIncidentStepNameEffect
		case start != nil && start.Covers(active, start.Subject) && strings.Contains(start.Subject, named.Digest):
			result.NextStep = adoptedIncidentStepTriggerEffect
		}
	}
	return result
}

func (h *serviceRuntimeHandlers) adoptedEscalationRequired() bool {
	return h.requireGatewayAdoptedEligibility || h.adoptedEscalator != nil
}

func projectAdoptedIncidentRecord(result *adoptedIncidentResponse, incident *incidents.Incident) {
	opened := incident.OpenedAt.UTC()
	result.EpisodeID, result.OpenedAt = incident.EpisodeID, &opened
	result.RecurrenceCount = incident.RecurrenceCount
	result.FunctionalCheckStatus, result.FunctionalCheckedAt = incident.FunctionalCheckStatus, incident.LastFunctionalCheckedAt
	result.State = incident.Status
	if incident.Active() && result.EarlierInstallation {
		result.State = adoptedIncidentEarlierOpen
	}
	if !incident.Active() {
		result.State = adoptedIncidentUnconfirmed
		proven := incident.FunctionalCheckStatus == incidents.FunctionalCheckPassed &&
			incident.ClosedAt != nil &&
			incident.LastFunctionalCheckedAt != nil &&
			!incident.LastFunctionalCheckedAt.Before(incident.OpenedAt) &&
			(incident.ObservedAt.IsZero() || !incident.LastFunctionalCheckedAt.Before(incident.ObservedAt)) &&
			(incident.RestartStartedAt == nil || !incident.LastFunctionalCheckedAt.Before(*incident.RestartStartedAt))
		if proven {
			result.ResolvedAt = incident.ClosedAt
		}
		// A replaced installation or a fault measured now is not covered by an
		// earlier check.
		if proven && !result.EarlierInstallation && len(result.Causes) == 0 {
			result.State = adoptedIncidentResolved
		}
	}
	for _, episode := range slices.Backward(incident.PriorEpisodes) {
		result.History = append(result.History, adoptedIncidentEpisode{
			EpisodeID: episode.EpisodeID, OpenedAt: episode.ObservedAt, ResolvedAt: episode.ResolvedAt,
			CauseClass: episode.CauseClass, RestartAttempted: episode.ActionTaken != "",
			FunctionalCheckStatus: episode.FunctionalCheckStatus,
		})
	}
}

// adoptedIncidentNextStep names the first step that is open to the owner, in
// the order in which the restart admission refuses. A restart is only named
// while the service itself offers it.
func adoptedIncidentNextStep(result *adoptedIncidentResponse, active *incidents.Incident, allowed []string) string {
	has := func(class string) bool {
		return slices.ContainsFunc(result.Causes, func(cause adoptedIncidentCause) bool { return cause.Class == class })
	}
	switch {
	case result.Escalation != "":
		return adoptedIncidentStepAwaitEscalation
	case has(incidents.CauseUnclearReply):
		return adoptedIncidentStepCheckAgain
	case has(incidents.CauseHostFailure):
		return adoptedIncidentStepReconnectServer
	case active != nil && active.Status == incidents.StatusAwaitingFunctionalCheck:
		return adoptedIncidentStepCheckAgain
	case has(incidents.CausePermissionMissing):
		return adoptedIncidentStepReviewConsent
	case active != nil && active.ActionCardID != "":
		return adoptedIncidentStepRepairPrepared
	case has(incidents.CauseServiceFailure) && slices.Contains(allowed, serviceActionRestart) &&
		(active == nil || incidents.CheckInterventionAllowed(active, "") == nil):
		return adoptedIncidentStepRestart
	}
	return ""
}
