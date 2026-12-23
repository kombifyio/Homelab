package appupdateauthority

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// LifecycleStore requires proof-backed settlement for a healthy update or rollback.
type LifecycleStore interface {
	Store
	RecordVerifiedOutcome(context.Context, VerifiedReceipt) error
}

// VerifiedReceipt binds the allowlisted public result produced by the lifecycle
// validator to one offered command. Neither the capability nor the raw node
// reply belongs in the receipt.
type VerifiedReceipt struct {
	Claim                                PolicyClaim
	StackID, ServiceID, AgentID, Version string
	CapabilityID, CapabilitySHA256       string
	Projection                           map[string]any
}

func (store PostgresStore) RecordVerifiedOutcome(ctx context.Context, proof VerifiedReceipt) error {
	outcome, _ := proof.Projection["result"].(string)
	reason, _ := proof.Projection["reason_code"].(string)
	if outcome != "updated" && outcome != "rolled_back" {
		return ErrNotAuthorized
	}
	return store.recordOutcome(ctx, proof.Claim.ID, outcome, reason, &proof)
}

// The breaker and claim are already locked. Take the job last, in dispatch
// order. Recheck the frozen offer, never current policy or grant expiry: the
// node may have finished legitimately after its admission window closed.
func (v VerifiedReceipt) persist(ctx context.Context, tx *sql.Tx, tenant, current, outcome string) error {
	c := v.Claim
	target, _ := v.Projection["target"].(map[string]any)
	runtime, _ := v.Projection["verified_runtime"].(map[string]any)
	op, _ := v.Projection["operation_id"].(string)
	state, image, platform := "checkpointed", c.TargetIndexDigest, c.TargetPlatformManifestDigest
	if outcome == "rolled_back" {
		prior, _ := v.Projection["prior"].(map[string]any)
		image, _ = prior["digest"].(string)
		state, platform = "finalized", c.ExpectedOldPlatformManifestDigest
	}
	if c.TenantID != tenant || tenant == "" || c.WorkloadRef == "" || c.ServerID == "" ||
		v.StackID == "" || v.AgentID == "" || v.ServiceID == "" || v.CapabilityID == "" ||
		!digestPattern.MatchString(v.CapabilitySHA256) || v.Version == "" ||
		v.Projection["workload_ref"] != c.WorkloadRef || target["version"] != v.Version || target["digest"] != c.TargetIndexDigest ||
		op == "" || v.Projection["operation_state"] != state || v.Projection["target_tested"] != true ||
		!digestPattern.MatchString(image) || runtime["image_digest"] != image ||
		runtime["health"] != "healthy" || runtime["platform_manifest_digest"] != platform ||
		runtime["workload_ref"] != c.WorkloadRef || runtime["operation_id"] != op {
		return ErrNotAuthorized
	}
	if err := tenantcontext.ApplyTenant(ctx, tx, tenant); err != nil {
		return err
	}
	expected, err := json.Marshal(map[string]any{
		"operation": "application_update", "tenant_id": tenant, "managed_runtime_server_id": c.ServerID,
		"agent_id": v.AgentID, "service_id": v.ServiceID, "workload_ref": c.WorkloadRef,
		"owner_approved": false, "automatic_policy_authorized": true, "automatic_policy_claim_id": c.ID,
		"durable_job_id": c.ID, "application_version": v.Version, "application_digest": c.TargetIndexDigest,
		"expected_old_platform_manifest_digest": c.ExpectedOldPlatformManifestDigest,
		"automatic_execute_before":              c.ExecuteBefore.UTC().Format(time.RFC3339),
		"automatic_update_dispatch": map[string]any{
			"command_id": c.ID, "tenant_id": tenant, "stack_id": v.StackID, "server_id": c.ServerID,
			"agent_id": v.AgentID, "workload_ref": c.WorkloadRef,
			"capability_id": v.CapabilityID, "capability_sha256": v.CapabilitySHA256,
		},
	})
	if err != nil {
		return err
	}
	raw, err := json.Marshal(v.Projection)
	if err != nil {
		return err
	}
	var matches bool
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(j.result_json->'application_update_outcome'=$5::jsonb,false)
 FROM jobs j JOIN app_update_policy_claims c ON c.tenant_id=j.tenant_id AND c.id=j.id
 WHERE j.tenant_id=$1 AND j.id=$2 AND j.stack_id=$3 AND j.type='stackkit_lifecycle'
   AND j.payload_json @> $4::jsonb
   AND j.result_json->'service_action_receipt' @> jsonb_build_object(
     'service_id',$4::jsonb->>'service_id','kit_deployment_id',j.stack_id,
     'action','application_update','version',$4::jsonb->>'application_version','digest',c.target_index_digest)
   AND jsonb_typeof(j.payload_json#>'{automatic_update_dispatch,offered_at}')='string'
   AND c.server_id=$6 AND c.workload_ref=$7 AND c.execute_before=$8
   AND c.expected_old_platform_manifest_digest=$9 AND c.target_index_digest=$10
   AND c.target_platform_manifest_digest=$11 AND c.qualification_receipt_sha256=$12
 FOR UPDATE OF j`, tenant, c.ID, v.StackID, string(expected), string(raw), c.ServerID, c.WorkloadRef, c.ExecuteBefore,
		c.ExpectedOldPlatformManifestDigest, c.TargetIndexDigest, c.TargetPlatformManifestDigest, c.QualificationReceiptSHA256).Scan(&matches)
	if err != nil {
		return notAuthorizedIfNoRows(err)
	}
	if current == outcome {
		if !matches {
			return ErrNotAuthorized
		}
		return nil
	}
	if current != "dispatched" && current != "outcome_unknown" {
		return ErrNotAuthorized
	}
	var stored bool
	err = tx.QueryRowContext(ctx, `UPDATE jobs SET result_json=jsonb_set(COALESCE(result_json,'{}'::jsonb),
   '{application_update_outcome}',$3::jsonb),updated_at=clock_timestamp()
 WHERE tenant_id=$1 AND id=$2 AND jsonb_typeof(COALESCE(result_json,'{}'::jsonb))='object'
   AND NOT COALESCE(result_json->'application_update_outcome' ? 'verified_runtime',false)
 RETURNING true`, tenant, c.ID, string(raw)).Scan(&stored)
	return notAuthorizedIfNoRows(err)
}
