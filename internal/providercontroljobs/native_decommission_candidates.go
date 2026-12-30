package providercontroljobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func (d *NativeDecommissioner) DecommissionManagedLeases(
	ctx context.Context,
	req jobs.ManagedLeaseDecommissionRequest,
) (*jobs.ManagedLeaseDecommissionResult, error) {
	ctx = providercontrol.SystemAuthorityContext(ctx)
	if d == nil || d.database == nil || d.application == nil || d.ledger == nil || d.servers == nil {
		return nil, ErrNativeDecommissionUnavailable
	}
	req.StackID = strings.TrimSpace(req.StackID)
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	req.ResourceGenerationDigest = strings.TrimSpace(req.ResourceGenerationDigest)
	if req.TenantID == "" || req.OwnerID == "" || (req.StackID == "" && req.LeaseID == "") {
		return nil, fmt.Errorf("%w: tenant, owner, and stack or lease are required", errNativeDecommissionCustody)
	}

	candidates, err := d.prepareCandidates(ctx, req)
	if err != nil {
		if retry := nativeDecommissionDeadlockWait(err); retry != nil {
			return nil, retry
		}
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, fmt.Errorf("%w: no authoritative native lease matched the destroy request", errNativeDecommissionCustody)
	}

	result := &jobs.ManagedLeaseDecommissionResult{}
	for _, candidate := range candidates {
		proof, terminal, durable, proofErr := d.convergeCandidate(ctx, candidate)
		if proofErr != nil {
			if retry := nativeDecommissionDeadlockWait(proofErr); retry != nil {
				return result, retry
			}
			return result, proofErr
		}
		if !terminal {
			wait := &jobs.JobWaitError{
				Reason: nativeDecommissionWaitReason,
				Message: fmt.Sprintf(
					"Managed server %s is being removed at %s; provider absence is not confirmed yet.",
					candidate.ServerID,
					candidate.ProviderID,
				),
				ResumeAfter: nativeDecommissionResumeDelay,
				Cause:       errNativeDecommissionPending,
			}
			if !durable {
				return result, wait
			}
			return result, &NativeDecommissionPendingError{
				Wait: wait,
			}
		}
		result.LeaseIDs = append(result.LeaseIDs, candidate.LeaseID)
		result.Proofs = append(result.Proofs, proof)
		if proof.ObservedState == jobs.ManagedLeaseDecommissionObservedDecommissioned {
			result.Decommissioned++
		}
	}
	return result, nil
}

// nativeDecommissionDeadlockWait converts only PostgreSQL's transaction
// deadlock victim into the existing resumable cleanup state. PostgreSQL has
// already rolled the transaction back, so no local intent or receipt is
// partially committed. A preparation-path retry has not started a provider
// operation; a convergence-path retry replays the same sealed idempotency key,
// then can advance only through its exact durable claim and receipt head. It
// therefore cannot turn a post-provider-call append deadlock into a second
// unbound delete dispatch. Other database errors remain terminal job errors
// rather than being masked as a retry.
func nativeDecommissionDeadlockWait(err error) *jobs.JobWaitError {
	var databaseErr *pgconn.PgError
	if !errors.As(err, &databaseErr) || databaseErr == nil || databaseErr.Code != "40P01" {
		return nil
	}
	return &jobs.JobWaitError{
		Reason:      nativeDecommissionWaitReason,
		Message:     "Managed server cleanup is retrying after a concurrent control-plane transaction.",
		ResumeAfter: nativeDecommissionResumeDelay,
		Cause:       err,
	}
}

func (d *NativeDecommissioner) prepareCandidates(
	ctx context.Context,
	req jobs.ManagedLeaseDecommissionRequest,
) ([]nativeDecommissionCandidate, error) {
	tx, err := d.database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("providercontroljobs: begin native decommission intent: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id', $1, true)`, req.TenantID); err != nil {
		return nil, fmt.Errorf("providercontroljobs: scope native decommission tenant: %w", err)
	}

	locked, err := lockNativeDecommissionCandidates(ctx, tx, req)
	if err != nil {
		return nil, err
	}

	prepared := make([]nativeDecommissionCandidate, 0, len(locked))
	for _, item := range locked {
		candidate, err := validateLockedNativeDecommissionCandidate(req, item)
		if err != nil {
			return nil, err
		}
		if err := ensureLeaseNotFencedBySupportReplacementTx(ctx, tx, req.TenantID, candidate.LeaseID); err != nil {
			return nil, err
		}
		candidate, err = d.persistNativeDecommissionIntent(ctx, tx, req.TenantID, candidate)
		if err != nil {
			return nil, err
		}
		candidate, err = loadNativeDecommissionCustody(ctx, tx, req.TenantID, candidate)
		if err != nil {
			return nil, err
		}
		prepared = append(prepared, candidate)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("providercontroljobs: commit native decommission intent: %w", err)
	}
	return prepared, nil
}

// lockNativeDecommissionCandidates acquires the exact lease and RuntimeServer
// rows inside the caller's tenant-scoped transaction. No later stage may
// broaden this candidate set or reacquire authority through another store.
func lockNativeDecommissionCandidates(
	ctx context.Context,
	tx *sql.Tx,
	req jobs.ManagedLeaseDecommissionRequest,
) ([]lockedNativeDecommissionCandidate, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT
		    lease.id,
		    lease.lease_revision,
		    lease.server_id,
		    lease.resource_generation_id::text,
		    LOWER(BTRIM(lease.provider_id)),
		    lease.owner_subject_id,
		    lease.lease_json::text,
		    COALESCE(lease.cancelled_at, 'epoch'::timestamptz),
		    server.revision,
		    server.generation,
		    server.lifecycle_state,
		    server.desired_state,
		    COALESCE(lease.lease_json->'metadata'->>'stack_id', '')
		FROM techstack_vm_leases AS lease
		JOIN runtime_lease_execution_authorities AS authority
		  ON authority.tenant_id = lease.tenant_id
		 AND authority.lease_id = lease.id
		 AND authority.execution_authority IN ('techstack_provider_control', 'homelab_provider_control')
		JOIN servers AS server
		  ON server.tenant_id = lease.tenant_id
		 AND server.id = lease.server_id
		 AND server.lease_id = lease.id
		WHERE lease.tenant_id = $1
		  AND (
		      (NULLIF($2, '') IS NOT NULL AND lease.id = $2)
		      OR
		      (NULLIF($2, '') IS NULL
		       AND COALESCE(lease.lease_json->'metadata'->>'stack_id', '') = $3)
		  )
		ORDER BY lease.id
		FOR UPDATE OF lease, server
	`, req.TenantID, req.LeaseID, req.StackID)
	if err != nil {
		return nil, fmt.Errorf("providercontroljobs: load native decommission candidates: %w", err)
	}
	defer rows.Close()

	locked := make([]lockedNativeDecommissionCandidate, 0, 4)
	for rows.Next() {
		var item lockedNativeDecommissionCandidate
		var leaseRevision int64
		if err := rows.Scan(
			&item.candidate.LeaseID,
			&leaseRevision,
			&item.candidate.ServerID,
			&item.candidate.ResourceGeneration,
			&item.candidate.ProviderID,
			&item.candidate.OwnerID,
			&item.leaseJSON,
			&item.candidate.CancelledAt,
			&item.candidate.ServerRevision,
			&item.candidate.ServerGeneration,
			&item.candidate.ServerLifecycle,
			&item.candidate.ServerDesired,
			&item.candidate.StackID,
		); err != nil {
			return nil, fmt.Errorf("providercontroljobs: scan native decommission candidate: %w", err)
		}
		nativeLeaseRevision, valid := positiveRevision(leaseRevision)
		if !valid {
			return nil, fmt.Errorf("%w: lease %s has no native revision", errNativeDecommissionCustody, item.candidate.LeaseID)
		}
		item.candidate.LeaseRevision = nativeLeaseRevision
		locked = append(locked, item)
		if len(locked) > maxNativeDecommissionBatch {
			return nil, fmt.Errorf("%w: destroy request exceeds %d native leases", errNativeDecommissionCustody, maxNativeDecommissionBatch)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("providercontroljobs: iterate native decommission candidates: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("providercontroljobs: close native decommission candidates: %w", err)
	}
	return locked, nil
}

func validateLockedNativeDecommissionCandidate(
	req jobs.ManagedLeaseDecommissionRequest,
	locked lockedNativeDecommissionCandidate,
) (nativeDecommissionCandidate, error) {
	candidate := locked.candidate
	if candidate.OwnerID != req.OwnerID {
		return candidate, fmt.Errorf("%w: lease %s is not owned by the request subject", errNativeDecommissionCustody, candidate.LeaseID)
	}
	if req.StackID != "" && candidate.StackID != req.StackID {
		return candidate, fmt.Errorf("%w: lease %s does not belong to stack %s", errNativeDecommissionCustody, candidate.LeaseID, req.StackID)
	}
	var lease vmlease.Lease
	if err := json.Unmarshal([]byte(locked.leaseJSON), &lease); err != nil {
		return candidate, fmt.Errorf("%w: decode lease %s: %v", errNativeDecommissionCustody, candidate.LeaseID, err)
	}
	digest, err := vmleases.ResourceGenerationDigest(req.TenantID, lease)
	if err != nil {
		return candidate, fmt.Errorf("%w: lease %s generation digest: %v", errNativeDecommissionCustody, candidate.LeaseID, err)
	}
	candidate.ResourceDigest = digest
	candidate.TenantID = req.TenantID
	if req.ResourceGenerationDigest != "" && req.ResourceGenerationDigest != digest {
		return candidate, vmleases.ErrResourceGenerationSuperseded
	}
	if candidate.ServerLifecycle == string(serverregistry.LifecycleDecommissioning) &&
		candidate.ServerDesired != string(serverregistry.DesiredAbsent) {
		return candidate, fmt.Errorf(
			"%w: server %s has inconsistent decommissioning desired state %q",
			errNativeDecommissionCustody,
			candidate.ServerID,
			candidate.ServerDesired,
		)
	}
	return candidate, nil
}

func ensureLeaseNotFencedBySupportReplacementTx(
	ctx context.Context,
	tx *sql.Tx,
	tenantID, leaseID string,
) error {
	var replacementID, phase, srcLeaseID, dstLeaseID string
	var writesObserved bool
	var cutoverAt sql.NullTime
	err := tx.QueryRowContext(ctx, `
		SELECT
			replacement_id,
			phase,
			source_lease_id,
			COALESCE(destination_lease_id, ''),
			destination_writes_observed,
			cutover_verified_at
		FROM managed_runtime_support_replacements
		WHERE tenant_id = $1
		  AND (source_lease_id = $2 OR destination_lease_id = $2)
		  AND phase IN (
		      'destination_admitted',
		      'staging',
		      'cutover_in_progress',
		      'cutover_verified',
		      'source_decommissioning',
		      'rolling_back',
		      'fenced_conflict'
		  )
		LIMIT 1
	`, tenantID, leaseID).Scan(&replacementID, &phase, &srcLeaseID, &dstLeaseID, &writesObserved, &cutoverAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("providercontroljobs: check support replacement lease fence: %w", err)
	}
	if phase == "rolling_back" && dstLeaseID == leaseID && !writesObserved {
		return nil
	}
	if (phase == "cutover_verified" || phase == "source_decommissioning") &&
		srcLeaseID == leaseID && cutoverAt.Valid && writesObserved {
		return nil
	}
	return fmt.Errorf("%w: lease %s is fenced by support replacement %s in phase %s", errNativeDecommissionCustody, leaseID, replacementID, phase)
}
