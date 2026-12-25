package monitoring

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
)

// AlertRule defines a PromQL-based alerting rule.
type AlertRule struct {
	Name     string            `json:"name"`
	Expr     string            `json:"expr"`     // PromQL expression that fires when result > 0
	For      time.Duration     `json:"for"`      // How long condition must hold before firing
	Severity string            `json:"severity"` // info, warning, critical
	Labels   map[string]string `json:"labels,omitempty"`
	Message  string            `json:"message"` // Go-style message template (use %v for value)
	// MessageCode is the stable, language-neutral code of Message, so a reader
	// can localise the alert; the evaluated value is the alert's own value.
	MessageCode string `json:"message_code,omitempty"`
}

const containerDownRule = "ContainerDown"

var measuredContainerName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

// ContainerAlertName is the measured container for a ContainerDown alert.
// It identifies an incident on one server, never a service to operate on.
func ContainerAlertName(rule string, values map[string]string) string {
	if rule != containerDownRule {
		return ""
	}
	name := values["container_name"]
	if !measuredContainerName.MatchString(name) {
		return ""
	}
	return name
}

// AlertStateKey isolates pending windows and firing episodes. Only the
// container rule has multiple independent subjects on the same server.
type AlertStateKey struct {
	TenantID      string
	ServerID      string
	RuleName      string
	ContainerName string
}

// AlertState tracks the current state of one alert rule instance.
type AlertState struct {
	TenantID    string            `json:"tenant_id,omitempty"`
	ServerID    string            `json:"server_id,omitempty"`
	Rule        AlertRule         `json:"rule"`
	Labels      map[string]string `json:"labels,omitempty"`
	Active      bool              `json:"active"`       // Currently firing or pending
	Value       float64           `json:"value"`        // Last evaluated value
	ActiveSince *time.Time        `json:"active_since"` // When condition first became true
	FiredAt     *time.Time        `json:"fired_at"`     // When alert was actually sent (after For duration)
	LastEval    time.Time         `json:"last_eval"`
	// Private state, never part of API responses or metric labels.
	pending  map[string][]Alert
	revision int64
}

// Key is shared by the engine and its durable and in-memory stores.
func (s AlertState) Key() AlertStateKey {
	return AlertStateKey{
		TenantID: strings.TrimSpace(s.TenantID), ServerID: strings.TrimSpace(s.ServerID),
		RuleName: strings.TrimSpace(s.Rule.Name), ContainerName: ContainerAlertName(s.Rule.Name, s.Labels),
	}
}

// EffectiveLabels returns the merged labels for this alert state, combining
// static rule labels with propagated PromQL sample labels.
func (s AlertState) EffectiveLabels() map[string]string {
	if len(s.Labels) == 0 && len(s.Rule.Labels) == 0 && s.TenantID == "" && s.ServerID == "" {
		return nil
	}
	merged := make(map[string]string, len(s.Rule.Labels)+len(s.Labels)+2)
	for k, v := range s.Labels {
		merged[k] = v
	}
	for k, v := range s.Rule.Labels {
		if s.Rule.Name == containerDownRule && k == "container_name" {
			continue
		}
		merged[k] = v
	}
	if s.TenantID != "" {
		if _, ok := merged["tenant_id"]; !ok {
			merged["tenant_id"] = s.TenantID
		}
	}
	return merged
}

// AlertStateStore persists AlertEngine states per AlertStateKey
// under forced tenant RLS.
type AlertStateStore interface {
	ListKnownTenants(ctx context.Context) ([]string, error)
	LoadActiveStatesForTenant(ctx context.Context, tenantID string) ([]AlertState, error)
	UpsertState(ctx context.Context, state AlertState) error
}

// SetSuppression installs the check that freezes the alerts of a server for
// as long as it answers true (the owner's maintenance window): no alert of
// that server starts, fires or resolves while it holds. Nil removes it.
func (e *AlertEngine) SetSuppression(suppressed func(ctx context.Context, tenantID, serverID string, at time.Time) bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.suppressed = suppressed
}

func (e *AlertEngine) isSuppressed(ctx context.Context, key AlertStateKey, at time.Time) bool {
	return e.suppressed != nil && key.TenantID != "" && key.ServerID != "" && e.suppressed(ctx, key.TenantID, key.ServerID, at)
}

// AlertEngine evaluates PromQL alert rules against the active monitoring backend
// on a schedule.
type AlertEngine struct {
	backend         MetricsQueryBackend
	notifier        Notifier
	outboxes        map[string]Notifier
	store           AlertStateStore
	rules           []AlertRule
	rulesByName     map[string]AlertRule
	states          map[AlertStateKey]*AlertState
	hydratedTenants map[string]bool
	startupHydrated bool
	suppressed      func(ctx context.Context, tenantID, serverID string, at time.Time) bool
	interval        time.Duration
	logger          *slog.Logger
	mu              sync.RWMutex
}

// AlertEngineConfig configures the alert evaluation engine.
type AlertEngineConfig struct {
	// Outboxes have stable names and idempotent enqueue keys. A delivery
	// can be retried if the process stops between enqueue and acknowledgement.
	Outboxes []Notifier
	Interval time.Duration // Evaluation interval (default: 30s)
	Logger   *slog.Logger
	Store    AlertStateStore
}

// NewAlertEngine creates an alert engine that evaluates rules against the
// currently configured monitoring query backend.
func NewAlertEngine(backend MetricsQueryBackend, notifier Notifier, rules []AlertRule, cfg AlertEngineConfig) *AlertEngine {
	if cfg.Interval <= 0 {
		cfg.Interval = 30 * time.Second
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	rulesCopy := make([]AlertRule, len(rules))
	rulesByName := make(map[string]AlertRule, len(rules))
	for i, r := range rules {
		rulesCopy[i] = cloneAlertRule(r)
		rulesByName[r.Name] = rulesCopy[i]
	}

	outboxes := make(map[string]Notifier, len(cfg.Outboxes))
	for _, outbox := range cfg.Outboxes {
		outboxes[outbox.Name()] = outbox
	}
	return &AlertEngine{
		backend:         backend,
		notifier:        notifier,
		outboxes:        outboxes,
		store:           cfg.Store,
		rules:           rulesCopy,
		rulesByName:     rulesByName,
		states:          make(map[AlertStateKey]*AlertState, len(rules)),
		hydratedTenants: make(map[string]bool),
		interval:        cfg.Interval,
		logger:          cfg.Logger,
	}
}

// DefaultAlertRules returns built-in alert rules for common infrastructure conditions.
func DefaultAlertRules() []AlertRule {
	return DefaultAlertRulesForOutboxRetention(serverregistry.DefaultOutboxRetention)
}

// DefaultAlertRulesForOutboxRetention returns built-in alert rules with the
// server_registry_outbox prune-stall threshold aligned to the active outbox
// retention window.
func DefaultAlertRulesForOutboxRetention(outboxRetention time.Duration) []AlertRule {
	stallThreshold, stallLabel := outboxPruneStallThreshold(outboxRetention)
	return []AlertRule{
		{
			Name:        "HighCPU",
			Expr:        `node_cpu_usage_percent{core="total"} > 90`,
			For:         5 * time.Minute,
			Severity:    "critical",
			Message:     "CPU usage above 90%% on agent",
			MessageCode: "high_cpu",
		},
		{
			Name:        "LowMemory",
			Expr:        `(node_memory_available_bytes / node_memory_total_bytes) * 100 < 10`,
			For:         5 * time.Minute,
			Severity:    "critical",
			Message:     "Available memory below 10%%",
			MessageCode: "low_memory",
		},
		{
			Name:        "DiskFull",
			Expr:        `node_disk_usage_percent > 90`,
			For:         0,
			Severity:    "warning",
			Message:     "Disk usage above 90%%",
			MessageCode: "disk_full",
		},
		{
			Name:        containerDownRule,
			Expr:        `container_running == 0`,
			For:         1 * time.Minute,
			Severity:    "warning",
			Message:     "Container is not running",
			MessageCode: "container_down",
		},
		{
			// server_registry_outbox is bounded by the registry sweeper's
			// retention prune; a growing estimate means the prune is not
			// keeping up with accepted revisions.
			Name:        "ServerRegistryOutboxBacklog",
			Expr:        `server_registry_outbox_rows_estimate > 500000`,
			For:         30 * time.Minute,
			Severity:    "warning",
			Message:     "server_registry_outbox above 500k rows; retention prune is not keeping up (%v rows)",
			MessageCode: "server_registry_outbox_backlog",
		},
		{
			// Oldest row far beyond the active retention window means the prune
			// loop has stalled entirely.
			Name:        "ServerRegistryOutboxPruneStalled",
			Expr:        fmt.Sprintf("server_registry_outbox_oldest_age_seconds > %d", int64(stallThreshold/time.Second)),
			For:         1 * time.Hour,
			Severity:    "warning",
			Message:     fmt.Sprintf("server_registry_outbox oldest row is older than %s; retention prune stalled (%%v seconds)", stallLabel),
			MessageCode: "server_registry_outbox_prune_stalled",
		},
	}
}

func outboxPruneStallThreshold(retention time.Duration) (time.Duration, string) {
	if retention <= 0 {
		retention = serverregistry.DefaultOutboxRetention
	}
	grace := min(3*24*time.Hour, max(time.Hour, retention))
	threshold := retention + grace
	if threshold%(24*time.Hour) == 0 {
		days := int(threshold / (24 * time.Hour))
		if days == 1 {
			return threshold, "1 day"
		}
		return threshold, fmt.Sprintf("%d days", days)
	}
	return threshold, threshold.String()
}

// Run starts the alert evaluation loop. Blocks until ctx is canceled.
func (e *AlertEngine) Run(ctx context.Context) {
	e.hydrateAllKnownTenants(ctx)

	ticker := time.NewTicker(e.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			e.evaluate(ctx)
		}
	}
}

// HydrateTenant loads any persisted active alert states for tenantID into the
// engine cache under forced RLS if not already hydrated.
func (e *AlertEngine) HydrateTenant(ctx context.Context, tenantID string) {
	if e == nil || e.store == nil {
		return
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return
	}

	e.mu.RLock()
	alreadyHydrated := e.hydratedTenants[tenantID]
	e.mu.RUnlock()
	if alreadyHydrated {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.hydrateTenantLocked(ctx, tenantID)
}

func (e *AlertEngine) hydrateAllKnownTenants(ctx context.Context) {
	if e == nil || e.store == nil {
		return
	}
	e.mu.Lock()
	if e.startupHydrated {
		e.mu.Unlock()
		return
	}
	e.mu.Unlock()

	tenants, err := e.store.ListKnownTenants(ctx)
	if err != nil {
		e.logger.Warn("alert store startup tenant list failed", "error", err)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.startupHydrated = true
	for _, tenantID := range tenants {
		e.hydrateTenantLocked(ctx, tenantID)
		if !e.hydratedTenants[tenantID] {
			e.startupHydrated = false
		}
	}
}

func (e *AlertEngine) hydrateTenantLocked(ctx context.Context, tenantID string) {
	if e.store == nil || tenantID == "" || e.hydratedTenants[tenantID] {
		return
	}
	persisted, err := e.store.LoadActiveStatesForTenant(ctx, tenantID)
	if err != nil {
		e.logger.Warn("alert store hydrate failed", "tenant_id", tenantID, "error", err)
		return
	}
	e.hydratedTenants[tenantID] = true
	// A failed commit invalidates the entire local snapshot, including
	// timers another replica may already have retired.
	for key := range e.states {
		if key.TenantID == tenantID {
			delete(e.states, key)
		}
	}
	for _, state := range persisted {
		key := state.Key()
		if key.RuleName == "" {
			continue
		}
		configured, ok := e.rulesByName[key.RuleName]
		if !ok && len(state.pending) == 0 {
			// Skip persisted rows for rules that are no longer configured so
			// removed or renamed rules never remain stuck firing forever.
			continue
		}
		if ok {
			state.Rule = cloneAlertRule(configured)
		}
		state.TenantID = key.TenantID
		state.ServerID = key.ServerID
		state.Labels = cloneLabels(state.Labels)
		copyState := state
		e.states[key] = &copyState
	}
}

// ActiveAlerts returns all currently firing alerts across tracked scopes.
func (e *AlertEngine) ActiveAlerts() []AlertState {
	e.mu.RLock()
	defer e.mu.RUnlock()

	var active []AlertState
	for _, s := range e.states {
		if s.Active && s.FiredAt != nil {
			active = append(active, cloneAlertState(*s))
		}
	}
	sortAlertStates(active)
	return active
}

// ActiveAlertsForTenant hydrates tenantID's persisted alerts if needed and
// returns currently firing alerts belonging strictly to tenantID.
func (e *AlertEngine) ActiveAlertsForTenant(ctx context.Context, tenantID string) []AlertState {
	e.HydrateTenant(ctx, tenantID)
	e.mu.RLock()
	scoped := make([]AlertState, 0)
	for _, s := range e.states {
		if s.Active && s.FiredAt != nil && alertStateTenantID(*s) == tenantID {
			scoped = append(scoped, cloneAlertState(*s))
		}
	}
	e.mu.RUnlock()
	sortAlertStates(scoped)
	return scoped
}

// AllStates returns the current state of all tracked alert scopes plus an
// inactive baseline entry for any configured rule with no scoped state yet.
func (e *AlertEngine) AllStates() []AlertState {
	e.mu.RLock()
	defer e.mu.RUnlock()

	all := make([]AlertState, 0, len(e.states)+len(e.rules))
	seenRules := make(map[string]bool, len(e.rules))
	for _, s := range e.states {
		all = append(all, cloneAlertState(*s))
		seenRules[s.Rule.Name] = true
	}
	for _, rule := range e.rules {
		if !seenRules[rule.Name] {
			tenantID := firstLabelValue(rule.Labels, "tenant_id", "organization_id")
			serverID := firstLabelValue(rule.Labels, "server_id", "runtime_server_id", "agent_id", "worker_id", "node_id", "hostname", "host", "instance")
			all = append(all, AlertState{
				TenantID: tenantID,
				ServerID: serverID,
				Rule:     cloneAlertRule(rule),
				Labels:   cloneLabels(rule.Labels),
			})
		}
	}
	sortAlertStates(all)
	return all
}

// AllStatesForTenant hydrates tenantID's persisted alerts if needed and returns
// rule states belonging strictly to tenantID.
func (e *AlertEngine) AllStatesForTenant(ctx context.Context, tenantID string) []AlertState {
	e.HydrateTenant(ctx, tenantID)
	e.mu.RLock()
	scoped := make([]AlertState, 0, len(e.rules))
	seenRules := make(map[string]bool, len(e.rules))
	for _, s := range e.states {
		seenRules[s.Rule.Name] = true
		if alertStateTenantID(*s) == tenantID {
			scoped = append(scoped, cloneAlertState(*s))
		}
	}
	for _, rule := range e.rules {
		if !seenRules[rule.Name] {
			ruleTenant := firstLabelValue(rule.Labels, "tenant_id", "organization_id")
			if ruleTenant != tenantID {
				continue
			}
			serverID := firstLabelValue(rule.Labels, "server_id", "runtime_server_id", "agent_id", "worker_id", "node_id", "hostname", "host", "instance")
			scoped = append(scoped, AlertState{
				TenantID: ruleTenant,
				ServerID: serverID,
				Rule:     cloneAlertRule(rule),
				Labels:   cloneLabels(rule.Labels),
			})
		}
	}
	e.mu.RUnlock()
	sortAlertStates(scoped)
	return scoped
}

type evaluatedSample struct {
	key    AlertStateKey
	value  float64
	labels map[string]string
}

func (e *AlertEngine) evaluate(ctx context.Context) {
	e.hydrateAllKnownTenants(ctx)
	optional := e.evaluateLocked(ctx)
	if e.notifier != nil {
		for _, alert := range optional {
			if err := e.notifier.Notify(ctx, alert); err != nil {
				e.logger.Warn("optional alert delivery failed", "rule", alert.RuleName, "notifier", e.notifier.Name())
			}
		}
	}
}

func (e *AlertEngine) evaluateLocked(ctx context.Context) []Alert {
	e.mu.Lock()
	defer e.mu.Unlock()

	var optional []Alert
	now := time.Now().UTC()

	for _, rule := range e.rules {
		result, err := e.backend.InstantQuery(ctx, rule.Expr, now)
		if err != nil {
			e.logger.Debug("alert eval error", "rule", rule.Name, "error", err)
			continue
		}

		samples := extractFiringSamples(rule, result)
		seenKeys := make(map[AlertStateKey]bool, len(samples))

		for _, sample := range samples {
			key := sample.key
			if key.TenantID != "" {
				e.hydrateTenantLocked(ctx, key.TenantID)
				if e.store != nil && !e.hydratedTenants[key.TenantID] {
					continue
				}
			}
			seenKeys[key] = true
			if e.isSuppressed(ctx, key, now) {
				continue
			}

			state, exists := e.states[key]
			var previous AlertState
			if exists {
				previous = *state
			}
			if !exists {
				state = &AlertState{
					TenantID: key.TenantID,
					ServerID: key.ServerID,
					Rule:     cloneAlertRule(rule),
				}
				e.states[key] = state
			}

			state.Rule = cloneAlertRule(rule)
			state.LastEval = now
			state.Value = sample.value
			state.Labels = cloneLabels(sample.labels)

			changed := false
			var transition *Alert
			if !state.Active {
				// Transition: inactive -> pending
				state.Active = true
				activeSince := now
				state.ActiveSince = &activeSince
				changed = true
				e.logger.Debug("alert pending", "rule", rule.Name, "tenant_id", key.TenantID, "server_id", key.ServerID, "value", state.Value)
			}

			// Check if For duration has elapsed
			if state.FiredAt == nil && state.ActiveSince != nil && now.Sub(*state.ActiveSince) >= rule.For {
				// The alert store persists microseconds. Both outboxes must
				// receive the same instant before and after a process restart.
				firedAt := now.Truncate(time.Microsecond)
				state.FiredAt = &firedAt
				changed = true
				e.logger.Info("alert fired", "rule", rule.Name, "tenant_id", key.TenantID, "server_id", key.ServerID, "severity", rule.Severity, "value", state.Value)

				transition = &Alert{
					RuleName: rule.Name,
					Severity: rule.Severity,
					Message:  rule.Message,
					Value:    state.Value,
					Labels:   state.EffectiveLabels(),
					FiredAt:  firedAt,
				}
			}

			if changed && !e.commitTransition(ctx, state, transition) {
				if exists {
					*state = previous
				} else {
					delete(e.states, key)
				}
			} else if transition != nil {
				optional = append(optional, *transition)
			}
		}

		// Resolve any active states for this rule that did not fire in this cycle.
		var running map[AlertStateKey]bool
		var runningErr error
		for key, state := range e.states {
			if key.RuleName != rule.Name || seenKeys[key] {
				continue
			}
			if e.store != nil && key.TenantID != "" && !e.hydratedTenants[key.TenantID] {
				continue
			}
			if e.isSuppressed(ctx, key, now) {
				continue
			}
			state.LastEval = now
			if !state.Active {
				continue
			}

			// A missing series clears the condition but cannot substantiate
			// a recovery notice. Check at most once per tick. A failed
			// observation leaves the fired state intact for the next tick.
			if key.RuleName == containerDownRule && key.ContainerName != "" && state.FiredAt != nil {
				if running == nil && runningErr == nil {
					running, runningErr = e.runningContainers(ctx, rule, now)
					if runningErr != nil {
						e.logger.Warn("container recovery query failed", "error", runningErr)
					}
				}
				if runningErr != nil {
					continue
				}
			}

			e.logger.Info("alert resolved", "rule", rule.Name, "tenant_id", key.TenantID, "server_id", key.ServerID)
			resolvedLabels := state.EffectiveLabels()
			wasFiredAt := state.FiredAt
			previous := *state

			state.Active = false
			state.ActiveSince = nil
			state.FiredAt = nil
			state.Value = 0

			var resolved *Alert
			if wasFiredAt != nil && (key.RuleName != containerDownRule || (key.ContainerName != "" && running[key])) {
				resolved = &Alert{
					RuleName:   rule.Name,
					Severity:   "resolved",
					Message:    fmt.Sprintf("RESOLVED: %s", rule.Message),
					Value:      0,
					Labels:     resolvedLabels,
					FiredAt:    *wasFiredAt,
					ResolvedAt: &now,
				}
				if key.RuleName == containerDownRule {
					resolved.Message = "The container is running again."
					resolved.Value = 1
				}
			}
			if !e.commitTransition(ctx, state, resolved) {
				*state = previous
			} else if resolved != nil {
				optional = append(optional, *resolved)
			}
		}
	}
	e.flushDeliveries(ctx)
	return optional
}

// Commit the transition and immutable outbox inputs together. Optional
// webhooks and Telegram remain best-effort and are never replayed.
func (e *AlertEngine) commitTransition(ctx context.Context, state *AlertState, alert *Alert) bool {
	if alert != nil && len(e.outboxes) > 0 && state.TenantID != "" {
		next := make(map[string][]Alert, len(state.pending)+len(e.outboxes))
		for name, queue := range state.pending {
			next[name] = queue
		}
		for name := range e.outboxes {
			next[name] = append(next[name], *alert)
		}
		state.pending = next
	}
	return e.persist(ctx, state)
}

func (e *AlertEngine) persist(ctx context.Context, state *AlertState) bool {
	if e.store == nil || state.TenantID == "" {
		return true
	}
	if err := e.store.UpsertState(ctx, cloneAlertState(*state)); err != nil {
		// Commit may have succeeded even if its response was lost. Reload
		// this tenant before trusting either the timer or the delivery cursor.
		e.logger.Warn("alert store persist failed", "rule", state.Rule.Name, "tenant_id", state.TenantID, "error", err)
		delete(e.hydratedTenants, state.TenantID)
		e.startupHydrated = false
		return false
	}
	state.revision = state.nextRevision()
	return true
}

// A retired container may reappear with the same name. Start its new timer
// at a fresh revision so a stale acknowledgement cannot overwrite it.
func (state AlertState) nextRevision() int64 {
	return max(state.revision+1, state.LastEval.UnixMicro())
}

func (e *AlertEngine) flushDeliveries(ctx context.Context) {
	cutoff := time.Now().UTC().Add(-15 * 24 * time.Hour)
	for key, state := range e.states {
		if e.store != nil && state.TenantID != "" && !e.hydratedTenants[state.TenantID] {
			continue
		}
		for name, queue := range state.pending {
			if len(queue) == 0 {
				delete(state.pending, name)
				if !e.persist(ctx, state) {
					break
				}
				continue
			}
			// Process the oldest transition first for each destination. A
			// failed channel cannot block a different outbox or a later tick.
			alert := queue[0]
			outbox := e.outboxes[name]
			switch {
			case !matchesAlertScope(key, alert):
				// Never redirect an old alert to a new tenant or server.
				e.logger.Warn("discarding mismatched alert delivery", "rule", key.RuleName, "destination", name)
			case outbox == nil:
				// Allow a temporarily disabled destination to return before
				// retiring its oldest event with the default metrics window.
				at := alert.FiredAt
				if alert.ResolvedAt != nil {
					at = *alert.ResolvedAt
				}
				if !at.Before(cutoff) {
					continue
				}
				e.logger.Warn("expired disabled alert destination", "rule", key.RuleName, "destination", name)
			default:
				if err := outbox.Notify(ctx, alert); err != nil {
					e.logger.Warn("alert enqueue failed", "rule", key.RuleName, "destination", name)
					continue
				}
			}
			if len(queue) == 1 {
				delete(state.pending, name)
			} else {
				state.pending[name] = queue[1:]
			}
			if !e.persist(ctx, state) {
				break
			}
		}
		_, configured := e.rulesByName[key.RuleName]
		if (!configured || (!state.Active && key.RuleName == containerDownRule)) && len(state.pending) == 0 {
			delete(e.states, key)
		}
	}
}

func matchesAlertScope(key AlertStateKey, alert Alert) bool {
	labels := alert.Labels
	return key.TenantID != "" && key.TenantID == firstLabelValue(labels, "organization_id", "tenant_id") &&
		key.TenantID == firstLabelValue(labels, "tenant_id", "organization_id") &&
		key.ServerID == firstLabelValue(labels, "server_id", "runtime_server_id", "agent_id", "worker_id", "node_id", "hostname", "host", "instance") &&
		key.RuleName == alert.RuleName && key.ContainerName == ContainerAlertName(alert.RuleName, labels)
}

func (e *AlertEngine) runningContainers(ctx context.Context, rule AlertRule, now time.Time) (map[AlertStateKey]bool, error) {
	running := make(map[AlertStateKey]bool)
	result, err := e.backend.InstantQuery(ctx, "container_running == 1", now)
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("container recovery query returned no result")
	}
	if _, ok := result.Value.(promql.Vector); !ok {
		return nil, fmt.Errorf("container recovery query requires a vector")
	}
	for _, sample := range extractFiringSamples(rule, result) {
		if sample.value == 1 {
			running[sample.key] = true
		}
	}
	return running, nil
}

func extractFiringSamples(rule AlertRule, result *QueryResult) []evaluatedSample {
	if result == nil || result.Value == nil {
		return nil
	}
	scope := func(values map[string]string) AlertStateKey {
		return AlertStateKey{
			TenantID: firstLabelValue(values, "tenant_id", "organization_id"),
			ServerID: firstLabelValue(values, "server_id", "runtime_server_id", "agent_id", "worker_id", "node_id", "hostname", "host", "instance"),
			RuleName: rule.Name, ContainerName: ContainerAlertName(rule.Name, values),
		}
	}
	if vec, ok := result.Value.(promql.Vector); ok {
		if len(vec) == 0 {
			return nil
		}
		byKey := make(map[AlertStateKey]evaluatedSample, len(vec))
		order := make([]AlertStateKey, 0, len(vec))
		for _, sample := range vec {
			merged := mergeSampleLabels(rule.Labels, sample.Metric)
			if rule.Name == containerDownRule {
				// A static label must never replace a measured identity.
				delete(merged, "container_name")
				if name := sample.Metric.Get("container_name"); measuredContainerName.MatchString(name) {
					merged["container_name"] = name
				}
			}
			dedupeKey := scope(merged)
			if _, exists := byKey[dedupeKey]; !exists {
				order = append(order, dedupeKey)
			}
			byKey[dedupeKey] = evaluatedSample{
				key:    dedupeKey,
				value:  sample.F,
				labels: merged,
			}
		}
		out := make([]evaluatedSample, 0, len(order))
		for _, key := range order {
			out = append(out, byKey[key])
		}
		return out
	}

	if !isResultFiring(result) {
		return nil
	}
	merged := cloneLabels(rule.Labels)
	if rule.Name == containerDownRule {
		delete(merged, "container_name")
	}
	return []evaluatedSample{{
		key:    scope(merged),
		value:  extractValue(result),
		labels: merged,
	}}
}

func mergeSampleLabels(ruleLabels map[string]string, metric labels.Labels) map[string]string {
	merged := make(map[string]string, len(ruleLabels)+4)
	for key, value := range ruleLabels {
		merged[key] = value
	}
	metric.Range(func(label labels.Label) {
		if label.Name == model.MetricNameLabel {
			return
		}
		if _, exists := merged[label.Name]; !exists {
			merged[label.Name] = label.Value
		}
	})
	return merged
}

func alertStateTenantID(state AlertState) string {
	if tenantID := strings.TrimSpace(state.TenantID); tenantID != "" {
		return tenantID
	}
	if tenantID := firstLabelValue(state.Rule.Labels, "tenant_id", "organization_id"); tenantID != "" {
		return tenantID
	}
	return firstLabelValue(state.Labels, "tenant_id", "organization_id")
}

func firstLabelValue(m map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(m[key]); value != "" {
			return value
		}
	}
	return ""
}

func cloneLabels(input map[string]string) map[string]string {
	if len(input) == 0 {
		return nil
	}
	out := make(map[string]string, len(input))
	for k, v := range input {
		out[k] = v
	}
	return out
}

func cloneAlertRule(rule AlertRule) AlertRule {
	rule.Labels = cloneLabels(rule.Labels)
	return rule
}

func cloneAlertState(state AlertState) AlertState {
	if len(state.pending) > 0 {
		pending := make(map[string][]Alert, len(state.pending))
		for name, queue := range state.pending {
			pending[name] = append([]Alert(nil), queue...)
		}
		state.pending = pending
	}
	state.Rule = cloneAlertRule(state.Rule)
	state.Labels = cloneLabels(state.Labels)
	if state.ActiveSince != nil {
		t := *state.ActiveSince
		state.ActiveSince = &t
	}
	if state.FiredAt != nil {
		t := *state.FiredAt
		state.FiredAt = &t
	}
	return state
}

func sortAlertStates(states []AlertState) {
	sort.Slice(states, func(i, j int) bool {
		if states[i].TenantID != states[j].TenantID {
			return states[i].TenantID < states[j].TenantID
		}
		if states[i].ServerID != states[j].ServerID {
			return states[i].ServerID < states[j].ServerID
		}
		if states[i].Rule.Name != states[j].Rule.Name {
			return states[i].Rule.Name < states[j].Rule.Name
		}
		return states[i].Key().ContainerName < states[j].Key().ContainerName
	})
}

// isResultFiring checks if a PromQL result indicates an active condition.
// A result is firing if it returns any non-empty vector.
func isResultFiring(result *QueryResult) bool {
	if result == nil || result.Value == nil {
		return false
	}
	str := result.Value.String()
	// Empty vector = no match = not firing
	return str != "" && !strings.Contains(str, "=> 0 @") && str != "{}"
}

// extractValue gets the first numeric value from a PromQL result.
func extractValue(result *QueryResult) float64 {
	if result == nil || result.Value == nil {
		return 0
	}

	// Try to extract from Vector type
	if vec, ok := result.Value.(promql.Vector); ok && len(vec) > 0 {
		return vec[0].F
	}

	return 0
}
