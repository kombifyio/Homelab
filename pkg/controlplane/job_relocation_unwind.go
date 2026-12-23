package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Unwinding an interrupted native move (homelab/docs/APPLICATION-MOVE-UNWIND.md,
// sections 3.3 and 8). After a move job is terminal only the unwind writes its
// row, through the two operations of WorkloadRelocationUnwindStore. The
// owner's unwind route claims an attempt; the unwind job records it.

var (
	// ErrMoveRunning refuses an unwind while the move job is pending or running.
	ErrMoveRunning = errors.New("controlplane: the move job is pending or running")
	// ErrUnwindRunning refuses an unwind while an earlier attempt runs or was
	// claimed less than 60 seconds ago.
	ErrUnwindRunning = errors.New("controlplane: an unwind attempt runs or was claimed less than 60 seconds ago")
	// ErrNotUnwindable refuses an unwind for any other failed condition of the
	// eligibility predicate; the wrapped text names it.
	ErrNotUnwindable = errors.New("controlplane: the move cannot be unwound")
	// ErrRelocationSourceStackDeleted refuses the caller's own move whose
	// source stack is deleted (claim step 0); it comes joined with
	// ErrConflict. Anyone else gets ErrNotFound.
	ErrRelocationSourceStackDeleted = errors.New("controlplane: the move's source stack is deleted")
)

// RelocationUnwindProtocol marks a move started with the unwind design.
const RelocationUnwindProtocol = 1

// relocationUnwindPendingGrace is how long a claimed unwind job may stay
// pending before the next claim cancels it.
const relocationUnwindPendingGrace = 60 * time.Second

// WorkloadRelocationUnwindStore claims and records unwind attempts and
// projects the owner's moves (section 10). It is its own optional interface,
// so no other JobStore implementation changes.
type WorkloadRelocationUnwindStore interface {
	ClaimRelocationUnwind(ctx context.Context, req ClaimRelocationUnwindRequest) (*RelocationUnwindClaim, error)
	UpdateRelocationUnwind(ctx context.Context, tenantID, moveID string, epoch int, execution RelocationUnwindExecution, patch map[string]any) error
	ListWorkloadRelocationStatuses(ctx context.Context, tenantID, ownerID string, now time.Time) ([]WorkloadRelocationStatus, error)
}

// RelocationUnwindExecution names the unwind job that writes the move and the
// process that executes it. An update commits only while that job is the
// move's current attempt and holds its execution: running, under this
// owner, with an unexpired lease. A reclaimed unwind job never changes the
// move row.
type RelocationUnwindExecution struct {
	JobID   string
	OwnerID string
}

// ClaimRelocationUnwindRequest names the move an owner unwinds.
type ClaimRelocationUnwindRequest struct {
	TenantID      string
	SourceStackID string
	MoveID        string
	OwnerID       string
	// ExpectedEpoch is the epoch the sweeper saw (Step B); the owner route
	// passes none.
	ExpectedEpoch *int
	// Now is the caller's injected clock.
	Now time.Time
	// AttemptDeadline computes unwind.attempt_deadline from the move's
	// outcome (section 12). The job package owns the transfer budgets.
	AttemptDeadline func(outcome map[string]any, now time.Time) time.Time
}

// RelocationUnwindClaim is the pending unwind job a claim created.
type RelocationUnwindClaim struct {
	UnwindJobID string
	Epoch       int
}

// RelocationUnwindEligible is the single eligibility predicate of section
// 3.3. It returns nil when an owner may start an attempt now, otherwise the
// first failing condition: ErrMoveRunning, ErrUnwindRunning, or
// ErrNotUnwindable with the reason. previous is the job named by
// unwind.job_id when that is not the move itself (nil when absent). The claim
// evaluates it inside its transaction; the projection evaluates it read-only.
func RelocationUnwindEligible(move Job, previous *Job, now time.Time) error {
	if move.Type != jobTypeWorkloadRelocation {
		return fmt.Errorf("%w: not a move", ErrNotUnwindable)
	}
	switch move.State {
	case jobStatePending, jobStateRunning, jobStateWaiting:
		return ErrMoveRunning
	case jobStateFailed, jobStateCanceled, jobStateCancelled:
	default:
		return fmt.Errorf("%w: the move job is %s", ErrNotUnwindable, move.State)
	}
	outcome := relocationOutcome(move.Result)
	if relocationInt(outcome["unwind_protocol"]) != RelocationUnwindProtocol {
		return fmt.Errorf("%w: the move predates the unwind protocol", ErrNotUnwindable)
	}
	switch state, _ := outcome["state"].(string); state {
	case "transferring", "destination_verification_required", "source_resume_required":
	default:
		return fmt.Errorf("%w: the move outcome is %q", ErrNotUnwindable, state)
	}
	unwind := relocationUnwind(outcome)
	switch state, _ := unwind["state"].(string); state {
	case "", "stopping_destination", "resuming_source", "retryable":
	default:
		return fmt.Errorf("%w: the unwind is %s", ErrNotUnwindable, state)
	}
	if previous == nil || relocationJobTerminal(previous.State) {
		return nil
	}
	if previous.State == jobStatePending && previous.CreatedAt.Before(now.Add(-relocationUnwindPendingGrace)) {
		return nil
	}
	return ErrUnwindRunning
}

func relocationJobTerminal(state string) bool {
	switch state {
	case jobStateCompleted, jobStateFailed, jobStateCanceled, jobStateCancelled:
		return true
	}
	return false
}

// relocationOutcome is result.workload_relocation, or an empty map.
func relocationOutcome(result map[string]any) map[string]any {
	outcome, _ := result["workload_relocation"].(map[string]any)
	if outcome == nil {
		return map[string]any{}
	}
	return outcome
}

// relocationUnwind is result.workload_relocation.unwind, or an empty map.
func relocationUnwind(outcome map[string]any) map[string]any {
	unwind, _ := outcome["unwind"].(map[string]any)
	if unwind == nil {
		return map[string]any{}
	}
	return unwind
}

// relocationInt reads a JSON number as an int (0 when absent or not whole).
func relocationInt(value any) int {
	switch v := value.(type) {
	case float64:
		if v == float64(int(v)) {
			return int(v)
		}
	case int:
		return v
	case int64:
		return int(v)
	case json.Number:
		if n, err := strconv.Atoi(v.String()); err == nil {
			return n
		}
	}
	return 0
}

// relocationUnwindJobID names the job of an unwind attempt.
func relocationUnwindJobID(moveID string, epoch int) string {
	return fmt.Sprintf("%s-unwind-%d", moveID, epoch)
}

func normalizeClaimRelocationUnwindRequest(req ClaimRelocationUnwindRequest) (ClaimRelocationUnwindRequest, error) {
	req.TenantID, req.SourceStackID = strings.TrimSpace(req.TenantID), strings.TrimSpace(req.SourceStackID)
	req.MoveID, req.OwnerID = strings.TrimSpace(req.MoveID), strings.TrimSpace(req.OwnerID)
	if req.TenantID == "" || req.SourceStackID == "" || req.MoveID == "" || req.OwnerID == "" || req.AttemptDeadline == nil {
		return req, fmt.Errorf("controlplane: an unwind claim needs tenant, source stack, move, owner and the attempt deadline")
	}
	if req.Now.IsZero() {
		req.Now = time.Now()
	}
	req.Now = req.Now.UTC()
	return req, nil
}

// claimedRelocationUnwind applies steps 4 and 6 of the claim to a locked,
// eligible move and returns the new outcome and the unwind job to create.
func claimedRelocationUnwind(move Job, req ClaimRelocationUnwindRequest) (map[string]any, UpsertJobRequest, int, error) {
	outcome := cloneMap(relocationOutcome(move.Result))
	unwind := cloneMap(relocationUnwind(outcome))
	epoch := relocationInt(unwind["epoch"])
	if req.ExpectedEpoch != nil && *req.ExpectedEpoch != epoch {
		return nil, UpsertJobRequest{}, 0, ErrConflict
	}
	next := epoch + 1
	jobID := relocationUnwindJobID(move.ID, next)
	unwind["epoch"], unwind["job_id"] = next, jobID
	if first, _ := unwind["first_attempt_at"].(string); first == "" {
		unwind["first_attempt_at"] = req.Now.Format(time.RFC3339)
	}
	unwind["attempt_deadline"] = req.AttemptDeadline(outcome, req.Now).UTC().Format(time.RFC3339)
	outcome["unwind"] = unwind
	request, _ := move.Payload["workload_relocation"].(map[string]any)
	payload := map[string]any{
		"tenant_id": req.TenantID, "owner_id": req.OwnerID, "relocation_job_id": move.ID,
		"agent_id": move.Payload["agent_id"], "execution_targets": move.Payload["execution_targets"],
		"source": request["source"], "destination": request["destination"],
	}
	return outcome, UpsertJobRequest{
		ID: jobID, TenantID: req.TenantID, StackID: move.StackID, Type: jobTypeWorkloadRelocationUnwind,
		State: jobStatePending, Payload: payload, ScheduledFor: req.Now,
	}, next, nil
}

func relocationMoveOwnedBy(move Job, req ClaimRelocationUnwindRequest) bool {
	owner, _ := move.Payload["owner_id"].(string)
	return move.StackID == req.SourceStackID && owner == req.OwnerID
}

// ClaimRelocationUnwind locks the move and the previous unwind job, evaluates
// the eligibility predicate, cancels an orphaned pending job, advances the
// epoch and creates the pending unwind job, in one transaction (section 8).
func (s *PostgresStore) ClaimRelocationUnwind(ctx context.Context, req ClaimRelocationUnwindRequest) (*RelocationUnwindClaim, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}
	req, err := normalizeClaimRelocationUnwindRequest(req)
	if err != nil {
		return nil, err
	}
	var claim *RelocationUnwindClaim
	err = s.withTenant(ctx, req.TenantID, func(tx *sql.Tx) error {
		var claimErr error
		claim, claimErr = s.claimRelocationUnwindTx(ctx, tx, req)
		return claimErr
	})
	if err != nil {
		return nil, err
	}
	return claim, nil
}

func (s *PostgresStore) claimRelocationUnwindTx(ctx context.Context, tx *sql.Tx, req ClaimRelocationUnwindRequest) (*RelocationUnwindClaim, error) {
	// 0. The source stack's content lock (shared) comes before any job row,
	// the order the stack deletion purge takes (stack content lock, then the
	// stack's job rows); createJobTx below re-takes it, which is a no-op.
	if err := lockLiveStackTx(ctx, tx, req.TenantID, req.SourceStackID); err != nil {
		if !errors.Is(err, ErrConflict) {
			return nil, err
		}
		// A deleted source stack is the caller's to learn only for the
		// caller's own move on it; anyone else gets the answer for a move
		// that does not exist. The read takes no lock, so the lock order
		// (stack, move, unwind job) is unchanged.
		owned, readErr := relocationMoveOwnedTx(ctx, tx, req)
		if readErr != nil {
			return nil, readErr
		}
		if !owned {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: %w", ErrConflict, ErrRelocationSourceStackDeleted)
	}
	// 1. The move, with its payload, under its row lock.
	move, err := lockRelocationMoveTx(ctx, tx, req)
	if err != nil {
		return nil, err
	}
	// 2. The previous unwind job, unless epoch 0 ran inside the move.
	previous, err := lockPreviousRelocationUnwindTx(ctx, tx, req.TenantID, *move)
	if err != nil {
		return nil, err
	}
	// 3. The predicate.
	if eligibleErr := RelocationUnwindEligible(*move, previous, req.Now); eligibleErr != nil {
		return nil, eligibleErr
	}
	// 4 and 6. The epoch and the new attempt.
	outcome, unwindJob, epoch, err := claimedRelocationUnwind(*move, req)
	if err != nil {
		return nil, err
	}
	// 5. An orphaned pending job older than 60 s is cancelled.
	if previous != nil && previous.State == jobStatePending {
		result, cancelErr := tx.ExecContext(ctx, `UPDATE jobs SET state = 'cancelled', completed_at = $3, updated_at = $3 WHERE tenant_id = $1 AND id = $2 AND state = 'pending'`,
			req.TenantID, previous.ID, req.Now)
		if cancelErr != nil {
			return nil, cancelErr
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			return nil, ErrConflict
		}
	}
	raw, err := json.Marshal(outcome)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE jobs SET result_json = jsonb_set(COALESCE(result_json, '{}'::jsonb), '{workload_relocation}', $3::jsonb), updated_at = $4
		WHERE tenant_id = $1 AND id = $2
	`, req.TenantID, move.ID, string(raw), req.Now); err != nil {
		return nil, err
	}
	// 7. The pending unwind job.
	if _, err := s.createJobTx(ctx, tx, unwindJob, ""); err != nil {
		return nil, err
	}
	return &RelocationUnwindClaim{UnwindJobID: unwindJob.ID, Epoch: epoch}, nil
}

// relocationMoveOwnedTx reports, without a row lock, whether the move is the
// caller's on the stack the request names.
func relocationMoveOwnedTx(ctx context.Context, tx *sql.Tx, req ClaimRelocationUnwindRequest) (bool, error) {
	var stackID, owner string
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(stack_id, ''), COALESCE(payload_json->>'owner_id', '')
		FROM jobs WHERE tenant_id = $1 AND id = $2 AND type = 'workload_relocation'
	`, req.TenantID, req.MoveID).Scan(&stackID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return stackID == req.SourceStackID && owner == req.OwnerID, nil
}

// lockRelocationMoveTx locks the owner's move on its source stack.
func lockRelocationMoveTx(ctx context.Context, tx *sql.Tx, req ClaimRelocationUnwindRequest) (*Job, error) {
	move, err := scanJobWithPayload(tx.QueryRowContext(ctx, `
		SELECT id, tenant_id, instance_id, stack_id, type, state, priority,
			progress, step, message, error, error_details, logs_json::text,
			result_json::text, payload_json::text, scheduled_for, started_at, completed_at,
			created_at, updated_at
		FROM jobs WHERE tenant_id = $1 AND id = $2 AND type = 'workload_relocation'
		FOR UPDATE
	`, req.TenantID, req.MoveID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if !relocationMoveOwnedBy(*move, req) {
		return nil, ErrNotFound
	}
	return move, nil
}

// lockPreviousRelocationUnwindTx locks the job unwind.job_id names, unless
// that is the move itself (epoch 0); nil when there is none.
func lockPreviousRelocationUnwindTx(ctx context.Context, tx *sql.Tx, tenantID string, move Job) (*Job, error) {
	prevID, _ := relocationUnwind(relocationOutcome(move.Result))["job_id"].(string)
	if prevID == "" || prevID == move.ID {
		return nil, nil
	}
	prev := Job{ID: prevID}
	err := tx.QueryRowContext(ctx, `SELECT state, created_at FROM jobs WHERE tenant_id = $1 AND id = $2 FOR UPDATE`,
		tenantID, prevID).Scan(&prev.State, &prev.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &prev, nil
}

// validRelocationUnwindPatch requires a non-empty patch whose unwind record,
// if present, carries the epoch it is written under.
func validRelocationUnwindPatch(epoch int, patch map[string]any) error {
	if len(patch) == 0 || epoch < 1 {
		return fmt.Errorf("controlplane: an unwind update needs an epoch and a patch")
	}
	if unwind, ok := patch["unwind"]; ok {
		record, _ := unwind.(map[string]any)
		if record == nil || relocationInt(record["epoch"]) != epoch {
			return fmt.Errorf("controlplane: an unwind update must carry its own epoch")
		}
	}
	return nil
}

// UpdateRelocationUnwind merges patch into result.workload_relocation of a
// terminal move. It commits only while the move is terminal at this epoch,
// names execution.JobID as its attempt, and that job holds its execution.
// Zero rows (ErrConflict) means a newer attempt owns the move or this attempt
// lost its execution, and the stale attempt stops.
//
// The source stack's content lock is taken first, as the claim and stack
// deletion take it, then the move row, then the unwind job's row FOR SHARE:
// the claim's order (stack, move, previous unwind job), so none of them waits
// on another in a cycle. Holding the unwind job FOR SHARE until commit
// makes a reclaim of that job wait for this write, or makes this write see
// the reclaimed row and change nothing.
func (s *PostgresStore) UpdateRelocationUnwind(ctx context.Context, tenantID, moveID string, epoch int, execution RelocationUnwindExecution, patch map[string]any) error {
	if s == nil || s.db == nil {
		return fmt.Errorf("controlplane: database not configured")
	}
	tenantID, moveID = strings.TrimSpace(tenantID), strings.TrimSpace(moveID)
	if tenantID == "" || moveID == "" {
		return fmt.Errorf("controlplane: tenant and move id required")
	}
	execution, err := validRelocationUnwindExecution(execution)
	if err != nil {
		return err
	}
	if err = validRelocationUnwindPatch(epoch, patch); err != nil {
		return err
	}
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		// The move's stack content lock (shared) comes first, as in the claim
		// and the stack deletion purge, so the purge's job-row updates never
		// wait on this transaction while it waits on them.
		var stackID string
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(stack_id, '') FROM jobs WHERE tenant_id = $1 AND id = $2 AND type = 'workload_relocation'`,
			tenantID, moveID).Scan(&stackID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		if err = shareStackJobsLockTx(ctx, tx, tenantID, stackID); err != nil {
			return err
		}
		var held string
		err = tx.QueryRowContext(ctx, `
			SELECT id FROM jobs
			WHERE tenant_id = $1 AND id = $2 AND type = 'workload_relocation'
				AND state IN ('cancelled', 'failed')
				AND COALESCE((result_json->'workload_relocation'->'unwind'->>'epoch')::int, 0) = $3
				AND result_json->'workload_relocation'->'unwind'->>'job_id' = $4
				AND COALESCE(stack_id, '') = $5
			FOR UPDATE
		`, tenantID, moveID, epoch, execution.JobID, stackID).Scan(&held)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `
			SELECT id FROM jobs
			WHERE tenant_id = $1 AND id = $2 AND type = 'workload_relocation_unwind'
				AND state = 'running' AND execution_owner_id = $3
				AND execution_lease_expires_at > clock_timestamp()
			FOR SHARE
		`, tenantID, execution.JobID, execution.OwnerID).Scan(&held)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrConflict
		}
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE jobs
			SET result_json = jsonb_set(COALESCE(result_json, '{}'::jsonb), '{workload_relocation}',
					COALESCE(result_json->'workload_relocation', '{}'::jsonb) || $3::jsonb),
				updated_at = clock_timestamp()
			WHERE tenant_id = $1 AND id = $2
		`, tenantID, moveID, string(raw))
		return err
	})
}

func validRelocationUnwindExecution(execution RelocationUnwindExecution) (RelocationUnwindExecution, error) {
	execution.JobID, execution.OwnerID = strings.TrimSpace(execution.JobID), strings.TrimSpace(execution.OwnerID)
	if execution.JobID == "" || execution.OwnerID == "" {
		return execution, fmt.Errorf("controlplane: an unwind update names its job and execution owner")
	}
	return execution, nil
}

// ClaimRelocationUnwind is the memory store's claim, under its lock.
func (s *MemoryStore) ClaimRelocationUnwind(_ context.Context, req ClaimRelocationUnwindRequest) (*RelocationUnwindClaim, error) {
	req, normalizeErr := normalizeClaimRelocationUnwindRequest(req)
	if normalizeErr != nil {
		return nil, normalizeErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	move, ok := s.jobs[req.MoveID]
	if !ok || move.TenantID != req.TenantID || move.Type != jobTypeWorkloadRelocation || !relocationMoveOwnedBy(move, req) {
		return nil, ErrNotFound
	}
	previous := s.previousRelocationUnwindLocked(req.TenantID, move)
	if err := RelocationUnwindEligible(move, previous, req.Now); err != nil {
		return nil, err
	}
	outcome, unwindJob, epoch, err := claimedRelocationUnwind(move, req)
	if err != nil {
		return nil, err
	}
	if _, exists := s.jobs[unwindJob.ID]; exists {
		return nil, ErrConflict
	}
	if previous != nil && previous.State == jobStatePending {
		previous.State, previous.CompletedAt, previous.UpdatedAt = jobStateCancelled, &req.Now, req.Now
		s.jobs[previous.ID] = *previous
	}
	move.Result = cloneMap(move.Result)
	if move.Result == nil {
		move.Result = map[string]any{}
	}
	move.Result["workload_relocation"], move.UpdatedAt = outcome, req.Now
	s.jobs[move.ID] = move
	s.jobs[unwindJob.ID] = memoryJobFromUpsertRequest(unwindJob, req.Now)
	return &RelocationUnwindClaim{UnwindJobID: unwindJob.ID, Epoch: epoch}, nil
}

func (s *MemoryStore) previousRelocationUnwindLocked(tenantID string, move Job) *Job {
	prevID, _ := relocationUnwind(relocationOutcome(move.Result))["job_id"].(string)
	if prevID == "" || prevID == move.ID {
		return nil
	}
	if prev, ok := s.jobs[prevID]; ok && prev.TenantID == tenantID {
		return &prev
	}
	return nil
}

// UpdateRelocationUnwind is the memory store's conditional update, with the
// same execution condition as Postgres.
func (s *MemoryStore) UpdateRelocationUnwind(_ context.Context, tenantID, moveID string, epoch int, execution RelocationUnwindExecution, patch map[string]any) error {
	execution, err := validRelocationUnwindExecution(execution)
	if err != nil {
		return err
	}
	if err := validRelocationUnwindPatch(epoch, patch); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	move, ok := s.jobs[strings.TrimSpace(moveID)]
	if !ok || move.TenantID != strings.TrimSpace(tenantID) || move.Type != jobTypeWorkloadRelocation {
		return ErrConflict
	}
	switch move.State {
	case jobStateFailed, jobStateCanceled, jobStateCancelled:
	default:
		return ErrConflict
	}
	outcome := cloneMap(relocationOutcome(move.Result))
	if unwind := relocationUnwind(outcome); relocationInt(unwind["epoch"]) != epoch || unwind["job_id"] != execution.JobID {
		return ErrConflict
	}
	if !s.relocationUnwindExecutionHeldLocked(move.TenantID, execution) {
		return ErrConflict
	}
	for key, value := range cloneMap(patch) {
		outcome[key] = value
	}
	move.Result = cloneMap(move.Result)
	if move.Result == nil {
		move.Result = map[string]any{}
	}
	move.Result["workload_relocation"], move.UpdatedAt = outcome, s.now()
	s.jobs[move.ID] = move
	return nil
}

// relocationUnwindExecutionHeldLocked reports an unwind job that holds its
// execution: running, under the owner, with an unexpired lease.
func (s *MemoryStore) relocationUnwindExecutionHeldLocked(tenantID string, execution RelocationUnwindExecution) bool {
	unwindJob, ok := s.jobs[execution.JobID]
	lease, leased := s.jobLeases[execution.JobID]
	return ok && unwindJob.TenantID == tenantID && unwindJob.Type == jobTypeWorkloadRelocationUnwind && unwindJob.State == jobStateRunning &&
		leased && lease.OwnerID == execution.OwnerID && lease.ExpiresAt.After(s.now())
}

var (
	_ WorkloadRelocationUnwindStore = (*PostgresStore)(nil)
	_ WorkloadRelocationUnwindStore = (*MemoryStore)(nil)
)
