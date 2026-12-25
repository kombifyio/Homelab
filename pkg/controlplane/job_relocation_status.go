package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

// The owner's view of native moves (homelab/docs/APPLICATION-MOVE-UNWIND.md,
// section 10): the registry attaches each move to the services it covers, so
// the Placement Board finds a running, interrupted or unwinding move again
// after a reload or a deploy.

// WorkloadRelocationStatus is one native move the registry reads: a shown
// move (job pending or running, or outcome shown and not final) or a move
// that hides an older one (Final). Section 10 of the design states which
// end state is which.
type WorkloadRelocationStatus struct {
	JobID         string
	SourceStackID string
	// SourceNodeRef, UseCase and Workloads name what the move covers, from
	// its request.
	SourceNodeRef    string
	UseCase          string
	Workloads        []string
	JobState         string
	OutcomeState     string
	UnwindProtocol   int
	UnwindState      string
	UnwindReasonCode string
	UnwindJobID      string
	UnwindJobState   string
	// Final marks a move that settled its application (aborted or moved)
	// and is newer than the oldest shown move on its stack. It is never
	// shown; it stands for the newest move of the applications it covers, so
	// an older move of them is not shown either. A move that never
	// transferred anything (preflight_failed, no outcome) is not read at all.
	// Only SourceStackID, SourceNodeRef, UseCase, Workloads, JobID, JobState,
	// OutcomeState and CreatedAt are set on it.
	Final bool
	// CanUnwind is RelocationUnwindEligible, the claim's predicate, evaluated
	// read-only at the read's time.
	CanUnwind bool
	CreatedAt time.Time
}

// relocationOutcomeField is the move's outcome in its result.
const relocationOutcomeField = "workload_relocation"

// relocationShownUnfinishedStates are the outcome states of section 3.1 that
// the owner is shown and that are unfinished. aborted and moved end a move and
// hide older ones (relocationHidingOutcomeStates); preflight_failed changed
// nothing and is skipped, hiding nothing (design section 10).
var relocationShownUnfinishedStates = []string{
	"exporting", "source_verification_required", "transferring",
	"destination_verification_required", "transfer_receipt_incomplete",
	"source_resume_required", "destination_activated_unconfirmed",
	"destination_verified", "moved_source_retirement_pending",
}

func relocationStatusActive(jobState string) bool {
	switch jobState {
	case jobStatePending, jobStateRunning:
		return true
	}
	return false
}

// relocationHidingOutcomeStates are the end states of a move that settled its
// application: a newer such move hides an older move of it (section 10).
var relocationHidingOutcomeStates = []string{"aborted", "moved"}

func relocationStatusHides(jobState, outcomeState string) bool {
	if relocationStatusActive(jobState) {
		return false
	}
	for _, state := range relocationHidingOutcomeStates {
		if state == outcomeState {
			return true
		}
	}
	return false
}

func relocationStatusShown(outcomeState string) bool {
	for _, state := range relocationShownUnfinishedStates {
		if state == outcomeState {
			return true
		}
	}
	return false
}

// relocationStatusFrom builds the status of one move from its row and the
// job its unwind record names (nil when there is none, or when that is the
// move itself).
func relocationStatusFrom(move Job, request map[string]any, previous *Job, previousState string, now time.Time) WorkloadRelocationStatus {
	outcome := relocationOutcome(move.Result)
	unwind := relocationUnwind(outcome)
	status := WorkloadRelocationStatus{JobID: move.ID, SourceStackID: move.StackID, JobState: move.State, CreatedAt: move.CreatedAt.UTC()}
	status.UseCase, _ = request["use_case"].(string)
	if raw, ok := request["workloads"].([]any); ok {
		status.Workloads = relocationStatusWorkloads(raw)
	}
	if source, ok := request["source"].(map[string]any); ok {
		status.SourceNodeRef, _ = source["node_ref"].(string)
	}
	status.OutcomeState, _ = outcome["state"].(string)
	status.UnwindProtocol = relocationInt(outcome["unwind_protocol"])
	status.UnwindState, _ = unwind["state"].(string)
	status.UnwindReasonCode, _ = unwind["reason_code"].(string)
	status.UnwindJobID, _ = unwind["job_id"].(string)
	switch {
	case status.UnwindJobID == move.ID:
		status.UnwindJobState = move.State
	case previous != nil:
		status.UnwindJobState = previousState
	}
	move.Type = jobTypeWorkloadRelocation
	status.CanUnwind = RelocationUnwindEligible(move, previous, now) == nil
	return status
}

// ListWorkloadRelocationStatuses returns the owner's native moves the
// registry reads, newest first, under tenant row security: every shown move,
// and the moves that hide an older one (Final), by the table of section 10.
// The newest move per application is chosen by the caller.
func (s *PostgresStore) ListWorkloadRelocationStatuses(ctx context.Context, tenantID, ownerID string, now time.Time) ([]WorkloadRelocationStatus, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	tenantID, ownerID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID)
	if tenantID == "" || ownerID == "" {
		return nil, fmt.Errorf("controlplane: tenant and owner required")
	}
	now = now.UTC()
	var out []WorkloadRelocationStatus
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var err error
		out, err = listWorkloadRelocationStatusesTx(ctx, tx, tenantID, ownerID, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// listWorkloadRelocationStatusesTx is ListWorkloadRelocationStatuses inside a
// transaction withTenant opened for the same tenant.
func listWorkloadRelocationStatusesTx(ctx context.Context, tx *sql.Tx, tenantID, ownerID string, now time.Time) ([]WorkloadRelocationStatus, error) {
	var out []WorkloadRelocationStatus
	moves, requests, err := listShownRelocationMovesTx(ctx, tx, tenantID, ownerID)
	if err != nil || len(moves) == 0 {
		return nil, err
	}
	// The jobs the unwind records of the shown moves name, by primary key
	// in the same transaction (a join lets the planner scan the tenant
	// per move).
	previous, err := relocationStatusUnwindJobsTx(ctx, tx, tenantID, moves)
	if err != nil {
		return nil, err
	}
	for i, move := range moves {
		var prev *Job
		prevState := ""
		if id, _ := relocationUnwind(relocationOutcome(move.Result))["job_id"].(string); id != "" && id != move.ID {
			if job, ok := previous[id]; ok {
				prev, prevState = &job, job.State
			}
		}
		out = append(out, relocationStatusFrom(move, requests[i], prev, prevState, now))
	}
	hiding, err := listHidingRelocationMovesTx(ctx, tx, tenantID, ownerID, out)
	if err != nil {
		return nil, err
	}
	out = append(out, hiding...)
	sortRelocationStatuses(out)
	return out, nil
}

func sortRelocationStatuses(statuses []WorkloadRelocationStatus) {
	sort.SliceStable(statuses, func(i, j int) bool {
		if !statuses[i].CreatedAt.Equal(statuses[j].CreatedAt) {
			return statuses[i].CreatedAt.After(statuses[j].CreatedAt)
		}
		return statuses[i].JobID > statuses[j].JobID
	})
}

// listShownRelocationMovesTx reads the owner's shown native moves, newest
// first, through jobs_workload_relocation_recent.
func listShownRelocationMovesTx(ctx context.Context, tx *sql.Tx, tenantID, ownerID string) ([]Job, []map[string]any, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, COALESCE(stack_id, ''), state, created_at,
			COALESCE(payload_json->'workload_relocation', '{}'::jsonb)::text,
			COALESCE(result_json->'workload_relocation', '{}'::jsonb)::text
		FROM jobs
		WHERE tenant_id = $1 AND type = 'workload_relocation'
			AND payload_json->>'owner_id' = $2
			AND payload_json->'workload_relocation'->>'engine' = 'native'
			AND (state IN ('pending', 'running')
				OR result_json->'workload_relocation'->>'state' = ANY($3::text[]))
		ORDER BY created_at DESC, id DESC
	`, tenantID, ownerID, "{"+strings.Join(relocationShownUnfinishedStates, ",")+"}")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var moves []Job
	var requests []map[string]any
	for rows.Next() {
		move := Job{TenantID: tenantID, Type: jobTypeWorkloadRelocation}
		var requestText, outcomeText string
		if err := rows.Scan(&move.ID, &move.StackID, &move.State, &move.CreatedAt, &requestText, &outcomeText); err != nil {
			return nil, nil, err
		}
		var request, outcome map[string]any
		if err := json.Unmarshal([]byte(requestText), &request); err != nil {
			return nil, nil, fmt.Errorf("decode move request %s: %w", move.ID, err)
		}
		if err := json.Unmarshal([]byte(outcomeText), &outcome); err != nil {
			return nil, nil, fmt.Errorf("decode move outcome %s: %w", move.ID, err)
		}
		move.Result = map[string]any{relocationOutcomeField: outcome}
		moves = append(moves, move)
		requests = append(requests, request)
	}
	return moves, requests, rows.Err()
}

// relocationHidingScope is where a hiding move can matter: the stacks of the
// shown moves, from the oldest of them on.
func relocationHidingScope(shown []WorkloadRelocationStatus) (stacks []string, since time.Time) {
	seen := map[string]bool{}
	for i, status := range shown {
		if !seen[status.SourceStackID] {
			seen[status.SourceStackID] = true
			stacks = append(stacks, status.SourceStackID)
		}
		if i == 0 || status.CreatedAt.Before(since) {
			since = status.CreatedAt
		}
	}
	sort.Strings(stacks)
	return stacks, since
}

// listHidingRelocationMovesTx reads the moves that hide an older shown move:
// settled (aborted, moved), on a stack of a shown move, not older than the
// oldest shown move, and only the newest of those that cover the same
// applications. Narrow columns: what the move covers, never its documents.
func listHidingRelocationMovesTx(ctx context.Context, tx *sql.Tx, tenantID, ownerID string, shown []WorkloadRelocationStatus) ([]WorkloadRelocationStatus, error) {
	stacks, since := relocationHidingScope(shown)
	rawStacks, err := json.Marshal(stacks)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, stack_id, state, created_at, node_ref, use_case, workloads, outcome_state
		FROM (
			SELECT DISTINCT ON (stack_id, node_ref, use_case, workloads)
				id, COALESCE(stack_id, '') AS stack_id, state, created_at,
				COALESCE(payload_json->'workload_relocation'->'source'->>'node_ref', '') AS node_ref,
				COALESCE(payload_json->'workload_relocation'->>'use_case', '') AS use_case,
				COALESCE(payload_json->'workload_relocation'->'workloads', '[]'::jsonb) AS workloads,
				result_json->'workload_relocation'->>'state' AS outcome_state
			FROM jobs
			WHERE tenant_id = $1 AND type = 'workload_relocation'
				AND created_at >= $3
				AND payload_json->>'owner_id' = $2
				AND payload_json->'workload_relocation'->>'engine' = 'native'
				AND state NOT IN ('pending', 'running')
				AND result_json->'workload_relocation'->>'state' = ANY($4::text[])
				AND stack_id IN (SELECT jsonb_array_elements_text($5::jsonb))
			ORDER BY stack_id, node_ref, use_case, workloads, created_at DESC, id DESC
		) newest
		ORDER BY created_at DESC, id DESC
	`, tenantID, ownerID, since, "{"+strings.Join(relocationHidingOutcomeStates, ",")+"}", string(rawStacks))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []WorkloadRelocationStatus
	for rows.Next() {
		status := WorkloadRelocationStatus{Final: true}
		var workloads string
		if err := rows.Scan(&status.JobID, &status.SourceStackID, &status.JobState, &status.CreatedAt, &status.SourceNodeRef, &status.UseCase, &workloads, &status.OutcomeState); err != nil {
			return nil, err
		}
		status.CreatedAt = status.CreatedAt.UTC()
		var list []any
		if err := json.Unmarshal([]byte(workloads), &list); err != nil {
			return nil, fmt.Errorf("decode move workloads %s: %w", status.JobID, err)
		}
		status.Workloads = relocationStatusWorkloads(list)
		out = append(out, status)
	}
	return out, rows.Err()
}

func relocationStatusWorkloads(raw []any) []string {
	var out []string
	for _, item := range raw {
		if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
			out = append(out, strings.TrimSpace(text))
		}
	}
	return out
}

// relocationStatusUnwindJobsTx reads the state and creation time of every
// job an unwind record of moves names (other than the move itself).
func relocationStatusUnwindJobsTx(ctx context.Context, tx *sql.Tx, tenantID string, moves []Job) (map[string]Job, error) {
	var ids []string
	for _, move := range moves {
		if id, _ := relocationUnwind(relocationOutcome(move.Result))["job_id"].(string); id != "" && id != move.ID {
			ids = append(ids, id)
		}
	}
	jobs := map[string]Job{}
	if len(ids) == 0 {
		return jobs, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, state, created_at FROM jobs
		WHERE tenant_id = $1 AND id IN (SELECT jsonb_array_elements_text($2::jsonb))
	`, tenantID, string(raw))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var job Job
		if err := rows.Scan(&job.ID, &job.State, &job.CreatedAt); err != nil {
			return nil, err
		}
		jobs[job.ID] = job
	}
	return jobs, rows.Err()
}

// ListWorkloadRelocationStatuses is the memory store's projection, with the
// same selection and order as Postgres.
func (s *MemoryStore) ListWorkloadRelocationStatuses(_ context.Context, tenantID, ownerID string, now time.Time) ([]WorkloadRelocationStatus, error) {
	tenantID, ownerID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID)
	if tenantID == "" || ownerID == "" {
		return nil, fmt.Errorf("controlplane: tenant and owner required")
	}
	now = now.UTC()
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []WorkloadRelocationStatus
	var settled []Job
	for _, job := range s.jobs {
		if job.TenantID != tenantID || job.Type != jobTypeWorkloadRelocation || job.Payload["owner_id"] != ownerID {
			continue
		}
		request := memoryJSONMap(memoryRelocationRequest(job))
		if request["engine"] != "native" {
			continue
		}
		state, _ := relocationOutcome(job.Result)["state"].(string)
		switch {
		case relocationStatusActive(job.State) || relocationStatusShown(state):
			previous := s.previousRelocationUnwindLocked(tenantID, job)
			previousState := ""
			if previous != nil {
				previousState = previous.State
			}
			out = append(out, relocationStatusFrom(*cloneJob(job), request, previous, previousState, now))
		case relocationStatusHides(job.State, state):
			settled = append(settled, *cloneJob(job))
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	out = append(out, memoryHidingRelocationStatuses(settled, out)...)
	sortRelocationStatuses(out)
	return out, nil
}

func memoryRelocationRequest(job Job) map[string]any {
	request, _ := job.Payload[relocationOutcomeField].(map[string]any)
	return request
}

// memoryHidingRelocationStatuses selects the hiding moves as Postgres does:
// on a stack of a shown move, not older than the oldest shown move, the
// newest per identical coverage.
func memoryHidingRelocationStatuses(settled []Job, shown []WorkloadRelocationStatus) []WorkloadRelocationStatus {
	stacks, since := relocationHidingScope(shown)
	inScope := map[string]bool{}
	for _, stack := range stacks {
		inScope[stack] = true
	}
	newest := map[string]WorkloadRelocationStatus{}
	for _, job := range settled {
		if !inScope[job.StackID] || job.CreatedAt.Before(since) {
			continue
		}
		request := memoryJSONMap(memoryRelocationRequest(job))
		status := WorkloadRelocationStatus{Final: true, JobID: job.ID, SourceStackID: job.StackID, JobState: job.State, CreatedAt: job.CreatedAt.UTC()}
		status.OutcomeState, _ = relocationOutcome(job.Result)["state"].(string)
		status.UseCase, _ = request["use_case"].(string)
		if source, ok := request["source"].(map[string]any); ok {
			status.SourceNodeRef, _ = source["node_ref"].(string)
		}
		workloads, _ := request["workloads"].([]any)
		status.Workloads = relocationStatusWorkloads(workloads)
		rawWorkloads, _ := json.Marshal(workloads)
		key := strings.Join([]string{status.SourceStackID, status.SourceNodeRef, status.UseCase, string(rawWorkloads)}, "\x00")
		if current, ok := newest[key]; !ok || status.CreatedAt.After(current.CreatedAt) || (status.CreatedAt.Equal(current.CreatedAt) && status.JobID > current.JobID) {
			newest[key] = status
		}
	}
	out := make([]WorkloadRelocationStatus, 0, len(newest))
	for _, status := range newest {
		out = append(out, status)
	}
	return out
}

// memoryJSONMap gives a memory-store request the JSON shape Postgres returns
// (string lists as []any), so both stores decode it alike.
func memoryJSONMap(value map[string]any) map[string]any {
	raw, err := json.Marshal(value)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return map[string]any{}
	}
	return out
}
