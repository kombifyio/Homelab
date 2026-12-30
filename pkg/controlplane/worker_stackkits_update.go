package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
)

// Homelab-owned worker keys of StackKits update management (D-2026-11-02-03).
// Heartbeats and Guard inventory never replace them.
const (
	// WorkerStackKitsUpdateBehaviorResourceKey holds the node's update setting.
	WorkerStackKitsUpdateBehaviorResourceKey = "stackkits_update_behavior"
	// WorkerStackKitsUpdateAttemptResourceKey holds the one update Homelab
	// started without a click: automatically or as a security patch.
	WorkerStackKitsUpdateAttemptResourceKey = "stackkits_update_attempt"
)

// Update settings of a node (D-2026-11-12-06), one setting for the StackKits
// release and the applications it manages. The default is ask.
//
//   - ask: Homelab proposes; the owner approves a StackKits release, and a
//     checked (tested) application version is offered with one click.
//   - automatic: a StackKits release starts without a click; the newest
//     stable version of an application on its installed major line applies as
//     soon as it is known, or in the hours the owner chose.
//   - with_stackkits_releases: applications change only with a StackKits
//     release; a StackKits release itself is approved like ask.
//
// Security fixes are offered in every setting. A stored legacy `approve`
// reads as ask.
const (
	StackKitsUpdateAsk                   = "ask"
	StackKitsUpdateAutomatic             = "automatic"
	StackKitsUpdateWithStackKitsReleases = "with_stackkits_releases"
)

// ValidStackKitsUpdateBehavior reports whether behavior is a setting value.
func ValidStackKitsUpdateBehavior(behavior string) bool {
	switch behavior {
	case StackKitsUpdateAsk, StackKitsUpdateAutomatic, StackKitsUpdateWithStackKitsReleases:
		return true
	}
	return false
}

// Triggers of an update Homelab starts without a click.
const (
	StackKitsUpdateTriggerAutomatic = "automatic"
	StackKitsUpdateTriggerSecurity  = "security"
)

// WorkerStackKitsUpdateBehavior is the update setting of a node. Without an
// ApplicationWindow, Automatic updates applications at any time.
type WorkerStackKitsUpdateBehavior struct {
	Behavior          string        `json:"behavior"`
	ApplicationWindow *UpdateWindow `json:"application_window,omitempty"`
	SetBy             string        `json:"set_by,omitempty"`
	SetAt             time.Time     `json:"set_at"`
}

// ApplicationsOpen reports whether Automatic may start an application update
// now, and when that time ends. Without a window it never closes and until is
// zero. A stored window that cannot be read keeps applications closed.
func (b WorkerStackKitsUpdateBehavior) ApplicationsOpen(now time.Time) (until time.Time, ok bool) {
	if b.Behavior != StackKitsUpdateAutomatic || b.ApplicationWindow == nil {
		return time.Time{}, b.Behavior == StackKitsUpdateAutomatic
	}
	_, until, ok = b.ApplicationWindow.Active(now)
	return until, ok
}

// ValidUpdateSetting accepts a window only with Automatic, which it limits to
// certain hours.
func ValidUpdateSetting(behavior string, window *UpdateWindow) bool {
	return ValidStackKitsUpdateBehavior(behavior) &&
		(window == nil || (behavior == StackKitsUpdateAutomatic && window.Valid()))
}

// Retrying a PUT must not mint another attempt for the same slot.
func (b WorkerStackKitsUpdateBehavior) unchanged(next WorkerStackKitsUpdateBehavior) bool {
	return !b.SetAt.IsZero() && b.SetBy == next.SetBy && b.Behavior == next.Behavior &&
		reflect.DeepEqual(b.ApplicationWindow, next.ApplicationWindow)
}

// On initial registration there is no previous worker row to protect the
// owner's policy. Only the owner setting operation may create it.
func withoutWorkerUpdateSetting(resources map[string]any) map[string]any {
	if _, ok := resources[WorkerStackKitsUpdateBehaviorResourceKey]; ok {
		resources = cloneMap(resources)
		delete(resources, WorkerStackKitsUpdateBehaviorResourceKey)
	}
	return resources
}

// WorkerStackKitsUpdateAttempt is the update Homelab started for a release
// without a click. One release is started at most once this way; a failed one
// waits for the owner's Approve.
type WorkerStackKitsUpdateAttempt struct {
	Version   string    `json:"version"`
	Trigger   string    `json:"trigger"`
	JobID     string    `json:"job_id,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// Patched says what a security patch fixed and why, from its release
	// notes, so the owner still reads it after the update moved the node.
	Patched []StackKitsPatchNote `json:"patched,omitempty"`
}

// StackKitsPatchNote is one security release note: the app and the fix.
type StackKitsPatchNote struct {
	App  string `json:"app,omitempty"`
	Text string `json:"text"`
}

// WorkerStackKitsUpdateStore persists the update setting and the started
// update of a node.
type WorkerStackKitsUpdateStore interface {
	SetWorkerStackKitsUpdateBehavior(ctx context.Context, tenantID, workerID string, behavior WorkerStackKitsUpdateBehavior) error
	// ClaimWorkerStackKitsUpdateAttempt records the attempt only when the node
	// has none for that release yet; false means another evaluation owns it.
	ClaimWorkerStackKitsUpdateAttempt(ctx context.Context, tenantID, workerID string, attempt WorkerStackKitsUpdateAttempt) (bool, error)
	// ReleaseWorkerStackKitsUpdateAttempt removes an attempt for that release
	// whose job never started, so a later evaluation may start it.
	ReleaseWorkerStackKitsUpdateAttempt(ctx context.Context, tenantID, workerID, version string) error
	RecordWorkerStackKitsUpdateAttemptJob(ctx context.Context, tenantID, workerID, version, jobID string) error
}

// WorkerStackKitsUpdateBehaviorOf reads a node's update setting; a node without
// one asks.
func WorkerStackKitsUpdateBehaviorOf(worker *Worker) WorkerStackKitsUpdateBehavior {
	// A damaged schedule or an unavailable zone closes application slots
	// without changing the owner's independent StackKits release behavior.
	var stored struct {
		Behavior string          `json:"behavior"`
		Window   json.RawMessage `json:"application_window"`
		SetBy    string          `json:"set_by"`
		SetAt    time.Time       `json:"set_at"`
	}
	if worker == nil || !decodeWorkerResource(worker.Resources[WorkerStackKitsUpdateBehaviorResourceKey], &stored) || !ValidStackKitsUpdateBehavior(stored.Behavior) {
		return WorkerStackKitsUpdateBehavior{Behavior: StackKitsUpdateAsk, SetBy: stored.SetBy, SetAt: stored.SetAt}
	}
	behavior := WorkerStackKitsUpdateBehavior{Behavior: stored.Behavior, SetBy: stored.SetBy, SetAt: stored.SetAt}
	var window UpdateWindow
	if stored.Behavior == StackKitsUpdateAutomatic && json.Unmarshal(stored.Window, &window) == nil && window.Valid() {
		behavior.ApplicationWindow = &window
	}
	return behavior
}

// WorkerStackKitsUpdateAttemptOf reads the update Homelab started without a click.
func WorkerStackKitsUpdateAttemptOf(worker *Worker) (WorkerStackKitsUpdateAttempt, bool) {
	var attempt WorkerStackKitsUpdateAttempt
	if worker == nil || !decodeWorkerResource(worker.Resources[WorkerStackKitsUpdateAttemptResourceKey], &attempt) || strings.TrimSpace(attempt.Version) == "" {
		return WorkerStackKitsUpdateAttempt{}, false
	}
	return attempt, true
}

func decodeWorkerResource(value any, target any) bool {
	if value == nil {
		return false
	}
	raw, err := json.Marshal(value)
	return err == nil && json.Unmarshal(raw, target) == nil
}

func resourceValue(value any) (map[string]any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}

func stackKitsUpdateBehaviorValue(behavior WorkerStackKitsUpdateBehavior) (map[string]any, error) {
	if !ValidUpdateSetting(behavior.Behavior, behavior.ApplicationWindow) || strings.TrimSpace(behavior.SetBy) == "" {
		return nil, fmt.Errorf("controlplane: invalid StackKits update setting or missing owner")
	}
	if behavior.SetAt.IsZero() {
		behavior.SetAt = time.Now().UTC()
	}
	return resourceValue(behavior)
}

func stackKitsUpdateAttemptValue(attempt WorkerStackKitsUpdateAttempt) (map[string]any, error) {
	attempt.Version = strings.TrimSpace(attempt.Version)
	if attempt.Version == "" || (attempt.Trigger != StackKitsUpdateTriggerAutomatic && attempt.Trigger != StackKitsUpdateTriggerSecurity) {
		return nil, fmt.Errorf("controlplane: a StackKits update attempt needs a release and a trigger")
	}
	if attempt.StartedAt.IsZero() {
		attempt.StartedAt = time.Now().UTC()
	}
	return resourceValue(attempt)
}

func (s *PostgresStore) SetWorkerStackKitsUpdateBehavior(ctx context.Context, tenantID, workerID string, behavior WorkerStackKitsUpdateBehavior) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	value, err := stackKitsUpdateBehaviorValue(behavior)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]any{WorkerStackKitsUpdateBehaviorResourceKey: value})
	if err != nil {
		return err
	}
	// The setting and its audit record commit together: who changed the
	// node's update setting, from what and to what.
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var previous []byte
		if err := tx.QueryRowContext(ctx, `
			SELECT resources_json->'stackkits_update_behavior'
			FROM workers WHERE tenant_id = $1 AND id = $2 AND owner_subject_id = $3 FOR UPDATE
		`, tenantID, workerID, behavior.SetBy).Scan(&previous); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		var prior WorkerStackKitsUpdateBehavior
		if json.Unmarshal(previous, &prior) == nil && prior.unchanged(behavior) {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE workers
			SET resources_json = COALESCE(resources_json, '{}'::jsonb) || $3::jsonb, updated_at = now()
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, workerID, string(raw)); err != nil {
			return err
		}
		from := prior.Behavior
		if !ValidStackKitsUpdateBehavior(from) {
			from = StackKitsUpdateAsk
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO audit_events (tenant_id, actor_subject_id, action, resource_type, resource_id, details_json)
			VALUES ($1, NULLIF($2, ''), 'worker.update_setting.changed', 'worker', $3,
				jsonb_build_object('from', $4::text, 'to', $5::text,
					'from_application_window', NULLIF($6::text,'')::jsonb->'application_window',
					'to_application_window', $7::jsonb->'stackkits_update_behavior'->'application_window'))
		`, tenantID, behavior.SetBy, workerID, from, behavior.Behavior, string(previous), string(raw))
		return err
	})
}

func (s *PostgresStore) ClaimWorkerStackKitsUpdateAttempt(ctx context.Context, tenantID, workerID string, attempt WorkerStackKitsUpdateAttempt) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("controlplane: database not configured")
	}
	value, err := stackKitsUpdateAttemptValue(attempt)
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(map[string]any{WorkerStackKitsUpdateAttemptResourceKey: value})
	if err != nil {
		return false, err
	}
	claimed := false
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		result, execErr := tx.ExecContext(ctx, `
			UPDATE workers
			SET resources_json = COALESCE(resources_json, '{}'::jsonb) || $3::jsonb, updated_at = now()
			WHERE tenant_id = $1 AND id = $2
				AND (resources_json->'stackkits_update_attempt'->>'version') IS DISTINCT FROM $4
		`, tenantID, workerID, string(raw), value["version"])
		if execErr != nil {
			return execErr
		}
		rows, rowsErr := result.RowsAffected()
		claimed = rowsErr == nil && rows == 1
		return rowsErr
	})
	return claimed, err
}

func (s *PostgresStore) ReleaseWorkerStackKitsUpdateAttempt(ctx context.Context, tenantID, workerID, version string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			UPDATE workers
			SET resources_json = resources_json - 'stackkits_update_attempt', updated_at = now()
			WHERE tenant_id = $1 AND id = $2
				AND resources_json->'stackkits_update_attempt'->>'version' = $3
				AND COALESCE(resources_json->'stackkits_update_attempt'->>'job_id', '') = ''
		`, tenantID, workerID, strings.TrimSpace(version))
		return execErr
	})
}

func (s *PostgresStore) RecordWorkerStackKitsUpdateAttemptJob(ctx context.Context, tenantID, workerID, version, jobID string) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, `
			UPDATE workers
			SET resources_json = jsonb_set(resources_json, '{stackkits_update_attempt,job_id}', to_jsonb($4::text)), updated_at = now()
			WHERE tenant_id = $1 AND id = $2
				AND resources_json->'stackkits_update_attempt'->>'version' = $3
		`, tenantID, workerID, strings.TrimSpace(version), jobID)
		return execErr
	})
}

func (s *MemoryStore) patchWorkerResource(tenantID, workerID, key string, update func(current any) (any, bool)) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := workerKey(tenantID, workerID)
	worker, ok := s.worker[id]
	if !ok {
		return false, ErrNotFound
	}
	next, changed := update(worker.Resources[key])
	if !changed {
		return false, nil
	}
	worker.Resources = cloneMap(worker.Resources)
	if worker.Resources == nil {
		worker.Resources = map[string]any{}
	}
	if next == nil {
		delete(worker.Resources, key)
	} else {
		worker.Resources[key] = next
	}
	s.worker[id] = worker
	return true, nil
}

func (s *MemoryStore) SetWorkerStackKitsUpdateBehavior(_ context.Context, tenantID, workerID string, behavior WorkerStackKitsUpdateBehavior) error {
	value, err := stackKitsUpdateBehaviorValue(behavior)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := workerKey(tenantID, workerID)
	worker, ok := s.worker[key]
	if !ok || worker.OwnerSubjectID != behavior.SetBy {
		return ErrNotFound
	}
	var prior WorkerStackKitsUpdateBehavior
	if decodeWorkerResource(worker.Resources[WorkerStackKitsUpdateBehaviorResourceKey], &prior) && prior.unchanged(behavior) {
		return nil
	}
	worker.Resources = cloneMap(worker.Resources)
	if worker.Resources == nil {
		worker.Resources = map[string]any{}
	}
	worker.Resources[WorkerStackKitsUpdateBehaviorResourceKey] = value
	s.worker[key] = worker
	return nil
}

func (s *MemoryStore) ClaimWorkerStackKitsUpdateAttempt(_ context.Context, tenantID, workerID string, attempt WorkerStackKitsUpdateAttempt) (bool, error) {
	value, err := stackKitsUpdateAttemptValue(attempt)
	if err != nil {
		return false, err
	}
	return s.patchWorkerResource(tenantID, workerID, WorkerStackKitsUpdateAttemptResourceKey, func(current any) (any, bool) {
		var existing WorkerStackKitsUpdateAttempt
		if decodeWorkerResource(current, &existing) && existing.Version == value["version"] {
			return nil, false
		}
		return value, true
	})
}

func (s *MemoryStore) ReleaseWorkerStackKitsUpdateAttempt(_ context.Context, tenantID, workerID, version string) error {
	_, err := s.patchWorkerResource(tenantID, workerID, WorkerStackKitsUpdateAttemptResourceKey, func(current any) (any, bool) {
		var existing WorkerStackKitsUpdateAttempt
		return nil, decodeWorkerResource(current, &existing) && existing.Version == strings.TrimSpace(version) && existing.JobID == ""
	})
	return err
}

func (s *MemoryStore) RecordWorkerStackKitsUpdateAttemptJob(_ context.Context, tenantID, workerID, version, jobID string) error {
	_, err := s.patchWorkerResource(tenantID, workerID, WorkerStackKitsUpdateAttemptResourceKey, func(current any) (any, bool) {
		var existing WorkerStackKitsUpdateAttempt
		if !decodeWorkerResource(current, &existing) || existing.Version != strings.TrimSpace(version) {
			return nil, false
		}
		existing.JobID = jobID
		value, valueErr := resourceValue(existing)
		return value, valueErr == nil
	})
	return err
}
