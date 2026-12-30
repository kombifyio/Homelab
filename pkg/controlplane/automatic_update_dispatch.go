package controlplane

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"
)

// UnboundModuleRollback identifies an uncleared rollback whose stored
// module cannot identify a runtime. Like a claim without a module, it
// still holds the exact failed digest for this server and workload.
// Both callers scope the claims alias c before applying this predicate.
const UnboundModuleRollback = `c.hold_cleared_at IS NULL
 AND c.status IN ('rolled_back','rollback_failed')
 AND c.application_module IS NOT NULL
 AND (length(c.application_module)>128 OR c.application_module !~ '` + appreleases.QualificationModulePattern + `')`

// Only the durable command transaction may add this recovery input. Queue
// snapshots replace result_json, never the running job's recovery payload.
const automaticDispatchKey = "automatic_update_dispatch"

var ErrAutomaticDispatchMismatch = errors.New("automatic update delivery does not match the live job and issued capability")

// automaticDispatch contains no capability bytes. CommandID is also the job
// and policy claim ID. The complete payload digest binds the addressed release
// and execution scope. Absence of an offer is never proof of nonexecution.
type automaticDispatch struct {
	// Freeze the addressed workspace and release pin. Recovery must not
	// substitute a new deployment, host or binary for the original one.
	Release          *agentpb.StackKitReleasePin `json:"release"`
	InstanceID       string                      `json:"instance_id"`
	HostKey          string                      `json:"host_thumbprint"`
	WorkingDirectory string                      `json:"working_directory"`
	SpecPath         string                      `json:"spec_path"`
	NodeRef          string                      `json:"node_ref"`
	SiteRef          string                      `json:"site_ref"`
	ChannelRef       string                      `json:"channel_ref"`
	TenantID         string                      `json:"tenant_id"`
	StackID          string                      `json:"stack_id"`
	ServerID         string                      `json:"server_id"`
	AgentID          string                      `json:"agent_id"`
	WorkloadRef      string                      `json:"workload_ref"`
	CommandID        string                      `json:"command_id"`
	CapabilityID     string                      `json:"capability_id"`
	CapabilitySHA256 string                      `json:"capability_sha256"`
	PayloadDigest    string                      `json:"payload_digest"`
	ExpiresAt        time.Time                   `json:"expires_at"`
}

// AutomaticOffer is supplied only by the authenticated poll. A known zero
// generation is valid for an unrotated host key.
type AutomaticOffer struct {
	ServerID           string
	Generation         int64
	AuthorityExpiresAt time.Time
}

// ErrAutomaticReleaseSuperseded means a release feed generation was published
// after the update was decided. It may have withdrawn the qualification.
var ErrAutomaticReleaseSuperseded = errors.New("a newer release feed generation ended the automatic update")

// checkReleaseGeneration keeps the generation of the dispatch decision in
// force until the transaction ends: a newer one is either refused here or
// published after the command was enqueued or offered.
func checkReleaseGeneration(ctx context.Context, tx *sql.Tx, decidedAt time.Time) error {
	rows, err := tx.QueryContext(ctx, "SELECT updated_at FROM app_releases_feed_watermarks ORDER BY feed_key FOR SHARE")
	if err != nil {
		return err
	}
	defer rows.Close()
	superseded := false
	for rows.Next() {
		var published time.Time
		if err := rows.Scan(&published); err != nil {
			return err
		}
		superseded = superseded || published.After(decidedAt)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if superseded {
		return ErrAutomaticReleaseSuperseded
	}
	return nil
}

// BindAutomaticUpdateTx runs at both durable boundaries. Enqueue records
// the exact bytes that Guard writes to the node. First offer must reproduce
// the same record, including the original execution owner, in the transaction
// that changes the command from queued to dispatched. A polling replica can
// differ from the sending process. Neither operation admits a second writer.
func BindAutomaticUpdateTx(ctx context.Context, tx *sql.Tx, tenant, agent string, cmd *agentpb.StackKitCommand, offer *AutomaticOffer) (time.Time, error) {
	var zero time.Time
	if tx == nil || tenant == "" || agent == "" || !cmd.GetAutomaticPolicyAuthorized() ||
		cmd.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_UPGRADE || cmd.CommandId == "" || cmd.OwnerApproved ||
		cmd.AcceptUntested || cmd.ApplicationReleaseStep != "" || cmd.DryRun || cmd.Offline {
		return zero, ErrAutomaticDispatchMismatch
	}
	grant, err := wire.DecodeCapability(cmd.AdvancedCapability)
	if err != nil || grant.ValidateClaims() != nil || !bytes.Equal(grant.Canonical(), cmd.AdvancedCapability) ||
		len(grant.AllowedOperations) != 1 || grant.AllowedOperations[0] != wire.OperationApplicationReleaseUpdate {
		return zero, ErrAutomaticDispatchMismatch
	}
	scope := grant.ApplicationRelease
	if scope == nil || scope.ReleaseKind != "tested" || scope.TestFault != nil || scope.UseCaseRef != cmd.UseCase ||
		scope.TargetRelease != cmd.ApplicationVersion || scope.TargetDigest != cmd.ApplicationDigest || scope.ExpectedOldPlatformManifestDigest == "" {
		return zero, ErrAutomaticDispatchMismatch
	}
	// Match the recovery lock order. Re-read all three rows even on a poll
	// served by another replica, before recording a generation or offering work.
	if _, err = tx.ExecContext(ctx, "SET LOCAL lock_timeout = '2s'"); err != nil {
		return zero, err
	}
	// Lock the breaker row for ordering only. Automatic failures are held
	// per application by their claim (checked below), so a legacy tenant
	// trip left in this row must not block unrelated applications; explicit
	// owner stops stay in the behavior and intent checks further below.
	var present bool
	if err = tx.QueryRowContext(ctx, "SELECT true FROM app_update_tenant_breakers WHERE tenant_id=$1 FOR UPDATE", tenant).Scan(&present); err != nil {
		return zero, err
	}
	var server, workload, module string
	var deadline, claimedAt, decidedAt time.Time
	err = tx.QueryRowContext(ctx, `
  SELECT server_id,workload_ref,execute_before,created_at,updated_at,application_module FROM app_update_policy_claims claim
  WHERE tenant_id=$1 AND id=$2 AND status='dispatched'
   AND expected_old_platform_manifest_digest=$3 AND target_index_digest=$4 AND target_version=$5 AND execute_before>clock_timestamp()
   AND NOT app_update_release_held(tenant_id,server_id,workload_ref,application_module,target_index_digest,target_version)
   AND NOT EXISTS (SELECT 1 FROM app_update_policy_claims c
     WHERE c.tenant_id=claim.tenant_id AND c.server_id=claim.server_id AND c.workload_ref=claim.workload_ref
       AND c.target_index_digest=claim.target_index_digest AND `+UnboundModuleRollback+`)
  FOR UPDATE`, tenant, cmd.CommandId, scope.ExpectedOldPlatformManifestDigest, cmd.ApplicationDigest, cmd.ApplicationVersion).Scan(&server, &workload, &deadline, &claimedAt, &decidedAt, &module)
	if err != nil {
		return zero, err
	}
	if err = checkReleaseGeneration(ctx, tx, decidedAt); err != nil {
		return zero, err
	}
	expires := grant.ExpiresAtTime()
	if server == "" || workload == "" || scope.ExecuteBefore != deadline.UTC().Format(time.RFC3339) || expires.After(deadline) {
		return zero, ErrAutomaticDispatchMismatch
	}
	expected, err := json.Marshal(map[string]any{
		"operation": "application_update", "tenant_id": tenant, "agent_id": agent, "managed_runtime_server_id": server, "workload_ref": workload,
		"automatic_policy_authorized": true, "owner_approved": false, "automatic_policy_claim_id": cmd.CommandId, "durable_job_id": cmd.CommandId,
		"use_case": cmd.UseCase, "application_version": cmd.ApplicationVersion, "application_digest": cmd.ApplicationDigest,
		"expected_old_platform_manifest_digest": scope.ExpectedOldPlatformManifestDigest, "automatic_execute_before": scope.ExecuteBefore,
		"working_directory": cmd.WorkingDirectory,
	})
	if err != nil {
		return zero, err
	}
	// A scheduler decision is not irrevocable. Lock the installation and
	// compare the current owner, opt-in and service intent at both boundaries.
	// The authenticated generation can also change during a long poll.
	var stackID, generation, hostKey, service, serviceKey string
	var setAt time.Time
	var setAtJSON []byte
	err = tx.QueryRowContext(ctx, `
  SELECT j.stack_id,v.id,v.service_key,wi.key_thumbprint,COALESCE(w.resources_json->>$4::text,'0'),w.resources_json->'stackkits_update_behavior'->'set_at'
  FROM jobs j
  JOIN stacks k ON k.tenant_id=j.tenant_id AND k.id=j.stack_id
   AND k.owner_subject_id=j.payload_json->>'owner_id' AND k.stackkit_instance_id=j.payload_json->>'stackkit_instance_id'
  JOIN advanced_trust_bindings t ON t.tenant_id=k.tenant_id AND t.stack_id=k.id
   AND COALESCE(NULLIF(t.stackkit_stack_id,''),k.stackkit_instance_id)=$8
   AND t.owner_ref=$9 AND t.issuer_id=$10 AND t.key_id=$11
  JOIN servers s ON s.tenant_id=k.tenant_id AND s.stack_id=k.id AND s.owner_subject_id=k.owner_subject_id AND s.id=$5
  JOIN workers w ON w.tenant_id=s.tenant_id AND w.stack_id=s.stack_id AND w.id=s.worker_id
   AND w.owner_subject_id=s.owner_subject_id AND w.capabilities_json->>'server_id'=s.id
   AND COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id',''),w.id)=$6
  JOIN worker_identities wi ON wi.tenant_id=w.tenant_id AND wi.worker_id=w.id AND wi.state=$7 AND wi.revoked_at IS NULL
  JOIN services v ON v.tenant_id=s.tenant_id AND v.server_id=s.id AND v.stack_id=s.stack_id
   AND v.id=j.payload_json->>'service_id' AND v.service_key=j.payload_json->>'service_key'
  WHERE j.tenant_id=$1 AND j.id=$2 AND j.type='stackkit_lifecycle'
   AND j.state='running' AND j.payload_json @> $3::jsonb
   AND k.deleted_at IS NULL AND s.decommissioned_at IS NULL
   AND w.approved AND lower(w.status) NOT IN ('rejected','revoked')
   AND w.resources_json->'stackkits_update_behavior'->>'behavior'='automatic'
   AND w.resources_json->'stackkits_update_behavior'->>'set_by'=w.owner_subject_id
   AND jsonb_typeof(w.resources_json->'stackkits_update_behavior'->'application_window')='object'
   AND v.management_state='managed' AND v.mutation_lock_state='unlocked'
   AND v.desired_state='running' AND v.observed_state='running' AND v.health_state='healthy'
  FOR UPDATE OF j FOR SHARE OF k,t,s,w,wi,v`, tenant, cmd.CommandId, string(expected), WorkerCredentialGenerationResourceKey, server, agent, WorkerIdentityBound, grant.StackID, grant.OwnerRef, grant.IssuerID, grant.KeyID).Scan(&stackID, &service, &serviceKey, &hostKey, &generation, &setAtJSON)
	if err != nil {
		return zero, err
	}
	if json.Unmarshal(setAtJSON, &setAt) != nil || setAt.IsZero() || setAt.After(claimedAt) || stackID == "" || grant.UIManagerRef != "urn:kombify:homelab:deployment:"+stackID {
		return zero, ErrAutomaticDispatchMismatch
	}
	// The lifecycle builder resolves its release separately. A queued command
	// must still address the installation inspected for this service, even
	// when the runtime changes between reservation, registration and offer.
	// Never wait on an inspector or reservation while holding the claim lock.
	var node string
	err = tx.QueryRowContext(ctx, `SELECT node_ref FROM stack_applied_states
 WHERE tenant_id=$1 AND stack_id=$2 AND server_id=$3 AND node_ref=$4 AND status='verified'
 FOR UPDATE SKIP LOCKED`, tenant, stackID, server, cmd.LocalNodeRef).Scan(&node)
	if errors.Is(err, sql.ErrNoRows) {
		return zero, ErrAutomaticDispatchMismatch
	}
	if err != nil {
		return zero, err
	}
	x, err := lockCurrentInspectionWorkspace(ctx, tx, tenant, agent, server)
	if err != nil {
		return zero, err
	}
	if x.stack != stackID || x.node != node || x.source.WorkingDirectory != cmd.WorkingDirectory || x.source.SpecPath != cmd.SpecPath ||
		x.source.StackkitInstanceId != cmd.StackkitInstanceId || x.source.LocalSiteRef != cmd.LocalSiteRef ||
		x.source.LocalExecutionChannelRef != cmd.LocalExecutionChannelRef || !proto.Equal(x.source.Release, cmd.Release) {
		return zero, ErrAutomaticDispatchMismatch
	}
	sample, err := x.currentInspection(ctx, tx, tenant, server, service, workload)
	if err != nil {
		return zero, err
	}
	if sample.Module != module || sample.UseCase != cmd.UseCase || sample.ServiceKey != serviceKey || sample.PlatformDigest != scope.ExpectedOldPlatformManifestDigest ||
		sample.Intent != "running" || sample.IntentRevision == 0 || sample.IntentDigest == "" || sample.Health != "healthy" {
		return zero, ErrAutomaticDispatchMismatch
	}
	digest, err := guardbinding.DigestOf(cmd)
	if err != nil {
		return zero, err
	}
	correlation := automaticDispatch{
		Release: cmd.Release, HostKey: hostKey, InstanceID: cmd.StackkitInstanceId, WorkingDirectory: cmd.WorkingDirectory, SpecPath: cmd.SpecPath,
		NodeRef: cmd.LocalNodeRef, SiteRef: cmd.LocalSiteRef, ChannelRef: cmd.LocalExecutionChannelRef,
		TenantID: tenant, StackID: stackID, ServerID: server, AgentID: agent, WorkloadRef: workload, CommandID: cmd.CommandId,
		CapabilityID: grant.CapabilityID, CapabilitySHA256: fmt.Sprintf("sha256:%x", sha256.Sum256(cmd.AdvancedCapability)), PayloadDigest: digest, ExpiresAt: expires,
	}
	raw, err := json.Marshal(correlation)
	if err != nil {
		return zero, err
	}
	var write sql.Result
	if offer == nil {
		// A grant for another deployment, Owner or issuer cannot borrow this job.
		write, err = tx.ExecContext(ctx, `
   UPDATE jobs j SET payload_json=jsonb_set(j.payload_json,'{automatic_update_dispatch}',
    $3::jsonb || jsonb_build_object('execution_owner_id',j.execution_owner_id))
   WHERE j.tenant_id=$1 AND j.id=$2 AND j.state='running' AND j.execution_owner_id=$4
    AND j.execution_lease_expires_at>clock_timestamp() AND NOT (j.payload_json ? 'automatic_update_dispatch')
    AND EXISTS (SELECT 1 FROM advanced_capability_issuances i
     WHERE i.tenant_id=j.tenant_id AND i.stack_id=j.stack_id AND i.capability_id=$5 AND i.stackkit_stack_id=$6
      AND i.owner_ref=$7 AND i.issuer_id=$8 AND i.key_id=$9 AND i.issued_at=$10 AND i.expires_at=$11
      AND i.issued_at<=clock_timestamp() AND i.expires_at>clock_timestamp()
      AND i.operations=ARRAY['application-release.update']::text[])`,
			tenant, cmd.CommandId, string(raw), ProcessExecutionOwnerID(), grant.CapabilityID, grant.StackID, grant.OwnerRef, grant.IssuerID, grant.KeyID, grant.IssuedAtTime(), expires)
	} else {
		if offer.ServerID != server || offer.Generation < 0 || fmt.Sprint(offer.Generation) != generation || offer.AuthorityExpiresAt.IsZero() || offer.AuthorityExpiresAt.After(expires) {
			return zero, ErrAutomaticDispatchMismatch
		}
		write, err = tx.ExecContext(ctx, `
   UPDATE jobs j SET payload_json=jsonb_set(j.payload_json,'{automatic_update_dispatch}',
    (j.payload_json->'automatic_update_dispatch') || jsonb_build_object('worker_generation',$4::bigint,
     'authority_expires_at',$5::timestamptz,'offered_at',clock_timestamp()))
   WHERE j.tenant_id=$1 AND j.id=$2 AND j.state='running' AND j.execution_owner_id IS NOT NULL
    AND j.execution_lease_expires_at>clock_timestamp() AND $5::timestamptz>clock_timestamp()
    AND j.payload_json->'automatic_update_dispatch'=($3::jsonb || jsonb_build_object('execution_owner_id',j.execution_owner_id))`,
			tenant, cmd.CommandId, string(raw), offer.Generation, offer.AuthorityExpiresAt)
	}
	if err != nil {
		return zero, err
	}
	if n, err := write.RowsAffected(); err != nil {
		return zero, err
	} else if n != 1 {
		return zero, ErrAutomaticDispatchMismatch
	}
	return expires, nil
}
