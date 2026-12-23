package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const (
	// ServerMaintenanceWindowKey is the servers.metadata_json member that holds
	// the owner's current (or last) maintenance window of the machine.
	ServerMaintenanceWindowKey = "maintenance_window"
	// ServerMaintenanceHistoryKey holds the windows that ended or were replaced,
	// so availability can count them as planned time after the fact.
	ServerMaintenanceHistoryKey = "maintenance_history"
	// MaxServerMaintenanceWindow bounds one window.
	MaxServerMaintenanceWindow = 7 * 24 * time.Hour
	// MaxServerMaintenanceReason bounds the free-text reason.
	MaxServerMaintenanceReason = 200

	serverMaintenanceHistoryRetention = 91 * 24 * time.Hour
	serverMaintenanceHistoryCap       = 64
)

// ErrServerMaintenanceWindow is returned for a window the store refuses.
var ErrServerMaintenanceWindow = errors.New("controlplane: invalid maintenance window")

// ServerMaintenanceWindow is the owner's statement that a machine is in planned
// maintenance from StartsAt to EndsAt.
type ServerMaintenanceWindow struct {
	StartsAt time.Time
	EndsAt   time.Time
	Reason   string
}

// ServerMaintenanceInterval is a window as availability reads it.
type ServerMaintenanceInterval struct {
	Start time.Time
	End   time.Time
}

// ServerMaintenanceWindowWriter starts or ends the owner's maintenance window.
// A nil window ends the current one at now. The write is bound to tenant,
// server and owner; a server outside that triple is ErrNotFound.
//
// Like the availability confirmation it merges into servers.metadata_json
// under the row lock the aggregate's own writes take, and it is not a state
// transition.
type ServerMaintenanceWindowWriter interface {
	SetServerMaintenanceWindow(ctx context.Context, tenantID, ownerSubjectID, serverID string, window *ServerMaintenanceWindow, now time.Time) (*ServerRuntime, error)
}

// ValidateServerMaintenanceWindow checks a window that starts now.
func ValidateServerMaintenanceWindow(window ServerMaintenanceWindow, now time.Time) error {
	if window.EndsAt.IsZero() || !window.EndsAt.After(now) {
		return fmt.Errorf("%w: ends_at must be in the future", ErrServerMaintenanceWindow)
	}
	if window.EndsAt.Sub(now) > MaxServerMaintenanceWindow {
		return fmt.Errorf("%w: a window lasts at most 7 days", ErrServerMaintenanceWindow)
	}
	if len(window.Reason) > MaxServerMaintenanceReason {
		return fmt.Errorf("%w: reason is too long", ErrServerMaintenanceWindow)
	}
	return nil
}

func maintenanceWindowFromMap(raw map[string]any) (ServerMaintenanceWindow, bool) {
	startsText, _ := raw["starts_at"].(string)
	endsText, _ := raw["ends_at"].(string)
	starts, startErr := time.Parse(time.RFC3339, startsText)
	ends, endErr := time.Parse(time.RFC3339, endsText)
	if startErr != nil || endErr != nil || !ends.After(starts) {
		return ServerMaintenanceWindow{}, false
	}
	reason, _ := raw["reason"].(string)
	return ServerMaintenanceWindow{StartsAt: starts.UTC(), EndsAt: ends.UTC(), Reason: strings.TrimSpace(reason)}, true
}

func maintenanceWindowMap(window ServerMaintenanceWindow) map[string]any {
	out := map[string]any{
		"starts_at": window.StartsAt.UTC().Format(time.RFC3339),
		"ends_at":   window.EndsAt.UTC().Format(time.RFC3339),
	}
	if window.Reason != "" {
		out["reason"] = window.Reason
	}
	return out
}

// ServerMaintenanceWindowOf reads the window that is active at now. It reports
// false for an absent, malformed, not yet started or already ended window.
func ServerMaintenanceWindowOf(server ServerRuntime, now time.Time) (ServerMaintenanceWindow, bool) {
	raw, ok := server.Metadata[ServerMaintenanceWindowKey].(map[string]any)
	if !ok {
		return ServerMaintenanceWindow{}, false
	}
	window, ok := maintenanceWindowFromMap(raw)
	if !ok || now.Before(window.StartsAt) || !now.Before(window.EndsAt) {
		return ServerMaintenanceWindow{}, false
	}
	return window, true
}

// ServerMaintenanceActiveAt reports whether the machine was in planned
// maintenance at the instant at: the current window or any recorded one.
func ServerMaintenanceActiveAt(server ServerRuntime, at time.Time) bool {
	at = at.UTC()
	for _, interval := range ServerMaintenanceIntervals(server) {
		if !at.Before(interval.Start) && at.Before(interval.End) {
			return true
		}
	}
	return false
}

// ServerMaintenanceIntervals lists every recorded window of the machine, the
// current one included, as stored (an early end already shortened its window).
func ServerMaintenanceIntervals(server ServerRuntime) []ServerMaintenanceInterval {
	out := []ServerMaintenanceInterval{}
	if history, ok := server.Metadata[ServerMaintenanceHistoryKey].([]any); ok {
		for _, item := range history {
			if raw, ok := item.(map[string]any); ok {
				if window, ok := maintenanceWindowFromMap(raw); ok {
					out = append(out, ServerMaintenanceInterval{Start: window.StartsAt, End: window.EndsAt})
				}
			}
		}
	}
	if raw, ok := server.Metadata[ServerMaintenanceWindowKey].(map[string]any); ok {
		if window, ok := maintenanceWindowFromMap(raw); ok {
			out = append(out, ServerMaintenanceInterval{Start: window.StartsAt, End: window.EndsAt})
		}
	}
	return out
}

// nextMaintenanceMetadata applies a window write to a metadata map: the window
// that was current moves into the history (shortened to now when it was still
// running), then the new window replaces it, or none does when window is nil.
func nextMaintenanceMetadata(metadata map[string]any, window *ServerMaintenanceWindow, now time.Time) map[string]any {
	next := cloneMap(metadata)
	if next == nil {
		next = map[string]any{}
	}
	history := []any{}
	if raw, ok := next[ServerMaintenanceHistoryKey].([]any); ok {
		history = append(history, raw...)
	}
	if raw, ok := next[ServerMaintenanceWindowKey].(map[string]any); ok {
		if current, ok := maintenanceWindowFromMap(raw); ok {
			if current.EndsAt.After(now) {
				current.EndsAt = now
			}
			if current.EndsAt.After(current.StartsAt) {
				history = append(history, maintenanceWindowMap(current))
			}
		}
	}
	cutoff := now.Add(-serverMaintenanceHistoryRetention)
	kept := make([]map[string]any, 0, len(history))
	for _, item := range history {
		raw, _ := item.(map[string]any)
		if w, ok := maintenanceWindowFromMap(raw); ok && w.EndsAt.After(cutoff) {
			kept = append(kept, raw)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool {
		a, _ := maintenanceWindowFromMap(kept[i])
		b, _ := maintenanceWindowFromMap(kept[j])
		return a.StartsAt.Before(b.StartsAt)
	})
	if len(kept) > serverMaintenanceHistoryCap {
		kept = kept[len(kept)-serverMaintenanceHistoryCap:]
	}
	if len(kept) == 0 {
		delete(next, ServerMaintenanceHistoryKey)
	} else {
		stored := make([]any, len(kept))
		for i := range kept {
			stored[i] = kept[i]
		}
		next[ServerMaintenanceHistoryKey] = stored
	}
	if window == nil {
		delete(next, ServerMaintenanceWindowKey)
	} else {
		next[ServerMaintenanceWindowKey] = maintenanceWindowMap(*window)
	}
	return next
}

func normalizedMaintenanceWindow(window *ServerMaintenanceWindow, now time.Time) (*ServerMaintenanceWindow, error) {
	if window == nil {
		return nil, nil
	}
	normalized := ServerMaintenanceWindow{StartsAt: now.UTC().Truncate(time.Second), EndsAt: window.EndsAt.UTC().Truncate(time.Second), Reason: strings.TrimSpace(window.Reason)}
	if err := ValidateServerMaintenanceWindow(normalized, now.UTC()); err != nil {
		return nil, err
	}
	return &normalized, nil
}

// SetServerMaintenanceWindow implements ServerMaintenanceWindowWriter.
func (s *PostgresStore) SetServerMaintenanceWindow(ctx context.Context, tenantID, ownerSubjectID, serverID string, window *ServerMaintenanceWindow, now time.Time) (*ServerRuntime, error) {
	ownerSubjectID, serverID = strings.TrimSpace(ownerSubjectID), strings.TrimSpace(serverID)
	if ownerSubjectID == "" || serverID == "" {
		return nil, ErrNotFound
	}
	normalized, err := normalizedMaintenanceWindow(window, now)
	if err != nil {
		return nil, err
	}
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	var out *ServerRuntime
	err = s.withTenant(ctx, strings.TrimSpace(tenantID), func(tx *sql.Tx) error {
		var raw []byte
		if scanErr := tx.QueryRowContext(ctx, `
			SELECT COALESCE(metadata_json, '{}'::jsonb)::text FROM servers
			WHERE tenant_id = $1 AND id = $2 AND owner_subject_id = $3 FOR UPDATE`,
			strings.TrimSpace(tenantID), serverID, ownerSubjectID).Scan(&raw); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}
		var metadata map[string]any
		if decodeErr := decodeObject(raw, &metadata); decodeErr != nil {
			return decodeErr
		}
		encoded, encodeErr := marshalObject(nextMaintenanceMetadata(metadata, normalized, now.UTC()))
		if encodeErr != nil {
			return encodeErr
		}
		row, rowErr := scanServerRuntime(tx.QueryRowContext(ctx, `
			UPDATE servers SET metadata_json = $4::jsonb, updated_at = now()
			WHERE tenant_id = $1 AND id = $2 AND owner_subject_id = $3
			RETURNING `+s.serverColumns(),
			strings.TrimSpace(tenantID), serverID, ownerSubjectID, encoded))
		if rowErr != nil {
			return rowErr
		}
		out = row
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetServerMaintenanceWindow implements ServerMaintenanceWindowWriter for the
// memory store.
func (s *MemoryStore) SetServerMaintenanceWindow(_ context.Context, tenantID, ownerSubjectID, serverID string, window *ServerMaintenanceWindow, now time.Time) (*ServerRuntime, error) {
	normalized, err := normalizedMaintenanceWindow(window, now)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	server, ok := s.servers[strings.TrimSpace(serverID)]
	if !ok || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(ownerSubjectID) == "" ||
		server.TenantID != strings.TrimSpace(tenantID) || server.OwnerSubjectID != strings.TrimSpace(ownerSubjectID) {
		return nil, ErrNotFound
	}
	server.Metadata = nextMaintenanceMetadata(server.Metadata, normalized, now.UTC())
	server.UpdatedAt = s.now()
	s.servers[server.ID] = server
	return cloneServerRuntime(server), nil
}

var (
	_ ServerMaintenanceWindowWriter = (*PostgresStore)(nil)
	_ ServerMaintenanceWindowWriter = (*MemoryStore)(nil)
)
