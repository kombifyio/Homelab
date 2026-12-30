package portinventory

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
	"sort"
	"strings"
)

// PostgresAuthority is the durable implementation of the provider-neutral
// host listener lifecycle.
type PostgresAuthority struct {
	db *sql.DB
}

func NewPostgresAuthority(db *sql.DB) *PostgresAuthority {
	return &PostgresAuthority{db: db}
}

func (a *PostgresAuthority) Admit(ctx context.Context, request AdmissionRequest) (Admission, error) {
	request, err := normalizeAdmission(request)
	if err != nil {
		return Admission{}, err
	}
	var admission Admission
	err = a.withServerGeneration(ctx, request.ServerRef, request.StackID, true, false, func(tx *sql.Tx) error {
		var persistErr error
		admission, persistErr = admitAndPersist(ctx, tx, request)
		return persistErr
	})
	return cloneAdmission(admission), err
}

// EvaluateCurrent evaluates the exact claim set against one read-only snapshot
// of the canonical current server generation. It never writes claim state.
func (a *PostgresAuthority) EvaluateCurrent(ctx context.Context, request CurrentAdmissionRequest) (CurrentAdmission, error) {
	request, err := normalizeCurrentAdmission(request)
	if err != nil {
		return CurrentAdmission{}, err
	}
	if a == nil || a.db == nil {
		return CurrentAdmission{}, fmt.Errorf("%w: database not configured", ErrInvalidRequest)
	}
	tx, err := tenantcontext.Database(ctx, a.db).BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return CurrentAdmission{}, err
	}
	defer tx.Rollback()
	if err = tenantcontext.ApplyTenant(ctx, tx, request.TenantID); err != nil {
		return CurrentAdmission{}, err
	}
	serverRef, err := currentServerRef(ctx, tx, request, false)
	if err != nil {
		return CurrentAdmission{}, err
	}
	admissionRequest, err := normalizeAdmission(AdmissionRequest{
		ServerRef: serverRef, StackID: request.StackID, ResolvedPlanHash: request.ResolvedPlanHash, Requirements: request.Requirements,
	})
	if err != nil {
		return CurrentAdmission{}, err
	}
	state, _, err := loadInventoryState(ctx, tx, serverRef)
	if err != nil {
		return CurrentAdmission{}, err
	}
	evaluated := cloneInventoryState(state, serverRef)
	admission, err := admitState(evaluated, admissionRequest)
	if err != nil {
		return CurrentAdmission{}, err
	}
	generation := evaluated.generations[claimGenerationKey(GenerationRef{
		ServerRef: serverRef, StackID: request.StackID, ResolvedPlanHash: request.ResolvedPlanHash,
	})]
	return currentAdmissionResult(admissionRequest, generation.State, admission), nil
}

// AdmitCurrent locks the Homelab lifecycle before the canonical server head
// and persists the exact claim generation atomically. A teardown snapshot uses
// the same first lock, so an admission is wholly before or after that snapshot.
func (a *PostgresAuthority) AdmitCurrent(ctx context.Context, request CurrentAdmissionRequest) (CurrentAdmission, error) {
	request, err := normalizeCurrentAdmission(request)
	if err != nil {
		return CurrentAdmission{}, err
	}
	if a == nil || a.db == nil {
		return CurrentAdmission{}, fmt.Errorf("%w: database not configured", ErrInvalidRequest)
	}
	tx, err := tenantcontext.Database(ctx, a.db).BeginTx(ctx, nil)
	if err != nil {
		return CurrentAdmission{}, err
	}
	defer tx.Rollback()
	if err = lockHomelab(ctx, tx, request.TenantID, request.StackID); err != nil {
		return CurrentAdmission{}, err
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, request.TenantID); err != nil {
		return CurrentAdmission{}, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, postgresCurrentServerLockKey(request)); err != nil {
		return CurrentAdmission{}, err
	}
	serverRef, err := currentServerRef(ctx, tx, request, true)
	if err != nil {
		return CurrentAdmission{}, err
	}
	admissionRequest, err := normalizeAdmission(AdmissionRequest{
		ServerRef: serverRef, StackID: request.StackID, ResolvedPlanHash: request.ResolvedPlanHash, Requirements: request.Requirements,
	})
	if err != nil {
		return CurrentAdmission{}, err
	}
	if err = supersedeOrphanedStackGenerations(ctx, tx, GenerationRef{
		ServerRef: serverRef, StackID: request.StackID, ResolvedPlanHash: request.ResolvedPlanHash,
	}); err != nil {
		return CurrentAdmission{}, err
	}
	admission, err := admitAndPersist(ctx, tx, admissionRequest)
	if err != nil {
		return CurrentAdmission{}, err
	}
	generationState, err := loadClaimGenerationState(ctx, tx, GenerationRef{
		ServerRef: serverRef, StackID: request.StackID, ResolvedPlanHash: request.ResolvedPlanHash,
	})
	if err != nil {
		return CurrentAdmission{}, err
	}
	if err = tx.Commit(); err != nil {
		return CurrentAdmission{}, err
	}
	return currentAdmissionResult(admissionRequest, generationState, admission), nil
}

// supersedeOrphanedStackGenerations settles this stack's other plan
// generations that a dead rollout left pending or mutating. AdmitCurrent runs
// only inside a deploy job that holds the stack's exclusive running claim
// (controlplane StartJob), so no live job owns them. A pending generation never
// touched the host and is released; a mutating one may have, so it becomes
// uncertain: its reservations stay with this stack, the new plan may reuse
// them, and Activate releases them once the new plan is live.
func supersedeOrphanedStackGenerations(ctx context.Context, tx *sql.Tx, ref GenerationRef) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE server_port_claim_generations
		SET state = CASE state WHEN 'pending' THEN 'released' ELSE 'uncertain' END,
		    released_at = CASE state WHEN 'pending' THEN COALESCE(released_at, clock_timestamp()) ELSE released_at END,
		    uncertain_at = CASE state WHEN 'mutating' THEN COALESCE(uncertain_at, clock_timestamp()) ELSE uncertain_at END,
		    updated_at = clock_timestamp()
		WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
		  AND stack_id = $4 AND resolved_plan_hash <> $5 AND state IN ('pending', 'mutating')
	`, ref.TenantID, ref.ServerID, ref.ServerGeneration, ref.StackID, ref.ResolvedPlanHash); err != nil {
		return err
	}
	return releaseUnusedReservations(ctx, tx, ref.ServerRef)
}

// SnapshotForTeardown captures every non-released generation for one exact
// Owner-owned Homelab deployment. It excludes concurrent admission through
// the shared lifecycle lock and reads the complete batch in one query, so the
// durable job receipt can never contain a partial cross-server batch.
func (a *PostgresAuthority) SnapshotForTeardown(ctx context.Context, request TeardownSnapshotRequest) (TeardownSnapshot, error) {
	request, err := normalizeTeardownRequest(request)
	if err != nil {
		return TeardownSnapshot{}, err
	}
	if a == nil || a.db == nil {
		return TeardownSnapshot{}, fmt.Errorf("%w: database not configured", ErrInvalidRequest)
	}
	tx, err := tenantcontext.Database(ctx, a.db).BeginTx(ctx, nil)
	if err != nil {
		return TeardownSnapshot{}, err
	}
	defer tx.Rollback()
	if err = lockHomelab(ctx, tx, request.TenantID, request.KitDeploymentID); err != nil {
		return TeardownSnapshot{}, err
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, request.TenantID); err != nil {
		return TeardownSnapshot{}, err
	}
	owned, err := ownsHomelab(ctx, tx, request)
	if err != nil {
		return TeardownSnapshot{}, err
	}
	if !owned {
		return TeardownSnapshot{}, ErrTeardownSnapshotMismatch
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT generation.server_id, generation.server_generation,
		       generation.resolved_plan_hash, generation.claim_set_digest,
		       server.owner_subject_id,
		       COALESCE((
		           SELECT jsonb_agg(nodes.node_ref ORDER BY nodes.node_ref)::text
		           FROM (
		               SELECT DISTINCT claim.node_ref
		               FROM server_port_reservation_claims AS claim
		               WHERE claim.tenant_id = generation.tenant_id
		                 AND claim.server_id = generation.server_id
		                 AND claim.server_generation = generation.server_generation
		                 AND claim.stack_id = generation.stack_id
		                 AND claim.resolved_plan_hash = generation.resolved_plan_hash
		           ) AS nodes
		       ), '[]')
		FROM server_port_claim_generations AS generation
		JOIN servers AS server
		  ON server.tenant_id = generation.tenant_id
		 AND server.id = generation.server_id
		WHERE generation.tenant_id = $1
		  AND generation.stack_id = $2
		  AND generation.state <> 'released'
		ORDER BY generation.server_id, generation.server_generation, generation.resolved_plan_hash
	`, request.TenantID, request.KitDeploymentID)
	if err != nil {
		return TeardownSnapshot{}, err
	}
	defer rows.Close()
	generations := make([]TeardownGeneration, 0)
	for rows.Next() {
		generation := TeardownGeneration{GenerationRef: GenerationRef{
			ServerRef: ServerRef{TenantID: request.TenantID}, StackID: request.KitDeploymentID,
		}}
		var serverOwner string
		var nodeRefsJSON string
		if err := rows.Scan(
			&generation.ServerID, &generation.ServerGeneration, &generation.ResolvedPlanHash,
			&generation.ClaimSetDigest, &serverOwner, &nodeRefsJSON,
		); err != nil {
			return TeardownSnapshot{}, err
		}
		if err := json.Unmarshal([]byte(nodeRefsJSON), &generation.NodeRefs); err != nil {
			return TeardownSnapshot{}, err
		}
		if strings.TrimSpace(serverOwner) != request.OwnerSubjectID {
			return TeardownSnapshot{}, ErrTeardownSnapshotMismatch
		}
		generations = append(generations, generation)
	}
	if err := rows.Err(); err != nil {
		return TeardownSnapshot{}, err
	}
	if err := rows.Close(); err != nil {
		return TeardownSnapshot{}, err
	}
	snapshot, err := sealTeardownSnapshot(request, generations)
	if err != nil {
		return TeardownSnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return TeardownSnapshot{}, err
	}
	return snapshot, nil
}

// ReleaseTeardownSnapshot releases an immutable batch atomically. Every row is
// locked and its claim-set digest is compared before the first update, so a
// missing or replaced member rolls the complete operation back.
func (a *PostgresAuthority) ReleaseTeardownSnapshot(ctx context.Context, snapshot TeardownSnapshot) error {
	if err := ValidateTeardownSnapshot(snapshot); err != nil {
		return err
	}
	if a == nil || a.db == nil {
		return fmt.Errorf("%w: database not configured", ErrInvalidRequest)
	}
	tx, err := tenantcontext.Database(ctx, a.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = lockHomelab(ctx, tx, snapshot.TenantID, snapshot.KitDeploymentID); err != nil {
		return err
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, snapshot.TenantID); err != nil {
		return err
	}
	owned, err := ownsHomelab(ctx, tx, TeardownSnapshotRequest{
		TenantID: snapshot.TenantID, OwnerSubjectID: snapshot.OwnerSubjectID, KitDeploymentID: snapshot.KitDeploymentID,
	})
	if err != nil {
		return err
	}
	if !owned {
		return ErrTeardownSnapshotMismatch
	}
	serverRefs := teardownServerRefs(snapshot.Generations)
	for _, ref := range serverRefs {
		if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, postgresServerLockKey(ref)); err != nil {
			return err
		}
	}
	states, err := matchExactTeardownBatch(ctx, tx, snapshot)
	if err != nil {
		return err
	}
	for index, generation := range snapshot.Generations {
		if states[index] == ClaimStateReleased {
			continue
		}
		result, updateErr := tx.ExecContext(ctx, `
			UPDATE server_port_claim_generations
			SET state = 'released', released_at = COALESCE(released_at, clock_timestamp()),
			    updated_at = clock_timestamp()
			WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
			  AND stack_id = $4 AND resolved_plan_hash = $5 AND state = $6
		`, generation.TenantID, generation.ServerID, generation.ServerGeneration,
			generation.StackID, generation.ResolvedPlanHash, states[index])
		if updateErr = requireOneRow(result, updateErr); updateErr != nil {
			return updateErr
		}
	}
	for _, ref := range serverRefs {
		if err := releaseUnusedReservations(ctx, tx, ref); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func lockHomelab(ctx context.Context, tx *sql.Tx, tenantID, kitDeploymentID string) error {
	_, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		stableID("portinventory-homelab-lock", tenantID, kitDeploymentID))
	return err
}

func ownsHomelab(ctx context.Context, tx *sql.Tx, request TeardownSnapshotRequest) (bool, error) {
	var marker int
	err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM stacks
		WHERE tenant_id = $1 AND id = $2 AND owner_subject_id = $3
		FOR UPDATE
	`, request.TenantID, request.KitDeploymentID, request.OwnerSubjectID).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && marker == 1, err
}

func matchExactTeardownBatch(ctx context.Context, tx *sql.Tx, snapshot TeardownSnapshot) ([]ClaimState, error) {
	expected := make(map[string]int, len(snapshot.Generations))
	for index, generation := range snapshot.Generations {
		expected[claimGenerationKey(generation.GenerationRef)] = index
	}
	states := make([]ClaimState, len(snapshot.Generations))
	seen := make(map[string]struct{}, len(snapshot.Generations))
	rows, err := tx.QueryContext(ctx, `
		SELECT server_id, server_generation, resolved_plan_hash, claim_set_digest, state
		FROM server_port_claim_generations
		WHERE tenant_id = $1 AND stack_id = $2
		ORDER BY server_id, server_generation, resolved_plan_hash
		FOR UPDATE
	`, snapshot.TenantID, snapshot.KitDeploymentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		generation := TeardownGeneration{GenerationRef: GenerationRef{
			ServerRef: ServerRef{TenantID: snapshot.TenantID}, StackID: snapshot.KitDeploymentID,
		}}
		var state ClaimState
		if err := rows.Scan(&generation.ServerID, &generation.ServerGeneration, &generation.ResolvedPlanHash, &generation.ClaimSetDigest, &state); err != nil {
			return nil, err
		}
		key := claimGenerationKey(generation.GenerationRef)
		index, included := expected[key]
		if !included {
			if state != ClaimStateReleased {
				return nil, ErrTeardownSnapshotMismatch
			}
			continue
		}
		if generation.ClaimSetDigest != snapshot.Generations[index].ClaimSetDigest || !validTeardownState(state) {
			return nil, ErrTeardownSnapshotMismatch
		}
		states[index] = state
		seen[key] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(seen) != len(expected) {
		return nil, ErrTeardownSnapshotMismatch
	}
	return states, nil
}

func validTeardownState(state ClaimState) bool {
	return containsState([]ClaimState{
		ClaimStatePending, ClaimStateMutating, ClaimStateActive, ClaimStateUncertain, ClaimStateReleased,
	}, state)
}

func teardownServerRefs(generations []TeardownGeneration) []ServerRef {
	byKey := make(map[string]ServerRef, len(generations))
	for _, generation := range generations {
		key := postgresServerLockKey(generation.ServerRef)
		byKey[key] = generation.ServerRef
	}
	keys := make([]string, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	refs := make([]ServerRef, 0, len(keys))
	for _, key := range keys {
		refs = append(refs, byKey[key])
	}
	return refs
}

type persistedInventory struct {
	reservations map[string]ReservationState
	generations  map[string]struct{}
	claims       map[string]struct{}
}

func loadInventoryState(ctx context.Context, tx *sql.Tx, ref ServerRef) (*inventoryState, persistedInventory, error) {
	state := cloneInventoryState(nil, ref)
	persisted := persistedInventory{
		reservations: make(map[string]ReservationState),
		generations:  make(map[string]struct{}),
		claims:       make(map[string]struct{}),
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT id, transport, bind_address, port, sharing, listener_group_ref, state
		FROM server_port_reservations
		WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
		ORDER BY id
	`, ref.TenantID, ref.ServerID, ref.ServerGeneration)
	if err != nil {
		return nil, persisted, err
	}
	for rows.Next() {
		var reservation Reservation
		var port int64
		if err = rows.Scan(&reservation.ID, &reservation.Transport, &reservation.BindAddress, &port, &reservation.Sharing, &reservation.ListenerGroupRef, &reservation.State); err != nil {
			_ = rows.Close()
			return nil, persisted, err
		}
		reservation.ServerRef = ref
		reservation.Port, err = persistedPort(port)
		if err != nil {
			_ = rows.Close()
			return nil, persisted, err
		}
		state.reservations[reservation.ID] = reservation
		persisted.reservations[reservation.ID] = reservation.State
	}
	if err = closeRows(rows); err != nil {
		return nil, persisted, err
	}

	rows, err = tx.QueryContext(ctx, `
		SELECT stack_id, resolved_plan_hash, claim_set_digest, state
		FROM server_port_claim_generations
		WHERE tenant_id = $1 AND server_id = $2 AND server_generation = $3
		ORDER BY stack_id, resolved_plan_hash
	`, ref.TenantID, ref.ServerID, ref.ServerGeneration)
	if err != nil {
		return nil, persisted, err
	}
	for rows.Next() {
		var generation ClaimGeneration
		generation.ServerRef = ref
		if err = rows.Scan(&generation.StackID, &generation.ResolvedPlanHash, &generation.ClaimSetDigest, &generation.State); err != nil {
			_ = rows.Close()
			return nil, persisted, err
		}
		key := claimGenerationKey(generation.GenerationRef)
		state.generations[key] = generation
		persisted.generations[key] = struct{}{}
	}
	if err = closeRows(rows); err != nil {
		return nil, persisted, err
	}

	rows, err = tx.QueryContext(ctx, `
		SELECT c.id, c.reservation_id, c.stack_id, c.resolved_plan_hash,
		       c.requirement_id, c.node_ref, r.transport, r.bind_address,
		       r.port, r.sharing, r.listener_group_ref, c.exposure,
		       c.source_route_refs_json::text
		FROM server_port_reservation_claims AS c
		JOIN server_port_reservations AS r
		  ON r.tenant_id = c.tenant_id
		 AND r.id = c.reservation_id
		 AND r.server_id = c.server_id
		 AND r.server_generation = c.server_generation
		WHERE c.tenant_id = $1 AND c.server_id = $2 AND c.server_generation = $3
		ORDER BY c.id
	`, ref.TenantID, ref.ServerID, ref.ServerGeneration)
	if err != nil {
		return nil, persisted, err
	}
	for rows.Next() {
		var claim Claim
		var port int64
		var sourceRefsJSON string
		claim.ServerRef = ref
		if err = rows.Scan(
			&claim.ID, &claim.ReservationID, &claim.StackID, &claim.ResolvedPlanHash,
			&claim.Requirement.ID, &claim.Requirement.NodeRef, &claim.Requirement.Transport,
			&claim.Requirement.BindAddress, &port, &claim.Requirement.Sharing,
			&claim.Requirement.ListenerGroupRef, &claim.Requirement.Exposure, &sourceRefsJSON,
		); err != nil {
			_ = rows.Close()
			return nil, persisted, err
		}
		claim.Requirement.Port, err = persistedPort(port)
		if err != nil {
			_ = rows.Close()
			return nil, persisted, err
		}
		if err = json.Unmarshal([]byte(sourceRefsJSON), &claim.Requirement.SourceRouteRefs); err != nil {
			_ = rows.Close()
			return nil, persisted, err
		}
		state.claims[claim.ID] = claim
		persisted.claims[claim.ID] = struct{}{}
	}
	if err = closeRows(rows); err != nil {
		return nil, persisted, err
	}
	return state, persisted, nil
}

func (a *PostgresAuthority) withServerGeneration(
	ctx context.Context,
	ref ServerRef,
	kitDeploymentID string,
	requireAllocatable bool,
	allowHistorical bool,
	fn func(*sql.Tx) error,
) error {
	if a == nil || a.db == nil {
		return fmt.Errorf("%w: database not configured", ErrInvalidRequest)
	}
	tx, err := tenantcontext.Database(ctx, a.db).BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if kitDeploymentID != "" {
		if err = lockHomelab(ctx, tx, ref.TenantID, kitDeploymentID); err != nil {
			return err
		}
	}
	if err = tenantcontext.ApplyTenant(ctx, tx, ref.TenantID); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, postgresServerLockKey(ref)); err != nil {
		return err
	}
	var actualGeneration int64
	var lifecycleState string
	err = tx.QueryRowContext(ctx, `
		SELECT generation, lifecycle_state
		FROM servers
		WHERE tenant_id = $1 AND id = $2
		FOR UPDATE
	`, ref.TenantID, ref.ServerID).Scan(&actualGeneration, &lifecycleState)
	if errors.Is(err, sql.ErrNoRows) {
		return &StaleServerGenerationError{ServerID: ref.ServerID, RequestedGeneration: ref.ServerGeneration}
	}
	if err != nil {
		return err
	}
	if actualGeneration != ref.ServerGeneration && (!allowHistorical || ref.ServerGeneration > actualGeneration) {
		return &StaleServerGenerationError{ServerID: ref.ServerID, RequestedGeneration: ref.ServerGeneration, ActualGeneration: actualGeneration}
	}
	if state := strings.TrimSpace(lifecycleState); requireAllocatable && (state == "decommissioning" || state == "decommissioned") {
		return ErrInvalidTransition
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

var _ Authority = (*PostgresAuthority)(nil)
var _ LifecycleAuthority = (*PostgresAuthority)(nil)
