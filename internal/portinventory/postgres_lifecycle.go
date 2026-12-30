package portinventory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

func (a *PostgresAuthority) MarkMutationStarted(ctx context.Context, ref GenerationRef) error {
	return a.transitionGeneration(ctx, ref, []ClaimState{ClaimStatePending, ClaimStateMutating, ClaimStateUncertain}, ClaimStateMutating, `
		UPDATE server_port_claim_generations
		SET state = 'mutating', mutation_started_at = COALESCE(mutation_started_at, clock_timestamp()),
		    uncertain_at = NULL, updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
		  AND stack_id = $4 AND resolved_plan_hash = $5 AND state IN ('pending', 'uncertain')
	`)
}

func (a *PostgresAuthority) Activate(ctx context.Context, ref GenerationRef) error {
	if err := normalizeGenerationRef(&ref); err != nil {
		return err
	}
	return a.withServerGeneration(ctx, ref.ServerRef, "", true, false, func(tx *sql.Tx) error {
		state, err := loadClaimGenerationState(ctx, tx, ref)
		if err != nil {
			return err
		}
		if state != ClaimStateMutating && state != ClaimStateActive {
			return ErrInvalidTransition
		}
		if state == ClaimStateMutating {
			result, updateErr := tx.ExecContext(ctx, `
				UPDATE server_port_claim_generations
				SET state = 'active', activated_at = COALESCE(activated_at, clock_timestamp()),
				    updated_at = clock_timestamp()
				WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
				  AND stack_id = $4 AND resolved_plan_hash = $5 AND state = 'mutating'
			`, ref.TenantID, ref.ServerID, ref.ServerGeneration, ref.StackID, ref.ResolvedPlanHash)
			if updateErr = requireOneRow(result, updateErr); updateErr != nil {
				return updateErr
			}
		}
		if _, err = tx.ExecContext(ctx, `
			UPDATE server_port_claim_generations
			SET state = 'released', released_at = COALESCE(released_at, clock_timestamp()),
			    updated_at = clock_timestamp()
			WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
			  AND stack_id = $4 AND resolved_plan_hash <> $5 AND state IN ('active', 'uncertain')
		`, ref.TenantID, ref.ServerID, ref.ServerGeneration, ref.StackID, ref.ResolvedPlanHash); err != nil {
			return err
		}
		return releaseUnusedReservations(ctx, tx, ref.ServerRef)
	})
}

func (a *PostgresAuthority) MarkUncertain(ctx context.Context, ref GenerationRef) error {
	return a.transitionGeneration(ctx, ref, []ClaimState{ClaimStateMutating, ClaimStateUncertain}, ClaimStateUncertain, `
		UPDATE server_port_claim_generations
		SET state = 'uncertain', uncertain_at = COALESCE(uncertain_at, clock_timestamp()),
		    updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
		  AND stack_id = $4 AND resolved_plan_hash = $5 AND state = 'mutating'
	`)
}

func (a *PostgresAuthority) AbortBeforeMutation(ctx context.Context, ref GenerationRef) error {
	return a.releaseGeneration(ctx, ref, []ClaimState{ClaimStatePending})
}

func (a *PostgresAuthority) ReleaseAfterTeardown(ctx context.Context, ref GenerationRef) error {
	return a.releaseGeneration(ctx, ref, []ClaimState{ClaimStateMutating, ClaimStateActive, ClaimStateUncertain})
}

func (a *PostgresAuthority) transitionGeneration(
	ctx context.Context,
	ref GenerationRef,
	allowed []ClaimState,
	next ClaimState,
	statement string,
) error {
	if err := normalizeGenerationRef(&ref); err != nil {
		return err
	}
	return a.withServerGeneration(ctx, ref.ServerRef, "", true, false, func(tx *sql.Tx) error {
		state, err := loadClaimGenerationState(ctx, tx, ref)
		if err != nil {
			return err
		}
		if !containsState(allowed, state) {
			return ErrInvalidTransition
		}
		if state == next {
			return nil
		}
		result, err := tx.ExecContext(ctx, statement,
			ref.TenantID, ref.ServerID, ref.ServerGeneration, ref.StackID, ref.ResolvedPlanHash)
		return requireOneRow(result, err)
	})
}

func (a *PostgresAuthority) releaseGeneration(ctx context.Context, ref GenerationRef, allowed []ClaimState) error {
	if err := normalizeGenerationRef(&ref); err != nil {
		return err
	}
	return a.withServerGeneration(ctx, ref.ServerRef, "", false, true, func(tx *sql.Tx) error {
		state, err := loadClaimGenerationState(ctx, tx, ref)
		if err != nil {
			return err
		}
		if state == ClaimStateReleased {
			return nil
		}
		if !containsState(allowed, state) {
			return ErrInvalidTransition
		}
		result, err := tx.ExecContext(ctx, `
			UPDATE server_port_claim_generations
			SET state = 'released', released_at = COALESCE(released_at, clock_timestamp()),
			    updated_at = clock_timestamp()
			WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
			  AND stack_id = $4 AND resolved_plan_hash = $5 AND state = $6
		`, ref.TenantID, ref.ServerID, ref.ServerGeneration, ref.StackID, ref.ResolvedPlanHash, state)
		if err = requireOneRow(result, err); err != nil {
			return err
		}
		return releaseUnusedReservations(ctx, tx, ref.ServerRef)
	})
}

func loadClaimGenerationState(ctx context.Context, tx *sql.Tx, ref GenerationRef) (ClaimState, error) {
	var state ClaimState
	err := tx.QueryRowContext(ctx, `
		SELECT state
		FROM server_port_claim_generations
		WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
		  AND stack_id = $4 AND resolved_plan_hash = $5
		FOR UPDATE
	`, ref.TenantID, ref.ServerID, ref.ServerGeneration, ref.StackID, ref.ResolvedPlanHash).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrClaimGenerationNotFound
	}
	return state, err
}

func releaseUnusedReservations(ctx context.Context, tx *sql.Tx, ref ServerRef) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE server_port_reservations AS reservation
		SET state = 'released', released_at = COALESCE(released_at, clock_timestamp()),
		    updated_at = clock_timestamp()
		WHERE reservation.tenant_id = $1
		  AND reservation.server_id = $2
		  AND reservation.server_generation = $3
		  AND reservation.state = 'reserved'
		  AND NOT EXISTS (
			SELECT 1
			FROM server_port_reservation_claims AS claim
			JOIN server_port_claim_generations AS generation
			  ON generation.tenant_id = claim.tenant_id
			 AND generation.server_id = claim.server_id
			 AND generation.server_generation = claim.server_generation
			 AND generation.stack_id = claim.stack_id
			 AND generation.resolved_plan_hash = claim.resolved_plan_hash
			WHERE claim.tenant_id = reservation.tenant_id
			  AND claim.reservation_id = reservation.id
			  AND claim.server_id = reservation.server_id
			  AND claim.server_generation = reservation.server_generation
			  AND generation.state <> 'released'
		  )
	`, ref.TenantID, ref.ServerID, ref.ServerGeneration)
	return err
}

func postgresServerLockKey(ref ServerRef) string {
	// serverKey is optimized for in-memory maps and contains NUL separators,
	// which PostgreSQL text values reject. A stable digest preserves the exact
	// tenant/server/generation fence without relying on delimiter escaping.
	return stableID(
		"portinventory-server-generation-lock",
		ref.TenantID,
		ref.ServerID,
		fmt.Sprint(ref.ServerGeneration),
	)
}

func postgresCurrentServerLockKey(request CurrentAdmissionRequest) string {
	return stableID("portinventory-current-server-lock", request.TenantID, request.ServerID)
}
