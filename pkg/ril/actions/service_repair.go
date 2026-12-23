package actions

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// ServiceRepair is a read-time projection, never a new receipt or authority.
// The owner can follow the existing card for recovery guidance. A restart
// has no inverse operation. A compensating action needs its own Decision.
type ServiceRepair struct {
	Reason       string     `json:"reason"`
	Change       string     `json:"change"`
	Outcome      string     `json:"outcome"`
	NextStep     string     `json:"next_step,omitempty"`
	ActionCardID string     `json:"action_card_id,omitempty"`
	CompletedAt  *time.Time `json:"completed_at,omitempty"`
	Probe        string     `json:"probe"`
	ObservedAt   *time.Time `json:"observed_at,omitempty"`
	// Automatic marks a restart kombify started by itself, also when it never
	// ran: there is no approval a person could check.
	Automatic bool `json:"-"`
}

type ServiceObservation struct {
	Server  *controlplane.ServerRuntime
	Service controlplane.ServiceRuntime
}

// ListServiceRepairs is called only after the inventory policy filtered the
// page. A household member's inventory grant does not convey owner history.
func (s *PostgresAuthority) ListServiceRepairs(ctx context.Context, tenant, owner string, page []ServiceObservation, now time.Time) (map[string]ServiceRepair, error) {
	var results map[string]ServiceRepair
	err := s.withTenant(ctx, tenant, func(tx *sql.Tx) error {
		var err error
		results, err = ServiceRepairsTx(ctx, tx, tenant, owner, page, now)
		return err
	})
	return results, err
}

// ServiceRepairsTx shares the Guard feed transaction or reads a bounded
// inventory page in one query. Select the newest request BEFORE checking its
// status. A denial, replacement, lost permission or regression must never
// reveal an older success. Never read connector history on this native path.
func ServiceRepairsTx(ctx context.Context, tx *sql.Tx, tenant, owner string, page []ServiceObservation, now time.Time) (map[string]ServiceRepair, error) {
	selected := make(map[string]ServiceObservation)
	ids := make([]string, 0, len(page))
	for _, o := range page {
		if o.Server == nil || tenant == "" || owner == "" || o.Server.OwnerSubjectID != owner ||
			o.Server.TenantID != tenant || o.Service.TenantID != tenant || o.Service.ServerID != o.Server.ID ||
			o.Service.StackID != o.Server.StackID || o.Service.ManagementState != "managed" {
			continue
		}
		selected[o.Service.ID] = o
		ids = append(ids, o.Service.ID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
 SELECT `+governedCardColumns+`, execution_request_json, decision_proposal_json,
    service_id, service_key, worker, generation, inventory, sample_at, sample_health, sample_state, guard_sample, incident, superseded, repair_refused
 FROM (
   SELECT card.*, s.id AS service_id, s.service_key, COALESCE(v.worker_id,'') AS worker, v.generation, v.inventory_revision AS inventory,
      s.observed_at AS sample_at, s.health_state AS sample_health, s.observed_state AS sample_state,
      COALESCE((SELECT t.source=s.source AND t.to_state=s.health_state AND t.evidence_json->>'source_authority'='guard'
        FROM service_state_transitions t WHERE t.tenant_id=s.tenant_id AND t.service_id=s.id AND t.dimension='health'
        ORDER BY t.id DESC LIMIT 1),false) AS guard_sample,
      COALESCE((SELECT t.to_state='unhealthy' AND t.source=s.source AND t.evidence_json->>'source_authority'='guard'
        FROM service_state_transitions t WHERE t.tenant_id=s.tenant_id AND t.service_id=s.id AND t.dimension='health'
          AND t.observed_at<=card.created_at ORDER BY t.id DESC LIMIT 1),false) AS incident,
      EXISTS(SELECT 1 FROM service_state_transitions t WHERE t.tenant_id=s.tenant_id AND t.service_id=s.id
          AND t.dimension='health' AND t.to_state='unhealthy' AND t.observed_at>card.completed_at) AS superseded,
      COALESCE((SELECT o.envelope_json ? 'repairRefusal' FROM ril_signal_outbox o
          WHERE o.tenant_id=card.tenant_id AND o.server_id=card.server_id AND o.action_card_id=card.id LIMIT 1),false) AS repair_refused
   FROM services s
   JOIN servers v ON v.tenant_id=s.tenant_id AND v.id=s.server_id AND v.stack_id=s.stack_id
   JOIN stacks k ON k.tenant_id=v.tenant_id AND k.id=v.stack_id AND k.owner_subject_id=v.owner_subject_id
   CROSS JOIN LATERAL (
     SELECT CASE WHEN s.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
            AND NULLIF(btrim(COALESCE(s.metadata_json->>'application_key','')),'') IS NOT NULL
            AND btrim(s.metadata_json->>'application_key')<>'system'
       THEN btrim(s.metadata_json->>'application_key')
       ELSE s.service_key END AS control_key
   ) target
   CROSS JOIN LATERAL (
     SELECT c.* FROM ril_action_cards c
     WHERE c.tenant_id=s.tenant_id AND c.server_id=v.id AND c.owner_subject_id=$2 AND c.card_kind='governed-action'
       AND c.created_at>=s.created_at AND c.action_template_json->>'stack_id'=s.stack_id
       AND c.action_template_json#>>'{primitive,id}'='restart-service'
       AND c.action_template_json#>>'{inputs,0,opaque_ref}'='object:service/'||target.control_key
       AND (c.id NOT LIKE 'ril-action-card:ril-signal:auto-restart-%'
         OR EXISTS (SELECT 1 FROM ril_signal_outbox o
           WHERE o.tenant_id=c.tenant_id AND o.server_id=c.server_id
             AND o.action_card_id=c.id AND o.envelope_json->>'serviceId'=s.id))
     ORDER BY c.created_at DESC,c.id DESC LIMIT 1
   ) card
   WHERE s.tenant_id=$1 AND v.owner_subject_id=$2 AND k.deleted_at IS NULL
     AND s.id IN (SELECT jsonb_array_elements_text($3::jsonb))
     AND s.management_state='managed' AND s.desired_state='running' AND v.lifecycle_state='active'
     AND s.source='stackkits-inventory' AND s.metadata_json->>'inventory_observed'='true'
     AND s.metadata_json->>'inventory_revision'=v.inventory_revision::text
     AND (
       card.id LIKE 'ril-action-card:ril-signal:auto-restart-%'
       OR NOT EXISTS (SELECT 1 FROM services other WHERE other.tenant_id=s.tenant_id AND other.stack_id=s.stack_id
         AND other.id<>s.id AND other.server_id IN (v.id,v.node_id)
         AND (other.service_key IN (s.service_key, target.control_key) OR other.metadata_json->>'application_key' IN (s.service_key, target.control_key))
         AND (other.source='observed' AND other.management_state='observed'
           AND other.status='stopped' AND other.observed_state='stopped' AND other.health_state='unknown'
           AND other.access_json->>'reason_code'='discovery_absent') IS NOT TRUE
         AND (s.metadata_json#>>'{runtime_identity,kind}'='docker_compose_service'
           AND other.source=s.source AND other.management_state='managed'
           AND other.service_key=target.control_key AND other.capabilities_json ? 'restart'
           AND COALESCE(other.metadata_json->>'application_key','')=''
           AND COALESCE(other.metadata_json#>>'{runtime_identity,kind}','')='') IS NOT TRUE)
     )
     AND NOT EXISTS (SELECT 1 FROM service_state_transitions t WHERE t.tenant_id=s.tenant_id AND t.service_id=s.id
         AND t.observed_at>=card.created_at AND ((t.dimension='management' AND t.to_state='observed')
            OR (t.dimension='desired' AND t.to_state='stopped')))
 ) projection`, tenant, owner, raw)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]ServiceRepair)
	for rows.Next() {
		var request, proposal []byte
		var id, key, worker, health, state string
		var generation, inventory int64
		var at *time.Time
		var guardSample, incident, superseded, repairRefused bool
		c, err := scanGovernedCard(rows, &request, &proposal, &id, &key, &worker, &generation, &inventory, &at, &health, &state, &guardSample, &incident, &superseded, &repairRefused)
		if err != nil {
			return nil, err
		}
		o, ok := selected[id]
		if !ok || o.Service.ServiceKey != key || o.Server.WorkerID != worker || o.Server.Generation != generation ||
			o.Server.InventoryRevision != inventory || at == nil || o.Service.ObservedAt == nil || at.UnixMicro() != o.Service.ObservedAt.UnixMicro() ||
			health != o.Service.HealthState || state != o.Service.ObservedState {
			continue
		}
		if !guardSample {
			o.Service.ObservedAt = nil
		}
		var frozen rilaction.Request
		if proposalMatchesRevision(string(proposal), c.CardRevision) && len(request) > 0 {
			if err := json.Unmarshal(request, &frozen); err != nil {
				return nil, err
			}
		}
		if result := repairResult(c, &frozen, o, incident, superseded || (IsManagedRestart(c.ID) && repairRefused), now); result != nil {
			out[id] = *result
		}
	}
	return out, rows.Err()
}

func serviceRepairControlKey(s controlplane.ServiceRuntime) string {
	if identity, ok := s.Metadata["runtime_identity"].(map[string]any); ok && identity["kind"] == "docker_compose_service" {
		if appKey, ok := s.Metadata["application_key"].(string); ok {
			if appKey = strings.TrimSpace(appKey); appKey != "" && appKey != "system" {
				return appKey
			}
		}
	}
	return s.ServiceKey
}

func validRestartPermission(c *GovernedCard, r *rilaction.Request) bool {
	return c.DeniedAt == nil && c.Status != "denied" && c.ExecutionAdmission != nil && validateNativeRestart(c, c, r) == nil
}

func validRestartEvidence(r *rilaction.Request, e *rilaction.Evidence, completed time.Time) bool {
	evaluated, err := time.Parse(time.RFC3339Nano, e.EvaluatedAt)
	// PostgreSQL persists completion instants with microsecond precision.
	return err == nil && evaluated.UnixMicro() <= completed.UnixMicro() && rilaction.ValidateEvidenceForRequest(*r, *e) == nil
}

func repairResult(c *GovernedCard, r *rilaction.Request, o ServiceObservation, incident, superseded bool, now time.Time) *ServiceRepair {
	v, s := o.Server, o.Service
	if v == nil || c.OwnerSubjectID == "" || c.OwnerSubjectID != v.OwnerSubjectID || c.TenantID != v.TenantID || c.ServerID != v.ID ||
		c.Template.StackID != v.StackID || c.Template.Primitive.ID != "restart-service" || c.Template.ConnectorBinding != nil ||
		c.Template.Grant != nil || c.Template.Target.RuntimeInstanceRef != v.WorkerID || len(c.Template.Inputs) != 1 ||
		primitives.InputValue(c.Template.Inputs, primitives.InputRuntimeInstanceRef) != serviceRepairControlKey(s) {
		return nil
	}
	result := &ServiceRepair{Reason: "restart_requested", Change: "unconfirmed", Probe: "unknown", Outcome: "unverified", NextStep: "check_approval", Automatic: IsManagedRestart(c.ID)}
	if incident {
		result.Reason = "guard_unhealthy"
	}
	if !validRestartPermission(c, r) || c.ExecutionAdmission.ServerGeneration != v.Generation || c.ExecutionAdmission.InventoryRevision > v.InventoryRevision || !admittedTarget(*r, v.ID, v.WorkerID) {
		return result
	}
	if IsManagedRestart(c.ID) {
		signal := c.ID[len("ril-action-card:"):]
		expected := ManagedRestartExecution(c.TenantID, c.OwnerSubjectID, signal, now)
		if expected.ExecutionID != c.ExecutionID || expected.IdempotencyKey != c.IdempotencyKey || expected.TraceID != c.TraceID ||
			c.Template.EvidenceSinkRef != ManagedEvidenceRef(signal) {
			return result
		}
	}
	result.NextStep = "read_action_card"
	result.ActionCardID = c.ID
	if c.Status != "completed" || c.CompletedAt == nil || c.CompletedAt.After(now) || c.ErrorCode != "" ||
		c.Evidence == nil || c.Evidence.Status != "succeeded" || !validRestartEvidence(r, c.Evidence, *c.CompletedAt) {
		return result
	}
	result.Change, result.CompletedAt, result.NextStep = "restart-service", c.CompletedAt, "recheck_service"
	if !controlplane.CurrentGuardServiceHealth(v, &s, now) || !s.ObservedAt.After(*c.CompletedAt) {
		return result
	}
	switch {
	case s.HealthState == "unhealthy" && (s.ObservedState == "running" || s.ObservedState == "error"):
		result.ObservedAt = s.ObservedAt
		result.Probe, result.Outcome, result.NextStep = "unhealthy", "unhealthy", "inspect_service"
	case s.HealthState == "healthy" && s.ObservedState == "running":
		result.ObservedAt = s.ObservedAt
		result.Probe = "healthy"
		if !superseded {
			result.Outcome, result.NextStep = "verified", ""
		} else {
			result.Outcome, result.NextStep = "superseded", ""
		}
	}
	return result
}
