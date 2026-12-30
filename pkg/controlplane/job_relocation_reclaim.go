package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Reclaim of the two relocation job types (homelab/docs/
// APPLICATION-MOVE-UNWIND.md, section 6, item 5): no command of a reclaimed
// move or unwind may be dispatched later, so a queued command of the job is
// withdrawn in the same transaction that terminalizes the job. Every other job
// type keeps the single reclaim UPDATE.

const (
	relocationReclaimJobType       = "workload_relocation"
	relocationUnwindReclaimJobType = "workload_relocation_unwind"
	// relocationReclaimWithdrawal is the error a withdrawn command carries. The
	// prefix is the Hub's cancelled-before-dispatch marker, so every reader
	// treats it as a command that never reached an agent.
	relocationReclaimWithdrawal = "cancelled_before_dispatch: job execution reclaimed"
	// relocationRecoveryWithdrawal is the same for a recovery that ended.
	relocationRecoveryWithdrawal = "cancelled_before_dispatch: relocation recovery ended"
	// relocationRecoveryStartWithdrawal is the same for a move that ended before
	// its recovery starts.
	relocationRecoveryStartWithdrawal = "cancelled_before_dispatch: relocation recovery started"
	// jobNodeCommandRunning matches a changing node command of job $2 that a
	// Guard took and that may still report. The placeholder is the seconds
	// parameter of the settle grace.
	jobNodeCommandRunning = `EXISTS (
					SELECT 1 FROM typed_agent_commands c
					WHERE c.tenant_id = $1
						AND (c.command_id = $2 OR left(c.command_id, length($2) + 1) = $2 || '-')
						AND c.command_family = 'stackkit' AND c.mutating
						AND c.state = 'dispatched'
						AND c.dispatched_at + make_interval(secs => COALESCE((c.command_json->>'timeoutSeconds')::int, 0) + %s) > now()
				)`
)

func relocationReclaim(jobType string) bool {
	jobType = strings.TrimSpace(jobType)
	return jobType == relocationReclaimJobType || jobType == relocationUnwindReclaimJobType
}

// RelocationReclaimHook withdraws a relocation job's queued commands for a
// store without a durable command table. It returns an error when a command
// of the job is in flight, which refuses the reclaim.
type RelocationReclaimHook func(ctx context.Context, tenantID, jobID string) error

// SetRelocationReclaimHook installs the memory store's queued-command
// withdrawal for the relocation job types. Without one, the memory reclaim is
// unchanged.
func (s *MemoryStore) SetRelocationReclaimHook(hook RelocationReclaimHook) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.relocationReclaimHook = hook
}

// prepareRelocationReclaimTx runs before the reclaim UPDATE, in its
// transaction, for the relocation job types only:
//  1. lock the job row FOR UPDATE under the reclaim's own predicate, so a
//     fenced enqueue (FOR SHARE) waits for this transaction or sees the row
//     terminal;
//  2. withdraw the job's queued commands, waiting for any Guard poll that
//     holds one and skipping a command it dispatched meanwhile.
//
// The reclaim UPDATE then runs as a fresh statement while this transaction
// holds the job row, so its existing check sees a command a poll dispatched
// while step 2 waited and refuses (ErrConflict, rolling back step 2). That
// UPDATE also refuses a relocation row unless this path ran, so a request
// without the relocation type fails closed instead of skipping the
// withdrawal.
func prepareRelocationReclaimTx(ctx context.Context, tx *sql.Tx, req ReclaimExpiredJobExecutionRequest) error {
	var held int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM jobs
		WHERE tenant_id = $1 AND id = $2 AND stack_id = $3
			AND type IN ('workload_relocation', 'workload_relocation_unwind')
			AND state = 'running'
			AND execution_lease_expires_at IS NOT NULL
			AND execution_lease_expires_at <= $4
			AND execution_lease_expires_at <= clock_timestamp()
			AND COALESCE(execution_owner_id, '') = $5
		FOR UPDATE
	`, req.TenantID, req.JobID, req.StackID, req.LeaseExpiredBefore.UTC(), req.ExpectedOwnerID).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	return withdrawRelocationCommandsTx(ctx, tx, req.TenantID, req.JobID, relocationReclaimWithdrawal)
}

// withdrawRelocationCommandsTx fails the job's commands that no Guard has
// taken yet. The caller holds the job row.
func withdrawRelocationCommandsTx(ctx context.Context, tx *sql.Tx, tenantID, jobID, reason string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE typed_agent_commands
		SET state = 'failed', error = $3, completed_at = now(), ril_proof_ciphertext = NULL, ril_proof_expires_at = NULL
		WHERE tenant_id = $1
			AND (command_id = $2 OR left(command_id, length($2) + 1) = $2 || '-')
			AND command_family = 'stackkit' AND state = 'queued'
	`, tenantID, jobID, reason)
	return err
}
