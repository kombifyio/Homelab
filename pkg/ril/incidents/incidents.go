// Package incidents implements Homelab's deduplicated, reopenable incident
// store and lost-reply readback gate for adopted Home Assistant services
// (AP16.1, K37 / K39 / K41).
//
// Invariants:
//   - At most one active (open, awaiting_functional_check, or awaiting_readback)
//     incident exists per (tenant, incidentKey). Repeated failures attach to the
//     active incident rather than opening duplicates or parallel action cards.
//   - A stale failure observation predating or equal to prior closure never
//     reopens a closed incident (DispositionStaleIgnored).
//   - Every card, execution, lost-reply, readback settlement, and functional
//     check transition is strictly fenced by (episode_id, card_id, execution_id)
//     and freshness timestamps, rejecting cross-episode or stale evidence.
//   - A raw restart receipt never closes an incident; only fresh post-restart
//     functionalCheckStatus == "passed" (with no unresolved readback) closes it.
//   - A lost reply / unknown outcome locks the incident in awaiting_readback,
//     blocking any second intervention or closure until measured Guard/HA
//     readback settles it for that exact card/execution.
package incidents

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// Incident lifecycle states.
	StatusOpen                    = "open"
	StatusAwaitingFunctionalCheck = "awaiting_functional_check"
	StatusAwaitingReadback        = "awaiting_readback"
	StatusClosed                  = "closed"

	// Closed functional-check statuses matching kombify-AI-Platform#8059.
	FunctionalCheckNotRun  = "not_run"
	FunctionalCheckPending = "pending"
	FunctionalCheckRunning = "running"
	FunctionalCheckPassed  = "passed"
	FunctionalCheckFailed  = "failed"
	FunctionalCheckUnknown = "unknown"

	// Closed cause classes matching kombify-AI-Platform#8059.
	CauseHostFailure       = "host_failure"
	CausePermissionMissing = "permission_missing"
	CauseServiceFailure    = "service_failure"
	CauseUnclearReply      = "unclear_reply"

	// Measured Guard readback states (matching pkg/ril/actions GuardOutcome*).
	ReadbackStateOpen       = "open"
	ReadbackStateApplied    = "applied"
	ReadbackStateNotApplied = "not_applied"
	ReadbackStateFailed     = "failed"
	ReadbackStateUnverified = "unverified"

	// MaxPriorEpisodes matches kombify-AI-Platform#8059 rilIncidentEpisodeSchema max(20).
	MaxPriorEpisodes = 20
)

var (
	ErrInvalidIncident        = errors.New("ril incidents: invalid incident input")
	ErrIncidentNotFound       = errors.New("ril incidents: incident not found")
	ErrIncidentClosed         = errors.New("ril incidents: incident is closed")
	ErrActionCardAlreadyBound = errors.New("ril incidents: active incident already has a bound action card")
	ErrActionCardMismatch     = errors.New("ril incidents: action card does not match the active episode")
	ErrEpisodeMismatch        = errors.New("ril incidents: episode does not match the active incident")
	ErrExecutionMismatch      = errors.New("ril incidents: execution does not match the active episode")
	ErrInstallationMismatch   = errors.New("ril incidents: evidence belongs to another installation")
	ErrStaleEvidence          = errors.New("ril incidents: evidence predates the current episode or restart")
	ErrEscalated              = errors.New("ril incidents: an escalation holds the incident")
	ErrReadbackRequired       = errors.New("ril incidents: measured state readback required before further intervention or closure")
)

// Disposition reports how ObserveFailure handled an incoming failure.
type Disposition string

const (
	DispositionOpened       Disposition = "opened"
	DispositionDeduplicated Disposition = "deduplicated"
	DispositionReopened     Disposition = "reopened"
	DispositionStaleIgnored Disposition = "stale_ignored"
)

// EpisodeHistoryEntry matches kombify-AI-Platform#8059 IncidentEpisodeHistoryEntry.
type EpisodeHistoryEntry struct {
	EpisodeID             string `json:"episodeId"`
	IncidentKey           string `json:"incidentKey,omitempty"`
	ObservedAt            string `json:"observedAt,omitempty"`
	ResolvedAt            string `json:"resolvedAt,omitempty"`
	CauseClass            string `json:"causeClass,omitempty"`
	ActionTaken           string `json:"actionTaken,omitempty"`
	FunctionalCheckStatus string `json:"functionalCheckStatus,omitempty"`
	Summary               string `json:"summary"`
}

// CardVerdict preserves the recorded post-restart functional-check outcome for
// one historical or active action card across subsequent episode recurrences.
type CardVerdict struct {
	ExecutionID           string    `json:"execution_id,omitempty"`
	FunctionalCheckStatus string    `json:"functional_check_status"`
	CheckedAt             time.Time `json:"checked_at,omitempty"`
}

// Incident is the canonical deduplicated state for one adopted Home Assistant
// target identified by (TenantID, IncidentKey).
type Incident struct {
	IncidentKey             string     `json:"incident_key"`
	TenantID                string     `json:"tenant_id"`
	OwnerSubjectID          string     `json:"owner_subject_id"`
	ServerID                string     `json:"server_id"`
	ServiceID               string     `json:"service_id"`
	ServiceControlKey       string     `json:"service_control_key,omitempty"`
	ContainerID             string     `json:"container_id"`
	SourceRevision          string     `json:"source_revision,omitempty"`
	AdoptionID              string     `json:"adoption_id,omitempty"`
	SourceMode              string     `json:"source_mode,omitempty"`
	EpisodeID               string     `json:"episode_id"`
	Status                  string     `json:"status"`
	CauseClass              string     `json:"cause_class,omitempty"`
	ActionCardID            string     `json:"action_card_id,omitempty"`
	LastExecutionID         string     `json:"last_execution_id,omitempty"`
	RestartStartedAt        *time.Time `json:"restart_started_at,omitempty"`
	LastFunctionalCheckedAt *time.Time `json:"last_functional_checked_at,omitempty"`
	FunctionalCheckStatus   string     `json:"functional_check_status"`
	FreshnessStatus         string     `json:"freshness_status,omitempty"`
	ObservedAt              time.Time  `json:"observed_at"`
	OpenedAt                time.Time  `json:"opened_at"`
	UpdatedAt               time.Time  `json:"updated_at"`
	ClosedAt                *time.Time `json:"closed_at,omitempty"`
	// RestartFence is when the case last ended. It outlives a reopening, so a
	// restart prepared before it never runs again. See RestartObsolete.
	RestartFence                *time.Time              `json:"restart_fence,omitempty"`
	SignalCount                 int                     `json:"signal_count"`
	RecurrenceCount             int                     `json:"recurrence_count"`
	Reopened                    bool                    `json:"reopened"`
	ReadbackRequired            bool                    `json:"readback_required"`
	ReadbackReason              string                  `json:"readback_reason,omitempty"`
	PriorEpisodes               []EpisodeHistoryEntry   `json:"prior_episodes,omitempty"`
	CardVerdicts                map[string]*CardVerdict `json:"card_verdicts,omitempty"`
	Summary                     string                  `json:"summary,omitempty"`
	EscalationPending           bool                    `json:"escalation_pending,omitempty"`
	EscalationReason            string                  `json:"escalation_reason,omitempty"`
	EscalationActionCardID      string                  `json:"escalation_action_card_id,omitempty"`
	EscalationServiceControlKey string                  `json:"escalation_service_control_key,omitempty"`
	EscalationID                string                  `json:"escalation_id,omitempty"`
	// EffectStart is what a later functional check is held against.
	EffectStart *EffectStart `json:"effect_start,omitempty"`
}

// Active reports whether this incident is still open (not closed).
func (i *Incident) Active() bool {
	return i != nil && i.Status != StatusClosed
}

// Clone returns an isolated copy safe to hand back to callers.
func (i *Incident) Clone() *Incident {
	if i == nil {
		return nil
	}
	cp := *i
	if i.ClosedAt != nil {
		t := *i.ClosedAt
		cp.ClosedAt = &t
	}
	if i.RestartFence != nil {
		t := *i.RestartFence
		cp.RestartFence = &t
	}
	if i.RestartStartedAt != nil {
		t := *i.RestartStartedAt
		cp.RestartStartedAt = &t
	}
	if i.LastFunctionalCheckedAt != nil {
		t := *i.LastFunctionalCheckedAt
		cp.LastFunctionalCheckedAt = &t
	}
	if i.EffectStart != nil {
		start := *i.EffectStart
		cp.EffectStart = &start
	}
	if len(i.PriorEpisodes) > 0 {
		cp.PriorEpisodes = slices.Clone(i.PriorEpisodes)
	}
	if len(i.CardVerdicts) > 0 {
		cp.CardVerdicts = make(map[string]*CardVerdict, len(i.CardVerdicts))
		for k, v := range i.CardVerdicts {
			if v != nil {
				vcp := *v
				cp.CardVerdicts[k] = &vcp
			}
		}
	}
	return &cp
}

func (i *Incident) recordCardVerdict(cardID, executionID, status string, checkedAt time.Time) {
	cardID = strings.TrimSpace(cardID)
	if i == nil || cardID == "" || !isValidFunctionalCheckStatus(status) {
		return
	}
	if i.CardVerdicts == nil {
		i.CardVerdicts = make(map[string]*CardVerdict)
	}
	i.CardVerdicts[cardID] = &CardVerdict{
		ExecutionID:           strings.TrimSpace(executionID),
		FunctionalCheckStatus: status,
		CheckedAt:             checkedAt.UTC(),
	}
}

// FailureObservation describes one health or functional failure for an adopted
// Home Assistant service.
type FailureObservation struct {
	TenantID              string
	OwnerSubjectID        string
	ServerID              string
	ServiceID             string
	ServiceControlKey     string
	ContainerID           string
	SourceRevision        string
	AdoptionID            string
	SourceMode            string
	IncidentKey           string
	CauseClass            string
	FreshnessStatus       string
	FunctionalCheckStatus string
	ObservedAt            time.Time
	Summary               string
}

// ObserveResult is returned by ObserveFailure.
type ObserveResult struct {
	Disposition Disposition
	Incident    *Incident
}

// CardExecutionRef fences an incident transition to one exact episode, action
// card, and execution attempt.
type CardExecutionRef struct {
	EpisodeID   string
	CardID      string
	ExecutionID string
}

// ReadbackOutcome describes the measured state readback from Guard and/or the
// read-only Home Assistant functional check after a lost reply / unknown outcome.
type ReadbackOutcome struct {
	EpisodeID             string
	GuardState            string
	SettledCardID         string
	ExecutionID           string
	FunctionalCheckStatus string
	FunctionalCheckedAt   *time.Time
	ObservedAt            *time.Time
	Summary               string
	// Proof is what a passed check rests on. Without it nothing passes.
	Proof Proof
}

// FunctionalCheckUpdate describes a post-restart read-only functional check
// observation fenced to one episode/card/execution.
type FunctionalCheckUpdate struct {
	EpisodeID   string
	CardID      string
	ExecutionID string
	Status      string
	Summary     string
	CheckedAt   time.Time
	// Proof is what a passed check rests on. Without it nothing passes.
	Proof Proof
}

// SelfRecoveryCheck is a passed read-only functional check of an installation
// that recovered without a restart. It is fenced to one episode, to exactly the
// measured installation and to the last failure known when the check began.
type SelfRecoveryCheck struct {
	EpisodeID         string
	ContainerID       string
	SourceRevision    string
	AdoptionID        string
	FailureObservedAt time.Time
	Status            string
	Summary           string
	CheckedAt         time.Time
	// Proof is what a passed check rests on. Without it nothing passes.
	Proof Proof
}

// EscalationPendingUpdate records that an episode requires a Gateway K40
// escalation whose delivery is pending or failed so retries remain fail-closed
// until Gateway confirms the escalation.
type EscalationPendingUpdate struct {
	EpisodeID         string
	Reason            string
	ActionCardID      string
	ServiceControlKey string
	ObservedAt        time.Time
}

// EscalationDispatchedUpdate records that Gateway K40 confirmed an episode's
// escalation (201 Created or 200 OK idempotent replay).
type EscalationDispatchedUpdate struct {
	EpisodeID         string
	EscalationID      string
	ActionCardID      string
	ServiceControlKey string
	DispatchedAt      time.Time
}

// Store is the concurrency-safe persistence contract for adopted HA incidents.
type Store interface {
	Get(ctx context.Context, tenantID, incidentKey string) (*Incident, error)
	FindByActionCard(ctx context.Context, tenantID, cardID string) (*Incident, error)
	FindByServerService(ctx context.Context, tenantID, serverID, serviceID string) (*Incident, error)
	ObserveFailure(ctx context.Context, obs FailureObservation) (ObserveResult, error)
	BindActionCard(ctx context.Context, tenantID, incidentKey, episodeID, cardID string, now time.Time) (*Incident, error)
	MarkExecutionStarted(ctx context.Context, tenantID, incidentKey string, ref CardExecutionRef, startedAt time.Time) (*Incident, error)
	RecordRestartReceipt(ctx context.Context, tenantID, incidentKey string, check FunctionalCheckUpdate) (*Incident, error)
	RecordLostReply(ctx context.Context, tenantID, incidentKey string, ref CardExecutionRef, reason string, observedAt time.Time) (*Incident, error)
	SettleReadback(ctx context.Context, tenantID, incidentKey string, outcome ReadbackOutcome, now time.Time) (*Incident, error)
	ApplyFunctionalCheck(ctx context.Context, tenantID, incidentKey string, update FunctionalCheckUpdate) (*Incident, error)
	ResolveSelfRecovery(ctx context.Context, tenantID, incidentKey string, check SelfRecoveryCheck) (*Incident, error)
	RecordEffectStart(ctx context.Context, tenantID, incidentKey string, start EffectStart) (*Incident, error)
	MarkEscalationPending(ctx context.Context, tenantID, incidentKey string, update EscalationPendingUpdate) (*Incident, error)
	RecordEscalationDispatched(ctx context.Context, tenantID, incidentKey string, update EscalationDispatchedUpdate) (*Incident, error)
}

// CanonicalEscalationActionCardID returns the immutable actionCardId for an
// episode's Gateway K40 escalation. Once an episode has a pending or recorded
// escalation, or when the episode is a recurrence (whose escalation opens
// before any card exists), the same actionCardId (possibly empty) is reused
// across all dispatches so Gateway K40 replays idempotently without 409 conflict.
func CanonicalEscalationActionCardID(inc *Incident, candidateCardID string) string {
	if inc == nil {
		return strings.TrimSpace(candidateCardID)
	}
	if inc.EscalationPending || strings.TrimSpace(inc.EscalationID) != "" {
		return strings.TrimSpace(inc.EscalationActionCardID)
	}
	if inc.RecurrenceCount > 0 {
		return ""
	}
	return strings.TrimSpace(candidateCardID)
}

// CanonicalEscalationServiceControlKey returns the immutable serviceControlKey
// for an episode's Gateway K40 escalation.
func CanonicalEscalationServiceControlKey(inc *Incident, candidateKey string) string {
	if inc != nil {
		if k := strings.TrimSpace(inc.EscalationServiceControlKey); k != "" {
			return k
		}
		if k := strings.TrimSpace(inc.ServiceControlKey); k != "" {
			return k
		}
	}
	return strings.TrimSpace(candidateKey)
}

// AdoptedHAIncidentKey builds a deterministic, bounded (<=256 bytes) incident
// key tying the incident strictly to one server, service, and container.
func AdoptedHAIncidentKey(serverID, serviceID, containerID string) string {
	serverID = strings.TrimSpace(serverID)
	serviceID = strings.TrimSpace(serviceID)
	containerID = strings.TrimSpace(containerID)
	if serverID == "" || serviceID == "" {
		return ""
	}
	target := containerID
	if target == "" {
		target = serviceID
	}
	candidate := "adopted-ha:" + serverID + ":" + serviceID + ":" + target
	if len(candidate) <= 256 {
		return candidate
	}
	sum := sha256.Sum256([]byte(serverID + "\x00" + serviceID + "\x00" + containerID))
	return "adopted-ha:" + hex.EncodeToString(sum[:24])
}

// LookupTarget describes the expected ownership and installation identity when
// validating an adopted incident returned by a store lookup.
type LookupTarget struct {
	TenantID          string
	OwnerSubjectID    string
	ServerID          string
	ServiceID         string
	ServiceControlKey string
	ContainerID       string
	// ByServiceFallback marks a broad server+service fallback lookup where an
	// already-closed incident for a different container may be treated as absent
	// so a replacement container is not blocked. Any active incident for another
	// container still fails closed with ErrInstallationMismatch.
	ByServiceFallback bool
}

// ValidateLookupTarget verifies that inc belongs to target (exact tenant,
// owner, server, compatible canonical service/control-key identity, and
// container).
//
// It returns (false, nil) when inc is nil or when target.ByServiceFallback is
// true and inc is an already-closed incident for another container. Any real
// ownership, service/control-key, or container mismatch (including an active
// incident for another container) fails closed with ErrInstallationMismatch.
func ValidateLookupTarget(inc *Incident, target LookupTarget) (bool, error) {
	if inc == nil {
		return false, nil
	}
	tenantID := strings.TrimSpace(target.TenantID)
	ownerID := strings.TrimSpace(target.OwnerSubjectID)
	serverID := strings.TrimSpace(target.ServerID)
	if tenantID == "" || ownerID == "" || serverID == "" ||
		inc.TenantID != tenantID || inc.OwnerSubjectID != ownerID || inc.ServerID != serverID {
		return false, ErrInstallationMismatch
	}
	if !incidentMatchesServiceIdentity(inc, target.ServiceID, target.ServiceControlKey) {
		return false, ErrInstallationMismatch
	}
	containerID := strings.TrimSpace(target.ContainerID)
	incContainer := strings.TrimSpace(inc.ContainerID)
	if containerID != "" && incContainer != containerID {
		if target.ByServiceFallback && incContainer != "" && !inc.Active() {
			return false, nil
		}
		return false, ErrInstallationMismatch
	}
	return true, nil
}

func incidentMatchesServiceIdentity(inc *Incident, serviceID, controlKey string) bool {
	if inc == nil {
		return false
	}
	serviceID = strings.TrimSpace(serviceID)
	controlKey = strings.TrimSpace(controlKey)
	if serviceID == "" && controlKey == "" {
		return true
	}
	incService := strings.TrimSpace(inc.ServiceID)
	incControl := strings.TrimSpace(inc.ServiceControlKey)
	incEscControl := strings.TrimSpace(inc.EscalationServiceControlKey)

	// Every non-empty stored control key must agree with the target. When
	// serviceID matches incService directly, a stored control key may hold
	// either controlKey or the serviceID alias (or any control key when the
	// caller did not specify controlKey).
	matchesStoredControl := func(stored string) bool {
		if stored == "" {
			return true
		}
		if controlKey != "" {
			return stored == controlKey || (serviceID != "" && incService == serviceID && stored == serviceID)
		}
		return incService == serviceID || stored == serviceID
	}
	if !matchesStoredControl(incControl) || !matchesStoredControl(incEscControl) {
		return false
	}

	// Positively prove the incident belongs to the requested service or
	// control key (never accept empty stored identity or an unrelated
	// incService when stored control keys are absent).
	if serviceID != "" {
		if incService == serviceID {
			return true
		}
		if incService == "" {
			return incControl != "" || incEscControl != ""
		}
		return (controlKey != "" && incService == controlKey) ||
			incControl == serviceID ||
			incEscControl == serviceID
	}
	return incControl == controlKey || incEscControl == controlKey || incService == controlKey
}

// CheckInterventionAllowed enforces K37 and K39 before any new repair action
// card is created or started for an adopted HA incident.
func CheckInterventionAllowed(inc *Incident, candidateCardID string) error {
	if inc == nil {
		return nil
	}
	if inc.ReadbackRequired || inc.Status == StatusAwaitingReadback {
		return ErrReadbackRequired
	}
	if inc.Status == StatusClosed {
		return ErrIncidentClosed
	}
	candidateCardID = strings.TrimSpace(candidateCardID)
	if inc.ActionCardID != "" && candidateCardID != inc.ActionCardID {
		return ErrActionCardAlreadyBound
	}
	return nil
}

// CheckSelfRecoveryAllowed reports whether a passed functional check alone may
// close the case. Once a restart began, or while a readback or an escalation
// holds the case, only their own paths settle it. A card that is merely
// prepared does not stand in the way: see RestartObsolete.
func CheckSelfRecoveryAllowed(inc *Incident) error {
	switch {
	case inc == nil:
		return ErrIncidentNotFound
	case inc.Status == StatusClosed:
		return ErrIncidentClosed
	case inc.ReadbackRequired || inc.Status == StatusAwaitingReadback:
		return ErrReadbackRequired
	case inc.Status != StatusOpen || inc.LastExecutionID != "" || inc.RestartStartedAt != nil:
		return ErrExecutionMismatch
	case inc.EscalationPending || strings.TrimSpace(inc.EscalationID) != "":
		return ErrEscalated
	}
	return nil
}

// RestartObsolete reports that cardID was prepared for a case that ended before
// that restart ever began. The approval was given for a fault that is gone. That
// holds for a card the case never knew, and it still holds when a new failure
// reopens the case: the new episode needs a new card. Only a new card is ever
// bound to an active case. preparedAt is when the card was created, or zero
// while it does not exist yet.
func RestartObsolete(inc *Incident, cardID string, preparedAt time.Time) bool {
	cardID = strings.TrimSpace(cardID)
	if inc == nil || cardID == "" {
		return false
	}
	if inc.ActionCardID == cardID {
		return inc.Status == StatusClosed && inc.LastExecutionID == "" && inc.RestartStartedAt == nil
	}
	return inc.RestartFence != nil && !preparedAt.IsZero() && !preparedAt.After(*inc.RestartFence)
}

// fenceRestarts notes on a case that just ended when it did, by the clock of
// the store that also dates the cards.
func fenceRestarts(before, after *Incident, storeNow time.Time) {
	if !before.Active() || after.Active() || after.ClosedAt == nil {
		return
	}
	after.EffectStart = nil
	at := after.ClosedAt.UTC()
	if storeNow.After(at) {
		at = storeNow.UTC()
	}
	after.RestartFence = &at
}

func isValidFunctionalCheckStatus(v string) bool {
	switch v {
	case FunctionalCheckNotRun, FunctionalCheckPending, FunctionalCheckRunning,
		FunctionalCheckPassed, FunctionalCheckFailed, FunctionalCheckUnknown:
		return true
	default:
		return false
	}
}

func isValidCauseClass(v string) bool {
	switch v {
	case CauseHostFailure, CausePermissionMissing, CauseServiceFailure, CauseUnclearReply:
		return true
	default:
		return false
	}
}

func normalizeSummary(value string, maxLen int) string {
	s := strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}

func normalizeObservationInput(obs FailureObservation) (FailureObservation, string, string, string, error) {
	obs.TenantID = strings.TrimSpace(obs.TenantID)
	obs.OwnerSubjectID = strings.TrimSpace(obs.OwnerSubjectID)
	obs.ServerID = strings.TrimSpace(obs.ServerID)
	obs.ServiceID = strings.TrimSpace(obs.ServiceID)
	obs.ServiceControlKey = strings.TrimSpace(obs.ServiceControlKey)
	obs.ContainerID = strings.TrimSpace(obs.ContainerID)
	obs.SourceRevision = strings.TrimSpace(obs.SourceRevision)
	obs.AdoptionID = strings.TrimSpace(obs.AdoptionID)
	obs.SourceMode = strings.TrimSpace(obs.SourceMode)
	obs.FreshnessStatus = strings.TrimSpace(obs.FreshnessStatus)
	obs.IncidentKey = strings.TrimSpace(obs.IncidentKey)
	if obs.IncidentKey == "" {
		obs.IncidentKey = AdoptedHAIncidentKey(obs.ServerID, obs.ServiceID, obs.ContainerID)
	}
	if obs.TenantID == "" || obs.OwnerSubjectID == "" || obs.ServerID == "" || obs.ServiceID == "" ||
		obs.IncidentKey == "" || len(obs.IncidentKey) > 256 || obs.ObservedAt.IsZero() {
		return obs, "", "", "", ErrInvalidIncident
	}
	obs.ObservedAt = obs.ObservedAt.UTC()
	cause := strings.TrimSpace(obs.CauseClass)
	if !isValidCauseClass(cause) {
		cause = CauseServiceFailure
	}
	fc := strings.TrimSpace(obs.FunctionalCheckStatus)
	if !isValidFunctionalCheckStatus(fc) {
		fc = FunctionalCheckNotRun
	}
	summary := normalizeSummary(obs.Summary, 480)
	if summary == "" {
		summary = "Adopted Home Assistant health failure observed."
	}
	return obs, cause, fc, summary, nil
}

// applyObservation applies one FailureObservation to an existing (or nil)
// incident using pure, deterministic K37/K39 state transitions.
func applyObservation(existing *Incident, raw FailureObservation) (ObserveResult, error) {
	obs, cause, fc, summary, err := normalizeObservationInput(raw)
	if err != nil {
		return ObserveResult{}, err
	}
	if existing == nil {
		return openNewIncident(obs, cause, fc, summary), nil
	}
	if existing.Status != StatusClosed {
		return deduplicateActiveIncident(existing, obs, cause, summary), nil
	}
	// Cross-episode freshness fence: a stale failure sampled before or at the
	// prior closure instant must NEVER reopen a closed incident.
	if existing.ClosedAt != nil && !obs.ObservedAt.After(*existing.ClosedAt) {
		return ObserveResult{Disposition: DispositionStaleIgnored, Incident: existing.Clone()}, nil
	}
	return reopenClosedIncident(existing, obs, cause, fc, summary), nil
}

func openNewIncident(obs FailureObservation, cause, fc, summary string) ObserveResult {
	return ObserveResult{
		Disposition: DispositionOpened,
		Incident: &Incident{
			IncidentKey:           obs.IncidentKey,
			TenantID:              obs.TenantID,
			OwnerSubjectID:        obs.OwnerSubjectID,
			ServerID:              obs.ServerID,
			ServiceID:             obs.ServiceID,
			ServiceControlKey:     obs.ServiceControlKey,
			ContainerID:           obs.ContainerID,
			SourceRevision:        obs.SourceRevision,
			AdoptionID:            obs.AdoptionID,
			SourceMode:            obs.SourceMode,
			EpisodeID:             "ep-1",
			Status:                StatusOpen,
			CauseClass:            cause,
			FunctionalCheckStatus: fc,
			FreshnessStatus:       obs.FreshnessStatus,
			ObservedAt:            obs.ObservedAt,
			OpenedAt:              obs.ObservedAt,
			UpdatedAt:             obs.ObservedAt,
			SignalCount:           1,
			Summary:               summary,
		},
	}
}

func deduplicateActiveIncident(existing *Incident, obs FailureObservation, cause, summary string) ObserveResult {
	inc := existing.Clone()
	if obs.ObservedAt.Before(inc.ObservedAt) {
		// Stale out-of-order sample: ignore without rewinding state or bumping counts.
		return ObserveResult{Disposition: DispositionStaleIgnored, Incident: inc}
	}
	inc.SignalCount++
	inc.ObservedAt = obs.ObservedAt
	inc.UpdatedAt = obs.ObservedAt
	applyOptionalMetadata(inc, obs)
	if !inc.ReadbackRequired && isValidCauseClass(obs.CauseClass) {
		inc.CauseClass = cause
	}
	if obs.FunctionalCheckStatus != "" && isValidFunctionalCheckStatus(obs.FunctionalCheckStatus) && obs.FunctionalCheckStatus != FunctionalCheckPassed {
		inc.FunctionalCheckStatus = obs.FunctionalCheckStatus
	}
	inc.Summary = summary
	return ObserveResult{Disposition: DispositionDeduplicated, Incident: inc}
}

func reopenClosedIncident(existing *Incident, obs FailureObservation, cause, fc, summary string) ObserveResult {
	inc := existing.Clone()
	priorEntry := buildPriorEpisodeEntry(inc)
	inc.PriorEpisodes = append(inc.PriorEpisodes, priorEntry)
	if len(inc.PriorEpisodes) > MaxPriorEpisodes {
		inc.PriorEpisodes = inc.PriorEpisodes[len(inc.PriorEpisodes)-MaxPriorEpisodes:]
	}
	inc.RecurrenceCount++
	inc.Reopened = true
	inc.EpisodeID = "ep-" + strconv.Itoa(inc.RecurrenceCount+1)
	inc.Status = StatusOpen
	inc.CauseClass = cause
	inc.ActionCardID = ""
	inc.LastExecutionID = ""
	inc.RestartStartedAt = nil
	inc.LastFunctionalCheckedAt = nil
	inc.FunctionalCheckStatus = fc
	inc.FreshnessStatus = obs.FreshnessStatus
	inc.ObservedAt = obs.ObservedAt
	inc.OpenedAt = obs.ObservedAt
	inc.UpdatedAt = obs.ObservedAt
	inc.ClosedAt = nil
	inc.SignalCount = 1
	inc.ReadbackRequired = false
	inc.ReadbackReason = ""
	inc.EscalationPending = false
	inc.EscalationReason = ""
	inc.EscalationActionCardID = ""
	if obs.ServiceControlKey != "" {
		inc.ServiceControlKey = obs.ServiceControlKey
	}
	inc.EscalationServiceControlKey = strings.TrimSpace(inc.ServiceControlKey)
	inc.EscalationID = ""
	if obs.ContainerID != "" {
		inc.ContainerID = obs.ContainerID
	}
	applyOptionalMetadata(inc, obs)
	inc.Summary = summary
	return ObserveResult{Disposition: DispositionReopened, Incident: inc}
}

func buildPriorEpisodeEntry(inc *Incident) EpisodeHistoryEntry {
	entry := EpisodeHistoryEntry{
		EpisodeID:             inc.EpisodeID,
		IncidentKey:           inc.IncidentKey,
		ObservedAt:            inc.OpenedAt.UTC().Format(time.RFC3339Nano),
		CauseClass:            inc.CauseClass,
		FunctionalCheckStatus: inc.FunctionalCheckStatus,
		Summary:               normalizeSummary(inc.Summary, 400),
	}
	if entry.Summary == "" {
		entry.Summary = fmt.Sprintf("Closed episode %s", inc.EpisodeID)
	}
	if inc.ClosedAt != nil {
		entry.ResolvedAt = inc.ClosedAt.UTC().Format(time.RFC3339Nano)
	}
	// A card that was prepared but never ran is no action taken.
	if inc.ActionCardID != "" && !RestartObsolete(inc, inc.ActionCardID, time.Time{}) {
		entry.ActionTaken = "restart-service"
	}
	return entry
}

func applyOptionalMetadata(inc *Incident, obs FailureObservation) {
	if obs.ServiceControlKey != "" && inc.ServiceControlKey == "" {
		inc.ServiceControlKey = obs.ServiceControlKey
		if inc.RecurrenceCount > 0 && inc.EscalationServiceControlKey == "" {
			inc.EscalationServiceControlKey = obs.ServiceControlKey
		}
	}
	if obs.SourceRevision != "" {
		inc.SourceRevision = obs.SourceRevision
	}
	if obs.AdoptionID != "" {
		inc.AdoptionID = obs.AdoptionID
	}
	if obs.SourceMode != "" {
		inc.SourceMode = obs.SourceMode
	}
	if obs.FreshnessStatus != "" {
		inc.FreshnessStatus = obs.FreshnessStatus
	}
}

func checkEpisodeFence(existing *Incident, episodeID string, required bool) error {
	ep := strings.TrimSpace(episodeID)
	if ep == "" {
		if required {
			return ErrInvalidIncident
		}
		return nil
	}
	if ep != existing.EpisodeID {
		return ErrEpisodeMismatch
	}
	return nil
}

func checkActiveCardExecutionFence(existing *Incident, ref CardExecutionRef, requireBoundCard, requireBoundExec bool) error {
	if err := checkEpisodeFence(existing, ref.EpisodeID, true); err != nil {
		return err
	}
	cardID := strings.TrimSpace(ref.CardID)
	execID := strings.TrimSpace(ref.ExecutionID)
	if cardID == "" || execID == "" {
		return ErrInvalidIncident
	}
	if requireBoundCard && existing.ActionCardID == "" {
		return ErrActionCardMismatch
	}
	if existing.ActionCardID != "" && existing.ActionCardID != cardID {
		return ErrActionCardMismatch
	}
	if requireBoundExec && existing.LastExecutionID == "" {
		return ErrExecutionMismatch
	}
	if existing.LastExecutionID != "" && existing.LastExecutionID != execID {
		return ErrExecutionMismatch
	}
	return nil
}

func checkPostRestartFreshness(existing *Incident, observedAt time.Time) error {
	at := observedAt.UTC()
	if at.Before(existing.OpenedAt) {
		return ErrStaleEvidence
	}
	if !existing.ObservedAt.IsZero() && at.Before(existing.ObservedAt) {
		return ErrStaleEvidence
	}
	if existing.RestartStartedAt != nil && at.Before(*existing.RestartStartedAt) {
		return ErrStaleEvidence
	}
	if existing.LastFunctionalCheckedAt != nil && at.Before(*existing.LastFunctionalCheckedAt) {
		return ErrStaleEvidence
	}
	return nil
}

func applyBindActionCard(existing *Incident, episodeID, cardID string, now time.Time) (*Incident, error) {
	cardID = strings.TrimSpace(cardID)
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	if cardID == "" || now.IsZero() {
		return nil, ErrInvalidIncident
	}
	if err := checkEpisodeFence(existing, episodeID, true); err != nil {
		return nil, err
	}
	if err := CheckInterventionAllowed(existing, cardID); err != nil {
		return nil, err
	}
	inc := existing.Clone()
	inc.ActionCardID = cardID
	inc.UpdatedAt = now.UTC()
	return inc, nil
}

func applyMarkExecutionStarted(existing *Incident, ref CardExecutionRef, startedAt time.Time) (*Incident, error) {
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	cardID := strings.TrimSpace(ref.CardID)
	execID := strings.TrimSpace(ref.ExecutionID)
	if cardID == "" || execID == "" || startedAt.IsZero() {
		return nil, ErrInvalidIncident
	}
	if err := checkEpisodeFence(existing, ref.EpisodeID, true); err != nil {
		return nil, err
	}
	if err := CheckInterventionAllowed(existing, cardID); err != nil {
		return nil, err
	}
	if existing.LastExecutionID != "" && existing.LastExecutionID != execID {
		return nil, ErrExecutionMismatch
	}
	at := startedAt.UTC()
	if at.Before(existing.OpenedAt) {
		return nil, ErrStaleEvidence
	}
	if existing.RestartStartedAt != nil && at.Before(*existing.RestartStartedAt) {
		return nil, ErrStaleEvidence
	}
	inc := existing.Clone()
	inc.ActionCardID = cardID
	inc.LastExecutionID = execID
	inc.RestartStartedAt = &at
	inc.FunctionalCheckStatus = FunctionalCheckPending
	inc.UpdatedAt = at
	return inc, nil
}

func applyRestartReceipt(existing *Incident, check FunctionalCheckUpdate) (*Incident, error) {
	ref := CardExecutionRef{EpisodeID: check.EpisodeID, CardID: check.CardID, ExecutionID: check.ExecutionID}
	observedAt := check.CheckedAt
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	if observedAt.IsZero() {
		return nil, ErrInvalidIncident
	}
	if existing.ReadbackRequired || existing.Status == StatusAwaitingReadback {
		return nil, ErrReadbackRequired
	}
	if existing.Status == StatusClosed {
		return nil, ErrIncidentClosed
	}
	if err := checkActiveCardExecutionFence(existing, ref, true, false); err != nil {
		return nil, err
	}
	if err := checkPostRestartFreshness(existing, observedAt); err != nil {
		return nil, err
	}
	fc := strings.TrimSpace(check.Status)
	if !isValidFunctionalCheckStatus(fc) {
		fc = FunctionalCheckPending
	}
	at := observedAt.UTC()
	inc := existing.Clone()
	inc.ActionCardID = strings.TrimSpace(ref.CardID)
	inc.LastExecutionID = strings.TrimSpace(ref.ExecutionID)
	if inc.RestartStartedAt == nil {
		inc.RestartStartedAt = &at
	}
	recordedStatus := fc
	if fc == FunctionalCheckPassed && inc.EscalationPending {
		recordedStatus = FunctionalCheckPending
	}
	inc.FunctionalCheckStatus = recordedStatus
	inc.LastFunctionalCheckedAt = &at
	inc.recordCardVerdict(inc.ActionCardID, inc.LastExecutionID, recordedStatus, at)
	inc.UpdatedAt = at
	if clean := normalizeSummary(check.Summary, 480); clean != "" {
		inc.Summary = clean
	}
	// K39 / K41: never close an incident on a raw restart receipt alone,
	// and never close an episode while a Gateway K40 escalation is pending.
	if recordedStatus == FunctionalCheckPassed {
		inc.Status = StatusClosed
		inc.ClosedAt = &at
	} else {
		inc.Status = StatusAwaitingFunctionalCheck
		inc.ClosedAt = nil
	}
	return inc, nil
}

func applyLostReply(existing *Incident, ref CardExecutionRef, reason string, observedAt time.Time) (*Incident, error) {
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	if observedAt.IsZero() {
		return nil, ErrInvalidIncident
	}
	if existing.Status == StatusClosed {
		return nil, ErrIncidentClosed
	}
	// Only an already-started execution (MarkExecutionStarted recorded) can enter
	// awaiting_readback; never invent a start on an unsent card.
	if err := checkActiveCardExecutionFence(existing, ref, true, true); err != nil {
		return nil, err
	}
	if existing.RestartStartedAt == nil {
		return nil, ErrExecutionMismatch
	}
	at := observedAt.UTC()
	if at.Before(existing.OpenedAt) || at.Before(*existing.RestartStartedAt) {
		return nil, ErrStaleEvidence
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "service_action_unresolved"
	}
	inc := existing.Clone()
	inc.Status = StatusAwaitingReadback
	inc.ReadbackRequired = true
	inc.ReadbackReason = reason
	inc.CauseClass = CauseUnclearReply
	inc.ClosedAt = nil
	inc.UpdatedAt = at
	return inc, nil
}

func applySettleReadback(existing *Incident, outcome ReadbackOutcome, now time.Time) (*Incident, error) {
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	if now.IsZero() {
		return nil, ErrInvalidIncident
	}
	if existing.Status == StatusClosed {
		return nil, ErrIncidentClosed
	}
	ref := CardExecutionRef{
		EpisodeID:   outcome.EpisodeID,
		CardID:      outcome.SettledCardID,
		ExecutionID: outcome.ExecutionID,
	}
	if err := checkActiveCardExecutionFence(existing, ref, true, true); err != nil {
		return nil, err
	}
	at := now.UTC()
	if at.Before(existing.OpenedAt) || (existing.RestartStartedAt != nil && at.Before(*existing.RestartStartedAt)) {
		return nil, ErrStaleEvidence
	}
	if outcome.ObservedAt != nil {
		obsAt := outcome.ObservedAt.UTC()
		if obsAt.Before(existing.OpenedAt) || (existing.RestartStartedAt != nil && obsAt.Before(*existing.RestartStartedAt)) {
			return nil, ErrStaleEvidence
		}
	}
	inc := existing.Clone()
	inc.UpdatedAt = at
	if summary := normalizeSummary(outcome.Summary, 480); summary != "" {
		inc.Summary = summary
	}
	return transitionReadbackState(inc, outcome, at)
}

func transitionReadbackState(inc *Incident, outcome ReadbackOutcome, at time.Time) (*Incident, error) {
	fc := strings.TrimSpace(outcome.FunctionalCheckStatus)
	switch strings.TrimSpace(outcome.GuardState) {
	case ReadbackStateOpen:
		inc.Status = StatusAwaitingReadback
		inc.ReadbackRequired = true
		inc.ClosedAt = nil
		return inc, nil
	case ReadbackStateApplied:
		checkedAt := time.Time{}
		if outcome.FunctionalCheckedAt != nil && !outcome.FunctionalCheckedAt.IsZero() {
			if err := checkPostRestartFreshness(inc, *outcome.FunctionalCheckedAt); err != nil {
				return nil, err
			}
			checkedAt = outcome.FunctionalCheckedAt.UTC()
			inc.LastFunctionalCheckedAt = &checkedAt
		}
		inc.ReadbackRequired = false
		inc.ReadbackReason = ""
		inc.CauseClass = CauseServiceFailure
		if fc == FunctionalCheckPassed && isFreshFunctionalCheck(inc, outcome.FunctionalCheckedAt) && !inc.EscalationPending {
			closedAt := at
			if !checkedAt.IsZero() && checkedAt.After(closedAt) {
				closedAt = checkedAt
			}
			inc.FunctionalCheckStatus = FunctionalCheckPassed
			inc.recordCardVerdict(inc.ActionCardID, inc.LastExecutionID, FunctionalCheckPassed, checkedAt)
			inc.Status = StatusClosed
			inc.ClosedAt = &closedAt
			inc.UpdatedAt = closedAt
			return inc, nil
		}
		if isValidFunctionalCheckStatus(fc) && fc != FunctionalCheckPassed {
			inc.FunctionalCheckStatus = fc
		} else {
			inc.FunctionalCheckStatus = FunctionalCheckPending
		}
		if !checkedAt.IsZero() {
			inc.recordCardVerdict(inc.ActionCardID, inc.LastExecutionID, inc.FunctionalCheckStatus, checkedAt)
		}
		inc.Status = StatusAwaitingFunctionalCheck
		inc.ClosedAt = nil
		return inc, nil
	case ReadbackStateNotApplied, ReadbackStateFailed, ReadbackStateUnverified:
		inc.ReadbackRequired = false
		inc.ReadbackReason = ""
		inc.CauseClass = CauseServiceFailure
		inc.Status = StatusOpen
		inc.ClosedAt = nil
		inc.ActionCardID = ""
		inc.LastExecutionID = ""
		inc.RestartStartedAt = nil
		inc.LastFunctionalCheckedAt = nil
		return inc, nil
	default:
		return nil, ErrInvalidIncident
	}
}

func isFreshFunctionalCheck(inc *Incident, checkedAt *time.Time) bool {
	if checkedAt == nil || checkedAt.IsZero() {
		return false
	}
	return checkPostRestartFreshness(inc, *checkedAt) == nil
}

func applyFunctionalCheck(existing *Incident, update FunctionalCheckUpdate) (*Incident, error) {
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	fc := strings.TrimSpace(update.Status)
	if !isValidFunctionalCheckStatus(fc) || update.CheckedAt.IsZero() {
		return nil, ErrInvalidIncident
	}
	if existing.ReadbackRequired || existing.Status == StatusAwaitingReadback {
		return nil, ErrReadbackRequired
	}
	if existing.Status == StatusClosed {
		return nil, ErrIncidentClosed
	}
	ref := CardExecutionRef{
		EpisodeID:   update.EpisodeID,
		CardID:      update.CardID,
		ExecutionID: update.ExecutionID,
	}
	if err := checkActiveCardExecutionFence(existing, ref, true, true); err != nil {
		return nil, err
	}
	if err := checkPostRestartFreshness(existing, update.CheckedAt); err != nil {
		return nil, err
	}
	at := update.CheckedAt.UTC()
	inc := existing.Clone()
	recordedStatus := fc
	if fc == FunctionalCheckPassed && inc.EscalationPending {
		recordedStatus = FunctionalCheckPending
	}
	inc.FunctionalCheckStatus = recordedStatus
	inc.LastFunctionalCheckedAt = &at
	inc.recordCardVerdict(inc.ActionCardID, inc.LastExecutionID, recordedStatus, at)
	inc.UpdatedAt = at
	if clean := normalizeSummary(update.Summary, 480); clean != "" {
		inc.Summary = clean
	}
	if recordedStatus == FunctionalCheckPassed {
		inc.Status = StatusClosed
		inc.ClosedAt = &at
	} else {
		inc.Status = StatusAwaitingFunctionalCheck
		inc.ClosedAt = nil
	}
	return inc, nil
}

// applySelfRecovery closes a case without a restart. Every fence runs under the
// row lock, so a failure, card start or escalation that arrives while the check
// runs keeps the case open.
func applySelfRecovery(existing *Incident, check SelfRecoveryCheck) (*Incident, error) {
	if err := CheckSelfRecoveryAllowed(existing); err != nil {
		return nil, err
	}
	if check.Status != FunctionalCheckPassed || check.CheckedAt.IsZero() || check.ContainerID == "" {
		return nil, ErrInvalidIncident
	}
	if err := checkEpisodeFence(existing, check.EpisodeID, true); err != nil {
		return nil, err
	}
	if check.ContainerID != existing.ContainerID || check.SourceRevision != existing.SourceRevision || check.AdoptionID != existing.AdoptionID {
		return nil, ErrInstallationMismatch
	}
	at := check.CheckedAt.UTC()
	if !check.FailureObservedAt.Equal(existing.ObservedAt) || !at.After(existing.ObservedAt) {
		return nil, ErrStaleEvidence
	}
	if err := checkPostRestartFreshness(existing, at); err != nil {
		return nil, err
	}
	inc := existing.Clone()
	inc.FunctionalCheckStatus = FunctionalCheckPassed
	inc.LastFunctionalCheckedAt = &at
	inc.Status = StatusClosed
	inc.ClosedAt = &at
	if at.After(inc.UpdatedAt) {
		inc.UpdatedAt = at
	}
	if clean := normalizeSummary(check.Summary, 480); clean != "" {
		inc.Summary = clean
	}
	return inc, nil
}

func applyMarkEscalationPending(existing *Incident, update EscalationPendingUpdate) (*Incident, error) {
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	if update.ObservedAt.IsZero() {
		return nil, ErrInvalidIncident
	}
	if existing.Status == StatusClosed {
		return nil, ErrIncidentClosed
	}
	if err := checkEpisodeFence(existing, update.EpisodeID, true); err != nil {
		return nil, err
	}
	inc := existing.Clone()
	inc.EscalationActionCardID = CanonicalEscalationActionCardID(existing, update.ActionCardID)
	inc.EscalationServiceControlKey = CanonicalEscalationServiceControlKey(existing, update.ServiceControlKey)
	inc.EscalationPending = true
	if r := strings.TrimSpace(update.Reason); r != "" {
		inc.EscalationReason = r
	}
	at := update.ObservedAt.UTC()
	if at.After(inc.UpdatedAt) {
		inc.UpdatedAt = at
	}
	return inc, nil
}

func applyRecordEscalationDispatched(existing *Incident, update EscalationDispatchedUpdate) (*Incident, error) {
	if existing == nil {
		return nil, ErrIncidentNotFound
	}
	escID := strings.TrimSpace(update.EscalationID)
	if escID == "" || update.DispatchedAt.IsZero() {
		return nil, ErrInvalidIncident
	}
	if err := checkEpisodeFence(existing, update.EpisodeID, true); err != nil {
		return nil, err
	}
	inc := existing.Clone()
	inc.EscalationActionCardID = CanonicalEscalationActionCardID(existing, update.ActionCardID)
	inc.EscalationServiceControlKey = CanonicalEscalationServiceControlKey(existing, update.ServiceControlKey)
	inc.EscalationPending = false
	inc.EscalationID = escID
	at := update.DispatchedAt.UTC()
	if at.After(inc.UpdatedAt) {
		inc.UpdatedAt = at
	}
	return inc, nil
}
