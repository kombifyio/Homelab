package monitoring

import (
	"context"
	"fmt"
	"time"
)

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
