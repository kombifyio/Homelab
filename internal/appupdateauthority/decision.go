package appupdateauthority

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
)

// Target is the complete input a scheduled scan can propose. It cannot
// supply an approval, a window, an image, or a release.
type Target struct {
	TenantID, StackID, ServerID, ServiceID string
}

// Installation is the current approved binding read under the row locks.
type Installation struct {
	Target
	OwnerID, WorkerID, AgentID, InstanceID, ServiceKey string
	NodeID, NodeRef                                    string
}

// Evidence is assembled inside the policy transaction. A successful read
// already requires explicit signed intent, a live capable Guard, a qualified
// installed release and an unlocked service group.
type Evidence struct {
	Installation
	Feed                                          appreleases.Status
	Node                                          appreleases.QualificationContext
	WorkloadRef, UseCase, Image, Version, Binding string
	ObservedAt, ValidUntil, HeartbeatValidUntil   time.Time
}

// Dispatch binds the actual job, command and capability to the same decision.
type Dispatch struct {
	Target
	ID, OwnerID, AgentID, InstanceID, ServiceKey                 string
	NodeID, NodeRef                                              string
	WorkloadRef, UseCase, Kit, Version, IndexDigest, OldManifest string
	ExecuteBefore                                                time.Time
}

type Reservation struct {
	Dispatch
	WorkerID, RequestDigest string
	module                  string
	claim                   PolicyClaim
}

// Discovery and reservation must agree on the current owner and managed service.
const automaticInstallations = `
  FROM servers s
  JOIN workers w ON w.tenant_id=s.tenant_id AND w.id=s.worker_id AND w.stack_id=s.stack_id
   AND w.owner_subject_id=s.owner_subject_id AND w.capabilities_json->>'server_id'=s.id
  JOIN services v ON v.tenant_id=s.tenant_id AND v.server_id=s.id AND v.stack_id=s.stack_id
  JOIN stacks k ON k.tenant_id=s.tenant_id AND k.id=s.stack_id AND k.owner_subject_id=w.owner_subject_id
  WHERE s.tenant_id=$1
   AND k.deleted_at IS NULL AND s.decommissioned_at IS NULL
   AND w.approved AND lower(btrim(w.status)) NOT IN ('rejected','revoked')
   AND COALESCE(jsonb_typeof(w.capabilities_json->'node_id'),'null') IN ('string','null')
   AND w.resources_json->'stackkits_update_behavior'->>'behavior'='automatic'
   AND w.resources_json->'stackkits_update_behavior'->>'set_by'=w.owner_subject_id
   AND v.management_state='managed' AND v.mutation_lock_state='unlocked'
   AND v.desired_state='running' AND v.observed_state='running' AND v.health_state='healthy'`

// lockInstallation serializes owner-setting changes, stop projections, worker
// replacement and service locks with this decision. The node still decides
// against its own signed desired state immediately before mutation.
func lockInstallation(ctx context.Context, tx *sql.Tx, t Target) (Installation, controlplane.WorkerStackKitsUpdateBehavior, error) {
	inst := Installation{Target: t}
	var raw []byte
	var policy controlplane.WorkerStackKitsUpdateBehavior
	err := tx.QueryRowContext(ctx, `
  SELECT w.owner_subject_id,w.id,COALESCE(NULLIF(w.capabilities_json->>'runtime_agent_id',''),w.id),
   k.stackkit_instance_id,v.service_key,
   CASE WHEN k.config_json #>> ARRAY[$5,'stackkit']='modern-homelab'
    THEN COALESCE(NULLIF(btrim(s.metadata_json->>'spec_node_id'),''),w.hostname) ELSE w.hostname END,
   COALESCE(w.capabilities_json->>'node_id',''),
   w.resources_json->'stackkits_update_behavior'
`+automaticInstallations+`
   AND s.stack_id=$2 AND s.id=$3 AND v.id=$4
  FOR SHARE OF w,s,v,k`, t.TenantID, t.StackID, t.ServerID, t.ServiceID, controlplane.StackKitRolloutBindingKey).
		Scan(&inst.OwnerID, &inst.WorkerID, &inst.AgentID, &inst.InstanceID, &inst.ServiceKey, &inst.NodeRef, &inst.NodeID, &raw)
	if err != nil {
		return Installation{}, policy, notAuthorizedIfNoRows(err)
	}
	// Read the node with the locked worker. Match the lifecycle binding's
	// server fallback when the worker does not advertise an explicit node ID.
	inst.NodeRef = strings.TrimSpace(inst.NodeRef)
	inst.NodeID = strings.TrimSpace(inst.NodeID)
	if inst.NodeID == "" {
		inst.NodeID = inst.ServerID
	}
	if inst.NodeRef == "" || inst.OwnerID == "" || inst.AgentID == "" || inst.InstanceID == "" || inst.ServiceKey == "" ||
		json.Unmarshal(raw, &policy) != nil || policy.SetBy != inst.OwnerID || policy.SetAt.IsZero() || policy.ApplicationWindow == nil {
		return Installation{}, policy, ErrNotAuthorized
	}
	return inst, policy, nil
}

func (store PostgresStore) current(ctx context.Context, tx *sql.Tx, t Target) (Reservation, error) {
	var zero Reservation
	if store.local == nil || store.feed == nil || t.TenantID == "" || t.ServerID == "" || t.StackID == "" || t.ServiceID == "" {
		return zero, ErrNotAuthorized
	}
	// Lock group membership and the applied-state row before the installation.
	// Inspection and policy paths cannot invert worker and service locks.
	if err := store.local.LockInstalledApplicationTx(ctx, tx, t.TenantID, t.StackID, t.ServerID); err != nil {
		return zero, notAuthorizedIfNoRows(err)
	}
	inst, policy, err := lockInstallation(ctx, tx, t)
	if err != nil {
		return zero, err
	}
	observed, err := store.readEvidence(ctx, tx, inst)
	if err != nil {
		return zero, err
	}
	var now time.Time
	if err = tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return zero, err
	}
	windowStart, windowEnd, active := policy.ApplicationWindow.Active(now)
	if !active || observed.Installation != inst || !observed.HeartbeatValidUntil.After(now) ||
		observed.WorkloadRef == "" || observed.UseCase == "" || observed.Version == "" ||
		policy.SetAt.After(now) || observed.ObservedAt.IsZero() || observed.ObservedAt.After(now) || !observed.ValidUntil.After(now) {
		return zero, ErrNotAuthorized
	}
	selected, ok := observed.Feed.AutomaticUpdate(observed.Image, observed.Version, observed.Node, now)
	receipt := selected.Receipt
	if !ok || receipt.Module == "" || !digestPattern.MatchString(receipt.OldPlatformManifestDigest) || !digestPattern.MatchString(receipt.NewPlatformManifestDigest) ||
		!digestPattern.MatchString(receipt.TargetIndexDigest) || !digestPattern.MatchString("sha256:"+strings.TrimPrefix(receipt.ReceiptSHA256, "sha256:")) {
		return zero, ErrNotAuthorized
	}
	// A different process may have advanced the verified generation while
	// this process still holds a locally fresh but superseded feed.
	var sequence int64
	if err = tx.QueryRowContext(ctx, `SELECT last_sequence FROM app_releases_feed_watermarks
  WHERE feed_key=$1 AND last_sequence=$2 AND last_index_sha256=$3 FOR SHARE`,
		selected.Watermark.FeedKey, selected.Watermark.Sequence, selected.Watermark.IndexSHA256).Scan(&sequence); err != nil {
		return zero, notAuthorizedIfNoRows(err)
	}
	deadline := windowEnd
	for _, limit := range []time.Time{observed.ValidUntil, observed.HeartbeatValidUntil, selected.ValidUntil} {
		if limit.Before(deadline) {
			deadline = limit
		}
	}
	deadline = deadline.UTC().Truncate(time.Second)
	if !deadline.After(now) {
		return zero, ErrNotAuthorized
	}
	d := Dispatch{Target: t, OwnerID: inst.OwnerID, AgentID: inst.AgentID, InstanceID: inst.InstanceID, ServiceKey: inst.ServiceKey,
		NodeID: inst.NodeID, NodeRef: inst.NodeRef,
		WorkloadRef: observed.WorkloadRef, UseCase: observed.UseCase, Kit: observed.Node.Kit,
		Version: selected.Offer.Version, IndexDigest: selected.Offer.Digest, OldManifest: receipt.OldPlatformManifestDigest}
	// Exclude the moving sampling time and validity horizon. A fresh observation
	// of the same installed image must not create another attempt for this slot.
	raw, err := json.Marshal([]any{"homelab.automatic-update/v1", d, inst.WorkerID, policy.SetAt.UTC(), policy.ApplicationWindow, windowStart, windowEnd,
		observed.Binding, observed.Node, receipt.Module, receipt.ReceiptSHA256, receipt.NewPlatformManifestDigest})
	if err != nil {
		return zero, err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	d.ID = "app-update-" + hash
	d.ExecuteBefore = deadline
	claim := PolicyClaim{ID: d.ID, TenantID: t.TenantID, ServerID: t.ServerID, WorkloadRef: d.WorkloadRef,
		ExpectedOldPlatformManifestDigest: d.OldManifest, TargetIndexDigest: d.IndexDigest,
		TargetPlatformManifestDigest: receipt.NewPlatformManifestDigest, QualificationReceiptSHA256: receipt.ReceiptSHA256, ExecuteBefore: deadline}
	return Reservation{Dispatch: d, WorkerID: inst.WorkerID, RequestDigest: hash, module: receipt.Module, claim: claim}, nil
}
