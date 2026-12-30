package actions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// ExecutorBoundTarget is one executor-bound card's binding as created: its
// server, stack, catalog profile, target and inputs.
type ExecutorBoundTarget struct {
	// CardID is the admitted card ("" while it is created).
	CardID string
	// PreparedAt is when that card was created (zero while it is created).
	PreparedAt time.Time
	// ManagedRestart selects the declared control for a measured component.
	// The locked signal and both service revisions still govern execution.
	ManagedRestart bool
	TenantID       string
	OwnerSubjectID string
	ServerID       string
	Template       ActionTemplate
	Profile        primitives.Profile
}

// ExecutorBoundAdmission admits an executor-bound card when it is created and
// again when it begins. ContractHash returns the authenticated release
// capability hash of exactly this primitive on the stack's pinned StackKits
// release ("" or ErrExecutionAdmission when the release does not qualify it;
// any other error is a failed lookup). Derive returns the
// server-derived target and inputs of a new card from fresh inventory: the
// caller names only the target scope and the inputs that select the target
// (the service key); every ref is derived, and a caller-supplied ref that
// differs refuses. Target validates the target and inputs against fresh
// inventory and refuses a protected, locked or maintained target. Consent
// returns the digest of the household owner's approval in force for the adopted
// application the card reaches, "" when it reaches none, and ErrConsentMissing
// when the owner approved none that covers the action.
type ExecutorBoundAdmission struct {
	ContractHash func(ctx context.Context, target ExecutorBoundTarget) (string, error)
	Derive       func(ctx context.Context, target ExecutorBoundTarget) (rilaction.TargetBinding, []rilaction.Input, error)
	Target       func(ctx context.Context, target ExecutorBoundTarget) error
	Consent      func(ctx context.Context, target ExecutorBoundTarget) (string, error)
	// Decidable refuses a waiting card whose reason has ended, before anybody is
	// asked to decide on it.
	Decidable func(ctx context.Context, card *GovernedCard) error
}

// ConfigureExecutorBoundAdmission installs the release and inventory authority
// of the executor-bound primitives.
func (s *PostgresAuthority) ConfigureExecutorBoundAdmission(admission ExecutorBoundAdmission) {
	s.executorBound = admission
}

// admitExecutorBound returns the primitive's authenticated contract hash after
// the target and inputs passed fresh inventory admission.
func (s *PostgresAuthority) admitExecutorBound(ctx context.Context, target ExecutorBoundTarget) (string, error) {
	if err := s.requireCommandChannel(); err != nil {
		return "", err
	}
	if s.executorBound.ContractHash == nil || s.executorBound.Target == nil {
		return "", fmt.Errorf("%w: executor-bound admission unavailable", ErrExecutionAdmission)
	}
	if !target.Profile.Admits(target.Template.Target, target.Template.Inputs) {
		return "", fmt.Errorf("%w: target or inputs differ from the primitive profile", ErrExecutionAdmission)
	}
	hash, err := s.executorBound.ContractHash(ctx, target)
	if err != nil && !errors.Is(err, ErrExecutionAdmission) {
		return "", fmt.Errorf("%w: pinned StackKits release: %w", ErrAdmissionUnavailable, err)
	}
	if err != nil || hash == "" {
		return "", fmt.Errorf("%w: pinned StackKits release lacks the authenticated primitive capability", ErrExecutionAdmission)
	}
	// The approval comes first: a release changes the target too, and the
	// person must read that the approval is another one by now.
	if err := s.requireConsent(ctx, target); err != nil {
		return "", err
	}
	if err := s.executorBound.Target(ctx, target); err != nil {
		return "", RefuseAdmission(err)
	}
	return hash, nil
}

func (s *PostgresAuthority) consentInForce(ctx context.Context, target ExecutorBoundTarget) (string, error) {
	if s.executorBound.Consent == nil {
		return "", fmt.Errorf("%w: consent admission unavailable", ErrExecutionAdmission)
	}
	digest, err := s.executorBound.Consent(ctx, target)
	if err != nil {
		return "", RefuseAdmission(err)
	}
	return digest, nil
}

// requireConsent holds a card to the approval it was prepared under. A release
// and a new adoption of the same container never revive a card that waited.
func (s *PostgresAuthority) requireConsent(ctx context.Context, target ExecutorBoundTarget) error {
	digest, err := s.consentInForce(ctx, target)
	if err != nil {
		return err
	}
	if digest != target.Template.ConsentDigest {
		return RefuseAdmission(ErrConsentSuperseded)
	}
	return nil
}

// RequireConsent reads the approval of an executing card again, immediately
// before its command is sent.
func (s *PostgresAuthority) RequireConsent(ctx context.Context, tenantID, ownerID, cardID string) error {
	card, err := s.Get(ctx, tenantID, ownerID, cardID)
	if err != nil {
		return err
	}
	profile, ok := primitives.For(card.Template.Primitive)
	if !ok {
		return ErrExecutionAdmission
	}
	return s.requireConsent(ctx, ExecutorBoundTarget{
		CardID: cardID, TenantID: tenantID, OwnerSubjectID: ownerID, ServerID: card.ServerID, Template: card.Template, Profile: profile,
	})
}

// AdmitHandOut reads the approval behind a queued command again, right before
// its server receives it (agentcontrol.Hub.AdmitHandOut). The card of the
// command must still execute, its server and the home of an adopted application
// must still belong to the person it was approved by.
func (s *PostgresAuthority) AdmitHandOut(ctx context.Context, tenantID, agentID, commandID string) (agentcontrol.ConfirmHandOut, error) {
	var before handOutBasis
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) (err error) {
		before, err = readHandOutBasis(ctx, tx, tenantID, agentID, commandID, "")
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: no executing action of this owner", agentcontrol.ErrApprovalEnded)
	}
	if err != nil {
		return nil, err
	}
	// Read after the row versions: a change in between shows when they are locked.
	if err := handOutRefusal(s.RequireConsent(ctx, tenantID, before.ownerID, before.cardID)); err != nil {
		return nil, err
	}
	return func(ctx context.Context, tx *sql.Tx) (bool, error) {
		// NOWAIT: a dispatch that waited here could deadlock with what takes
		// the approval back.
		now, err := readHandOutBasis(ctx, tx, tenantID, agentID, commandID, " FOR SHARE NOWAIT")
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil && now == before, err
	}, nil
}

// handOutBasis names the rows the approval of a card is read from, each with its
// row version.
type handOutBasis struct{ cardID, ownerID, versions string }

func readHandOutBasis(ctx context.Context, tx *sql.Tx, tenantID, agentID, commandID, locking string) (handOutBasis, error) {
	var basis handOutBasis
	var serverID, stackID, consent, leaseID, leaseGenerationID, cardVersion, serverVersion, workerVersion string
	var leaseRevision int64
	if err := tx.QueryRowContext(ctx, `
		SELECT card.id, card.owner_subject_id, card.server_id, COALESCE(card.stack_id,''),
		       COALESCE(card.action_template_json->>'consent_digest',''),
		       COALESCE(card.admission_lease_id,''), COALESCE(card.admission_lease_revision,0),
		       COALESCE(card.admission_resource_generation_id::text,''),
		       card.xmin::text, server.xmin::text, worker.xmin::text
		FROM ril_action_cards card
		JOIN servers server ON server.tenant_id=card.tenant_id AND server.id=card.server_id
		  AND server.worker_id=$2 AND server.owner_subject_id=card.owner_subject_id
		  AND server.decommissioned_at IS NULL AND server.lifecycle_state='active' AND server.desired_state='running'
		  AND (card.admission_server_generation IS NULL OR card.admission_server_generation<=0 OR server.generation=card.admission_server_generation)
		JOIN workers worker ON worker.tenant_id=server.tenant_id AND worker.id=server.worker_id
		  AND worker.approved AND lower(btrim(worker.status)) NOT IN ('rejected','revoked')
		WHERE card.tenant_id=$1 AND card.execution_id=$3 AND card.status='executing'`+locking,
		tenantID, agentID, commandID).Scan(&basis.cardID, &basis.ownerID, &serverID, &stackID, &consent, &leaseID, &leaseRevision, &leaseGenerationID, &cardVersion, &serverVersion, &workerVersion); err != nil {
		return basis, err
	}
	versions := []string{cardVersion, serverVersion, workerVersion}
	var identityState, identityVersion string
	var identityRevoked bool
	if err := tx.QueryRowContext(ctx, `
		SELECT state, revoked_at IS NOT NULL, xmin::text
		FROM worker_identities
		WHERE tenant_id=$1 AND worker_id=$2`+locking,
		tenantID, agentID).Scan(&identityState, &identityRevoked, &identityVersion); err == nil {
		if identityRevoked || strings.EqualFold(strings.TrimSpace(identityState), "revoked") {
			return basis, sql.ErrNoRows
		}
		versions = append(versions, identityVersion)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return basis, err
	}
	if stackID != "" || consent != "" {
		var stackVersion string
		if err := tx.QueryRowContext(ctx, `SELECT xmin::text FROM stacks WHERE tenant_id=$1 AND id=$2 AND owner_subject_id=$3 AND deleted_at IS NULL`+locking,
			tenantID, stackID, basis.ownerID).Scan(&stackVersion); err != nil {
			return basis, err
		}
		versions = append(versions, stackVersion)
	}
	if leaseID != "" && !strings.HasPrefix(leaseID, "server:") {
		if leaseRevision < 1 || leaseGenerationID == "" {
			return basis, sql.ErrNoRows
		}
		var leaseVersion string
		if err := tx.QueryRowContext(ctx, `
			SELECT xmin::text
			FROM techstack_vm_leases
			WHERE tenant_id=$1 AND id=$2 AND server_id=$3 AND owner_subject_id=$4
			  AND desired_state='running' AND cancelled_at IS NULL AND valid_until>clock_timestamp()
			  AND lease_revision=$5 AND resource_generation_id=$6::uuid`+locking,
			tenantID, leaseID, serverID, basis.ownerID, leaseRevision, leaseGenerationID).Scan(&leaseVersion); err != nil {
			return basis, err
		}
		versions = append(versions, leaseVersion)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, xmin::text FROM services WHERE tenant_id=$1 AND server_id=$2 ORDER BY id`+locking, tenantID, serverID)
	if err != nil {
		return basis, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, version string
		if err := rows.Scan(&id, &version); err != nil {
			return basis, err
		}
		versions = append(versions, id, version)
	}
	basis.versions = strings.Join(versions, "\n")
	return basis, rows.Err()
}

// handOutRefusal separates an approval that ended from one that was not read.
func handOutRefusal(err error) error {
	if errors.Is(err, ErrConsentMissing) || errors.Is(err, ErrConsentSuperseded) {
		return fmt.Errorf("%w: %w", agentcontrol.ErrApprovalEnded, err)
	}
	return err
}

// ReadmitRestart admits an executing restart again on the current inventory,
// because its home may have changed while it waited for its turn. Server,
// worker, generation and lifecycle must be the ones it began with; only the
// inventory may have moved on. A service that was stopped on purpose, is gone
// or no longer allows a restart is refused.
func (s *PostgresAuthority) ReadmitRestart(ctx context.Context, tenantID, ownerID, cardID string) error {
	card, err := s.Get(ctx, tenantID, ownerID, cardID)
	if err != nil {
		return err
	}
	profile, ok := primitives.For(card.Template.Primitive)
	if !ok || profile.ID != "restart-service" || card.Status != "executing" || card.ExecutionAdmission == nil {
		return ErrExecutionAdmission
	}
	heads, err := s.lifecycleHeads(ctx, card, BeginExecution{TenantID: tenantID, OwnerSubjectID: ownerID, CardID: cardID})
	if err != nil {
		return err
	}
	if !heads.ContinuesAdmission(*card.ExecutionAdmission) {
		return fmt.Errorf("%w: server or lifecycle changed", ErrExecutionAdmission)
	}
	hash, err := s.admitExecutorBound(ctx, ExecutorBoundTarget{
		CardID: cardID, PreparedAt: card.CreatedAt, TenantID: tenantID, OwnerSubjectID: ownerID, ServerID: card.ServerID, Template: card.Template, Profile: profile,
	})
	if err != nil {
		return err
	}
	if hash != card.Template.Primitive.ContractHash {
		return fmt.Errorf("%w: release capability or primitive changed", ErrExecutionAdmission)
	}
	return s.withTenant(ctx, tenantID, func(tx *sql.Tx) error {
		var stopped bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM services WHERE tenant_id=$1 AND server_id=$2 AND service_key=$3 AND desired_state='stopped')`,
			tenantID, card.ServerID, primitives.InputValue(card.Template.Inputs, primitives.InputRuntimeInstanceRef)).Scan(&stopped); err != nil {
			return err
		}
		if stopped {
			return fmt.Errorf("%w: the service was stopped on purpose", ErrExecutionAdmission)
		}
		return nil
	})
}

// callerRefsMatchDerived reports whether every target field and input the
// caller named equals the server-derived one. The caller must name the
// derived scope; it may omit any ref, but never supply a different or an
// additional one.
func callerRefsMatchDerived(template ActionTemplate, target rilaction.TargetBinding, inputs []rilaction.Input) bool {
	caller := template.Target
	if caller.Scope != target.Scope {
		return false
	}
	for _, pair := range [][2]string{
		{caller.SiteRef, target.SiteRef}, {caller.NodeRef, target.NodeRef}, {caller.ModuleInstanceRef, target.ModuleInstanceRef},
		{caller.RuntimeInstanceRef, target.RuntimeInstanceRef}, {caller.ExecutionChannelRef, target.ExecutionChannelRef},
	} {
		if pair[0] != "" && pair[0] != pair[1] {
			return false
		}
	}
	seen := map[string]bool{}
	for _, supplied := range template.Inputs {
		if seen[supplied.ID] {
			return false
		}
		seen[supplied.ID] = true
		matched := false
		for _, derived := range inputs {
			if derived.ID == supplied.ID {
				matched = supplied.Type == derived.Type && supplied.OpaqueRef == derived.OpaqueRef &&
					supplied.Boolean == nil && supplied.Integer == nil && supplied.Enum == ""
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// MutationConflict is the card that keeps the next change from starting. CardID
// is "" when none does.
type MutationConflict struct {
	CardID string
	// Unresolved: the card has ended, but its server has not settled yet whether
	// the change took effect. Otherwise the card still runs.
	Unresolved bool
}

// ServiceMutationConflict returns the card that holds this service: an executing
// or verifying start-service, stop-service or restart-service card for the same
// service key, or an update-service, run-backup or host-primitive card anywhere
// on the stack (an update rewrites every service of the stack; a backup
// snapshots all of them; a host action changes the server under all of them, and
// two host actions never run side by side). An empty serviceKey (a stack-wide
// update or backup) matches every mutating service card of the stack.
//
// A card whose command on this server has an unknown outcome
// holds the whole server, as the command queue does: its Guard starts no other
// change before that. Only that server's Guard, or the owner's decision on
// exactly this outcome, settles the command and with it this conflict.
//
// excludeCardID is the card being admitted itself. This is the action-card half
// of the managed service concurrency guard; the job half is
// FindUnresolvedServiceJob.
func (s *PostgresAuthority) ServiceMutationConflict(ctx context.Context, tenantID, stackID, serverID, serviceKey, excludeCardID string) (MutationConflict, error) {
	if s == nil || s.db == nil {
		return MutationConflict{}, fmt.Errorf("ril actions: database not configured")
	}
	var conflict MutationConflict
	err := s.withTenant(ctx, tenantID, func(tx *sql.Tx) (err error) {
		conflict, err = serviceMutationConflictTx(ctx, tx, tenantID, stackID, serverID, serviceKey, excludeCardID)
		return err
	})
	return conflict, err
}

func serviceMutationConflictTx(ctx context.Context, tx *sql.Tx, tenantID, stackID, serverID, serviceKey, excludeCardID string) (MutationConflict, error) {
	serviceRef := ""
	if serviceKey != "" {
		serviceRef = primitives.Input(primitives.InputRuntimeInstanceRef, serviceKey).OpaqueRef
	}
	var conflict MutationConflict
	err := tx.QueryRowContext(ctx, `
			SELECT card.id, card.server_id=$5 AND (card.status='failed' OR EXISTS (
			    SELECT 1 FROM typed_agent_commands running
			    WHERE running.tenant_id=card.tenant_id AND running.command_id=card.execution_id AND running.command_family='stackkit' AND running.state='outcome_unknown')) AS unresolved
			FROM ril_action_cards card
			WHERE card.tenant_id=$1 AND card.id<>$4 AND (
			  (card.stack_id=$2 AND card.status IN ('executing','verifying')
			  AND (card.action_template_json->'primitive'->>'id' IN ('update-service','run-backup',`+hostPrimitiveList()+`)
			    OR (card.action_template_json->'primitive'->>'id' IN ('start-service','stop-service','restart-service')
			      AND ($3 = '' OR EXISTS (
			        SELECT 1 FROM jsonb_array_elements(COALESCE(card.action_template_json->'inputs','[]'::jsonb)) AS input
			        WHERE input->>'id' = 'runtime-instance-ref' AND input->>'opaque_ref' = $3)))))
			  OR (card.server_id=$5 AND card.status IN ('executing','verifying','failed')
			    AND card.action_template_json->'primitive'->>'id' IN (`+mutatingPrimitiveList()+`)
			    AND EXISTS (
			      SELECT 1 FROM typed_agent_commands command
			      JOIN servers server ON server.tenant_id=command.tenant_id AND server.id=card.server_id AND server.worker_id=command.agent_id
			      WHERE command.tenant_id=card.tenant_id AND command.command_id=card.execution_id AND command.command_family='stackkit'
			        AND ((command.state='outcome_unknown' AND command.mutating)
			          OR (card.status='failed' AND ((command.state='dispatched' AND command.mutating)
			            OR (command.state='queued' AND command.expires_at>clock_timestamp())))))))
			ORDER BY unresolved, card.created_at ASC LIMIT 1`, tenantID, stackID, serviceRef, excludeCardID, serverID).Scan(&conflict.CardID, &conflict.Unresolved)
	if errors.Is(err, sql.ErrNoRows) {
		return MutationConflict{}, nil
	}
	return conflict, err
}

// mutatingPrimitiveList is the SQL literal list of the executor-bound primitive
// ids that change a server.
func mutatingPrimitiveList() string {
	ids := []string{}
	for _, profile := range primitives.All() {
		if profile.Mutation {
			ids = append(ids, "'"+profile.ID+"'")
		}
	}
	return strings.Join(ids, ",")
}

// hostPrimitiveList is the SQL literal list of the host primitive ids, which
// serialize with every other mutating card of their stack.
func hostPrimitiveList() string {
	ids := []string{}
	for _, profile := range primitives.All() {
		if profile.IsHost() {
			ids = append(ids, "'"+profile.ID+"'")
		}
	}
	return strings.Join(ids, ",")
}

// executorBoundPrimitiveList is the SQL literal list of the closed
// executor-bound primitive ids; a person approval never admits one of them.
func executorBoundPrimitiveList() string {
	ids := make([]string, 0, len(primitives.All()))
	for _, profile := range primitives.All() {
		ids = append(ids, "'"+profile.ID+"'")
	}
	return strings.Join(ids, ",")
}
