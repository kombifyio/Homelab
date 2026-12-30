package signals

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/incidents"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const (
	// Closed server connection statuses matching kombify-AI-Platform#8059.
	ConnectionConnected    = "connected"
	ConnectionDegraded     = "degraded"
	ConnectionDisconnected = "disconnected"
	ConnectionOffline      = "offline"
	ConnectionStale        = "stale"

	// Closed freshness statuses matching kombify-AI-Platform#8059.
	FreshnessFresh   = "fresh"
	FreshnessStale   = "stale"
	FreshnessExpired = "expired"
	FreshnessUnknown = "unknown"

	// AlertRuleAdoptedHAIncident routes adopted Home Assistant failure signals
	// to Homelab's adopted-HA remediation policy in Emit so the governed action
	// card is created atomically when consent, freshness, and readback admit it.
	AlertRuleAdoptedHAIncident = "adopted-ha-incident"

	// Closed consent / readback error codes matching kombify-AI-Platform#8059 & #7263.
	ErrorCodeConsentMissing          = "adoption_consent_missing"
	ErrorCodeConsentSuperseded       = "adoption_consent_superseded"
	ErrorCodeServiceActionUnresolved = "service_action_unresolved"
	ErrorCodeOutcomeUnknown          = "outcome_unknown"

	maxSummaryBytes             = 8000
	maxPriorEpisodeSummaryBytes = 2000
	maxReasonCodes              = 16
	maxReasonCodeBytes          = 128
)

var (
	// ErrNotAdoptedHomeAssistant refuses binding native or unverified services
	// through the adopted Home Assistant signal binding path.
	ErrNotAdoptedHomeAssistant = errors.New("ril signals: service is not a verified adopted Home Assistant installation")
	adoptedContainerIDPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// AdoptedHAIdentity is the verified identity and consent posture extracted from
// an adopted Home Assistant ServiceRuntime. It carries no tokens or secrets.
type AdoptedHAIdentity struct {
	AdoptionID           string
	ServiceID            string
	ServerID             string
	ContainerID          string
	SourceRevision       string
	SourceMode           string
	ConsentDigest        string
	ConsentAllowsRestart bool
}

// ExtractAdoptedHAIdentity verifies that service is a live, verified in-place
// adopted Home Assistant installation and reads its exact identity and
// household owner consent posture without modifying or elevating anything.
// Native StackKits services are rejected with ErrNotAdoptedHomeAssistant.
func ExtractAdoptedHAIdentity(service *controlplane.ServiceRuntime, tenantID, ownerID string) (AdoptedHAIdentity, error) {
	if service == nil || service.ManagementState != "managed" || service.Metadata == nil {
		return AdoptedHAIdentity{}, ErrNotAdoptedHomeAssistant
	}
	rawAdoption, err := json.Marshal(service.Metadata["application_adoption"])
	if err != nil {
		return AdoptedHAIdentity{}, ErrNotAdoptedHomeAssistant
	}
	var evidence stackkitcommand.ApplicationEvidence
	if json.Unmarshal(rawAdoption, &evidence) != nil ||
		evidence.ProfileRef != stackkitcommand.HomeAssistantAdoptionProfile ||
		evidence.Status != "verified" {
		return AdoptedHAIdentity{}, ErrNotAdoptedHomeAssistant
	}
	containerID := strings.TrimSpace(jobs.ApplicationContainerIdentity(service))
	if !adoptedContainerIDPattern.MatchString(containerID) {
		return AdoptedHAIdentity{}, ErrNotAdoptedHomeAssistant
	}
	sourceRevision := strings.TrimSpace(evidence.Source.Revision)
	if sourceRevision == "" {
		return AdoptedHAIdentity{}, ErrNotAdoptedHomeAssistant
	}
	adoptionID, _ := service.Metadata["application_adoption_job_id"].(string)
	adoptionID = strings.TrimSpace(adoptionID)
	if adoptionID == "" {
		adoptionID = strings.TrimSpace(evidence.PlanDigest)
	}
	sourceMode := strings.TrimSpace(evidence.Mode)
	if sourceMode == "" {
		sourceMode = "adopt_in_place"
	}
	var consentDigest string
	if consent := jobs.ServiceApplicationConsent(service); consent != nil {
		consentDigest = strings.TrimSpace(consent.Digest)
	}
	allowsRestart := jobs.ApplicationConsentAllows(service, strings.TrimSpace(tenantID), strings.TrimSpace(ownerID), "restart")
	return AdoptedHAIdentity{
		AdoptionID:           adoptionID,
		ServiceID:            strings.TrimSpace(service.ID),
		ServerID:             strings.TrimSpace(service.ServerID),
		ContainerID:          containerID,
		SourceRevision:       sourceRevision,
		SourceMode:           sourceMode,
		ConsentDigest:        consentDigest,
		ConsentAllowsRestart: allowsRestart,
	}, nil
}

func normalizeServerConnectionState(raw string) string {
	switch s := strings.ToLower(strings.TrimSpace(raw)); s {
	case ConnectionConnected, ConnectionDegraded, ConnectionDisconnected, ConnectionOffline, ConnectionStale:
		return s
	default:
		return ConnectionOffline
	}
}

func latestObservationTime(server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime) time.Time {
	if service != nil && service.ObservedAt != nil && !service.ObservedAt.IsZero() {
		return service.ObservedAt.UTC()
	}
	if server != nil && server.LastHeartbeatAt != nil && !server.LastHeartbeatAt.IsZero() {
		return server.LastHeartbeatAt.UTC()
	}
	return time.Time{}
}

func metadataRevisionMatchesServer(server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime) bool {
	if server == nil || server.InventoryRevision <= 0 || service == nil || service.Metadata == nil {
		return false
	}
	raw, ok := service.Metadata["inventory_revision"]
	if !ok || raw == nil {
		return false
	}
	parsed, valid := parseStrictPositiveInt64(raw)
	return valid && parsed == server.InventoryRevision
}

func parseStrictPositiveInt64(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, v > 0
	case int:
		return int64(v), v > 0
	case int32:
		return int64(v), v > 0
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 || math.Trunc(v) != v || v > float64(math.MaxInt64) {
			return 0, false
		}
		return int64(v), true
	case json.Number:
		return parseStrictPositiveInt64String(v.String())
	case string:
		return parseStrictPositiveInt64String(v)
	default:
		return 0, false
	}
}

func parseStrictPositiveInt64String(raw string) (int64, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || parsed <= 0 {
		return 0, false
	}
	return parsed, true
}

func freshnessOfTimestamp(now time.Time, sample *time.Time) string {
	if sample == nil || sample.IsZero() {
		return FreshnessUnknown
	}
	age := now.Sub(sample.UTC())
	switch {
	case age < -2*time.Second:
		return FreshnessUnknown
	case age <= runtimehealth.FreshHeartbeatWindow:
		return FreshnessFresh
	case age <= 3*runtimehealth.FreshHeartbeatWindow:
		return FreshnessStale
	default:
		return FreshnessExpired
	}
}

// worstFreshness returns the stricter (less fresh) of two freshness states so a
// stale/expired/unknown server heartbeat is NEVER masked by a recent service
// timestamp (or vice versa).
func worstFreshness(a, b string) string {
	rank := map[string]int{
		FreshnessFresh:   0,
		FreshnessUnknown: 1,
		FreshnessStale:   2,
		FreshnessExpired: 3,
	}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// EvaluateServerFreshness computes the canonical connection status, freshness
// status, and latest observation timestamp from server and service runtime
// state at trusted UTC instant now. Both server.LastHeartbeatAt and
// service.ObservedAt must be explicitly fresh (and inventory_revision matching
// when present) for freshness to be "fresh".
func EvaluateServerFreshness(server *controlplane.ServerRuntime, service *controlplane.ServiceRuntime, now time.Time) (connStatus, freshness string, observedAt time.Time) {
	now = now.UTC()
	if server == nil {
		return ConnectionOffline, FreshnessUnknown, time.Time{}
	}
	connStatus = normalizeServerConnectionState(server.ConnectionState)
	observedAt = latestObservationTime(server, service)

	if connStatus == ConnectionOffline || connStatus == ConnectionDisconnected {
		return connStatus, offlineFreshness(now, observedAt), observedAt
	}
	if connStatus == ConnectionStale {
		return ConnectionStale, FreshnessStale, observedAt
	}
	var serviceObservedAt *time.Time
	if service != nil {
		serviceObservedAt = service.ObservedAt
	}
	heartbeatFreshness := freshnessOfTimestamp(now, server.LastHeartbeatAt)
	serviceFreshness := freshnessOfTimestamp(now, serviceObservedAt)
	freshness = worstFreshness(heartbeatFreshness, serviceFreshness)
	if !metadataRevisionMatchesServer(server, service) {
		freshness = worstFreshness(freshness, FreshnessStale)
	}
	if freshness == FreshnessStale || freshness == FreshnessExpired {
		connStatus = ConnectionStale
	}
	return connStatus, freshness, observedAt
}

func offlineFreshness(now, sampleAt time.Time) string {
	if sampleAt.IsZero() {
		return FreshnessUnknown
	}
	if now.Sub(sampleAt) > 3*runtimehealth.FreshHeartbeatWindow {
		return FreshnessExpired
	}
	return FreshnessStale
}

// AdoptedHAIncidentSignalInput holds all verified runtime facts required to
// construct a fail-closed RIL incident signal for an adopted Home Assistant
// service.
type AdoptedHAIncidentSignalInput struct {
	TenantID              string
	OwnerSubjectID        string
	Server                *controlplane.ServerRuntime
	Service               *controlplane.ServiceRuntime
	Incident              *incidents.Incident
	FunctionalCheckStatus string
	ConsentSuperseded     bool
	UnresolvedOutcome     bool
	UnresolvedReason      string
	Title                 string
	Summary               string
	Severity              Severity
	TraceID               string
	AuditID               string
	Now                   time.Time
}

// BuildAdoptedHAIncidentObservation constructs a normalized Observation and
// wire Envelope bound to the exact adopted Home Assistant identity, freshness
// metadata, consent posture, lost-reply readback lock, and deduplicated
// incident recurrence history.
//
// Invariants:
//   - Fails closed with ErrNotAdoptedHomeAssistant for native StackKits services.
//   - Preserves #7263 consent enforcement: missing or superseded consent sets
//     causeClass="permission_missing", repairRefusal="permission",
//     requiresHumanApproval=true, and leaves repairAction empty.
//   - Lost-reply / unknown outcome sets causeClass="unclear_reply",
//     requiresHumanApproval=true, and leaves repairAction empty (blocks blind retry).
//   - Offline/disconnected/stale host sets causeClass="host_failure",
//     requiresHumanApproval=true, and leaves repairAction empty.
//   - Never claims repairAction="restart-service" unless concrete failure
//     evidence is present AND host is fresh/reachable AND consent allows restart.
type adoptedHAClassification struct {
	causeClass            string
	errorCode             string
	reasonCodes           []string
	repairRefusal         string
	repairAction          string
	requiresHumanApproval bool
}

func resolveIncidentKeyAndEpisode(identity AdoptedHAIdentity, inc *incidents.Incident) (string, string) {
	episodeID := "ep-1"
	if inc != nil {
		if ep := strings.TrimSpace(inc.EpisodeID); ep != "" {
			episodeID = ep
		}
		if key := strings.TrimSpace(inc.IncidentKey); key != "" {
			return key, episodeID
		}
	}
	return incidents.AdoptedHAIncidentKey(identity.ServerID, identity.ServiceID, identity.ContainerID), episodeID
}

func resolveFunctionalCheck(requested string, inc *incidents.Incident) string {
	if fc := strings.TrimSpace(requested); isValidFunctionalCheck(fc) {
		return fc
	}
	if inc != nil && isValidFunctionalCheck(inc.FunctionalCheckStatus) {
		return inc.FunctionalCheckStatus
	}
	return incidents.FunctionalCheckNotRun
}

func classifyAdoptedHAIncident(input AdoptedHAIncidentSignalInput, identity AdoptedHAIdentity, connStatus, freshness, serviceHealth, fc string) adoptedHAClassification {
	unresolved := input.UnresolvedOutcome || (input.Incident != nil && (input.Incident.ReadbackRequired || input.Incident.Status == incidents.StatusAwaitingReadback))
	// Fail closed: require explicit FreshnessFresh AND connected/degraded host
	// before allowing service_failure / restart-service. Unknown, stale, or
	// expired freshness always classifies as host_failure and blocks restart.
	hostUnavailable := connStatus == ConnectionOffline || connStatus == ConnectionDisconnected || connStatus == ConnectionStale ||
		freshness != FreshnessFresh

	switch {
	case unresolved:
		code := firstNonEmpty(input.UnresolvedReason, incidentReadbackReason(input.Incident), ErrorCodeServiceActionUnresolved)
		return adoptedHAClassification{
			causeClass:            incidents.CauseUnclearReply,
			errorCode:             code,
			reasonCodes:           []string{code, ErrorCodeOutcomeUnknown},
			requiresHumanApproval: true,
		}
	case input.ConsentSuperseded:
		return adoptedHAClassification{
			causeClass:            incidents.CausePermissionMissing,
			repairRefusal:         RepairRefusedPermission,
			errorCode:             ErrorCodeConsentSuperseded,
			reasonCodes:           []string{ErrorCodeConsentSuperseded},
			requiresHumanApproval: true,
		}
	case !identity.ConsentAllowsRestart || identity.ConsentDigest == "":
		return adoptedHAClassification{
			causeClass:            incidents.CausePermissionMissing,
			repairRefusal:         RepairRefusedPermission,
			errorCode:             ErrorCodeConsentMissing,
			reasonCodes:           []string{ErrorCodeConsentMissing},
			requiresHumanApproval: true,
		}
	case hostUnavailable:
		code := hostUnavailableErrorCode(connStatus, freshness)
		return adoptedHAClassification{
			causeClass:            incidents.CauseHostFailure,
			errorCode:             code,
			reasonCodes:           []string{code},
			requiresHumanApproval: true,
		}
	default:
		if isConcreteServiceFailure(serviceHealth, fc) {
			reason := "service_unhealthy"
			if fc == incidents.FunctionalCheckFailed {
				reason = "functional_check_failed"
			}
			return adoptedHAClassification{
				causeClass:            incidents.CauseServiceFailure,
				reasonCodes:           []string{reason},
				repairAction:          "restart-service",
				requiresHumanApproval: false,
			}
		}
		return adoptedHAClassification{
			causeClass:            incidents.CauseServiceFailure,
			requiresHumanApproval: true,
		}
	}
}

func incidentReadbackReason(inc *incidents.Incident) string {
	if inc == nil {
		return ""
	}
	return inc.ReadbackReason
}

func hostUnavailableErrorCode(connStatus, freshness string) string {
	if connStatus == ConnectionOffline || connStatus == ConnectionDisconnected || connStatus == ConnectionStale {
		return "server_connection_" + connStatus
	}
	return "server_connection_" + freshness
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func BuildAdoptedHAIncidentObservation(input AdoptedHAIncidentSignalInput) (Observation, Envelope, error) {
	if input.Server == nil || input.Service == nil {
		return Observation{}, Envelope{}, ErrInvalidSignal
	}
	if input.Now.IsZero() || input.Now.Location() != time.UTC {
		return Observation{}, Envelope{}, fmt.Errorf("%w: UTC timestamp required", ErrInvalidSignal)
	}
	tenantID := firstNonEmpty(input.TenantID, input.Server.TenantID)
	ownerID := firstNonEmpty(input.OwnerSubjectID, input.Server.OwnerSubjectID)
	if input.Service.ServerID != input.Server.ID || input.Service.TenantID != tenantID {
		return Observation{}, Envelope{}, ErrServerUnauthorized
	}

	identity, err := ExtractAdoptedHAIdentity(input.Service, tenantID, ownerID)
	if err != nil {
		return Observation{}, Envelope{}, err
	}

	connStatus, freshness, observedAt := EvaluateServerFreshness(input.Server, input.Service, input.Now)
	incidentKey, episodeID := resolveIncidentKeyAndEpisode(identity, input.Incident)
	fc := resolveFunctionalCheck(input.FunctionalCheckStatus, input.Incident)
	serviceHealth := normalizedServiceHealth(input.Service)
	cls := classifyAdoptedHAIncident(input, identity, connStatus, freshness, serviceHealth, fc)

	severity := input.Severity
	if severity == "" {
		severity = SeverityHigh
	}
	title := firstNonEmpty(input.Title, "Adopted Home Assistant incident")
	incidentSummary := ""
	if input.Incident != nil {
		incidentSummary = input.Incident.Summary
	}
	summary := firstNonEmpty(
		input.Summary,
		incidentSummary,
		formatAdoptedHASummary(identity, cls.causeClass, serviceHealth, freshness, observedAt),
	)

	dedupeDigest := sha256.Sum256([]byte(strings.Join([]string{
		tenantID, identity.ServerID, incidentKey, episodeID, cls.causeClass,
	}, "\x00")))
	dedupeHex := hex.EncodeToString(dedupeDigest[:16])

	adopted := true
	requiresHuman := cls.requiresHumanApproval
	obs := Observation{
		TenantID:               tenantID,
		UserID:                 ownerID,
		ServerID:               identity.ServerID,
		ServiceID:              identity.ServiceID,
		DedupeKey:              "adopted-ha:" + dedupeHex,
		Source:                 SourceHealth,
		Severity:               severity,
		TraceID:                firstNonEmpty(input.TraceID, "ril-adopted-ha-trace:"+dedupeHex),
		AuditID:                firstNonEmpty(input.AuditID, "ril-adopted-ha-audit:"+dedupeHex),
		ReceivedAt:             input.Now.UTC(),
		AlertRule:              AlertRuleAdoptedHAIncident,
		Title:                  title,
		Summary:                summary,
		ServerConnectionStatus: connStatus,
		ServerFreshness:        freshness,
		FreshnessStatus:        freshness,
		ServiceHealth:          serviceHealth,
		AdoptedService:         &adopted,
		AdoptionID:             identity.AdoptionID,
		SourceMode:             identity.SourceMode,
		ContainerID:            identity.ContainerID,
		SourceRevision:         identity.SourceRevision,
		IncidentKey:            incidentKey,
		CauseClass:             cls.causeClass,
		RepairRefusal:          cls.repairRefusal,
		ErrorCode:              cls.errorCode,
		ReasonCodes:            dedupeStrings(cls.reasonCodes),
		FunctionalCheckStatus:  fc,
		RepairAction:           cls.repairAction,
		RequiresHumanApproval:  &requiresHuman,
	}
	if !observedAt.IsZero() {
		at := observedAt.UTC()
		obs.ObservedAt = &at
	}
	attachIncidentRecurrence(&obs, input.Incident)
	return normalizeObservation(obs)
}

func attachIncidentRecurrence(obs *Observation, inc *incidents.Incident) {
	if inc == nil {
		return
	}
	obs.RecurrenceCount = inc.RecurrenceCount
	obs.Reopened = inc.Reopened
	if len(inc.PriorEpisodes) > 0 {
		obs.PriorEpisodes = append([]incidents.EpisodeHistoryEntry(nil), inc.PriorEpisodes...)
		obs.PriorEpisodeSummary = inc.PriorEpisodes[len(inc.PriorEpisodes)-1].Summary
	}
}

func isConcreteServiceFailure(serviceHealth, functionalCheckStatus string) bool {
	if functionalCheckStatus == incidents.FunctionalCheckFailed {
		return true
	}
	switch serviceHealth {
	case "unhealthy", "degraded", "stopped", "failed", "exited", "crashed", "down", "error", "dead", "restarting", "oom_killed":
		return true
	default:
		return false
	}
}

func isValidConnectionStatus(v string) bool {
	switch v {
	case ConnectionConnected, ConnectionDegraded, ConnectionDisconnected, ConnectionOffline, ConnectionStale:
		return true
	default:
		return false
	}
}

func isValidFreshnessStatus(v string) bool {
	switch v {
	case FreshnessFresh, FreshnessStale, FreshnessExpired, FreshnessUnknown:
		return true
	default:
		return false
	}
}

func isValidCauseClass(v string) bool {
	switch v {
	case incidents.CauseHostFailure, incidents.CausePermissionMissing, incidents.CauseServiceFailure, incidents.CauseUnclearReply:
		return true
	default:
		return false
	}
}

func isValidFunctionalCheck(v string) bool {
	switch v {
	case incidents.FunctionalCheckNotRun, incidents.FunctionalCheckPending, incidents.FunctionalCheckRunning,
		incidents.FunctionalCheckPassed, incidents.FunctionalCheckFailed, incidents.FunctionalCheckUnknown:
		return true
	default:
		return false
	}
}

func dedupeStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, raw := range values {
		v := strings.TrimSpace(raw)
		if v == "" || len(v) > maxReasonCodeBytes {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
		if len(out) >= maxReasonCodes {
			break
		}
	}
	return out
}

func truncateText(value string, maxLen int) string {
	v := strings.TrimSpace(value)
	if len(v) <= maxLen {
		return v
	}
	return strings.TrimSpace(v[:maxLen])
}

func applyAdoptedHAEnvelopeFields(envelope *Envelope, input Observation) {
	if envelope == nil {
		return
	}
	applyAdoptedHAFreshnessAndIdentity(envelope, input)
	applyAdoptedHACauseAndPolicy(envelope, input)
	applyAdoptedHARecurrenceFields(envelope, input)
}

func formatAdoptedHASummary(identity AdoptedHAIdentity, causeClass, serviceHealth, freshness string, observedAt time.Time) string {
	obsText := "unknown"
	if !observedAt.IsZero() {
		obsText = observedAt.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf(
		"Adopted Home Assistant (%s, adoption_id=%s, source_mode=%s) reported %s (health=%s, freshness=%s, observed_at=%s).",
		identity.ServiceID, identity.AdoptionID, identity.SourceMode, causeClass, serviceHealth, freshness, obsText,
	)
}

func applyAdoptedHAFreshnessAndIdentity(envelope *Envelope, input Observation) {
	envelope.Summary = truncateText(input.Summary, maxSummaryBytes)
	if conn := strings.ToLower(strings.TrimSpace(input.ServerConnectionStatus)); isValidConnectionStatus(conn) {
		envelope.ServerConnectionStatus = conn
	}
	freshness := firstNonEmpty(strings.ToLower(strings.TrimSpace(input.ServerFreshness)), strings.ToLower(strings.TrimSpace(input.FreshnessStatus)))
	if isValidFreshnessStatus(freshness) {
		envelope.ServerFreshness = freshness
	}
	envelope.ServiceHealth = truncateText(input.ServiceHealth, 64)
	if input.AdoptedService != nil {
		v := *input.AdoptedService
		envelope.AdoptedService = &v
	}
	envelope.ContainerID = truncateText(input.ContainerID, 256)
	envelope.SourceRevision = truncateText(input.SourceRevision, 128)
	envelope.IncidentKey = truncateText(input.IncidentKey, 256)
}

func applyAdoptedHACauseAndPolicy(envelope *Envelope, input Observation) {
	if cause := strings.ToLower(strings.TrimSpace(input.CauseClass)); isValidCauseClass(cause) {
		envelope.CauseClass = cause
	}
	envelope.RepairRefusal = truncateText(input.RepairRefusal, 64)
	envelope.ErrorCode = truncateText(input.ErrorCode, 128)
	envelope.ReasonCodes = dedupeStrings(input.ReasonCodes)
	if fc := strings.ToLower(strings.TrimSpace(input.FunctionalCheckStatus)); isValidFunctionalCheck(fc) {
		envelope.FunctionalCheckStatus = fc
	}
	envelope.RepairAction = truncateText(input.RepairAction, 64)
	if input.RequiresHumanApproval != nil {
		v := *input.RequiresHumanApproval
		envelope.RequiresHumanApproval = &v
	}
}

func applyAdoptedHARecurrenceFields(envelope *Envelope, input Observation) {
	if input.RecurrenceCount > 0 {
		envelope.RecurrenceCount = min(input.RecurrenceCount, 1000)
	}
	envelope.Reopened = input.Reopened
	envelope.PriorEpisodeSummary = truncateText(input.PriorEpisodeSummary, maxPriorEpisodeSummaryBytes)
	if len(input.PriorEpisodes) > 0 {
		episodes := input.PriorEpisodes
		if len(episodes) > incidents.MaxPriorEpisodes {
			episodes = episodes[len(episodes)-incidents.MaxPriorEpisodes:]
		}
		envelope.PriorEpisodes = append([]incidents.EpisodeHistoryEntry(nil), episodes...)
	}
}
