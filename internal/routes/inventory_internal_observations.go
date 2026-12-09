package routes

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

// The private Cloud reads of what Homelab already observes about the owner's
// servers: active alerts, domain and certificate expiry, drive health and the
// open Guard security findings. They sit next to /runtime/backups and
// /runtime/updates, behind the same servicecall boundary (serveCloudRead) and
// the same owner-scoped collection policy (ownerInventoryReadPolicy): the
// owner's server collection is authorized first, and every source row is kept
// only when it belongs to one of the owner's own servers.
//
// They are projections only. Each reads the store or in-memory state the
// owner-facing monitoring routes read (the alert engine, the domain monitor's
// recorded evidence, the drive health snapshots, the Guard findings ledger);
// none starts a probe, a collection, a repair or any other operation on a
// node, and none writes. A source that is not configured or cannot be read
// answers the surface's error envelope (503), never an empty list.

const (
	// runtimeAlertsLimit bounds the alerts read; the newest are kept.
	runtimeAlertsLimit = 100
	// runtimeSecurityFindingsLimit is the findings ledger window per Guard,
	// the same bound the owner's findings read uses.
	runtimeSecurityFindingsLimit = 200
	runtimeSecurityReported      = "reported"
)

var (
	runtimeAlertsSurface = cloudReadSurface{
		errorPrefix: "homelab.runtime_alerts.", unavailableReason: "runtime_alerts_unavailable",
		title: "Runtime alerts unavailable", body: "Homelab Runtime could not resolve these alerts safely.",
	}
	runtimeDomainsSurface = cloudReadSurface{
		errorPrefix: "homelab.runtime_domains.", unavailableReason: "runtime_domains_unavailable",
		title: "Runtime domains unavailable", body: "Homelab Runtime could not resolve these domain observations safely.",
	}
	runtimeDriveHealthSurface = cloudReadSurface{
		errorPrefix: "homelab.runtime_drive_health.", unavailableReason: "runtime_drive_health_unavailable",
		title: "Drive health unavailable", body: "Homelab Runtime could not resolve this drive health safely.",
	}
	runtimeSecuritySurface = cloudReadSurface{
		errorPrefix: "homelab.runtime_security.", unavailableReason: "runtime_security_unavailable",
		title: "Security findings unavailable", body: "Homelab Runtime could not resolve these security findings safely.",
	}
)

// ownerServerRows authorizes the owner's server collection and returns all of
// its rows with the policy-issued scope.
func (h inventoryHandlers) ownerServerRows(ctx context.Context, scope inventoryScope) (*inventoryApplication, controlplane.InventoryReadScope, []controlplane.ServerRuntime, error) {
	app := h.ownerReadApplication()
	readScope, err := app.authorize(ctx, scope, InventoryActionRead, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		return nil, controlplane.InventoryReadScope{}, nil, err
	}
	servers, err := allInventoryServerRows(ctx, app.read, readScope)
	if err != nil {
		return nil, controlplane.InventoryReadScope{}, nil, inventoryStoreError(err)
	}
	return app, readScope, servers, nil
}

// ---------------------------------------------------------------------------
// GET /api/v1/internal/runtime/alerts
// ---------------------------------------------------------------------------

// runtimeAlert is one firing alert of the monitoring alert engine on one of
// the owner's servers. Value is absent when the last evaluation was not a
// finite number. MessageCode is the stable code of the rule's message, so
// Cloud can localise it (the value fills it); absent for a rule without one.
type runtimeAlert struct {
	ServerID    string     `json:"server_id"`
	Rule        string     `json:"rule"`
	Severity    string     `json:"severity"`
	Message     string     `json:"message"`
	MessageCode string     `json:"message_code,omitempty"`
	Value       *float64   `json:"value,omitempty"`
	ActiveSince *time.Time `json:"active_since,omitempty"`
	FiredAt     time.Time  `json:"fired_at"`
}

type runtimeAlerts struct {
	runtimeMonitoringEnvelope
	// Alerts are the firing alerts, newest first, at most runtimeAlertsLimit.
	Alerts []runtimeAlert `json:"alerts"`
}

func (h inventoryHandlers) httpInternalRuntimeAlerts(e *httpx.Event) error {
	return h.serveCloudRead(e, runtimeAlertsSurface, h.serveRuntimeAlerts)
}

func (h inventoryHandlers) serveRuntimeAlerts(e *httpx.Event, ctx context.Context, scope inventoryScope) {
	if h.alerts == nil {
		_ = runtimeAlertsSurface.deny(e, http.StatusServiceUnavailable, runtimeAlertsSurface.unavailableReason, true,
			"Retry after the Homelab Runtime alert engine is available.")
		return
	}
	app, readScope, servers, err := h.ownerServerRows(ctx, scope)
	if err != nil {
		h.writeCloudReadError(e, runtimeAlertsSurface, err)
		return
	}
	// The alert engine names a server by its server ID or, for samples labelled
	// by the reporting agent, by its Guard (worker) ID. Host names are not
	// matched: they are not unique across servers.
	owned := make(map[string]string, 2*len(servers))
	for _, server := range servers {
		id := strings.TrimSpace(server.ID)
		if id == "" {
			continue
		}
		owned[id] = id
		if worker := strings.TrimSpace(server.WorkerID); worker != "" {
			owned[worker] = id
		}
	}
	// The same tenant selection as the owner's alert read (alertStatesForCaller).
	var states []monitoring.AlertState
	if tenantguard.Active() {
		states = h.alerts.ActiveAlertsForTenant(ctx, readScope.TenantID())
	} else {
		states = h.alerts.ActiveAlerts()
	}
	response := runtimeAlerts{runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(app.now()), Alerts: []runtimeAlert{}}
	for _, state := range states {
		serverID, ok := owned[strings.TrimSpace(state.ServerID)]
		if !ok || !state.Active || state.FiredAt == nil {
			continue
		}
		alert := runtimeAlert{
			ServerID: serverID, Rule: safeLabel(state.Rule.Name, 128), Severity: safeState(state.Rule.Severity, "unknown"),
			Message: alertMessage(state.Rule.Message, state.Value), MessageCode: safeReasonToken(state.Rule.MessageCode),
			FiredAt: state.FiredAt.UTC(),
		}
		if !math.IsNaN(state.Value) && !math.IsInf(state.Value, 0) {
			value := state.Value
			alert.Value = &value
		}
		if state.ActiveSince != nil {
			since := state.ActiveSince.UTC()
			alert.ActiveSince = &since
		}
		response.Alerts = append(response.Alerts, alert)
	}
	sort.SliceStable(response.Alerts, func(i, j int) bool {
		a, b := response.Alerts[i], response.Alerts[j]
		if !a.FiredAt.Equal(b.FiredAt) {
			return a.FiredAt.After(b.FiredAt)
		}
		if a.ServerID != b.ServerID {
			return a.ServerID < b.ServerID
		}
		return a.Rule < b.Rule
	})
	if len(response.Alerts) > runtimeAlertsLimit {
		response.Alerts = response.Alerts[:runtimeAlertsLimit]
	}
	_ = e.JSON(http.StatusOK, response)
}

// alertMessage renders the rule's Go-style message template (`%v` is the
// evaluated value, `%%` a literal percent sign) as one bounded line.
func alertMessage(template string, value float64) string {
	const literalPercent = "\x00"
	text := strings.ReplaceAll(template, "%%", literalPercent)
	text = strings.ReplaceAll(text, "%v", fmt.Sprint(value))
	text = strings.ReplaceAll(text, literalPercent, "%")
	return boundedSingleLine(text, 512)
}

// ---------------------------------------------------------------------------
// GET /api/v1/internal/runtime/domains
// ---------------------------------------------------------------------------

// runtimeDomainExpiry is the recorded expiry evidence of a registration or a
// certificate. State is known or unknown (with a reason code); Freshness is
// fresh, stale or unknown. RemainingSeconds is computed at the read and is
// negative once the expiry has passed.
type runtimeDomainExpiry struct {
	State            string     `json:"state"`
	Freshness        string     `json:"freshness"`
	ReasonCode       string     `json:"reason_code,omitempty"`
	ExpiresAt        *time.Time `json:"expires_at,omitempty"`
	RemainingSeconds *int64     `json:"remaining_seconds,omitempty"`
}

type runtimeDomainTLS struct {
	runtimeDomainExpiry
	Issuer string `json:"issuer,omitempty"`
	Valid  *bool  `json:"valid,omitempty"`
}

// runtimeDomainCondition is a condition episode of the domain monitor: kind
// names the channel (for example registration_expiring, tls_expiring,
// dns_drift), state is active or resolved.
type runtimeDomainCondition struct {
	Kind            string    `json:"kind"`
	Severity        string    `json:"severity"`
	State           string    `json:"state"`
	FirstDetectedAt time.Time `json:"first_detected_at"`
}

type runtimeDomain struct {
	// ID is the monitor's opaque target ID: one domain can be served on
	// several servers or ports.
	ID           string                   `json:"id"`
	Domain       string                   `json:"domain"`
	ServerID     string                   `json:"server_id"`
	Registration runtimeDomainExpiry      `json:"registration"`
	TLS          runtimeDomainTLS         `json:"tls"`
	Conditions   []runtimeDomainCondition `json:"conditions"`
}

type runtimeDomains struct {
	runtimeMonitoringEnvelope
	Domains []runtimeDomain `json:"domains"`
}

func (h inventoryHandlers) httpInternalRuntimeDomains(e *httpx.Event) error {
	return h.serveCloudRead(e, runtimeDomainsSurface, h.serveRuntimeDomains)
}

func (h inventoryHandlers) serveRuntimeDomains(e *httpx.Event, ctx context.Context, scope inventoryScope) {
	if h.domains == nil {
		_ = runtimeDomainsSurface.deny(e, http.StatusServiceUnavailable, runtimeDomainsSurface.unavailableReason, true,
			"Retry after the Homelab Runtime domain monitor is available.")
		return
	}
	app := h.ownerReadApplication()
	readScope, err := app.authorize(ctx, scope, InventoryActionRead, controlplane.InventoryReadTargetServerCollection, "")
	if err != nil {
		h.writeCloudReadError(e, runtimeDomainsSurface, err)
		return
	}
	now := app.now().UTC()
	// The report is the owner's own domains: its targets come from the stacks
	// and servers of that owner, and it reads recorded evidence without
	// probing anything.
	report, err := h.domains.Report(ctx, stackrouting.Principal{
		TenantID: readScope.TenantID(), OwnerSubjectID: strings.TrimSpace(scope.ownerID),
	}, "", "", now)
	if err != nil || report == nil {
		_ = runtimeDomainsSurface.deny(e, http.StatusServiceUnavailable, runtimeDomainsSurface.unavailableReason, true,
			"Retry after the Homelab Runtime domain observations are available.")
		return
	}
	response := runtimeDomains{runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(now), Domains: make([]runtimeDomain, 0, len(report.Domains))}
	for _, row := range report.Domains {
		domain := runtimeDomain{
			ID: safeLabel(row.ID, 128), Domain: safeLabel(row.Domain, 253), ServerID: safeLabel(row.ServerID, 256),
			Registration: runtimeDomainExpiryFrom(row.Registration),
			TLS: runtimeDomainTLS{
				runtimeDomainExpiry: runtimeDomainExpiryFrom(row.TLS.ExpiryEvidence),
				Issuer:              safeLabel(row.TLS.Issuer, 256), Valid: row.TLS.Valid,
			},
			Conditions: make([]runtimeDomainCondition, 0, len(row.Conditions)),
		}
		for _, condition := range row.Conditions {
			domain.Conditions = append(domain.Conditions, runtimeDomainCondition{
				Kind: safeState(condition.Kind, "unknown"), Severity: safeState(condition.Severity, "unknown"),
				State: safeState(condition.State, "unknown"), FirstDetectedAt: condition.FirstDetectedAt.UTC(),
			})
		}
		response.Domains = append(response.Domains, domain)
	}
	_ = e.JSON(http.StatusOK, response)
}

func runtimeDomainExpiryFrom(evidence stackrouting.ExpiryEvidence) runtimeDomainExpiry {
	out := runtimeDomainExpiry{
		State: safeState(evidence.State, "unknown"), Freshness: safeState(evidence.Freshness, "unknown"),
		ReasonCode: safeReasonToken(evidence.ReasonCode), RemainingSeconds: evidence.RemainingSeconds,
	}
	if evidence.ExpiresAt != nil {
		expires := evidence.ExpiresAt.UTC()
		out.ExpiresAt = &expires
	}
	return out
}

// ---------------------------------------------------------------------------
// GET /api/v1/internal/runtime/drive-health
// ---------------------------------------------------------------------------

type runtimeDrive struct {
	DriveID string `json:"drive_id"`
	// Health is the drive's judged health; ObservationStatus says whether the
	// last reading is usable (for example observed, stale, disconnected).
	Health            string `json:"health"`
	ObservationStatus string `json:"observation_status"`
}

// runtimeDriveAlert is one unresolved drive health condition. DriveID is
// absent for a condition of the whole collection. Code names the observed
// condition; MessageCode and RecommendedStepCode name the English message and
// step texts, so Cloud can localise them. Each code is absent when its stored
// text is not one of the drive condition texts; the text is always sent.
type runtimeDriveAlert struct {
	DriveID             string    `json:"drive_id,omitempty"`
	Severity            string    `json:"severity"`
	Code                string    `json:"code"`
	Message             string    `json:"message"`
	MessageCode         string    `json:"message_code,omitempty"`
	RecommendedStep     string    `json:"recommended_step"`
	RecommendedStepCode string    `json:"recommended_step_code,omitempty"`
	FirstSeenAt         time.Time `json:"first_seen_at"`
}

type runtimeDriveHealthServer struct {
	ServerID string `json:"server_id"`
	// CollectionStatus is the Guard's drive collection status; `missing` with
	// reason `no_observation` when the server never reported drive health.
	CollectionStatus  string              `json:"collection_status"`
	CollectionReason  string              `json:"collection_reason,omitempty"`
	LastAttemptAt     *time.Time          `json:"last_attempt_at,omitempty"`
	InventoryComplete bool                `json:"inventory_complete"`
	Drives            []runtimeDrive      `json:"drives"`
	Alerts            []runtimeDriveAlert `json:"alerts"`
}

type runtimeDriveHealth struct {
	runtimeMonitoringEnvelope
	Servers []runtimeDriveHealthServer `json:"servers"`
}

func (h inventoryHandlers) httpInternalRuntimeDriveHealth(e *httpx.Event) error {
	return h.serveCloudRead(e, runtimeDriveHealthSurface, h.serveRuntimeDriveHealth)
}

func (h inventoryHandlers) serveRuntimeDriveHealth(e *httpx.Event, ctx context.Context, scope inventoryScope) {
	if h.driveHealth == nil || h.driveHealth.Store == nil {
		_ = runtimeDriveHealthSurface.deny(e, http.StatusServiceUnavailable, runtimeDriveHealthSurface.unavailableReason, true,
			"Retry after the Homelab Runtime drive health store is available.")
		return
	}
	app, readScope, servers, err := h.ownerServerRows(ctx, scope)
	if err != nil {
		h.writeCloudReadError(e, runtimeDriveHealthSurface, err)
		return
	}
	queryCtx, cancel := defaultMonitoringQueryPolicy().context(ctx)
	defer cancel()
	// The stored snapshots as they are: the drive health service ages stale
	// evidence in its own background loop, so this read writes nothing.
	states, err := h.driveHealth.Store.List(queryCtx, readScope.TenantID(), "")
	if err != nil {
		_ = runtimeDriveHealthSurface.deny(e, http.StatusServiceUnavailable, runtimeDriveHealthSurface.unavailableReason, true,
			"Retry after the Homelab Runtime drive health store is available.")
		return
	}
	byServer := make(map[string]monitoring.DriveServerState, len(states))
	for _, state := range states {
		byServer[strings.TrimSpace(state.ServerID)] = state
	}
	response := runtimeDriveHealth{runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(app.now()), Servers: make([]runtimeDriveHealthServer, 0, len(servers))}
	for _, server := range servers {
		id := strings.TrimSpace(server.ID)
		if id == "" {
			continue
		}
		state, ok := byServer[id]
		if !ok {
			response.Servers = append(response.Servers, runtimeDriveHealthServer{
				ServerID: safeLabel(id, 256), CollectionStatus: "missing", CollectionReason: "no_observation",
				Drives: []runtimeDrive{}, Alerts: []runtimeDriveAlert{},
			})
			continue
		}
		response.Servers = append(response.Servers, runtimeDriveHealthServerFrom(id, state))
	}
	_ = e.JSON(http.StatusOK, response)
}

func runtimeDriveHealthServerFrom(serverID string, state monitoring.DriveServerState) runtimeDriveHealthServer {
	out := runtimeDriveHealthServer{
		ServerID: safeLabel(serverID, 256), CollectionStatus: safeState(state.CollectionStatus, "unknown"),
		CollectionReason: safeReasonToken(state.CollectionReason), InventoryComplete: state.InventoryComplete,
		Drives: make([]runtimeDrive, 0, len(state.Drives)), Alerts: []runtimeDriveAlert{},
	}
	if !state.LastAttemptAt.IsZero() {
		attempted := state.LastAttemptAt.UTC()
		out.LastAttemptAt = &attempted
	}
	out.Alerts = appendRuntimeDriveAlerts(out.Alerts, "", state.Alerts)
	for _, drive := range state.Drives {
		driveID := safeLabel(drive.DriveID, 128)
		out.Drives = append(out.Drives, runtimeDrive{
			DriveID: driveID, Health: safeState(drive.Health, "unknown"),
			ObservationStatus: safeState(drive.ObservationStatus, "unknown"),
		})
		out.Alerts = appendRuntimeDriveAlerts(out.Alerts, driveID, drive.Alerts)
	}
	return out
}

// appendRuntimeDriveAlerts keeps the unresolved alerts. Their evidence map
// (device paths, raw readings) is not projected.
func appendRuntimeDriveAlerts(out []runtimeDriveAlert, driveID string, alerts []monitoring.DriveAlert) []runtimeDriveAlert {
	for _, alert := range alerts {
		if alert.ResolvedAt != nil {
			continue
		}
		out = append(out, runtimeDriveAlert{
			DriveID: driveID, Severity: safeState(alert.Severity, "unknown"), Code: safeState(alert.Code, "unknown"),
			Message: boundedSingleLine(alert.Message, 512), MessageCode: alert.MessageCode(),
			RecommendedStep: boundedSingleLine(alert.RecommendedStep, 512), RecommendedStepCode: alert.RecommendedStepCode(),
			FirstSeenAt: alert.FirstSeenAt.UTC(),
		})
	}
	return out
}

// ---------------------------------------------------------------------------
// GET /api/v1/internal/runtime/security
// ---------------------------------------------------------------------------

// runtimeSecurityFinding is one open finding of the Guard's findings ledger.
// The finding's expected and observed texts are not projected: they are the
// node's own free text, which the evidence only clips, never redacts.
type runtimeSecurityFinding struct {
	Key        string    `json:"key"`
	Scope      string    `json:"scope"`
	Severity   string    `json:"severity"`
	State      string    `json:"state"`
	ReasonCode string    `json:"reason_code,omitempty"`
	OpenedAt   time.Time `json:"opened_at"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

type runtimeSecurityServer struct {
	ServerID string `json:"server_id"`
	// State is the judged host security posture of the Guard's current
	// evidence (compliant, drifted, exception_only or unknown). Unknown
	// carries a reason code: no_guard, posture_unavailable or the posture's
	// own. An empty findings list alone never means the host is secure.
	State      string     `json:"state"`
	ReasonCode string     `json:"reason_code,omitempty"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	// Findings are the open findings of the ledger, newest first; empty
	// without a Guard.
	Findings []runtimeSecurityFinding `json:"findings"`
}

type runtimeSecurity struct {
	runtimeMonitoringEnvelope
	Servers []runtimeSecurityServer `json:"servers"`
}

func (h inventoryHandlers) httpInternalRuntimeSecurity(e *httpx.Event) error {
	return h.serveCloudRead(e, runtimeSecuritySurface, h.serveRuntimeSecurity)
}

func (h inventoryHandlers) serveRuntimeSecurity(e *httpx.Event, ctx context.Context, scope inventoryScope) {
	if h.posture == nil {
		_ = runtimeSecuritySurface.deny(e, http.StatusServiceUnavailable, runtimeSecuritySurface.unavailableReason, true,
			"Retry after the Homelab Runtime security posture is available.")
		return
	}
	app, readScope, servers, err := h.ownerServerRows(ctx, scope)
	if err != nil {
		h.writeCloudReadError(e, runtimeSecuritySurface, err)
		return
	}
	tenantID := readScope.TenantID()
	views, viewErr := h.posture.Views(ctx, tenantID)
	postureReadable := viewErr == nil
	response := runtimeSecurity{runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(app.now()), Servers: make([]runtimeSecurityServer, 0, len(servers))}
	for _, server := range servers {
		workerID := strings.TrimSpace(server.WorkerID)
		item := runtimeSecurityServer{ServerID: safeLabel(server.ID, 256), State: guardposture.SecurityUnknown, Findings: []runtimeSecurityFinding{}}
		if workerID == "" {
			item.ReasonCode = "no_guard"
			response.Servers = append(response.Servers, item)
			continue
		}
		if postureReadable {
			view, ok := views[workerID]
			if !ok {
				view = h.posture.View(nil)
			}
			item.State = safeState(view.Security.State, guardposture.SecurityUnknown)
			item.ReasonCode = safeReasonToken(view.Security.ReasonCode)
			if view.Security.ObservedAt != nil {
				observed := view.Security.ObservedAt.UTC()
				item.ObservedAt = &observed
			}
		} else {
			item.ReasonCode = "posture_unavailable"
		}
		records, findingsErr := h.posture.Findings(ctx, tenantID, workerID, runtimeSecurityFindingsLimit)
		if findingsErr != nil {
			_ = runtimeSecuritySurface.deny(e, http.StatusServiceUnavailable, runtimeSecuritySurface.unavailableReason, true,
				"Retry after the Homelab Runtime security findings are available.")
			return
		}
		for _, record := range records {
			if record.ResolvedAt != nil {
				continue
			}
			item.Findings = append(item.Findings, runtimeSecurityFinding{
				Key: safeLabel(record.Key, 128), Scope: safeState(record.Scope, "unknown"),
				Severity: safeState(record.Severity, "unknown"), State: safeState(record.State, "unknown"),
				ReasonCode: safeReasonToken(record.ReasonCode), OpenedAt: record.OpenedAt.UTC(), LastSeenAt: record.LastSeenAt.UTC(),
			})
		}
		sort.SliceStable(item.Findings, func(i, j int) bool { return item.Findings[i].OpenedAt.After(item.Findings[j].OpenedAt) })
		response.Servers = append(response.Servers, item)
	}
	_ = e.JSON(http.StatusOK, response)
}
