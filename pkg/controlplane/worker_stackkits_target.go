package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// WorkerStackKitsTargetResourceKey holds the StackKits release Homelab
// approved for a worker's node. Homelab owns it; heartbeats never replace it.
const WorkerStackKitsTargetResourceKey = "stackkits_target"

// WorkerStackKitsInstalledResourceKey holds the StackKits release a node's
// Guard last reported as installed. A Guard that cannot converge reports none,
// so this is what a damaged server is on.
const WorkerStackKitsInstalledResourceKey = "stackkits_installed"

// Outcomes of the owner-approved governed `stackkit upgrade` to a target.
const (
	StackKitsTargetSucceeded = "succeeded"
	StackKitsTargetFailed    = "failed"
	// StackKitsTargetApproved lets the runtime endpoint serve the node the
	// release before the upgrade runs, so that the release's own CLI performs it.
	StackKitsTargetApproved = "approved"
)

// UpgradeCapableStackKitsRelease is the first published StackKits release whose
// own CLI can finish `stackkit upgrade` on every home. Empty means there is
// none, and every update is on hold: the pull request that pins that release
// names it here and thereby offers updates again. A CLI before v0.67.18 ends
// each archive download after 30 seconds, every CLI up to v0.69.11 ends the
// whole upgrade after 15 minutes (kombify-StackKits-qa4u), and every CLI up to
// v0.70.14 fails with stale Guard operations digest after Guard self-updates
// (platform-7rni.10.99.3). A node below this release installs the target CLI
// first.
const UpgradeCapableStackKitsRelease = "v0.70.16"

// StackKitsUpdatesOnHold takes the StackKits update of every deployed node off:
// it is not offered, not started automatically and refused at dispatch.
const StackKitsUpdatesOnHold = UpgradeCapableStackKitsRelease == ""

// StackKitsTargetSourceCLIFirst marks an upgrade whose node installs the target
// CLI first, because its own CLI cannot finish the upgrade's downloads
// (UpgradeCapableStackKitsRelease). Previous names the release that compiled
// the node's plan; the mark stays until an upgrade succeeded.
const StackKitsTargetSourceCLIFirst = "cli_first"

// StackKitsTargetSourceRefusedHome marks a node that got the CLI because its own
// one refuses the stored description of its home (jobs.StackKitsRefusesHome).
// The target CLI backs the home up from its last signed Apply, but refuses the
// description too, so no upgrade can run: only a corrected description, applied
// as a change, brings the home forward. No change waits for an upgrade there.
const StackKitsTargetSourceRefusedHome = "refused_home"

// StackKitsTargetSourceFirstRollout marks the target a stack's first rollout
// records: the node holds no applied deployment, so no plan of an older CLI
// can break, and the first INIT must run on the release that authored its
// candidate. An owner-approved governed upgrade records no source.
const StackKitsTargetSourceFirstRollout = "first_rollout"

// WorkerStackKitsTarget is the owner-approved StackKits release of a node and
// the outcome of the governed upgrade to it. The runtime bundle endpoint
// serves a published release to a deployed node only while it is the target
// of a succeeded upgrade, of an approved one that installs the CLI first, of the
// stack's first rollout, or of a refused home (Source).
type WorkerStackKitsTarget struct {
	Version    string    `json:"version"`
	Outcome    string    `json:"outcome"`
	Source     string    `json:"source,omitempty"`
	Previous   string    `json:"previous,omitempty"`
	ApprovedBy string    `json:"approved_by,omitempty"`
	JobID      string    `json:"job_id,omitempty"`
	RecordedAt time.Time `json:"recorded_at"`
	// Home is what the node proved about the home after a failed update (one of
	// the StackKitsHome values); empty when nothing is confirmed.
	Home string `json:"home,omitempty"`
}

// What a StackKits update left on a home, as far as the node proved it.
const (
	StackKitsHomeUpdated          = "updated"
	StackKitsHomeReturned         = "returned"
	StackKitsHomeReturnedWithData = "returned_with_data"
	StackKitsHomeUnchanged        = "unchanged"
	StackKitsHomeUnfinished       = "unfinished"
)

// WorkerStackKitsTargetRecorder records a node's approved StackKits target.
type WorkerStackKitsTargetRecorder interface {
	RecordWorkerStackKitsTarget(ctx context.Context, tenantID, workerID string, target WorkerStackKitsTarget) error
}

// WorkerStackKitsTargetCASRecorder atomically records a node's approved
// StackKits target only while the locked worker row satisfies allow.
type WorkerStackKitsTargetCASRecorder interface {
	RecordWorkerStackKitsTargetIf(ctx context.Context, tenantID, workerID string, target WorkerStackKitsTarget, allow func(current *Worker) bool) (bool, error)
}

// WorkerStackKitsTargetOf reads the recorded target of a worker.
func WorkerStackKitsTargetOf(worker *Worker) (WorkerStackKitsTarget, bool) {
	var target WorkerStackKitsTarget
	if worker == nil || worker.Resources[WorkerStackKitsTargetResourceKey] == nil {
		return target, false
	}
	raw, err := json.Marshal(worker.Resources[WorkerStackKitsTargetResourceKey])
	if err != nil || json.Unmarshal(raw, &target) != nil || strings.TrimSpace(target.Version) == "" {
		return WorkerStackKitsTarget{}, false
	}
	return target, true
}

// WorkerStackKitsTargetServes reports whether the worker's recorded target
// lets the runtime bundle endpoint serve its node the given release. The
// endpoint and the command dispatch read this one predicate, so a command
// never names a release the node is not served. While updates are on hold an
// approved upgrade serves nothing; a succeeded one, a first rollout and a
// refused home, which gets no upgrade, stay.
func WorkerStackKitsTargetServes(worker *Worker, release string) bool {
	target, ok := WorkerStackKitsTargetOf(worker)
	return ok && (target.Outcome == StackKitsTargetSucceeded ||
		(target.Outcome == StackKitsTargetApproved && (!StackKitsUpdatesOnHold || target.Source == StackKitsTargetSourceRefusedHome))) &&
		stackKitsReleaseTag(target.Version) == stackKitsReleaseTag(release)
}

// WorkerStackKitsUpgradeUnfinished returns the release that compiled the node's
// plan while the node runs, or may run, the newer CLI of an upgrade that did not
// succeed, or "". Only a node that reports that same release as installed is
// back on it; a node that reports none (its Guard could not converge) is not.
func WorkerStackKitsUpgradeUnfinished(worker *Worker, installed string) string {
	target, ok := WorkerStackKitsTargetOf(worker)
	if !ok || target.Source != StackKitsTargetSourceCLIFirst || target.Outcome == StackKitsTargetSucceeded ||
		target.Previous == "" {
		return ""
	}
	if target.Outcome != StackKitsTargetApproved &&
		stackKitsReleaseTag(installed) == stackKitsReleaseTag(target.Previous) {
		return ""
	}
	return stackKitsReleaseTag(target.Previous)
}

func stackKitsReleaseTag(version string) string {
	return "v" + strings.TrimPrefix(strings.TrimSpace(version), "v")
}

func stackKitsTargetValue(target WorkerStackKitsTarget) (map[string]any, error) {
	target.Version = strings.TrimSpace(target.Version)
	if target.Version == "" || (target.Outcome != StackKitsTargetSucceeded && target.Outcome != StackKitsTargetFailed && target.Outcome != StackKitsTargetApproved) {
		return nil, fmt.Errorf("controlplane: StackKits target needs a version and an outcome")
	}
	if target.RecordedAt.IsZero() {
		target.RecordedAt = time.Now().UTC()
	}
	raw, err := json.Marshal(target)
	if err != nil {
		return nil, err
	}
	var value map[string]any
	return value, json.Unmarshal(raw, &value)
}

func (s *PostgresStore) RecordWorkerStackKitsTarget(ctx context.Context, tenantID, workerID string, target WorkerStackKitsTarget) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	value, err := stackKitsTargetValue(target)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{WorkerStackKitsTargetResourceKey: value})
	if err != nil {
		return err
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		result, execErr := tx.ExecContext(ctx, `
			UPDATE workers
			SET resources_json = COALESCE(resources_json, '{}'::jsonb) || $3::jsonb, updated_at = now()
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, workerID, string(patch))
		if execErr != nil {
			return execErr
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr == nil && rows == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (s *PostgresStore) RecordWorkerStackKitsTargetIf(ctx context.Context, tenantID, workerID string, target WorkerStackKitsTarget, allow func(current *Worker) bool) (bool, error) {
	if s == nil || s.db == nil {
		return false, fmt.Errorf("controlplane: database not configured")
	}
	value, err := stackKitsTargetValue(target)
	if err != nil {
		return false, err
	}
	patch, err := json.Marshal(map[string]any{WorkerStackKitsTargetResourceKey: value})
	if err != nil {
		return false, err
	}
	recorded := false
	err = s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var stackID string
		var rawResources []byte
		if scanErr := tx.QueryRowContext(ctx, `
			SELECT COALESCE(stack_id, ''), COALESCE(resources_json, '{}'::jsonb)
			FROM workers
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, tenantID, workerID).Scan(&stackID, &rawResources); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}
		var resources map[string]any
		if len(rawResources) > 0 {
			if unmarshalErr := json.Unmarshal(rawResources, &resources); unmarshalErr != nil {
				return fmt.Errorf("controlplane: decode worker resources: %w", unmarshalErr)
			}
		}
		current := &Worker{ID: workerID, TenantID: tenantID, StackID: stackID, Resources: resources}
		if allow != nil && !allow(current) {
			return nil
		}
		result, execErr := tx.ExecContext(ctx, `
			UPDATE workers
			SET resources_json = COALESCE(resources_json, '{}'::jsonb) || $3::jsonb, updated_at = now()
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, workerID, string(patch))
		if execErr != nil {
			return execErr
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr == nil && rows == 0 {
			return ErrNotFound
		}
		recorded = true
		return nil
	})
	return recorded, err
}

func (s *MemoryStore) RecordWorkerStackKitsTarget(_ context.Context, tenantID, workerID string, target WorkerStackKitsTarget) error {
	value, err := stackKitsTargetValue(target)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := workerKey(tenantID, workerID)
	worker, ok := s.worker[key]
	if !ok {
		return ErrNotFound
	}
	worker.Resources = cloneMap(worker.Resources)
	if worker.Resources == nil {
		worker.Resources = map[string]any{}
	}
	worker.Resources[WorkerStackKitsTargetResourceKey] = value
	s.worker[key] = worker
	return nil
}

func (s *MemoryStore) RecordWorkerStackKitsTargetIf(_ context.Context, tenantID, workerID string, target WorkerStackKitsTarget, allow func(current *Worker) bool) (bool, error) {
	value, err := stackKitsTargetValue(target)
	if err != nil {
		return false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := workerKey(tenantID, workerID)
	worker, ok := s.worker[key]
	if !ok {
		return false, ErrNotFound
	}
	current := &Worker{
		ID:        worker.ID,
		TenantID:  worker.TenantID,
		StackID:   worker.StackID,
		Resources: cloneMap(worker.Resources),
	}
	if allow != nil && !allow(current) {
		return false, nil
	}
	worker.Resources = cloneMap(worker.Resources)
	if worker.Resources == nil {
		worker.Resources = map[string]any{}
	}
	worker.Resources[WorkerStackKitsTargetResourceKey] = value
	s.worker[key] = worker
	return true, nil
}
