package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

var (
	ErrServerDetachConfirmation = errors.New("controlplane: exact server detach confirmation required")
	ErrServerDetachUnsupported  = errors.New("controlplane: server is not customer-operated BYO infrastructure")
	ErrServerAgentCustody       = errors.New("controlplane: exact server agent is unavailable")
)

const (
	selfOwnedServerDetachSource = "owner-byo-detach"
	// selfOwnedServerDetachCompleted is the lifecycle reason only the owner's
	// own detach ends a server with.
	selfOwnedServerDetachCompleted = "owner_detach_completed"
)

// SelfOwnedServerDetachRequest binds an Owner-approved detach to one exact
// tenant/server/agent aggregate. ConfirmServerID is deliberately redundant:
// mutation surfaces must echo the concrete server selected by the Owner.
type SelfOwnedServerDetachRequest struct {
	TenantID        string
	OwnerSubjectID  string
	ServerID        string
	ConfirmServerID string
}

// SelfOwnedServerDetachReceipt is the secret-free terminal readback. The
// canonical aggregate transition timeline remains the durable audit record.
type SelfOwnedServerDetachReceipt struct {
	ServerID   string    `json:"server_id"`
	AgentID    string    `json:"agent_id"`
	Revision   int64     `json:"revision"`
	Generation int64     `json:"generation"`
	DetachedAt time.Time `json:"detached_at"`
	Replay     bool      `json:"replay"`
}

type SelfOwnedServerDetacher interface {
	DetachSelfOwnedServer(context.Context, SelfOwnedServerDetachRequest) (*SelfOwnedServerDetachReceipt, error)
}

// DetachSelfOwnedServer atomically revokes the exact Guard custody (worker
// credential, host-key identity, reach, and the gRPC enrollment when one
// exists) and advances a customer-operated BYO RuntimeServer to its terminal tombstone.
// It performs no provider I/O and never deletes the canonical aggregate.
func (s *PostgresStore) DetachSelfOwnedServer(ctx context.Context, request SelfOwnedServerDetachRequest) (*SelfOwnedServerDetachReceipt, error) {
	request.TenantID = strings.TrimSpace(request.TenantID)
	request.OwnerSubjectID = strings.TrimSpace(request.OwnerSubjectID)
	request.ServerID = strings.TrimSpace(request.ServerID)
	request.ConfirmServerID = strings.TrimSpace(request.ConfirmServerID)
	if request.TenantID == "" || request.OwnerSubjectID == "" || request.ServerID == "" {
		return nil, fmt.Errorf("controlplane: server detach tenant, owner, and server are required")
	}
	if request.ConfirmServerID != request.ServerID {
		return nil, ErrServerDetachConfirmation
	}
	return s.detachOwnerServer(ctx, request, "", ownerServerDetachPolicy{
		source:          selfOwnedServerDetachSource,
		requestedReason: "owner_detach_requested", completedReason: selfOwnedServerDetachCompleted,
		eligible: func(current ServerRuntime, _ time.Time) error {
			if !selfOwnedServerDetachAllowed(current) {
				return ErrServerDetachUnsupported
			}
			return nil
		},
		evidence: selfOwnedServerDetachEvidence,
	})
}

// ownerServerDetachPolicy is what differs between the owner's BYO detach and
// the retirement of a server the owner confirmed gone: who may be retired, and
// how the tombstone is attributed. The custody revocation and the terminal
// transition are the same transaction for both.
type ownerServerDetachPolicy struct {
	source          string
	requestedReason string
	completedReason string
	eligible        func(current ServerRuntime, now time.Time) error
	evidence        func(agentID string, terminal bool) map[string]any
}

// detachOwnerServer revokes the exact Guard custody of one server and advances
// it to the terminal tombstone. expectedAgentID, when set, must be the worker
// bound to the server.
func (s *PostgresStore) detachOwnerServer(ctx context.Context, request SelfOwnedServerDetachRequest, expectedAgentID string, policy ownerServerDetachPolicy) (*SelfOwnedServerDetachReceipt, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("controlplane: database not configured")
	}

	var receipt *SelfOwnedServerDetachReceipt
	var detachEvents []*ServerEventResult
	err := s.withTenant(ctx, request.TenantID, func(tx *sql.Tx) error {
		var now time.Time
		if err := tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
			return fmt.Errorf("controlplane: read server detach database time: %w", err)
		}
		now = now.UTC()
		current, err := scanServerRuntime(tx.QueryRowContext(ctx, `
			SELECT `+serverRuntimeColumns+` FROM servers
			WHERE tenant_id = $1 AND id = $2
			FOR UPDATE
		`, request.TenantID, request.ServerID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if strings.TrimSpace(current.OwnerSubjectID) != request.OwnerSubjectID {
			return ErrNotFound
		}
		if err := policy.eligible(*current, now); err != nil {
			return err
		}
		agentID := strings.TrimSpace(current.WorkerID)
		if (agentID == "" && !neverConnectedServer(*current)) || (expectedAgentID != "" && agentID != expectedAgentID) {
			return ErrServerAgentCustody
		}

		if agentID == "" && !OwnerServerCustodyEnded(*current) {
			// A Guard that is enrolling right now is bound in the next moment.
			if claimed, claimErr := serverClaimedByGuardTx(ctx, tx, request.TenantID, request.ServerID); claimErr != nil {
				return claimErr
			} else if claimed {
				return ErrServerAgentCustody
			}
		}

		revokedAt := now
		if agentID != "" {
			if revokedAt, err = revokeServerAgentTx(ctx, tx, request.TenantID, request.OwnerSubjectID, agentID, now); err != nil {
				return err
			}
		}

		replay := OwnerServerCustodyEnded(*current)
		terminal := current
		if !replay {
			ended, events, endErr := endOwnerServerTx(ctx, tx, current, agentID, request.OwnerSubjectID, policy, now, s.serverEventProjector)
			if endErr != nil {
				return endErr
			}
			detachEvents = append(detachEvents, events...)
			terminal = ended
		}
		detachedAt := revokedAt.UTC()
		if terminal.DecommissionedAt != nil {
			detachedAt = terminal.DecommissionedAt.UTC()
		}
		receipt = &SelfOwnedServerDetachReceipt{
			ServerID: terminal.ID, AgentID: agentID, Revision: terminal.Revision,
			Generation: terminal.Generation, DetachedAt: detachedAt, Replay: replay,
		}
		return nil
	})
	if err == nil {
		s.announceServerEvents(detachEvents...)
	}
	return receipt, err
}

// revokeServerAgentTx ends the exact Guard custody of one server: its
// enrollment, worker row, credential and host-key identity.
func revokeServerAgentTx(ctx context.Context, tx *sql.Tx, tenantID, ownerID, agentID string, now time.Time) (time.Time, error) {
	// A gRPC enrollment exists only for a Guard that paired before hosted
	// editions stopped issuing gRPC identities; an HTTPS Guard is bound by
	// its worker row, credential and host-key identity alone. The
	// enrollment is therefore revoked when present, never required.
	revokedAt := now
	err := tx.QueryRowContext(ctx, `
		UPDATE techstack_agent_enrollments
		SET revoked_at = COALESCE(revoked_at, $3)
		WHERE tenant_id = $1 AND agent_id = $2
		RETURNING revoked_at
	`, tenantID, agentID, now).Scan(&revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		revokedAt = now
	} else if err != nil {
		return now, fmt.Errorf("controlplane: revoke server agent enrollment: %w", err)
	}
	workerResult, err := tx.ExecContext(ctx, `
		UPDATE workers
		SET status = 'revoked', updated_at = $4
		WHERE tenant_id = $1 AND id = $2 AND owner_subject_id = $3
	`, tenantID, agentID, ownerID, now)
	if err != nil {
		return now, fmt.Errorf("controlplane: revoke server worker projection: %w", err)
	}
	if affected, _ := workerResult.RowsAffected(); affected != 1 {
		return now, ErrServerAgentCustody
	}
	// Detach also ends the Guard host-key binding in the same transaction,
	// so neither the credential nor the key can authenticate afterwards.
	if err := revokeWorkerIdentityTx(ctx, tx, tenantID, agentID, now); err != nil {
		return now, fmt.Errorf("controlplane: revoke server worker identity: %w", err)
	}
	return revokedAt, nil
}

// endOwnerServerTx advances one server its owner operates to the terminal
// tombstone, attributed as the policy says.
func endOwnerServerTx(ctx context.Context, tx *sql.Tx, current *ServerRuntime, agentID, ownerID string, policy ownerServerDetachPolicy, now time.Time, projector ServerEventProjector) (*ServerRuntime, []*ServerEventResult, error) {
	var events []*ServerEventResult
	terminal := current
	if current.LifecycleState != string(serverregistry.LifecycleDecommissioning) {
		started, err := applyServerEventTx(ctx, tx, ServerEvent{
			TenantID: current.TenantID, ServerID: current.ID,
			ExpectedRevision: current.Revision, Generation: current.Generation,
			Authority: ServerEventAuthorityControlPlane, Source: policy.source,
			SourceID: ownerID, ObservedAt: now,
			Runtime: ServerRuntime{
				LifecycleState:      string(serverregistry.LifecycleDecommissioning),
				DesiredState:        string(serverregistry.DesiredAbsent),
				LifecycleReasonCode: policy.requestedReason,
				DesiredReasonCode:   policy.requestedReason,
			},
			Evidence: policy.evidence(agentID, false),
		}, now, projector)
		if err != nil {
			return nil, nil, err
		}
		events = append(events, started)
		terminal = started.Server
	}
	completed, err := applyServerEventTx(ctx, tx, ServerEvent{
		TenantID: current.TenantID, ServerID: current.ID,
		ExpectedRevision: terminal.Revision, Generation: terminal.Generation,
		Authority: ServerEventAuthorityControlPlane, Source: policy.source,
		SourceID: ownerID, ObservedAt: now,
		Runtime: ServerRuntime{
			LifecycleState:      string(serverregistry.LifecycleDecommissioned),
			DesiredState:        string(serverregistry.DesiredAbsent),
			LifecycleReasonCode: policy.completedReason,
			DesiredReasonCode:   policy.requestedReason,
			DecommissionedAt:    &now,
		},
		Evidence: policy.evidence(agentID, true),
	}, now, projector)
	if err != nil {
		return nil, nil, err
	}
	return completed.Server, append(events, completed), nil
}

// neverConnectedServer reports a server its owner only planned: no Guard ever
// enrolled, so there is no custody to revoke.
func neverConnectedServer(server ServerRuntime) bool {
	return strings.TrimSpace(server.WorkerID) == "" && server.LifecycleState == string(serverregistry.LifecyclePlanned) ||
		strings.TrimSpace(server.WorkerID) == "" && OwnerServerCustodyEnded(server)
}

// serverClaimedByGuardTx reports whether an enrollment has claimed its worker
// for this server. The claim commits before the server row names the worker.
func serverClaimedByGuardTx(ctx context.Context, tx *sql.Tx, tenantID, serverID string) (bool, error) {
	var claimed bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM workers
			WHERE tenant_id = $1 AND capabilities_json ->> 'server_id' = $2 AND status <> 'revoked')
	`, tenantID, serverID).Scan(&claimed); err != nil {
		return false, fmt.Errorf("controlplane: read the enrollment of a planned server: %w", err)
	}
	return claimed, nil
}

// endNeverConnectedServersTx ends the servers of a removed home that its owner
// only planned. A connected server stays with its owner; a planned one is
// nothing but a name, and no surface could remove it afterwards.
func endNeverConnectedServersTx(ctx context.Context, tx *sql.Tx, tenantID, stackID string, projector ServerEventProjector) ([]*ServerEventResult, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT `+serverRuntimeColumns+` FROM servers
		WHERE tenant_id = $1 AND stack_id = $2 AND lifecycle_state = $3 AND COALESCE(worker_id, '') = ''
		ORDER BY id FOR UPDATE
	`, tenantID, stackID, string(serverregistry.LifecyclePlanned))
	if err != nil {
		return nil, err
	}
	var planned []*ServerRuntime
	for rows.Next() {
		server, scanErr := scanServerRuntime(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if selfOwnedServerDetachAllowed(*server) {
			planned = append(planned, server)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(planned) == 0 {
		return nil, nil
	}
	var now time.Time
	if err := tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return nil, fmt.Errorf("controlplane: read planned server end time: %w", err)
	}
	var events []*ServerEventResult
	for _, server := range planned {
		claimed, err := serverClaimedByGuardTx(ctx, tx, tenantID, server.ID)
		if err != nil {
			return nil, err
		}
		if claimed {
			continue
		}
		_, ended, err := endOwnerServerTx(ctx, tx, server, "", server.OwnerSubjectID, ownerServerDetachPolicy{
			source: "home-removed", requestedReason: "home_removed_before_connect", completedReason: "home_removed_before_connect",
			evidence: selfOwnedServerDetachEvidence,
		}, now.UTC(), projector)
		if err != nil {
			return nil, fmt.Errorf("controlplane: end a planned server of a removed home: %w", err)
		}
		events = append(events, ended...)
	}
	return events, nil
}

// SelfOwnedServerDetachAllowed reports whether this aggregate may be detached
// by its owner without provider mutation. The route must not advertise detach
// unless this predicate is true.
func SelfOwnedServerDetachAllowed(server ServerRuntime) bool {
	return selfOwnedServerDetachAllowed(server)
}

// OwnerEnrolledServer reports whether a server without a lease and without a
// classification is one its owner enrolled: pairing classifies only a local
// device, so a server connected from the wizard or through the install command
// stays unclassified. Retiring an absent server already treats it as the
// owner's (CheckOwnerServerAbsentEligible). A substrate host is excluded.
func OwnerEnrolledServer(target serverregistry.RuntimeTarget, leaseID, nodeRole string) bool {
	target = serverregistry.NormalizeRuntimeTarget(target)
	if target.EnvironmentClass == "" {
		target.EnvironmentClass = serverregistry.EnvironmentUnknown
	}
	return target.EnvironmentClass == serverregistry.EnvironmentUnknown && strings.TrimSpace(leaseID) == "" &&
		serverregistry.ValidateRuntimeTarget(target, "") == nil && !strings.EqualFold(strings.TrimSpace(nodeRole), "substrate")
}

func selfOwnedServerDetachAllowed(server ServerRuntime) bool {
	target := serverregistry.NormalizeRuntimeTarget(server.RuntimeTarget)
	if target.EnvironmentClass == "" {
		target.EnvironmentClass = serverregistry.EnvironmentUnknown
	}
	if strings.TrimSpace(server.LeaseID) != "" || serverregistry.ValidateRuntimeTarget(target, server.LeaseID) != nil {
		return false
	}
	// A substrate host stays attached: the guests it hosts depend on its Guard.
	if target.EnvironmentClass == serverregistry.EnvironmentUnknown {
		role, _ := server.Metadata[nodehandoff.KeyServerNodeRole].(string)
		return OwnerEnrolledServer(target, server.LeaseID, role)
	}
	if target.OperationsOwner != serverregistry.OperationsCustomer {
		return false
	}
	return target.EnvironmentClass == serverregistry.EnvironmentLocal && target.Offering == serverregistry.OfferingSelfOwnedDevice ||
		target.EnvironmentClass == serverregistry.EnvironmentCloud && target.Offering == serverregistry.OfferingExternalVPS
}

func selfOwnedServerDetachEvidence(agentID string, terminal bool) map[string]any {
	return map[string]any{
		"action": "self_owned_server_detach", "agent_id": agentID,
		"provider_mutation": false, "terminal": terminal,
	}
}
