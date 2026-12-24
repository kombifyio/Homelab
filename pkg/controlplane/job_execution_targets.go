package controlplane

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// ExecutionTarget extends the existing job lease to both nodes of a move.
// There is still one durable job, owner and lease, never a second lock store.
type ExecutionTarget struct {
	StackID string `json:"stack_id"`
	AgentID string `json:"agent_id"`
}

// The two relocation job types hold both nodes of a move: the move itself and
// the job that unwinds an interrupted move (homelab/docs/
// APPLICATION-MOVE-UNWIND.md, section 9).
const (
	jobTypeWorkloadRelocation       = "workload_relocation"
	jobTypeWorkloadRelocationUnwind = "workload_relocation_unwind"
)

func isRelocationJobType(jobType string) bool {
	return jobType == jobTypeWorkloadRelocation || jobType == jobTypeWorkloadRelocationUnwind
}

// relocationFenceStates are the states of FENCE_STATES (move-unwind design,
// section 3.1): a terminal move in one of them still holds both of its nodes.
// Every fence site uses exactly this set; the SQL sites and the backup
// worker's projection (migration 240) spell it out. source_resume_required
// is fenced since the owner can unwind it: jobs, backups and server
// maintenance on both servers wait until the unwind ends the move.
var relocationFenceStates = map[string]bool{
	"transferring":                      true,
	"destination_verification_required": true,
	"transfer_receipt_incomplete":       true,
	"source_resume_required":            true,
	"destination_activated_unconfirmed": true,
}

func jobExecutionTargets(job Job) ([]ExecutionTarget, error) {
	agent, _ := job.Payload["agent_id"].(string)
	targets := []ExecutionTarget{{StackID: job.StackID, AgentID: agent}}
	if !isRelocationJobType(job.Type) {
		return targets, nil
	}
	raw, err := json.Marshal(job.Payload["execution_targets"])
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(raw, &targets) != nil || len(targets) != 2 {
		return nil, fmt.Errorf("relocation requires two canonical execution targets")
	}
	primary := false
	for _, target := range targets {
		if strings.TrimSpace(target.StackID) == "" || strings.TrimSpace(target.AgentID) == "" {
			return nil, ErrConflict
		}
		primary = primary || target.StackID == job.StackID
	}
	if !primary || targets[0].AgentID == targets[1].AgentID {
		return nil, ErrConflict
	}
	return targets, nil
}

func executionTargetsOverlap(left, right []ExecutionTarget) bool {
	for _, a := range left {
		for _, b := range right {
			if (a.StackID != "" && a.StackID == b.StackID) || ((len(left) > 1 || len(right) > 1) && a.AgentID != "" && a.AgentID == b.AgentID) {
				return true
			}
		}
	}
	return false
}

// relocationFencesExecution reports a move whose outcome still holds both of
// its nodes, whatever its job state: the fence other work must respect.
func relocationFencesExecution(job Job) bool {
	if job.Type != jobTypeWorkloadRelocation {
		return false
	}
	outcome, _ := job.Result["workload_relocation"].(map[string]any)
	state, _ := outcome["state"].(string)
	return relocationFenceStates[state]
}

// unwindExemptRelocationID is the move a workload_relocation_unwind job
// unwinds, the one row its start may pass while that row is terminal.
func unwindExemptRelocationID(job Job) string {
	if job.Type != jobTypeWorkloadRelocationUnwind {
		return ""
	}
	id, _ := job.Payload["relocation_job_id"].(string)
	return strings.TrimSpace(id)
}

// relocationHoldsExecution is the narrower set a Coolify recovery may resolve
// (transferring and the two verification states). It decides only whether the
// move itself can be resolved; fencing other work uses
// relocationFencesExecution.
func relocationHoldsExecution(job Job) bool {
	if job.Type != "workload_relocation" {
		return false
	}
	outcome, _ := job.Result["workload_relocation"].(map[string]any)
	state, _ := outcome["state"].(string)
	return state == "transferring" || state == "destination_verification_required" || state == "transfer_receipt_incomplete"
}

func lockExecutionTargetsTx(ctx context.Context, tx *sql.Tx, tenantID string, targets []ExecutionTarget) error {
	set := map[string]bool{}
	for _, target := range targets {
		for _, key := range nodeAdmissionKeys(tenantID, target.AgentID, target.StackID) {
			set[key] = true
		}
	}
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if _, err := tx.ExecContext(ctx, `SELECT set_config('lock_timeout', '10s', true)`); err != nil {
		return err
	}
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key); err != nil {
			return err
		}
	}
	return nil
}

// refuseExecutionTargetConflictTx refuses a start whose targets overlap a
// running job or a fencing move. exemptRelocationID is the move a starting
// workload_relocation_unwind job unwinds: that row is skipped only while it
// is in a terminal job state (move-unwind design, section 8).
func refuseExecutionTargetConflictTx(ctx context.Context, tx *sql.Tx, tenantID, jobID, exemptRelocationID string, targets []ExecutionTarget, workerProjection ...bool) error {
	backupWorker := len(workerProjection) == 1 && workerProjection[0]
	query := `SELECT id, COALESCE(stack_id, ''), type, state, payload_json::text, result_json::text FROM jobs WHERE tenant_id=$1 AND id<>$2 AND (state='running' OR (type='workload_relocation' AND result_json->'workload_relocation'->>'state' IN ('transferring','destination_verification_required','transfer_receipt_incomplete','source_resume_required','destination_activated_unconfirmed')))`
	if backupWorker {
		// This purpose principal can see only backup payloads. The existing
		// stack/node fence consumes only the other jobs' resource identities.
		query = `SELECT id,stack_id,type,''::text,targets_json::text,'{}'::text FROM techstack_backup_execution_conflicts($1,$2)`
	}
	rows, err := tx.QueryContext(ctx, query, tenantID, jobID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var candidate Job
		var payload, result []byte
		if err := rows.Scan(&candidate.ID, &candidate.StackID, &candidate.Type, &candidate.State, &payload, &result); err != nil {
			return err
		}
		if exemptRelocationID != "" && candidate.ID == exemptRelocationID && relocationJobTerminal(candidate.State) {
			continue
		}
		if json.Unmarshal(payload, &candidate.Payload) != nil || json.Unmarshal(result, &candidate.Result) != nil {
			return ErrConflict
		}
		openJobResult(candidate.ID, candidate.Result)
		other := existingJobExecutionTargets(candidate)
		if executionTargetsOverlap(targets, other) {
			return ErrStackExecutionBusy
		}
	}
	return rows.Err()
}

// StackBusyTx reports that a stack is being worked on: StartJob would hold a
// new job back now, or another one is about to start. A pending job counts for
// an hour, as long as a restart takes it up again (ListPendingBackupJobPage).
func StackBusyTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string) (bool, error) {
	err := refuseExecutionTargetConflictTx(ctx, tx, tenantID, "", "", []ExecutionTarget{{StackID: stackID}})
	if err == nil {
		err = refuseNodeUnderMaintenanceTx(ctx, tx, tenantID, "", stackID)
	}
	if errors.Is(err, ErrStackExecutionBusy) || errors.Is(err, ErrNodeUnderMaintenance) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var waiting bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE tenant_id = $1 AND stack_id = $2 AND state = 'pending'
		AND created_at > now() - interval '1 hour')`, tenantID, stackID).Scan(&waiting)
	return waiting, err
}

// Old persisted relocations predate the two-target schema. Preserve their known
// source/destination identities without making an unrelated tenant row a global lock.
func existingJobExecutionTargets(job Job) []ExecutionTarget {
	targets, err := jobExecutionTargets(job)
	if err == nil {
		return targets
	}
	agent, _ := job.Payload["agent_id"].(string)
	targets = []ExecutionTarget{{StackID: job.StackID, AgentID: agent}}
	raw, _ := json.Marshal(job.Payload["workload_relocation"])
	var old struct {
		Source, Destination struct {
			StackID string `json:"stack_id"`
			AgentID string `json:"agent_id"`
		}
	}
	if json.Unmarshal(raw, &old) == nil {
		for _, n := range []struct {
			StackID string `json:"stack_id"`
			AgentID string `json:"agent_id"`
		}{old.Source, old.Destination} {
			if n.StackID != "" || n.AgentID != "" {
				targets = append(targets, ExecutionTarget{StackID: n.StackID, AgentID: n.AgentID})
			}
		}
	}
	if isRelocationJobType(job.Type) && len(targets) == 1 {
		targets = append(targets, ExecutionTarget{})
	}
	return targets
}

// JobStackIDs returns every stack a job changes, its own first: a move changes
// both of its homes.
func JobStackIDs(job Job) []string {
	var ids []string
	for _, target := range append([]ExecutionTarget{{StackID: job.StackID}}, existingJobExecutionTargets(job)...) {
		if target.StackID != "" && !slices.Contains(ids, target.StackID) {
			ids = append(ids, target.StackID)
		}
	}
	return ids
}

func maintenanceTargetsOverlap(node ExecutionTarget, targets []ExecutionTarget) bool {
	for _, t := range targets {
		if node.AgentID != "" && t.AgentID != "" {
			if node.AgentID == t.AgentID {
				return true
			}
		} else if node.StackID != "" && node.StackID == t.StackID {
			return true
		}
	}
	return false
}
