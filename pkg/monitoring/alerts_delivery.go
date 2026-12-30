package monitoring

import (
	"context"
	"time"
)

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
