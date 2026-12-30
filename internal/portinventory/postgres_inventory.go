package portinventory

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

func normalizeCurrentAdmission(request CurrentAdmissionRequest) (CurrentAdmissionRequest, error) {
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.ServerID = strings.TrimSpace(request.ServerID)
	request.OwnerSubjectID = strings.TrimSpace(request.OwnerSubjectID)
	request.StackID = strings.TrimSpace(request.StackID)
	request.ResolvedPlanHash = strings.TrimSpace(request.ResolvedPlanHash)
	request.Requirements = append([]Requirement(nil), request.Requirements...)
	if request.TenantID == "" || request.ServerID == "" || request.OwnerSubjectID == "" || request.StackID == "" || request.ResolvedPlanHash == "" {
		return CurrentAdmissionRequest{}, ErrInvalidRequest
	}
	return request, nil
}

func currentServerRef(ctx context.Context, tx *sql.Tx, request CurrentAdmissionRequest, lock bool) (ServerRef, error) {
	query := `
		SELECT server.generation, server.lifecycle_state, stack.status
		FROM servers AS server
		JOIN stacks AS stack
		  ON stack.tenant_id = server.tenant_id
		 AND stack.id = server.stack_id
		 AND stack.owner_subject_id = server.owner_subject_id
		 AND stack.deleted_at IS NULL
		WHERE server.tenant_id = $1 AND server.id = $2
		  AND server.stack_id = $3 AND server.owner_subject_id = $4
	`
	if lock {
		query += ` FOR UPDATE OF server, stack`
	}
	var generation int64
	var lifecycleState, stackStatus string
	err := tx.QueryRowContext(ctx, query, request.TenantID, request.ServerID, request.StackID, request.OwnerSubjectID).Scan(&generation, &lifecycleState, &stackStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return ServerRef{}, &StaleServerGenerationError{ServerID: request.ServerID}
	}
	if err != nil {
		return ServerRef{}, err
	}
	if state := strings.TrimSpace(lifecycleState); state == "decommissioning" || state == "decommissioned" {
		return ServerRef{}, ErrInvalidTransition
	}
	if state := strings.ToLower(strings.TrimSpace(stackStatus)); state == "stopping" || state == "stopped" {
		return ServerRef{}, ErrInvalidTransition
	}
	return ServerRef{TenantID: request.TenantID, ServerID: request.ServerID, ServerGeneration: generation}, nil
}

func currentAdmissionResult(request AdmissionRequest, state ClaimState, admission Admission) CurrentAdmission {
	return CurrentAdmission{
		GenerationRef: GenerationRef{ServerRef: request.ServerRef, StackID: request.StackID, ResolvedPlanHash: request.ResolvedPlanHash},
		State:         state,
		Admission:     cloneAdmission(admission),
	}
}

func admitAndPersist(ctx context.Context, tx *sql.Tx, request AdmissionRequest) (Admission, error) {
	state, persisted, err := loadInventoryState(ctx, tx, request.ServerRef)
	if err != nil {
		return Admission{}, err
	}
	admission, err := admitState(state, request)
	if err != nil {
		return Admission{}, err
	}
	generationKey := claimGenerationKey(GenerationRef{
		ServerRef: request.ServerRef, StackID: request.StackID, ResolvedPlanHash: request.ResolvedPlanHash,
	})
	if _, exists := persisted.generations[generationKey]; !exists {
		if err = insertClaimGeneration(ctx, tx, state.generations[generationKey]); err != nil {
			return Admission{}, err
		}
		persisted.generations[generationKey] = struct{}{}
	}
	for _, claim := range admission.Claims {
		reservation := state.reservations[claim.ReservationID]
		if existingState, exists := persisted.reservations[reservation.ID]; !exists || existingState == ReservationStateReleased {
			if err = reservePort(ctx, tx, reservation); err != nil {
				return Admission{}, err
			}
			persisted.reservations[reservation.ID] = ReservationStateReserved
		}
		if _, exists := persisted.claims[claim.ID]; !exists {
			if err = insertReservationClaim(ctx, tx, claim); err != nil {
				return Admission{}, err
			}
			persisted.claims[claim.ID] = struct{}{}
		}
	}
	return admission, nil
}

func persistedPort(value int64) (uint16, error) {
	if value < 1 || value > math.MaxUint16 {
		return 0, fmt.Errorf("persisted port %d: %w", value, ErrInvalidRequirement)
	}
	// #nosec G115 -- value is restricted to the valid TCP/UDP port range above.
	return uint16(value), nil
}

func closeRows(rows *sql.Rows) error {
	iterationErr := rows.Err()
	closeErr := rows.Close()
	if iterationErr != nil {
		return iterationErr
	}
	return closeErr
}

func insertClaimGeneration(ctx context.Context, tx *sql.Tx, generation ClaimGeneration) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO server_port_claim_generations (
			tenant_id, server_id, server_generation, stack_id,
			resolved_plan_hash, claim_set_digest, state
		) VALUES ($1, $2, $3, $4, $5, $6, 'pending')
	`, generation.TenantID, generation.ServerID, generation.ServerGeneration,
		generation.StackID, generation.ResolvedPlanHash, generation.ClaimSetDigest)
	return requireOneRow(result, err)
}

func reservePort(ctx context.Context, tx *sql.Tx, reservation Reservation) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO server_port_reservations (
			id, tenant_id, server_id, server_generation, transport,
			bind_address, port, sharing, listener_group_ref, state
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'reserved')
		ON CONFLICT (id) DO UPDATE SET
			state = 'reserved', released_at = NULL, updated_at = clock_timestamp()
		WHERE server_port_reservations.tenant_id = EXCLUDED.tenant_id
		  AND server_port_reservations.server_id = EXCLUDED.server_id
		  AND server_port_reservations.server_generation = EXCLUDED.server_generation
		  AND server_port_reservations.transport = EXCLUDED.transport
		  AND server_port_reservations.bind_address = EXCLUDED.bind_address
		  AND server_port_reservations.port = EXCLUDED.port
		  AND server_port_reservations.sharing = EXCLUDED.sharing
		  AND server_port_reservations.listener_group_ref = EXCLUDED.listener_group_ref
		  AND server_port_reservations.state = 'released'
	`, reservation.ID, reservation.ServerRef.TenantID, reservation.ServerRef.ServerID, reservation.ServerRef.ServerGeneration,
		reservation.Transport, reservation.BindAddress, int64(reservation.Port), reservation.Sharing, reservation.ListenerGroupRef)
	return requireOneRow(result, err)
}

func insertReservationClaim(ctx context.Context, tx *sql.Tx, claim Claim) error {
	refsJSON, err := json.Marshal(claim.Requirement.SourceRouteRefs)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO server_port_reservation_claims (
			id, tenant_id, reservation_id, server_id, server_generation,
			stack_id, resolved_plan_hash, requirement_id, node_ref, exposure,
			source_route_refs_json, claim_digest
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::jsonb, $12)
	`, claim.ID, claim.ServerRef.TenantID, claim.ReservationID, claim.ServerRef.ServerID, claim.ServerRef.ServerGeneration,
		claim.StackID, claim.ResolvedPlanHash, claim.Requirement.ID, claim.Requirement.NodeRef,
		claim.Requirement.Exposure, string(refsJSON), persistedClaimDigest(claim))
	return requireOneRow(result, err)
}

func persistedClaimDigest(claim Claim) string {
	payload, _ := json.Marshal(struct {
		ReservationID string      `json:"reservation_id"`
		Requirement   Requirement `json:"requirement"`
	}{ReservationID: claim.ReservationID, Requirement: claim.Requirement})
	digest := sha256.Sum256(payload)
	return "sha256:" + hex.EncodeToString(digest[:])
}

func requireOneRow(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrInvalidTransition
	}
	return nil
}
