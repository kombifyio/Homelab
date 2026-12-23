package controlplane

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const maxReleaseReads = 3

// These fields are added to the private dispatch only by its first offer.
// The original identity is immutable. Subsequent reads append separate,
// bounded attempts and never change the job outcome or policy claim.
type heldDispatch struct {
	automaticDispatch
	WorkerGeneration   *int64        `json:"worker_generation"`
	OfferedAt          time.Time     `json:"offered_at"`
	AuthorityExpiresAt time.Time     `json:"authority_expires_at"`
	Observations       []releaseRead `json:"observations"`
}

type releaseRead struct {
	CommandID     string                              `json:"command_id"`
	PayloadDigest string                              `json:"payload_digest"`
	Generation    int64                               `json:"worker_generation"`
	IssuedAt      time.Time                           `json:"issued_at"`
	ExpiresAt     time.Time                           `json:"expires_at"`
	Revision      int64                               `json:"revision,omitempty"`
	ResultDigest  string                              `json:"result_digest,omitempty"`
	Evidence      *stackkitcommand.ReleaseObservation `json:"evidence,omitempty"`
}

// Select only the recovery inputs, without projecting job logs or results.
type heldRelease struct {
	deadline                                                              time.Time
	stack, workload, oldManifest, index, targetManifest, useCase, version string
}

// lockHeldDispatch checks the same installation again at report time. A
// replacement Guard cannot supply evidence for the original host. A rotation
// of the credential on that same host uses its own current generation.
func lockHeldDispatch(ctx context.Context, tx *sql.Tx, tenant, agent, server, id string, generation int64) (heldRelease, heldDispatch, time.Time, error) {
	var d heldDispatch
	var now time.Time
	var a heldRelease
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout='2s'"); err != nil {
		return a, d, now, err
	}
	// Hold the uncertain claim before locking its job. A read never owns
	// the breaker or changes the claim, even when it observes a healthy image.
	err := tx.QueryRowContext(ctx, `
  SELECT execute_before,workload_ref,expected_old_platform_manifest_digest,target_index_digest,target_platform_manifest_digest
  FROM app_update_policy_claims WHERE tenant_id=$1 AND id=$2 AND server_id=$3 AND status='outcome_unknown'
  FOR SHARE`, tenant, id, server).Scan(&a.deadline, &a.workload, &a.oldManifest, &a.index, &a.targetManifest)
	if err != nil {
		return a, d, now, err
	}
	// The signed wire deadline and the admitted job use whole UTC seconds.
	// The original claim may have subsecond precision.
	var raw []byte
	var owner, service, serviceKey string
	err = tx.QueryRowContext(ctx, `
  SELECT stack_id,payload_json->'automatic_update_dispatch',payload_json->>'owner_id',payload_json->>'service_id',
   payload_json->>'service_key',payload_json->>'use_case',payload_json->>'application_version'
  FROM jobs
  WHERE tenant_id=$1 AND id=$2 AND type='stackkit_lifecycle'
   AND payload_json @> '{"operation":"application_update","automatic_policy_authorized":true,"owner_approved":false}'::jsonb
   AND payload_json->>'tenant_id'=$1 AND payload_json->>'durable_job_id'=$2 AND payload_json->>'automatic_policy_claim_id'=$2
   AND payload_json->>'managed_runtime_server_id'=$3 AND payload_json->>'agent_id'=$4 AND payload_json->>'workload_ref'=$5
   AND payload_json->>'expected_old_platform_manifest_digest'=$6 AND payload_json->>'application_digest'=$7
   AND payload_json->>'automatic_execute_before'=$8
   AND payload_json->>'working_directory'=payload_json#>>'{automatic_update_dispatch,working_directory}'
   AND payload_json->>'stackkit_instance_id'=payload_json#>>'{automatic_update_dispatch,instance_id}'
  FOR UPDATE`, tenant, id, server, agent, a.workload, a.oldManifest, a.index, a.deadline.UTC().Format(time.RFC3339)).
		Scan(&a.stack, &raw, &owner, &service, &serviceKey, &a.useCase, &a.version)
	if err != nil {
		return a, d, now, err
	}
	if json.Unmarshal(raw, &d) != nil || d.CommandID != id || d.TenantID != tenant || d.StackID != a.stack || d.AgentID != agent ||
		d.ServerID != server || a.workload != d.WorkloadRef || d.CapabilityID == "" || d.WorkerGeneration == nil || *d.WorkerGeneration < 0 || d.OfferedAt.IsZero() ||
		!d.OfferedAt.Before(d.AuthorityExpiresAt) || d.AuthorityExpiresAt.After(d.ExpiresAt) ||
		d.ExpiresAt.After(a.deadline) || d.Release == nil || d.WorkingDirectory == "" ||
		d.InstanceID == "" || d.NodeRef == "" || d.HostKey == "" || generation < 0 {
		return a, d, now, ErrAutomaticDispatchMismatch
	}
	err = tx.QueryRowContext(ctx, `
  SELECT clock_timestamp()
  FROM stacks k
  JOIN servers s ON s.tenant_id=k.tenant_id AND s.stack_id=k.id AND s.owner_subject_id=k.owner_subject_id
  JOIN workers w ON w.tenant_id=s.tenant_id AND w.stack_id=s.stack_id AND w.id=s.worker_id AND w.owner_subject_id=s.owner_subject_id
  JOIN worker_identities wi ON wi.tenant_id=w.tenant_id AND wi.worker_id=w.id
  JOIN services v ON v.tenant_id=s.tenant_id AND v.server_id=s.id AND v.stack_id=s.stack_id
  JOIN advanced_capability_issuances i ON i.tenant_id=k.tenant_id AND i.stack_id=k.id AND i.capability_id=$12
  JOIN advanced_trust_bindings t ON t.tenant_id=i.tenant_id AND t.stack_id=i.stack_id AND t.owner_ref=i.owner_ref
   AND t.issuer_id=i.issuer_id AND t.key_id=i.key_id AND COALESCE(NULLIF(t.stackkit_stack_id,''),k.stackkit_instance_id)=i.stackkit_stack_id
  WHERE k.tenant_id=$1 AND k.id=$2 AND k.owner_subject_id=$3 AND k.stackkit_instance_id=$4 AND k.deleted_at IS NULL
   AND s.id=$5 AND s.decommissioned_at IS NULL AND w.capabilities_json->>'server_id'=s.id
   AND COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id',''),w.id)=$6
   AND w.approved AND lower(w.status) NOT IN ('revoked','rejected')
   AND w.resources_json->'stackkits_update_behavior'->>'behavior'='automatic'
   AND w.resources_json->'stackkits_update_behavior'->>'set_by'=w.owner_subject_id
   AND COALESCE(w.resources_json->>$7::text,'0')=$8
   AND `+automaticUpdateHostKeyGenerationSQL("w", "$7", "$13", "$14")+`
   AND wi.state='bound' AND wi.revoked_at IS NULL AND wi.key_thumbprint=$9
   AND v.id=$10 AND v.service_key=$11 AND v.management_state='managed'
  FOR SHARE OF k,s,w,wi,v,t`, tenant, a.stack, owner, d.InstanceID, server, agent, WorkerCredentialGenerationResourceKey, fmt.Sprint(generation), d.HostKey, service, serviceKey, d.CapabilityID, WorkerCredentialRequestSHA256ResourceKey, WorkerCredentialIdempotencySHA256ResourceKey).Scan(&now)
	if err == nil && now.Before(d.AuthorityExpiresAt) {
		err = ErrAutomaticDispatchMismatch
	}
	return a, d, now, err
}

func (d heldDispatch) persistReads(ctx context.Context, tx *sql.Tx) error {
	raw, err := json.Marshal(d.Observations)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE jobs SET payload_json=jsonb_set(payload_json,
  '{automatic_update_dispatch,observations}',$3::jsonb) WHERE tenant_id=$1 AND id=$2 AND payload_json ? 'automatic_update_dispatch'`, d.TenantID, d.CommandID, string(raw))
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrAutomaticDispatchMismatch
	}
	return nil
}

// OfferReleaseReadTx is called once per authenticated idle poll. The cheap
// directory lookup uses the active tenant/server claim index. The command
// and its fresh read authority are persisted in the same transaction.
func OfferReleaseReadTx(ctx context.Context, tx *sql.Tx, tenant, agent, server string, generation int64) (*agentpb.StackKitCommand, time.Time, error) {
	var zero time.Time
	// There is at most one active claim per workload on this server. Move
	// past stale installations in ID order, releasing their locks before
	// trying another. Returning the oldest row alone can starve other reads.
	var after string
	for {
		var id string
		err := tx.QueryRowContext(ctx, `
  SELECT c.id FROM app_update_policy_claims c JOIN jobs j ON j.tenant_id=c.tenant_id AND j.id=c.id
  CROSS JOIN LATERAL (SELECT j.payload_json->'automatic_update_dispatch' AS d) original
  WHERE c.tenant_id=$1 AND c.server_id=$2 AND c.status='outcome_unknown' AND c.id>$5
   AND d->>'agent_id'=$3 AND d ? 'offered_at' AND d ? 'host_thumbprint'
   AND CASE WHEN jsonb_typeof(d->'observations')='array' THEN jsonb_array_length(d->'observations')<$4 ELSE NOT (d ? 'observations') END
   AND COALESCE(d#>>'{observations,-1,evidence,observation}','unresolved')='unresolved'
  ORDER BY c.id LIMIT 1`, tenant, server, agent, maxReleaseReads, after).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, zero, nil
		}
		if err != nil {
			return nil, zero, err
		}
		after = id
		if _, err = tx.ExecContext(ctx, "SAVEPOINT release_read_candidate"); err != nil {
			return nil, zero, err
		}
		cmd, expires, err := tryReleaseRead(ctx, tx, tenant, agent, server, id, generation)
		if err != nil || cmd != nil {
			return cmd, expires, err
		}
		if _, err = tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT release_read_candidate"); err != nil {
			return nil, zero, err
		}
		if _, err = tx.ExecContext(ctx, "RELEASE SAVEPOINT release_read_candidate"); err != nil {
			return nil, zero, err
		}
	}
}

func tryReleaseRead(ctx context.Context, tx *sql.Tx, tenant, agent, server, id string, generation int64) (*agentpb.StackKitCommand, time.Time, error) {
	var zero time.Time
	a, d, now, err := lockHeldDispatch(ctx, tx, tenant, agent, server, id, generation)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrAutomaticDispatchMismatch) {
		return nil, zero, nil
	}
	if err != nil {
		return nil, zero, err
	}
	n := len(d.Observations)
	if n >= maxReleaseReads {
		return nil, zero, nil
	}
	if n > 0 {
		prior := d.Observations[n-1]
		if now.Before(prior.ExpiresAt.Add(time.Minute)) || prior.Evidence != nil && prior.Evidence.Observation != "unresolved" {
			return nil, zero, nil
		}
	}
	cmd := &agentpb.StackKitCommand{
		CommandId:        fmt.Sprintf("observe.%x.%d", sha256.Sum256([]byte(tenant+"\x00"+id)), n+1),
		Operation:        agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_OBSERVE_RELEASE,
		WorkingDirectory: d.WorkingDirectory, SpecPath: d.SpecPath, Release: d.Release, StackkitInstanceId: d.InstanceID,
		LocalNodeRef: d.NodeRef, LocalSiteRef: d.SiteRef, LocalExecutionChannelRef: d.ChannelRef,
		TimeoutSeconds:     stackkitcommand.ReleaseObservationTimeout,
		ReleaseObservation: &agentpb.StackKitReleaseObservation{OriginalCommandId: id, CapabilitySha256: d.CapabilitySHA256, UseCase: a.useCase},
	}
	if err := stackkitcommand.ValidateCommand(cmd); err != nil {
		return nil, zero, nil
	}
	digest, err := guardbinding.DigestOf(cmd)
	if err != nil {
		return nil, zero, err
	}
	expiry := now.Add(time.Minute)
	d.Observations = append(d.Observations, releaseRead{CommandID: cmd.CommandId, PayloadDigest: digest, Generation: generation, IssuedAt: now, ExpiresAt: expiry})
	return cmd, expiry, d.persistReads(ctx, tx)
}

// RecordReleaseReadTx attaches a measured state to the exact read revision.
// A healthy prior image does not establish who restored it. This transaction
// never writes an update outcome, resets a breaker or removes a fence.
func RecordReleaseReadTx(ctx context.Context, tx *sql.Tx, tenant, agent, server string, generation int64, cmd *agentpb.StackKitCommand, report guardbinding.ResultReport, result *agentpb.StackKitResult) error {
	o := cmd.ReleaseObservation
	a, d, now, err := lockHeldDispatch(ctx, tx, tenant, agent, server, o.OriginalCommandId, generation)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrAutomaticDispatchMismatch
	}
	if err != nil {
		return err
	}
	if len(d.Observations) == 0 || len(d.Observations) > maxReleaseReads {
		return ErrAutomaticDispatchMismatch
	}
	last := &d.Observations[len(d.Observations)-1]
	digest, err := guardbinding.DigestOf(cmd)
	if err != nil {
		return err
	}
	if last.Evidence != nil || last.CommandID != cmd.CommandId || last.Generation != generation || digest != last.PayloadDigest ||
		!now.Before(last.ExpiresAt) || o.CapabilitySha256 != d.CapabilitySHA256 || report.Truncated {
		return ErrAutomaticDispatchMismatch
	}
	data, err := stackkitcommand.ParseReleaseObservation(result.CommandResultJson, cmd)
	if err != nil || data.ObservedAt.Before(last.IssuedAt) || data.ObservedAt.After(now) ||
		data.CapabilityID != "" && data.CapabilityID != d.CapabilityID || data.WorkloadRef != "" && data.WorkloadRef != d.WorkloadRef ||
		data.NodeRef != "" && data.NodeRef != d.NodeRef || data.UseCase != "" && data.UseCase != o.UseCase ||
		data.TargetDigest != "" && data.TargetDigest != a.index {
		return ErrAutomaticDispatchMismatch
	}
	switch data.Observation {
	case "target_running":
		if data.Version != a.version || data.Runtime.PlatformDigest != a.targetManifest {
			return ErrAutomaticDispatchMismatch
		}
	case "prior_running":
		if data.Runtime.PlatformDigest != a.oldManifest {
			return ErrAutomaticDispatchMismatch
		}
	}
	last.Revision, last.ResultDigest, last.Evidence = report.Revision, report.Digest, data
	return d.persistReads(ctx, tx)
}
