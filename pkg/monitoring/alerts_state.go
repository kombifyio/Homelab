package monitoring

import (
	"context"
	"sort"
	"strings"
)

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

func alertStateTenantID(state AlertState) string {
	if tenantID := strings.TrimSpace(state.TenantID); tenantID != "" {
		return tenantID
	}
	if tenantID := firstLabelValue(state.Rule.Labels, "tenant_id", "organization_id"); tenantID != "" {
		return tenantID
	}
	return firstLabelValue(state.Labels, "tenant_id", "organization_id")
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
