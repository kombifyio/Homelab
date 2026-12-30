package monitoring

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"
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
