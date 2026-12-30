package homeassistant

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// FunctionalCheckStatus is the closed functional-check status vocabulary shared
// with AI Platform (kombify-AI-Platform#8059). Only FunctionalCheckPassed may
// close an adopted Home Assistant incident after a restart.
type FunctionalCheckStatus string

const (
	FunctionalCheckNotRun  FunctionalCheckStatus = "not_run"
	FunctionalCheckPending FunctionalCheckStatus = "pending"
	FunctionalCheckRunning FunctionalCheckStatus = "running"
	FunctionalCheckPassed  FunctionalCheckStatus = "passed"
	FunctionalCheckFailed  FunctionalCheckStatus = "failed"
	FunctionalCheckUnknown FunctionalCheckStatus = "unknown"
)

// Safe, closed classifications for read-only adopted Home Assistant functional
// checks. They never expose credentials, URLs, or raw response bodies.
const (
	FunctionalCheckClassPassed      = "passed"
	FunctionalCheckClassAuthRefused = "auth_refused"
	FunctionalCheckClassUnreachable = "unreachable"
	FunctionalCheckClassStarting    = "starting"
	FunctionalCheckClassUnhealthy   = "unhealthy"
	// FunctionalCheckClassUnproven: Core answers, but the expected effect of its
	// automation is not confirmed. It stays pending and never passes.
	FunctionalCheckClassUnproven      = "unproven"
	FunctionalCheckClassNotConfigured = "not_configured"
	FunctionalCheckClassAmbiguous     = "ambiguous"
)

const (
	// DefaultFunctionalCheckTimeout bounds the entire read-only functional check
	// (DB lookup + DNS + HTTP).
	DefaultFunctionalCheckTimeout = 10 * time.Second
	// MaxFunctionalCheckTimeout is the hard upper ceiling for a functional check.
	MaxFunctionalCheckTimeout = 20 * time.Second
	minFunctionalCheckTimeout = 1 * time.Second
	// FunctionalCheckDefaultTimeout bounds read-only adopted HA probes.
	observedManagementScope = "observed"
)

// IsValidFunctionalCheckStatus reports whether value is in the closed
// functional-check status enum.
func IsValidFunctionalCheckStatus(value string) bool {
	switch FunctionalCheckStatus(value) {
	case FunctionalCheckNotRun, FunctionalCheckPending, FunctionalCheckRunning,
		FunctionalCheckPassed, FunctionalCheckFailed, FunctionalCheckUnknown:
		return true
	default:
		return false
	}
}

// AdoptedTarget names the exact adopted Home Assistant installation to verify.
// Resolution is strictly limited to active read-only (management_scope='observed')
// connections matching this identity; it never falls back to a managed instance
// or an ambiguous sibling connection.
type AdoptedTarget struct {
	TenantID             string
	OwnerID              string
	StackID              string
	ServerID             string
	ServiceID            string
	ServiceKey           string
	ContainerID          string
	InstallationIdentity string
	WorkerID             string
	BindingRef           string
	Endpoint             string
}

// FunctionalCheckOptions configures a bounded read-only functional check.
// It can never grant write authority or request new permissions.
type FunctionalCheckOptions struct {
	// Timeout bounds the total read-only check duration (default 10s, max 20s),
	// covering DB lookup, DNS resolution, and HTTP probes.
	Timeout time.Duration
	// ExpectedEffect is the one effect that proves this installation works. Without
	// it the check never passes.
	ExpectedEffect *ExpectedEffect
	// Now overrides the UTC clock for deterministic tests.
	Now func() time.Time
}

// ExpectedEffect names a device action, the one existing automation that answers
// it and the device state that automation must bring about. It must come from
// whoever knows what the installation is for: Homelab never derives it from
// whatever happens to work.
type ExpectedEffect struct {
	TriggerEntityID    string
	AutomationEntityID string
	DeviceEntityID     string
	State              string
	// Attributes are exact target values as JSON decodes them, such as a
	// brightness of float64(128).
	Attributes map[string]any
	// Start is what the three showed when they were first read after the failure.
	// Only a run whose parts have all been replaced since then proves anything.
	Start *EffectTrace
}

func (e *ExpectedEffect) complete() bool {
	return e != nil && e.TriggerEntityID != "" && e.AutomationEntityID != "" && e.DeviceEntityID != "" && isUsableEntityState(e.State)
}

// EffectTrace is what last changed the trigger, the automation and the device of
// an expected effect, by the marks Home Assistant itself gives each change. It
// holds no state and no value.
type EffectTrace struct {
	Trigger, Automation, Device string
	// At is the latest change of the three on the clock of Home Assistant. It is
	// only ever compared with times of that same clock.
	At time.Time
}

// FunctionalCheckResult is the public-safe outcome of one read-only functional
// check against an adopted Home Assistant instance.
type FunctionalCheckResult struct {
	Status         FunctionalCheckStatus `json:"functional_check_status"`
	Classification string                `json:"classification"`
	ReasonCode     string                `json:"reason_code"`
	CoreVersion    string                `json:"core_version,omitempty"`
	CoreState      string                `json:"core_state,omitempty"`
	EntityCount    int                   `json:"entity_count,omitempty"`
	CheckedAt      time.Time             `json:"checked_at"`
	DurationMS     int64                 `json:"duration_ms"`
	ReadOnly       bool                  `json:"read_only"`
	// Trace is what the parts of the expected effect showed in this read, if all
	// three were there.
	Trace *EffectTrace `json:"-"`
}

// Passed reports whether the read-only functional check strictly passed.
func (r FunctionalCheckResult) Passed() bool {
	return r.Status == FunctionalCheckPassed && r.Classification == FunctionalCheckClassPassed
}

// SummaryCodes returns strictly contract-valid (lowercase ASCII + hyphens)
// closed summary codes suitable for rilaction.Evidence.SummaryCodes.
func (r FunctionalCheckResult) SummaryCodes() []string {
	status := string(r.Status)
	if !IsValidFunctionalCheckStatus(status) {
		status = string(FunctionalCheckUnknown)
	}
	codes := []string{"functional-check-" + strings.ReplaceAll(status, "_", "-")}
	if r.Classification != "" && r.Classification != FunctionalCheckClassPassed {
		codes = append(codes, "ha-functional-"+strings.ReplaceAll(r.Classification, "_", "-"))
	}
	return codes
}

func clampFunctionalCheckTimeout(requested time.Duration) time.Duration {
	if requested <= 0 {
		return DefaultFunctionalCheckTimeout
	}
	if requested < minFunctionalCheckTimeout {
		return minFunctionalCheckTimeout
	}
	if requested > MaxFunctionalCheckTimeout {
		return MaxFunctionalCheckTimeout
	}
	return requested
}

// RunFunctionalCheck runs a bounded, strictly read-only functional check using
// the provided adopted Home Assistant client. Passing a nil client fails closed
// as not_run / not_configured without claiming success.
func RunFunctionalCheck(ctx context.Context, client *Client, opts FunctionalCheckOptions) FunctionalCheckResult {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if client == nil {
		return notConfiguredResult(nowFn().UTC(), "read_only_connection_unavailable")
	}
	return client.FunctionalCheck(ctx, opts)
}

// FunctionalCheck performs a strictly read-only, bounded functional check
// against an adopted Home Assistant instance using its existing read-only
// bearer access:
//  1. GET /api/config — verifies Core API login, supported production Core
//     version, and Core state == "RUNNING" (distinguishing starting vs
//     unhealthy vs auth refusal). Recovery mode also reports RUNNING, but runs
//     without devices and automations.
//  2. GET /api/states — verifies the state machine returns a non-empty list
//     with at least one usable (non-unavailable, non-unknown) entity.
//  3. The same states — verifies that the expected automation has already
//     answered the expected device action with exactly the expected effect,
//     in a run that began after an earlier read of the same failure (G53).
//     Another automation or a device that merely answers proves nothing.
//
// It only recognizes an effect that has occurred. No device is switched and no
// automation is triggered to obtain one.
//
// It never mutates Home Assistant, never triggers services, never follows
// redirects, and never requests additional permissions or scopes.
func (c *Client) FunctionalCheck(ctx context.Context, opts FunctionalCheckOptions) FunctionalCheckResult {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	startedAt := nowFn().UTC()
	finish := func(res FunctionalCheckResult) FunctionalCheckResult {
		completedAt := nowFn().UTC()
		res.CheckedAt = completedAt
		if elapsed := completedAt.Sub(startedAt).Milliseconds(); elapsed >= 0 {
			res.DurationMS = elapsed
		}
		res.ReadOnly = true
		return res
	}
	if c == nil || c.http == nil {
		return finish(FunctionalCheckResult{
			Status:         FunctionalCheckNotRun,
			Classification: FunctionalCheckClassNotConfigured,
			ReasonCode:     "read_only_connection_unavailable",
		})
	}
	checkCtx, cancel := context.WithTimeout(ctx, clampFunctionalCheckTimeout(opts.Timeout))
	defer cancel()

	version, state, failure := c.checkFunctionalConfig(checkCtx)
	if failure != nil {
		return finish(*failure)
	}
	states, statesFailure := c.checkFunctionalStates(checkCtx, version, state)
	if statesFailure != nil {
		return finish(*statesFailure)
	}
	missing, trace := missingEffect(states, opts.ExpectedEffect)
	if missing != "" {
		return finish(FunctionalCheckResult{
			Status:         FunctionalCheckPending,
			Classification: FunctionalCheckClassUnproven,
			ReasonCode:     missing,
			CoreVersion:    version,
			CoreState:      state,
			EntityCount:    len(states),
			Trace:          trace,
		})
	}
	return finish(FunctionalCheckResult{
		Status:         FunctionalCheckPassed,
		Classification: FunctionalCheckClassPassed,
		ReasonCode:     "functional_check_passed",
		CoreVersion:    version,
		CoreState:      state,
		EntityCount:    len(states),
		Trace:          trace,
	})
}

func (c *Client) checkFunctionalConfig(ctx context.Context) (version, state string, failure *FunctionalCheckResult) {
	config, err := c.running(ctx)
	if err != nil {
		res := classifyFunctionalCheckError(ctx, err, "config")
		return "", "", &res
	}
	version = strings.TrimSpace(config.Version)
	state = strings.ToUpper(strings.TrimSpace(config.State))
	if version == "" {
		return "", state, &FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     "home_assistant_version_missing",
			CoreState:      state,
		}
	}
	if RequireSupportedCoreVersion(version) != nil {
		return version, state, &FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     ReasonVersionUnsupported,
			CoreVersion:    version,
			CoreState:      state,
		}
	}
	switch {
	case config.RecoveryMode:
		return version, state, &FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     "home_assistant_recovery_mode",
			CoreVersion:    version,
			CoreState:      state,
		}
	case config.SafeMode:
		return version, state, &FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     "home_assistant_safe_mode",
			CoreVersion:    version,
			CoreState:      state,
		}
	case state == "RUNNING":
		return version, state, nil
	case state == "NOT_RUNNING", state == "STARTING", state == "RESTARTING":
		return version, state, &FunctionalCheckResult{
			Status:         FunctionalCheckPending,
			Classification: FunctionalCheckClassStarting,
			ReasonCode:     "home_assistant_starting",
			CoreVersion:    version,
			CoreState:      state,
		}
	default:
		return version, state, &FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     "home_assistant_core_not_running",
			CoreVersion:    version,
			CoreState:      state,
		}
	}
}

type functionalState struct {
	EntityID    string         `json:"entity_id"`
	State       string         `json:"state"`
	Attributes  map[string]any `json:"attributes"`
	LastUpdated time.Time      `json:"last_updated"`
	// Context ties a state to what caused it: an automation's run is a child of
	// its trigger's context, and everything the run changes carries the run's.
	Context struct {
		ID       string `json:"id"`
		ParentID string `json:"parent_id"`
	} `json:"context"`
}

func (c *Client) checkFunctionalStates(ctx context.Context, version, state string) ([]functionalState, *FunctionalCheckResult) {
	var states []functionalState
	// An address of its own keeps a cache in between from answering for it.
	if err := c.json(ctx, http.MethodGet, "/api/states?read="+rand.Text(), nil, &states); err != nil {
		res := classifyFunctionalCheckError(ctx, err, "states")
		res.CoreVersion = version
		res.CoreState = state
		return nil, &res
	}
	if len(states) == 0 {
		return nil, &FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     "home_assistant_no_entities_reported",
			CoreVersion:    version,
			CoreState:      state,
		}
	}
	usableCount := 0
	for _, entry := range states {
		id := strings.TrimSpace(entry.EntityID)
		if id == "" {
			return nil, &FunctionalCheckResult{
				Status:         FunctionalCheckFailed,
				Classification: FunctionalCheckClassUnhealthy,
				ReasonCode:     "home_assistant_invalid_entity_state",
				CoreVersion:    version,
				CoreState:      state,
			}
		}
		if isUsableEntityState(entry.State) {
			usableCount++
		}
	}
	if usableCount == 0 {
		return states, &FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     "home_assistant_all_entities_unavailable",
			CoreVersion:    version,
			CoreState:      state,
			EntityCount:    len(states),
		}
	}
	return states, nil
}

// missingEffect names what keeps the states from proving the expected effect, or
// returns "" when they prove it. The device must still show the target values
// from exactly that run: once anything else has touched it, or a restart has
// replaced the contexts, the run can no longer be told apart and proves nothing.
//
// It never asks when something happened on this side. A run counts when its
// trigger, automation and device all carry other marks than at want.Start and
// its trigger is also later than those on the clock of Home Assistant itself, so
// an old answer that is delivered again does not count either.
func missingEffect(states []functionalState, want *ExpectedEffect) (string, *EffectTrace) {
	if !want.complete() {
		return "home_assistant_no_expected_effect", nil
	}
	found := map[string]functionalState{}
	for _, s := range states {
		found[s.EntityID] = s
	}
	trigger, automation, device := found[want.TriggerEntityID], found[want.AutomationEntityID], found[want.DeviceEntityID]
	if automation.State != "on" {
		return "home_assistant_expected_automation_inactive", nil
	}
	trace := traceEffect(trigger, automation, device)
	switch {
	case trace == nil:
		return "home_assistant_expected_entity_missing", nil
	case want.Start == nil:
		return "home_assistant_effect_start_recorded", baselineTrace(states, trigger, automation, device)
	case trace.Trigger == want.Start.Trigger || trace.Automation == want.Start.Automation:
		return "home_assistant_no_effect_since_failure", trace
	}
	ran, known := lastTriggered(automation)
	if !known || trace.Device == want.Start.Device || !ranInOrder(trigger, automation, device, ran) {
		return "home_assistant_effect_not_attributable", trace
	}
	if !trigger.LastUpdated.After(want.Start.At) || !automation.LastUpdated.After(want.Start.At) {
		return "home_assistant_clock_differs", trace
	}
	if !want.shownBy(device) {
		return "home_assistant_effect_differs", trace
	}
	return "", trace
}

// baselineTrace advances the starting trace watermark to the latest Home
// Assistant Core state timestamp observed at baseline capture so a late old
// event from before the baseline can never settle the check.
func baselineTrace(states []functionalState, trigger, automation, device functionalState) *EffectTrace {
	trace := traceEffect(trigger, automation, device)
	if trace == nil {
		return nil
	}
	if ran, known := lastTriggered(automation); known && ran.After(trace.At) {
		trace.At = ran.UTC()
	}
	for _, s := range states {
		if s.LastUpdated.After(trace.At) {
			trace.At = s.LastUpdated.UTC()
		}
	}
	return trace
}

func traceEffect(trigger, automation, device functionalState) *EffectTrace {
	trace := EffectTrace{Trigger: trigger.Context.ID, Automation: automation.Context.ID, Device: device.Context.ID}
	if trace.Trigger == "" || trace.Automation == "" || trace.Device == "" {
		return nil
	}
	for _, s := range []functionalState{trigger, automation, device} {
		if s.LastUpdated.IsZero() {
			return nil
		}
		if s.LastUpdated.After(trace.At) {
			trace.At = s.LastUpdated.UTC()
		}
	}
	return &trace
}

func (e *ExpectedEffect) shownBy(device functionalState) bool {
	for name, value := range e.Attributes {
		if got, ok := device.Attributes[name]; !ok || !reflect.DeepEqual(got, value) {
			return false
		}
	}
	return device.State == e.State
}

func lastTriggered(automation functionalState) (time.Time, bool) {
	raw, _ := automation.Attributes["last_triggered"].(string)
	ran, err := time.Parse(time.RFC3339Nano, raw)
	return ran, err == nil
}

// ranInOrder reports one run whose trigger, automation and device also follow
// each other in time.
func ranInOrder(trigger, automation, device functionalState, ran time.Time) bool {
	return sameRun(trigger, automation, device) && !ran.Before(trigger.LastUpdated) && !device.LastUpdated.Before(ran)
}

// sameRun reports that the trigger started exactly the automation run that set
// the device.
func sameRun(trigger, automation, device functionalState) bool {
	run := automation.Context
	return run.ID != "" && run.ParentID != "" && run.ParentID == trigger.Context.ID && run.ID == device.Context.ID
}

func isUsableEntityState(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return s != "" && s != "unavailable" && s != "unknown"
}

func classifyFunctionalCheckError(ctx context.Context, err error, phase string) FunctionalCheckResult {
	switch {
	case errors.Is(err, ErrUnauthorized), errors.Is(err, ErrDetached):
		return FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassAuthRefused,
			ReasonCode:     "home_assistant_auth_refused",
		}
	case errors.Is(err, ErrUnavailable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled), ctx.Err() != nil:
		return FunctionalCheckResult{
			Status:         FunctionalCheckPending,
			Classification: FunctionalCheckClassUnreachable,
			ReasonCode:     "home_assistant_unreachable",
		}
	default:
		reason := "home_assistant_unhealthy"
		if phase == "states" {
			reason = "home_assistant_states_unhealthy"
		}
		return FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassUnhealthy,
			ReasonCode:     reason,
		}
	}
}

type observedHACandidate struct {
	BindingRef     string
	RuntimeAgentID string
	ServerID       string
	InstanceRef    string
	ContainerID    string
	Endpoint       string
	Client         *Client
	Binding        *OwnerBinding
	Detached       bool
	Scope          string
}

// CheckAdoptedTargetFunctional runs a bounded read-only functional check
// against the exact adopted Home Assistant read-only connection identified by
// target. The single timeout covers DB lookup, decryption, DNS resolution, and
// HTTP probes. It strictly selects active management_scope='observed'
// connections on active approved workers/nodes, refuses detached or ambiguous
// connections, and never falls back to a managed instance or foreign target.
func (s *EnrollmentStore) CheckAdoptedTargetFunctional(ctx context.Context, target AdoptedTarget, opts FunctionalCheckOptions) FunctionalCheckResult {
	return s.readAdoptedTarget(ctx, target, opts, func(checkCtx context.Context, client *Client) FunctionalCheckResult {
		return client.FunctionalCheck(checkCtx, opts)
	})
}

// readAdoptedTarget runs one bounded read over the connection to exactly target.
func (s *EnrollmentStore) readAdoptedTarget(ctx context.Context, target AdoptedTarget, opts FunctionalCheckOptions, read func(context.Context, *Client) FunctionalCheckResult) FunctionalCheckResult {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	if s == nil || s.DB == nil || strings.TrimSpace(target.TenantID) == "" || strings.TrimSpace(target.OwnerID) == "" || strings.TrimSpace(target.StackID) == "" {
		return notConfiguredResult(nowFn().UTC(), "read_only_connection_unavailable")
	}
	if !hasTargetAnchor(target) {
		return notConfiguredResult(nowFn().UTC(), "read_only_connection_unavailable")
	}

	// Enforce one single deadline across DB lookup, decryption, DNS, and HTTP.
	checkCtx, cancel := context.WithTimeout(ctx, clampFunctionalCheckTimeout(opts.Timeout))
	defer cancel()

	selected, expectedInstallation, refusal, lookupErr := s.loadSelectedObservedCandidate(checkCtx, target, nowFn().UTC())
	if lookupErr != nil {
		if errors.Is(lookupErr, context.DeadlineExceeded) || errors.Is(lookupErr, context.Canceled) || checkCtx.Err() != nil {
			return FunctionalCheckResult{
				Status: FunctionalCheckPending, Classification: FunctionalCheckClassUnreachable,
				ReasonCode: "home_assistant_unreachable", CheckedAt: nowFn().UTC(), ReadOnly: true,
			}
		}
		return lookupFailedResult(nowFn().UTC())
	}
	if refusal != nil {
		return *refusal
	}
	return s.runSelectedObservedCheck(checkCtx, selected, func(ctx context.Context, client *Client) FunctionalCheckResult {
		if instRefusal := refuseOtherInstallation(ctx, client, expectedInstallation); instRefusal != nil {
			instRefusal.CheckedAt, instRefusal.ReadOnly = nowFn().UTC(), true
			return *instRefusal
		}
		return read(ctx, client)
	}, nowFn)
}

// refuseOtherInstallation answers nil only when the active installation itself answers.
func refuseOtherInstallation(ctx context.Context, client *Client, installation string) *FunctionalCheckResult {
	_, err := client.proveInstallation(ctx, installation)
	return installationRefusalResult(ctx, err)
}

func installationRefusalResult(ctx context.Context, err error) *FunctionalCheckResult {
	if err == nil {
		return nil
	}
	unproven := FunctionalCheckResult{Status: FunctionalCheckPending, Classification: FunctionalCheckClassUnproven}
	switch {
	case errors.Is(err, ErrInstallationChanged):
		unproven.ReasonCode = "home_assistant_instance_changed"
	case errors.Is(err, ErrInstallationUnproven):
		unproven.ReasonCode = "home_assistant_identity_unproven"
	default:
		unproven = classifyFunctionalCheckError(ctx, err, "installation")
	}
	return &unproven
}

func (s *EnrollmentStore) runSelectedObservedCheck(
	checkCtx context.Context,
	selected observedHACandidate,
	read func(context.Context, *Client) FunctionalCheckResult,
	nowFn func() time.Time,
) FunctionalCheckResult {
	if selected.Client == nil {
		return notConfiguredResult(nowFn().UTC(), "read_only_connection_unavailable")
	}
	return read(checkCtx, selected.Client)
}

func hasTargetAnchor(target AdoptedTarget) bool {
	return strings.TrimSpace(target.WorkerID) != "" ||
		strings.TrimSpace(target.ServerID) != "" ||
		strings.TrimSpace(target.BindingRef) != "" ||
		strings.TrimSpace(target.Endpoint) != ""
}

func (s *EnrollmentStore) loadSelectedObservedCandidate(ctx context.Context, target AdoptedTarget, now time.Time) (observedHACandidate, string, *FunctionalCheckResult, error) {
	tx, err := s.tenantTransaction(ctx, target.TenantID)
	if err != nil {
		return observedHACandidate{}, "", nil, err
	}
	defer tx.Rollback()
	resolved, candidates, err := s.observedCandidatesTx(ctx, tx, target)
	if err != nil {
		return observedHACandidate{}, "", nil, err
	}
	selected, refusal := selectObservedCandidate(candidates, resolved, now)
	if refusal != nil {
		return observedHACandidate{}, "", refusal, nil
	}
	expectedInstallation, err := verifyObservedCandidateInstallationTx(ctx, tx, resolved, selected)
	if err != nil {
		if errors.Is(err, ErrInstallationChanged) || errors.Is(err, ErrInstallationUnproven) {
			instRefusal := installationRefusalResult(ctx, err)
			instRefusal.CheckedAt, instRefusal.ReadOnly = now, true
			return observedHACandidate{}, "", instRefusal, nil
		}
		return observedHACandidate{}, "", nil, err
	}
	return selected, expectedInstallation, nil, nil
}

func (s *EnrollmentStore) observedCandidatesTx(ctx context.Context, tx *sql.Tx, target AdoptedTarget) (AdoptedTarget, []observedHACandidate, error) {
	resolved, ok, err := resolveTargetServerWorker(ctx, tx, target)
	if err != nil || !ok {
		return resolved, nil, err
	}
	if closed, err := tokenClosedTx(ctx, tx, resolved); err != nil || closed {
		return resolved, nil, err
	}
	fileCands, err := s.queryFileObservedCandidates(ctx, tx, resolved)
	if err != nil {
		return resolved, nil, err
	}
	return resolved, fileCands, nil
}

// resolveTargetServerWorker verifies target.ServerID (when supplied) belongs to
// the tenant/owner/stack and pins target.WorkerID to that server's active
// worker. A mismatched or missing server fails closed (ok=false).
func resolveTargetServerWorker(ctx context.Context, tx *sql.Tx, target AdoptedTarget) (AdoptedTarget, bool, error) {
	serverID := strings.TrimSpace(target.ServerID)
	if serverID == "" {
		return target, true, nil
	}
	var workerID string
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(s.worker_id, '')
		FROM servers s
		JOIN stacks st ON st.tenant_id = s.tenant_id AND st.id = s.stack_id
			AND st.owner_subject_id = s.owner_subject_id AND st.deleted_at IS NULL
		JOIN workers w ON w.tenant_id = s.tenant_id AND w.id = s.worker_id
			AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')
		WHERE s.tenant_id = $1 AND s.id = $2 AND s.stack_id = $3 AND s.owner_subject_id = $4
			AND lower(btrim(COALESCE(s.lifecycle_state, ''))) NOT IN ('decommissioning','decommissioned')
			AND s.decommissioned_at IS NULL`,
		strings.TrimSpace(target.TenantID), serverID, strings.TrimSpace(target.StackID), strings.TrimSpace(target.OwnerID)).
		Scan(&workerID)
	if errors.Is(err, sql.ErrNoRows) {
		return target, false, nil
	}
	if err != nil {
		return target, false, err
	}
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		return target, false, nil
	}
	if wantWorker := strings.TrimSpace(target.WorkerID); wantWorker != "" && wantWorker != workerID {
		return target, false, nil
	}
	target.WorkerID = workerID
	return target, true, nil
}

func (s *EnrollmentStore) queryFileObservedCandidates(ctx context.Context, tx *sql.Tx, target AdoptedTarget) ([]observedHACandidate, error) {
	files, err := s.ownedFiles(ctx, tx, strings.TrimSpace(target.TenantID), strings.TrimSpace(target.OwnerID), strings.TrimSpace(target.StackID))
	if err != nil {
		return nil, err
	}
	var out []observedHACandidate
	for _, b := range files {
		if b == nil || b.Instance == nil || b.Instance.Core == nil || b.Instance.ManagementScope != observedManagementScope {
			continue
		}
		serverID, active, activeErr := lookupActiveFileBindingNode(ctx, tx, b, strings.TrimSpace(target.OwnerID))
		if activeErr != nil {
			return nil, activeErr
		}
		if !active {
			continue
		}
		cid, inconsistent := bindingContainerIdentity(b)
		if inconsistent {
			continue
		}
		detached, detErr := fileDetached(ctx, tx, b)
		if detErr != nil {
			return nil, detErr
		}
		out = append(out, observedHACandidate{
			BindingRef:     b.Instance.BindingRef,
			RuntimeAgentID: b.RuntimeAgentID,
			ServerID:       serverID,
			InstanceRef:    b.Target.InstanceRef,
			ContainerID:    cid,
			Endpoint:       b.Instance.Core.Endpoint(),
			Client:         b.Instance.Core,
			Binding:        b,
			Detached:       detached,
			Scope:          b.Instance.ManagementScope,
		})
	}
	return out, nil
}

// lookupActiveFileBindingNode verifies a file-based binding's runtime agent is
// still an approved worker whose access is still valid attached to a node of this stack and
// resolves its server ID when present.
func lookupActiveFileBindingNode(ctx context.Context, tx *sql.Tx, b *OwnerBinding, ownerID string) (string, bool, error) {
	agentID := strings.TrimSpace(b.RuntimeAgentID)
	if agentID == "" {
		return "", false, nil
	}
	var serverID string
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(s.id, '')
		FROM workers w
		JOIN nodes n ON n.tenant_id = w.tenant_id AND n.stack_id = $2 AND n.worker_id = w.id
		LEFT JOIN servers s ON s.tenant_id = w.tenant_id AND s.stack_id = $2 AND s.worker_id = w.id AND s.owner_subject_id = $4
			AND lower(btrim(COALESCE(s.lifecycle_state, ''))) NOT IN ('decommissioning','decommissioned') AND s.decommissioned_at IS NULL
		WHERE w.tenant_id = $1 AND w.id = $3 AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')
		LIMIT 1`,
		strings.TrimSpace(b.TenantID), strings.TrimSpace(b.StackID), agentID, ownerID).Scan(&serverID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return strings.TrimSpace(serverID), true, nil
}

// selectObservedCandidate selects the single unambiguous active observed
// read-only connection matching target. It fails closed on detached connections,
// managed-only connections, worker/server/service/container/binding/endpoint
// mismatches, and ambiguous multiple distinct bindings or endpoints.
func selectObservedCandidate(candidates []observedHACandidate, target AdoptedTarget, now time.Time) (observedHACandidate, *FunctionalCheckResult) {
	var matchedActive []observedHACandidate
	sawDetached := false
	for _, c := range candidates {
		if !candidateMatchesTarget(c, target) {
			continue
		}
		if c.Detached {
			sawDetached = true
			continue
		}
		matchedActive = append(matchedActive, c)
	}
	if sawDetached {
		res := FunctionalCheckResult{
			Status:         FunctionalCheckFailed,
			Classification: FunctionalCheckClassAuthRefused,
			ReasonCode:     "home_assistant_connection_detached",
			CheckedAt:      now,
			ReadOnly:       true,
		}
		return observedHACandidate{}, &res
	}
	if len(matchedActive) == 0 {
		res := notConfiguredResult(now, "read_only_connection_unavailable")
		return observedHACandidate{}, &res
	}
	return disambiguateObservedCandidates(matchedActive, target, now)
}

func candidateMatchesTarget(c observedHACandidate, target AdoptedTarget) bool {
	if c.Scope != observedManagementScope {
		return false
	}
	if wantRef := strings.TrimSpace(target.BindingRef); wantRef != "" && c.BindingRef != wantRef {
		return false
	}
	if wantWorker := strings.TrimSpace(target.WorkerID); wantWorker != "" && strings.TrimSpace(c.RuntimeAgentID) != wantWorker {
		return false
	}
	if wantServer := strings.TrimSpace(target.ServerID); wantServer != "" && strings.TrimSpace(c.ServerID) != wantServer {
		return false
	}
	if wantEndpoint := strings.TrimSpace(target.Endpoint); wantEndpoint != "" && !SameEndpoint(c.Endpoint, wantEndpoint) {
		return false
	}
	return candidateMatchesServiceIdentity(c, target)
}

func isHexLower(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return len(s) > 0
}

func candidateMatchesServiceIdentity(c observedHACandidate, target AdoptedTarget) bool {
	explicitAnchor := strings.TrimSpace(target.BindingRef) != "" || strings.TrimSpace(target.Endpoint) != ""
	wantContainer := strings.TrimSpace(target.ContainerID)
	candContainer := strings.TrimSpace(c.ContainerID)
	candRef := strings.TrimSpace(c.InstanceRef)

	if wantContainer != "" {
		if candContainer != "" {
			return candContainer == wantContainer
		}
		if candRef == wantContainer {
			return true
		}
		// Never match a container-bound target solely via a reusable service key
		// or missing container/instance identity; require an explicit positive
		// binding_ref/endpoint anchor (resolved from container-matched inventory).
		return explicitAnchor
	}

	wantService := strings.TrimSpace(target.ServiceID)
	wantKey := strings.TrimSpace(target.ServiceKey)
	if wantService == "" && wantKey == "" {
		return true
	}
	if candRef != "" {
		return candRef == wantService || candRef == wantKey
	}
	return explicitAnchor
}

func disambiguateObservedCandidates(matchedActive []observedHACandidate, target AdoptedTarget, now time.Time) (observedHACandidate, *FunctionalCheckResult) {
	chosen := matchedActive[0]
	wantRef := strings.TrimSpace(target.BindingRef)
	for _, other := range matchedActive[1:] {
		if !SameEndpoint(chosen.Endpoint, other.Endpoint) || (wantRef == "" && chosen.BindingRef != other.BindingRef) {
			res := FunctionalCheckResult{
				Status:         FunctionalCheckFailed,
				Classification: FunctionalCheckClassAmbiguous,
				ReasonCode:     "home_assistant_target_ambiguous",
				CheckedAt:      now,
				ReadOnly:       true,
			}
			return observedHACandidate{}, &res
		}
	}
	return chosen, nil
}

func notConfiguredResult(at time.Time, reason string) FunctionalCheckResult {
	return FunctionalCheckResult{
		Status:         FunctionalCheckNotRun,
		Classification: FunctionalCheckClassNotConfigured,
		ReasonCode:     reason,
		CheckedAt:      at,
		ReadOnly:       true,
	}
}

func lookupFailedResult(at time.Time) FunctionalCheckResult {
	return FunctionalCheckResult{
		Status:         FunctionalCheckUnknown,
		Classification: FunctionalCheckClassUnreachable,
		ReasonCode:     "read_only_connection_lookup_failed",
		CheckedAt:      at,
		ReadOnly:       true,
	}
}
