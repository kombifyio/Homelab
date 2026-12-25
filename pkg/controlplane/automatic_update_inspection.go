package controlplane

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/encoding/protojson"
)

// This is an observation of one verified installation. It never authorizes
// an update. A new request replaces the last sample before leaving the Hub.
const (
	inspectionLifetime = 90 * time.Second
	inspectionRefresh  = 5 * time.Minute
	inspectionMaxAge   = 10 * time.Minute
)

var ErrInspectionMismatch = errors.New("application inspection no longer matches the authenticated installation")

type inspectionAttempt struct {
	ID       string                            `json:"id"`
	Scope    string                            `json:"scope"`
	Payload  string                            `json:"payload_digest"`
	Issued   time.Time                         `json:"issued"`
	Expires  time.Time                         `json:"expires"`
	Result   string                            `json:"result_digest,omitempty"`
	Service  string                            `json:"service_id,omitempty"`
	Revision int64                             `json:"service_revision,omitempty"`
	Held     string                            `json:"held,omitempty"`
	Sample   *stackkitcommand.UpdateInspection `json:"sample,omitempty"`
}

type installationReads struct {
	Generation int64                        `json:"generation"`
	Latest     map[string]inspectionAttempt `json:"latest"`
}

type inspectionWorkspace struct {
	stack, native, node, plan, scope string
	source                           agentpb.StackKitCommand
	runtime                          installedRuntime
	now                              time.Time
	workloads                        []AppliedWorkload
	reads                            installationReads
}

// Settled commands are pruned after 24 hours. Save only the authenticated
// placement and release while terminal Apply/Verify evidence is available.
// No command arguments, grants, outputs or private key material are copied.
func captureInspectionPlacement(ctx context.Context, tx *sql.Tx, tenant, stack, job, commandID, applyHash string, at time.Time) error {
	if commandID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
 UPDATE stack_applied_states a
 SET inspection_source=jsonb_build_object(
   'generation',a.generation,'host',wi.key_thumbprint,'agent',c.agent_id,'owner',s.owner_subject_id,
   'server_generation',s.generation,'digest',c.payload_digest,
   'placement',jsonb_build_object('workingDirectory',c.command_json->'workingDirectory','specPath',c.command_json->'specPath',
     'localNodeRef',a.node_ref,'localSiteRef',c.command_json->'localSiteRef',
     'localExecutionChannelRef',c.command_json->'localExecutionChannelRef',
     'stackkitInstanceId',k.stackkit_instance_id,'release',c.command_json->'release'))
 FROM typed_agent_commands c
 JOIN stacks k ON k.tenant_id=c.tenant_id AND k.id=$2 AND k.deleted_at IS NULL
 JOIN servers s ON s.tenant_id=k.tenant_id AND s.stack_id=k.id AND s.owner_subject_id=k.owner_subject_id
 JOIN workers w ON w.tenant_id=s.tenant_id AND w.id=s.worker_id AND w.stack_id=s.stack_id AND w.owner_subject_id=k.owner_subject_id
 JOIN worker_identities wi ON wi.tenant_id=w.tenant_id AND wi.worker_id=w.id
 WHERE a.tenant_id=$1 AND a.stack_id=$2 AND a.status='verified' AND a.server_id=s.id AND a.apply_result_hash=$4
   AND ((a.source_job_id=$3 AND a.observed_at=$5) OR (a.checked_at=$5 AND c.command_json->>'operation'='STACKKIT_OPERATION_VERIFY'))
   AND w.capabilities_json->>'server_id'=s.id AND c.worker_generation>=0
   AND c.worker_generation::text=COALESCE(w.resources_json->>$7::text,'0')
   AND `+automaticUpdateHostKeyGenerationSQL("w", "$7", "$9", "$10")+`
   AND c.tenant_id=$1 AND c.command_id=$8 AND c.command_json->>'commandId'=$8 AND c.agent_id=COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id',''),w.id)
   AND wi.state='bound' AND wi.revoked_at IS NULL AND wi.key_thumbprint<>''
   AND c.command_family='stackkit' AND c.contract_version=$6 AND c.payload_digest<>'' AND c.state='completed'
   AND c.result_json->>'success'='true' AND c.command_json->>'operation' IN ('STACKKIT_OPERATION_APPLY','STACKKIT_OPERATION_VERIFY')
   AND c.command_json->>'stackkitInstanceId'=k.stackkit_instance_id AND c.command_json->>'localNodeRef'=a.node_ref
   AND c.command_json#>>'{release,version}'=a.release_version
   AND c.command_json#>>'{release,archiveSha256}'=a.release_archive_sha256
   AND c.command_json#>>'{release,releaseIndexSha256}'=a.release_index_sha256`, tenant, stack, job, applyHash, at, guardbinding.ContractVersion, WorkerCredentialGenerationResourceKey, commandID, WorkerCredentialRequestSHA256ResourceKey, WorkerCredentialIdempotencySHA256ResourceKey)
	return err
}

func lockInspectionWorkspace(ctx context.Context, tx *sql.Tx, tenant, agent, server string, generation int64) (*inspectionWorkspace, error) {
	if generation < 0 {
		return nil, ErrInspectionMismatch
	}
	x, err := lockCurrentInspectionWorkspace(ctx, tx, tenant, agent, server)
	if err != nil {
		return nil, err
	}
	if x.runtime.generation != generation {
		return nil, ErrInspectionMismatch
	}
	return x, nil
}

// Placement comes only from the successful typed Apply/Verify. Read the
// current runtime under those same locks at offer, report and consumption.
func lockCurrentInspectionWorkspace(ctx context.Context, tx *sql.Tx, tenant, agent, server string) (*inspectionWorkspace, error) {
	if tenant == "" || server == "" || agent == "" {
		return nil, ErrInspectionMismatch
	}
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout='2s'"); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
 SELECT a.stack_id,a.node_ref,a.generation,a.plan_hash,a.workloads,a.update_inspections,
   COALESCE(NULLIF(t.stackkit_stack_id,''),k.stackkit_instance_id),
   jsonb_build_array(k.owner_subject_id,k.stackkit_instance_id,s.id,s.generation,w.id,wi.key_thumbprint,
     t.stackkit_stack_id,t.owner_ref,t.issuer_id,t.key_id,t.bundle_sha256,EXTRACT(EPOCH FROM t.imported_at),
     w.resources_json->'stackkits_update_behavior',a.source_job_id,a.apply_result_hash,a.inspection_source),
   a.inspection_source->'placement',w.capabilities_json->'automatic_update_support',
   COALESCE(w.resources_json->>$4::text,'0'),s.last_heartbeat_at,wi.key_thumbprint
 FROM stack_applied_states a
 JOIN stacks k ON k.tenant_id=a.tenant_id AND k.id=a.stack_id AND k.deleted_at IS NULL
 JOIN servers s ON s.tenant_id=a.tenant_id AND s.id=a.server_id AND s.stack_id=k.id AND s.owner_subject_id=k.owner_subject_id
 JOIN workers w ON w.tenant_id=a.tenant_id AND w.id=s.worker_id AND w.stack_id=s.stack_id AND w.owner_subject_id=k.owner_subject_id
 JOIN worker_identities wi ON wi.tenant_id=w.tenant_id AND wi.worker_id=w.id
 JOIN advanced_trust_bindings t ON t.tenant_id=k.tenant_id AND t.stack_id=k.id
   AND t.imported_at<=clock_timestamp() AND btrim(t.issuer_id)<>'' AND btrim(t.key_id)<>''
 WHERE a.tenant_id=$1 AND a.server_id=$3 AND a.status='verified' AND a.plan_hash<>'' AND a.apply_result_hash<>''
   AND NOT EXISTS (SELECT 1 FROM stack_applied_states other WHERE other.tenant_id=a.tenant_id
     AND other.server_id=a.server_id AND other.status='verified' AND (other.stack_id,other.node_ref)<>(a.stack_id,a.node_ref))
   AND s.decommissioned_at IS NULL AND s.lifecycle_state='active' AND s.desired_state='running' AND s.connection_state='connected'
   AND w.approved AND lower(w.status) NOT IN ('revoked','rejected') AND w.capabilities_json->>'server_id'=s.id
   AND COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id',''),w.id)=$2
   AND wi.state='bound' AND wi.revoked_at IS NULL AND wi.key_thumbprint<>'' AND s.last_heartbeat_at IS NOT NULL
   AND jsonb_typeof(w.capabilities_json->'stackkit_capabilities')='array'
   AND w.capabilities_json->'stackkit_capabilities' ? $5 AND w.capabilities_json->'stackkit_capabilities' ? $6
   AND `+automaticUpdateHostKeyGenerationSQL("w", "$4", "$7", "$8")+`
   AND w.resources_json->'stackkits_update_behavior'->>'behavior'='automatic'
   AND w.resources_json->'stackkits_update_behavior'->>'set_by'=k.owner_subject_id
   AND a.inspection_source->>'generation'=a.generation::text AND a.inspection_source->>'agent'=$2
   AND a.inspection_source->>'host'=wi.key_thumbprint AND a.inspection_source->>'owner'=k.owner_subject_id
   AND a.inspection_source->>'server_generation'=s.generation::text
   AND a.inspection_source#>>'{placement,stackkitInstanceId}'=k.stackkit_instance_id
   AND a.inspection_source#>>'{placement,release,version}'=a.release_version
   AND a.inspection_source#>>'{placement,release,archiveSha256}'=a.release_archive_sha256
   AND a.inspection_source#>>'{placement,release,releaseIndexSha256}'=a.release_index_sha256
   AND EXISTS(SELECT 1 FROM services v WHERE v.tenant_id=a.tenant_id AND v.server_id=s.id AND v.stack_id=k.id AND v.management_state='managed')
 LIMIT 2 FOR UPDATE OF a FOR SHARE OF k,s,w,wi,t`, tenant, agent, server, WorkerCredentialGenerationResourceKey,
		stackkitcommand.AutomaticApplicationUpdateCapability, stackkitcommand.UpdateInspectionCapability,
		WorkerCredentialRequestSHA256ResourceKey, WorkerCredentialIdempotencySHA256ResourceKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var x inspectionWorkspace
	var scope, placement, workloads, reads, support []byte
	var heartbeat time.Time
	var generationText, host string
	var epoch int64
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, ErrInspectionMismatch
	}
	if err = rows.Scan(&x.stack, &x.node, &epoch, &x.plan, &workloads, &reads, &x.native, &scope, &placement, &support, &generationText, &heartbeat, &host); err != nil {
		return nil, err
	}
	if rows.Next() {
		return nil, ErrInspectionMismatch
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if epoch <= 0 || x.native == "" || protojson.Unmarshal(placement, &x.source) != nil || x.source.WorkingDirectory == "" || x.source.SpecPath == "" || x.node == "" || x.source.LocalNodeRef != x.node ||
		stackkitcommand.ValidateReleasePin(x.source.Release) != nil || json.Unmarshal(workloads, &x.workloads) != nil ||
		json.Unmarshal(reads, &x.reads) != nil {
		return nil, ErrInspectionMismatch
	}

	if x.reads.Generation != epoch || x.reads.Latest == nil {
		x.reads = installationReads{Generation: epoch, Latest: make(map[string]inspectionAttempt)}
	}
	if err = tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&x.now); err != nil {
		return nil, err
	}
	x.runtime, err = currentUpdateSupport(support, server, host, generationText, heartbeat, x.now, x.source.Release)
	if err != nil {
		return nil, err
	}
	x.source.Release = x.runtime.pin
	// Only the stable runtime identity belongs in the scope. A timestamp
	// refresh must neither reissue work nor discard a valid measurement.
	identity, err := json.Marshal([]any{json.RawMessage(scope), x.runtime.generation, epoch, x.runtime.guard, x.runtime.pin})
	if err != nil {
		return nil, err
	}
	x.scope = fmt.Sprintf("%x", sha256.Sum256(identity))
	return &x, nil
}

func (x *inspectionWorkspace) save(ctx context.Context, tx *sql.Tx, tenant, workload string, a inspectionAttempt) error {
	x.reads.Latest[workload] = a
	raw, err := json.Marshal(x.reads)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE stack_applied_states SET update_inspections=$5::jsonb
  WHERE tenant_id=$1 AND stack_id=$2 AND node_ref=$3 AND generation=$4 AND status='verified'`, tenant, x.stack, x.node, x.reads.Generation, string(raw))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrInspectionMismatch
	}
	return nil
}

func workloadUseCaseCounts(workloads []AppliedWorkload) map[string]int {
	seen := make(map[string]int, len(workloads))
	for _, w := range workloads {
		seen[w.UseCase]++
	}
	return seen
}

// inspectionTargetSlug is the slug StackKits inspects, upgrades and observes
// for one applied workload. A single-app use case keeps its use-case slug;
// a multi-app use case (for example Jellyfin and Navidrome in media) addresses
// each application by its workload ref starting with
// MinAutomaticApplicationNameRelease (the first release where observe-release
// also resolves individual applications).
func inspectionTargetSlug(w AppliedWorkload, countInUseCase int, releaseVersion string) (string, bool) {
	if w.Resolution != "catalog" || w.State != "applied" || w.Alternative == "" || w.UseCase == "" || len(w.ModuleRefs) != 1 {
		return "", false
	}
	if countInUseCase == 1 {
		return w.UseCase, true
	}
	if countInUseCase < 1 || w.WorkloadRef == "" || !stackkitcommand.ReleaseAtLeast(releaseVersion, stackkitcommand.MinAutomaticApplicationNameRelease) {
		return "", false
	}
	return w.WorkloadRef, true
}

// Inspect one eligible workload per idle authenticated poll, oldest first.
// Hold while a prior mutation is unresolved. A failed or lost inspection
// never resurrects an older measurement and never becomes a mutation.
func OfferUpdateInspectionTx(ctx context.Context, tx *sql.Tx, tenant, agent, server string, generation int64) (*agentpb.StackKitCommand, time.Time, error) {
	var zero time.Time
	var busy bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM typed_agent_commands WHERE tenant_id=$1 AND agent_id=$2
   AND command_family='stackkit' AND (state='queued' AND expires_at>clock_timestamp() OR
   state IN ('dispatched','outcome_unknown') AND (mutating OR authority_expires_at>clock_timestamp())))`, tenant, agent).Scan(&busy)
	if err != nil || busy {
		return nil, zero, err
	}
	x, err := lockInspectionWorkspace(ctx, tx, tenant, agent, server, generation)
	if errors.Is(err, ErrInspectionMismatch) {
		return nil, zero, nil
	}
	if err != nil {
		return nil, zero, err
	}
	seen := workloadUseCaseCounts(x.workloads)
	var selected *agentpb.StackKitCommand
	var oldest time.Time
	issued := x.now.UTC().Truncate(time.Second)
	expires := issued.Add(inspectionLifetime)
	for _, w := range x.workloads {
		prior := x.reads.Latest[w.WorkloadRef]
		slug, ok := inspectionTargetSlug(w, seen[w.UseCase], x.source.Release.GetVersion())
		if !ok ||
			prior.Scope == x.scope && x.now.Before(prior.Issued.Add(inspectionRefresh)) || selected != nil && !prior.Issued.Before(oldest) {
			continue
		}
		cmd := &agentpb.StackKitCommand{
			CommandId: "inspect." + rand.Text(), Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_USE_CASE_INSPECT_UPDATE,
			TimeoutSeconds: stackkitcommand.UpdateInspectionTimeout, WorkingDirectory: x.source.WorkingDirectory, SpecPath: x.source.SpecPath,
			StackkitInstanceId: x.source.StackkitInstanceId, Release: x.source.Release, LocalNodeRef: x.node, LocalSiteRef: x.source.LocalSiteRef,
			LocalExecutionChannelRef: x.source.LocalExecutionChannelRef,
			UpdateInspection:         &agentpb.StackKitUpdateInspection{UseCase: slug, StackId: x.native, WorkloadRef: w.WorkloadRef, Module: w.ModuleRefs[0], IssuedAtUnix: issued.Unix(), ExpiresAtUnix: expires.Unix()},
		}
		if stackkitcommand.ValidateCommand(cmd) != nil {
			continue
		}
		selected, oldest = cmd, prior.Issued
	}
	if selected == nil {
		return nil, zero, nil
	}
	digest, err := guardbinding.DigestOf(selected)
	if err != nil {
		return nil, zero, err
	}
	a := inspectionAttempt{ID: selected.CommandId, Scope: x.scope, Payload: digest, Issued: issued, Expires: expires}
	return selected, expires, x.save(ctx, tx, tenant, selected.UpdateInspection.WorkloadRef, a)
}

// The catalog identifies a workload and module, not its service control.
// The node resolves that key from the verified plan. Require exactly one
// current managed service on the same server, including on subsequent use.
func (x *inspectionWorkspace) service(ctx context.Context, tx *sql.Tx, tenant, server, key string) (string, int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,revision FROM services WHERE tenant_id=$1 AND stack_id=$2 AND server_id=$3
   AND service_key=$4 AND management_state='managed' LIMIT 2 FOR SHARE`, tenant, x.stack, server, key)
	if err != nil {
		return "", 0, err
	}
	defer rows.Close()
	var id string
	var rev int64
	if !rows.Next() {
		if err = rows.Err(); err != nil {
			return "", 0, err
		}
		return "", 0, ErrInspectionMismatch
	}
	if err = rows.Scan(&id, &rev); err != nil {
		return "", 0, err
	}
	if rows.Next() || id == "" || rev < 1 {
		return "", 0, ErrInspectionMismatch
	}
	return id, rev, rows.Err()
}

// RecordUpdateInspectionTx runs in the same transaction as the authenticated
// result revision. A late reply cannot replace a newer hold or request.
func RecordUpdateInspectionTx(ctx context.Context, tx *sql.Tx, tenant, agent, server string, generation int64, cmd *agentpb.StackKitCommand, report guardbinding.ResultReport, result *agentpb.StackKitResult) error {
	if report.State != guardbinding.ReportTerminal || report.Truncated || !result.GetSuccess() || cmd.GetUpdateInspection() == nil || cmd.CommandId != result.CommandId {
		return ErrInspectionMismatch
	}
	x, err := lockInspectionWorkspace(ctx, tx, tenant, agent, server, generation)
	if err != nil {
		return err
	}
	ref := cmd.UpdateInspection.WorkloadRef
	a := x.reads.Latest[ref]
	digest, err := guardbinding.DigestOf(cmd)
	if err != nil || a.ID != cmd.CommandId || a.Scope != x.scope || a.Payload != digest || a.Result != "" ||
		!x.now.Before(a.Expires) || x.now.Before(a.Issued) {
		return ErrInspectionMismatch
	}
	data, err := stackkitcommand.ParseUpdateInspection(result.CommandResultJson, cmd)
	if err != nil || data.ObservedAt.After(x.now) || data.ObservedAt.Before(a.Issued) {
		return ErrInspectionMismatch
	}
	a.Result = report.Digest
	if data.Observation == "held" {
		a.Held = data.Reason
	} else {
		if data.PlanHash != x.plan {
			return ErrInspectionMismatch
		}
		a.Service, a.Revision, err = x.service(ctx, tx, tenant, server, data.ServiceKey)
		if err != nil {
			return err
		}
		a.Sample = data
	}
	return x.save(ctx, tx, tenant, ref, a)
}

// CurrentUpdateInspectionTx returns only a fresh measurement of this exact
// installation and service. No network calls, policy claim or permission to
// run an update. A signed running override and plan_default remain distinct.
func CurrentUpdateInspectionTx(ctx context.Context, tx *sql.Tx, tenant, agent, server string, generation int64, service, workload string) (*stackkitcommand.UpdateInspection, error) {
	x, err := lockInspectionWorkspace(ctx, tx, tenant, agent, server, generation)
	if err != nil {
		return nil, err
	}
	return x.currentInspection(ctx, tx, tenant, server, service, workload)
}

func (x *inspectionWorkspace) currentInspection(ctx context.Context, tx *sql.Tx, tenant, server, service, workload string) (*stackkitcommand.UpdateInspection, error) {
	a := x.reads.Latest[workload]
	d := a.Sample
	if d == nil || d.Observation != "measured" || d.WorkloadRef != workload || d.NodeRef != x.node || d.PlanHash != x.plan ||
		d.StackID != x.native || a.Scope != x.scope || a.Service != service || a.ID == "" || a.Held != "" || a.Result == "" ||
		x.now.Before(d.ObservedAt) || !x.now.Before(d.ObservedAt.Add(inspectionMaxAge)) {
		return nil, ErrInspectionMismatch
	}
	id, rev, err := x.service(ctx, tx, tenant, server, d.ServiceKey)
	if err != nil {
		return nil, err
	}
	if id != service || rev != a.Revision {
		return nil, ErrInspectionMismatch
	}
	return d, nil
}
