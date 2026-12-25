package controlplane

import (
	"context"
	"database/sql"
	"time"
)

type WikiJobFact struct {
	ID, StackID, Type, State, Operation, Actor, NodeID, AgentID string
	ServiceID, ServiceKey, Outcome, PriorVersion, TargetVersion string
	CompletedAt                                                 time.Time
}

func (s *PostgresStore) ListWikiJobFacts(ctx context.Context, scope InventoryReadScope, limit int) ([]WikiJobFact, error) {
	if !scope.IsOwnerScoped() || !inventoryScopeAllowsServerCollection(scope) {
		return nil, ErrInvalidInventoryReadScope
	}
	var facts []WikiJobFact
	err := s.withTenant(ctx, scope.TenantID(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT j.id, j.stack_id, j.type, j.state, COALESCE(j.payload_json->>'operation',''),
				COALESCE(NULLIF(j.payload_json #>> '{actor,user_id}',''), NULLIF(j.payload_json->>'actor_user_id',''),
					-- Homelab repeats the restore test, and closes an open one, by itself.
					CASE WHEN j.payload_json->>'scheduled_restore_check'='true' OR j.payload_json->>'operation'='backup_restore_abandon' THEN 'homelab' END,
					CASE WHEN j.type='workload_relocation' OR j.payload_json->>'owner_approved'='true'
						THEN COALESCE(NULLIF(j.payload_json->>'owner_id',''),j.payload_json #>> '{workload_relocation,owner_id}') END,
					CASE WHEN j.type='backup' THEN 'homelab' ELSE '' END),
				COALESCE(NULLIF(j.payload_json->>'managed_runtime_server_id',''),j.payload_json->>'node_id',''),
				COALESCE(j.payload_json->>'agent_id',j.payload_json #>> '{workload_relocation,source,agent_id}',''),
				COALESCE(j.payload_json->>'service_id',j.result_json #>> '{service_action_receipt,service_id}',''),
				COALESCE(j.payload_json->>'service_key',j.result_json #>> '{service_action_receipt,service_key}',''),
				COALESCE(j.result_json #>> '{application_update_outcome,result}',j.result_json #>> '{update_outcome,result}',
					j.result_json #>> '{workload_relocation,state}',''),
				COALESCE(j.result_json #>> '{application_update_outcome,prior,version}',''),
				COALESCE(j.result_json #>> '{application_update_outcome,target,version}',''),
				j.completed_at
			FROM jobs j JOIN stacks st ON st.tenant_id=j.tenant_id AND st.id=j.stack_id
			WHERE j.tenant_id=$1 AND st.owner_subject_id=$2
				AND (NULLIF(j.payload_json->>'owner_id','') IS NULL OR j.payload_json->>'owner_id'=$2)
				AND (j.type IN ('backup','workload_relocation') OR (j.type='stackkit_lifecycle'
					AND j.payload_json->>'operation' IN ('application_update','service_start','service_stop','service_restart','upgrade','backup_run','restore_drill')
					AND j.payload_json->>'dry_run' IS DISTINCT FROM 'true' AND j.payload_json->>'offline' IS DISTINCT FROM 'true'))
				AND j.state IN ('completed','failed','cancelled') AND j.completed_at IS NOT NULL
				-- A restore test that waited for the server did not happen.
				AND j.result_json #>> '{restore_check,status}' IS DISTINCT FROM 'waiting'
			ORDER BY j.completed_at DESC,j.id DESC LIMIT $3`, scope.TenantID(), scope.OwnerSubjectID(), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var fact WikiJobFact
			if err := rows.Scan(&fact.ID, &fact.StackID, &fact.Type, &fact.State, &fact.Operation,
				&fact.Actor, &fact.NodeID, &fact.AgentID, &fact.ServiceID, &fact.ServiceKey, &fact.Outcome,
				&fact.PriorVersion, &fact.TargetVersion, &fact.CompletedAt); err != nil {
				return err
			}
			facts = append(facts, fact)
		}
		return rows.Err()
	})
	return facts, err
}

type WikiRepairFact struct {
	ID, ServerID, Actor, Status string
	CompletedAt                 time.Time
}

func (s *PostgresStore) ListWikiRepairFacts(ctx context.Context, scope InventoryReadScope, limit int) ([]WikiRepairFact, error) {
	if !scope.IsOwnerScoped() || !inventoryScopeAllowsServerCollection(scope) {
		return nil, ErrInvalidInventoryReadScope
	}
	var facts []WikiRepairFact
	err := s.withTenant(ctx, scope.TenantID(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT r.id,s.id,CASE WHEN r.requested_by LIKE 'guard-local-policy:%' THEN 'guard'
				ELSE COALESCE(NULLIF(r.acting_agent_id,''),r.requested_by) END,r.status,r.finished_at
			FROM guard_posture_repairs r JOIN servers s ON s.tenant_id=r.tenant_id AND s.id=r.server_id AND s.worker_id=r.worker_id
			WHERE r.tenant_id=$1 AND s.owner_subject_id=$2 AND r.finished_at IS NOT NULL
				AND (r.requested_by=$2 OR (r.mode='auto' AND r.requested_by LIKE 'guard-local-policy:%'))
				AND r.status IN ('succeeded','manual_required','blocked','failed','expired','outcome_unknown')
			ORDER BY r.finished_at DESC,r.id DESC LIMIT $3`, scope.TenantID(), scope.OwnerSubjectID(), limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var fact WikiRepairFact
			if err := rows.Scan(&fact.ID, &fact.ServerID, &fact.Actor, &fact.Status, &fact.CompletedAt); err != nil {
				return err
			}
			facts = append(facts, fact)
		}
		return rows.Err()
	})
	return facts, err
}

func (s *PostgresStore) ListWikiOwners(ctx context.Context, tenant, after string, limit int) ([]string, error) {
	var owners []string
	err := s.withTenant(ctx, tenant, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT owner_subject_id FROM servers
			WHERE tenant_id=$1 AND owner_subject_id>$2
			ORDER BY owner_subject_id LIMIT $3`, tenant, after, limit)
		if err != nil {
			return err
		}
		owners, err = scanTenantIDPage(rows, limit)
		return err
	})
	return owners, err
}
