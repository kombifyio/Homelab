package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Deletion of a Modern Homelab (S6b; design
// docs/plans/modern-homelab-fabric-end-to-end.md 6.6 "Deletion" and section 8
// rows 34 to 36; decisions in modern-homelab-brief-s6b-deletion.md). Home
// revokes the Cloud member's key first, which flushes every link peer of that
// member and refuses it any new lease, so the Cloud loses its access to the
// home network before anything else runs. Then each node removes its half of
// the link and its workloads. The Cloud holds no Owner key: Home signs one
// removal grant per workload, also for a member whose access it just ended,
// and the Cloud removes with it, its core last. A server the owner confirmed
// gone receives no command and is never reported cleaned.
const (
	// ModernTeardownAuthorityResultField holds the destroy admission's
	// authority: the two nodes, every link the stack's rollouts made and the
	// Cloud's Apply evidence.
	ModernTeardownAuthorityResultField = "modern_teardown_authority"
	// ModernTeardownResultField holds, per server, what was removed and what
	// is left.
	ModernTeardownResultField = "modern_teardown"
	// ModernCloudApplyOutputField is the Cloud member's Apply summary in a
	// Modern rollout's stackkit_outputs, beside Home's "apply".
	ModernCloudApplyOutputField = "modern_cloud_apply"
	// modernCloudNodeApplyField is the Cloud's normalized Apply result inside
	// Home's typed Apply result.
	modernCloudNodeApplyField = "modern_cloud_node_apply"

	// ModernHomeNodeRef and ModernCloudNodeRef are the Modern kit's nodes.
	ModernHomeNodeRef  = modernHomeNodeRef
	ModernCloudNodeRef = modernCloudNodeRef

	// ModernReasonRecordUnavailable: the rollout could not write its record
	// to the job store before changing a node, so it changed nothing.
	ModernReasonRecordUnavailable = "modern_rollout_record_unavailable"
	// ModernReasonCloudApplyUnrecorded: a Cloud Apply began but its result was
	// never recorded, so deletion cannot name what to remove there.
	ModernReasonCloudApplyUnrecorded = "modern_cloud_apply_unrecorded"

	modernTeardownAuthorityVersion = "homelab.modern-teardown-authority/v1"
	modernTeardownVersion          = "homelab.modern-teardown/v1"
	modernLinkPhaseTeardown        = "teardown"
)

// The states of one row (access, link, workloads) of one server.
const (
	ModernTeardownPending = "pending"
	ModernTeardownRemoved = "removed"
	// ModernTeardownNone: there was nothing to remove.
	ModernTeardownNone = "none"
	// ModernTeardownGone: the owner confirmed the server gone; nothing ran
	// there and nothing is claimed removed.
	ModernTeardownGone = "gone"
	// ModernTeardownUnbound: the server has no approved agent of this stack;
	// nothing could run there.
	ModernTeardownUnbound = "not_bound"
	ModernTeardownFailed  = "failed"
)

// ErrModernCloudApplyUnrecorded reports a Cloud Apply without a recorded
// result.
var ErrModernCloudApplyUnrecorded = errors.New(ModernReasonCloudApplyUnrecorded)

// ErrModernTeardownNotNeeded reports a stack no Modern rollout ever started
// on: no node holds a pin or a link of it.
var ErrModernTeardownNotNeeded = errors.New("no Modern rollout of this stack ever started")

var modernFabricRefPattern = regexp.MustCompile(`^federation-link-fabric://sha256/[0-9a-f]{64}$`)

// ModernTeardownNode is one node of the stack and the approved agent that
// holds it; ServerID and AgentID are empty when no approved agent holds it.
// Retired marks a node without an agent whose server's custody provably
// ended (retired after a confirmed absence, detached by its owner, or gone
// from the registry): ServerID names it, nothing can run there and nothing
// has to.
type ModernTeardownNode struct {
	NodeRef  string `json:"node_ref"`
	ServerID string `json:"server_id,omitempty"`
	AgentID  string `json:"agent_id,omitempty"`
	Retired  bool   `json:"retired,omitempty"`
}

// Bound reports a node with an approved agent.
func (node ModernTeardownNode) Bound() bool { return node.ServerID != "" && node.AgentID != "" }

// ModernTeardownAuthority is what a Modern deletion may do, fixed at
// admission. It is secret-free.
type ModernTeardownAuthority struct {
	SchemaVersion      string             `json:"schema_version"`
	KitDeploymentID    string             `json:"kit_deployment_id"`
	StackKitInstanceID string             `json:"stackkit_instance_id"`
	TenantID           string             `json:"tenant_id"`
	OwnerID            string             `json:"owner_id"`
	StackKit           string             `json:"stackkit"`
	Home               ModernTeardownNode `json:"home"`
	Cloud              ModernTeardownNode `json:"cloud"`
	// FabricRefs are the links of every rollout record of the stack.
	FabricRefs []string `json:"fabric_refs"`
	// CloudMemberStarted: a rollout began the member phase, so the Cloud may
	// hold member custody.
	CloudMemberStarted bool `json:"cloud_member_started"`
	// CloudApplied: the Cloud holds an Apply of this stack.
	CloudApplied bool `json:"cloud_applied"`
	// CloudApplyUnrecorded: a Cloud Apply was sent but its result was never
	// recorded, so nobody knows what it installed. Admission refuses the
	// deletion while that Cloud still answers; a Cloud confirmed gone or
	// without its agent is never claimed cleaned.
	CloudApplyUnrecorded bool `json:"cloud_apply_unrecorded,omitempty"`
	// LinkStarted: a rollout reached the link phase, so a link may exist.
	LinkStarted bool `json:"link_started,omitempty"`
	// CloudWorkloads is that Apply's removal authority; nil when the Cloud
	// applied no workload or is not bound.
	CloudWorkloads *LocalStackKitTeardownAuthority `json:"cloud_workloads,omitempty"`
}

// ModernTeardownInput is what admission read for NewModernTeardownAuthority.
type ModernTeardownInput struct {
	KitDeploymentID, StackKitInstanceID, TenantID, OwnerID, StackKit string
	Home, Cloud                                                      ModernTeardownNode
	// History is the stack's job history.
	History []controlplane.Job
	// Snapshot and Bindings are the port-claim snapshot of this destroy and
	// the approved node bindings, as for the local teardown authority.
	Snapshot portinventory.TeardownSnapshot
	Bindings []LocalStackKitTeardownNodeBinding
}

// NewModernTeardownAuthority builds the authority from the stack's Modern
// rollout records. The Cloud's Apply is the one the newest record names
// (CloudApplyJob); a Cloud Apply that was sent without a recorded result is
// marked CloudApplyUnrecorded, because what it installed cannot be named.
func NewModernTeardownAuthority(input ModernTeardownInput) (ModernTeardownAuthority, error) {
	type entry struct {
		job    *controlplane.Job
		record *ModernRolloutCheckpoint
	}
	entries := make([]entry, 0)
	byID := make(map[string]*controlplane.Job, len(input.History))
	for index := range input.History {
		job := &input.History[index]
		byID[job.ID] = job
		if job.Type != string(JobTypeDeploy) {
			continue
		}
		if record := modernCheckpointFromValue(job.Result[ModernRolloutField]); record != nil {
			entries = append(entries, entry{job: job, record: record})
		}
	}
	if len(entries) == 0 {
		return ModernTeardownAuthority{}, ErrModernTeardownNotNeeded
	}
	sort.SliceStable(entries, func(i, j int) bool {
		left, right := historyJobTime(entries[i].job), historyJobTime(entries[j].job)
		if left.Equal(right) {
			return entries[i].job.ID > entries[j].job.ID
		}
		return left.After(right)
	})
	authority := ModernTeardownAuthority{
		SchemaVersion:   modernTeardownAuthorityVersion,
		KitDeploymentID: strings.TrimSpace(input.KitDeploymentID), StackKitInstanceID: strings.TrimSpace(input.StackKitInstanceID),
		TenantID: strings.TrimSpace(input.TenantID), OwnerID: strings.TrimSpace(input.OwnerID), StackKit: strings.TrimSpace(input.StackKit),
		Home: input.Home, Cloud: input.Cloud, FabricRefs: []string{},
	}
	cloudApplyJob := ""
	for _, item := range entries {
		record := item.record
		if record.Binding != nil && record.Binding.FabricRef != "" && !slices.Contains(authority.FabricRefs, record.Binding.FabricRef) {
			authority.FabricRefs = append(authority.FabricRefs, record.Binding.FabricRef)
		}
		if slices.Contains(record.Completed, modernPhaseMember) || (record.Current != "" && record.Current != modernPhaseHome) {
			authority.CloudMemberStarted = true
		}
		if modernRecordReached(record, modernPhaseLink) {
			authority.LinkStarted = true
		}
		if cloudApplyJob == "" && record.CloudApplyJob != "" {
			cloudApplyJob = record.CloudApplyJob
		}
	}
	sort.Strings(authority.FabricRefs)
	if cloudApplyJob != "" {
		source := byID[cloudApplyJob]
		var apply map[string]interface{}
		if source != nil {
			apply = mapFromInterface(mapFromInterface(source.Result[metadataKeyStackKitOutputs])[ModernCloudApplyOutputField])
		}
		authority.CloudApplied = true
		if len(apply) == 0 {
			authority.CloudApplyUnrecorded = true
		} else if authority.Cloud.Bound() {
			summary := map[string]any{
				metadataKeyStackKitOutputs:    map[string]any{"apply": apply},
				metadataKeyStackKitCatalogRef: authority.StackKit,
			}
			// The Cloud's Apply placed its workloads on the Cloud node: its
			// resolved agent is their custody, beside the stack's approved
			// bindings (a different agent on the same node is ambiguous).
			bindings := append(slices.Clone(input.Bindings), LocalStackKitTeardownNodeBinding{
				NodeRef: authority.Cloud.NodeRef, ServerID: authority.Cloud.ServerID, AgentID: authority.Cloud.AgentID,
			})
			workloads, err := BuildLocalStackKitTeardownAuthority(authority.KitDeploymentID, authority.StackKitInstanceID,
				authority.TenantID, authority.OwnerID, summary, input.Snapshot, bindings)
			switch {
			case errors.Is(err, ErrLocalTeardownNoAppliedWorkloads):
			case err != nil:
				return ModernTeardownAuthority{}, fmt.Errorf("bind the Cloud's workloads: %w", err)
			default:
				authority.CloudWorkloads = &workloads
			}
		}
	}
	if err := authority.Validate(); err != nil {
		return ModernTeardownAuthority{}, err
	}
	return authority, nil
}

// historyJobTime orders a stack's jobs: when one finished, else last changed.
func historyJobTime(job *controlplane.Job) time.Time {
	if job.CompletedAt != nil && !job.CompletedAt.IsZero() {
		return *job.CompletedAt
	}
	if !job.UpdatedAt.IsZero() {
		return job.UpdatedAt
	}
	return job.CreatedAt
}

// Validate checks the authority is complete and canonical.
func (authority ModernTeardownAuthority) Validate() error {
	for _, value := range []string{authority.KitDeploymentID, authority.StackKitInstanceID, authority.TenantID, authority.OwnerID, authority.StackKit} {
		if value == "" || value != strings.TrimSpace(value) {
			return errors.New("Modern teardown authority identity is incomplete")
		}
	}
	nodeValid := func(node ModernTeardownNode, ref string) bool {
		bound := node.ServerID != "" && node.AgentID != "" && !node.Retired
		retired := node.Retired && node.ServerID != "" && node.AgentID == ""
		unbound := node.ServerID == "" && node.AgentID == "" && !node.Retired
		return node.NodeRef == ref && (bound || retired || unbound) &&
			node.ServerID == strings.TrimSpace(node.ServerID) && node.AgentID == strings.TrimSpace(node.AgentID)
	}
	switch {
	case authority.SchemaVersion != modernTeardownAuthorityVersion:
		return errors.New("Modern teardown authority version is not supported")
	case !nodeValid(authority.Home, modernHomeNodeRef) || !nodeValid(authority.Cloud, modernCloudNodeRef):
		return errors.New("Modern teardown authority nodes are invalid")
	case authority.Home.Bound() && authority.Cloud.Bound() &&
		(authority.Home.ServerID == authority.Cloud.ServerID || authority.Home.AgentID == authority.Cloud.AgentID):
		return errors.New("Modern teardown authority names one server for both nodes")
	case !sort.StringsAreSorted(authority.FabricRefs):
		return errors.New("Modern teardown authority links are not canonical")
	case authority.CloudWorkloads != nil && (!authority.CloudApplied || authority.CloudApplyUnrecorded || !authority.Cloud.Bound()):
		return errors.New("Modern teardown authority binds Cloud workloads without a bound, recorded Cloud Apply")
	case authority.CloudApplyUnrecorded && !authority.CloudApplied:
		return errors.New("Modern teardown authority marks an unrecorded Cloud Apply that never began")
	}
	for index, ref := range authority.FabricRefs {
		if !modernFabricRefPattern.MatchString(ref) || (index > 0 && authority.FabricRefs[index-1] == ref) {
			return errors.New("Modern teardown authority names an invalid link")
		}
	}
	if workloads := authority.CloudWorkloads; workloads != nil {
		if err := workloads.Validate(); err != nil {
			return err
		}
		if workloads.KitDeploymentID != authority.KitDeploymentID || workloads.TenantID != authority.TenantID || workloads.OwnerID != authority.OwnerID {
			return errors.New("Modern teardown authority binds the workloads of another stack")
		}
		for _, server := range workloads.Servers {
			if server.ServerID != authority.Cloud.ServerID || server.AgentID != authority.Cloud.AgentID {
				return errors.New("the Cloud Apply names a workload on another server than the Cloud")
			}
		}
	}
	return nil
}

// DecodeModernTeardownAuthority restores the authority from a job result.
func DecodeModernTeardownAuthority(value any) (ModernTeardownAuthority, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return ModernTeardownAuthority{}, fmt.Errorf("encode Modern teardown authority: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var authority ModernTeardownAuthority
	if err := decoder.Decode(&authority); err != nil {
		return ModernTeardownAuthority{}, fmt.Errorf("decode Modern teardown authority: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ModernTeardownAuthority{}, errors.New("Modern teardown authority contains trailing data")
	}
	if err := authority.Validate(); err != nil {
		return ModernTeardownAuthority{}, err
	}
	return authority, nil
}

// boundModernTeardownAuthority is the destroy job's authority; false when the
// job carries none.
func boundModernTeardownAuthority(job *Job) (ModernTeardownAuthority, bool, error) {
	if job == nil {
		return ModernTeardownAuthority{}, false, errors.New("Modern teardown job is missing")
	}
	raw, exists := job.Snapshot().Result[ModernTeardownAuthorityResultField]
	if !exists {
		return ModernTeardownAuthority{}, false, nil
	}
	authority, err := DecodeModernTeardownAuthority(raw)
	if err != nil {
		return ModernTeardownAuthority{}, false, err
	}
	if authority.KitDeploymentID != job.TargetID || authority.TenantID != payloadString(job.Payload, tenantIDField) ||
		authority.OwnerID != payloadString(job.Payload, "owner_id") {
		return ModernTeardownAuthority{}, false, errors.New("Modern teardown authority does not match the destroy job")
	}
	return authority, true, nil
}

// modernTeardownServerIDs are the servers a Modern destroy may confirm gone
// beside those holding port claims.
func modernTeardownServerIDs(job *Job) map[string]struct{} {
	authority, ok, err := boundModernTeardownAuthority(job)
	if err != nil || !ok {
		return nil
	}
	ids := map[string]struct{}{}
	for _, node := range []ModernTeardownNode{authority.Home, authority.Cloud} {
		if node.Bound() {
			ids[node.ServerID] = struct{}{}
		}
	}
	return ids
}

// ModernTeardownServer is what happened on one server. Access is Home's
// revocation of the Cloud member; Link is the server's half of the link;
// Workloads are the stack's applications on it.
type ModernTeardownServer struct {
	Role      string `json:"role"`
	ServerID  string `json:"server_id,omitempty"`
	Access    string `json:"access,omitempty"`
	Link      string `json:"link"`
	Workloads string `json:"workloads"`
	Reason    string `json:"reason,omitempty"`
}

// ModernTeardownProgress is the destroy job's per-server record. Authority
// is the digest of the admission it was built for; Removed remembers every
// step ("home.access", "cloud.link", ...) an attempt of this job removed, so a
// later attempt that finds nothing there still reports it removed.
type ModernTeardownProgress struct {
	Version   string                 `json:"version"`
	Authority string                 `json:"authority,omitempty"`
	Removed   []string               `json:"removed,omitempty"`
	Servers   []ModernTeardownServer `json:"servers"`
}

func newModernTeardownProgress(authority ModernTeardownAuthority, gone map[string]struct{}) ModernTeardownProgress {
	state := func(node ModernTeardownNode, pending, nothing string, has bool) string {
		_, isGone := gone[node.ServerID]
		switch {
		case node.Retired:
			return ModernTeardownGone
		case !node.Bound():
			return ModernTeardownUnbound
		case node.ServerID != "" && isGone:
			return ModernTeardownGone
		case !has:
			return nothing
		}
		return pending
	}
	links := len(authority.FabricRefs) > 0
	home := ModernTeardownServer{Role: "home", ServerID: authority.Home.ServerID,
		Access:    state(authority.Home, ModernTeardownPending, ModernTeardownNone, true),
		Link:      state(authority.Home, ModernTeardownPending, ModernTeardownNone, links),
		Workloads: state(authority.Home, ModernTeardownPending, ModernTeardownNone, true)}
	cloud := ModernTeardownServer{Role: "cloud", ServerID: authority.Cloud.ServerID,
		Link:      state(authority.Cloud, ModernTeardownPending, ModernTeardownNone, links),
		Workloads: state(authority.Cloud, ModernTeardownPending, ModernTeardownNone, authority.CloudApplied)}
	if !authority.CloudApplied {
		// A Cloud that never applied holds no workload of the stack, bound
		// or not.
		cloud.Workloads = ModernTeardownNone
	}
	return ModernTeardownProgress{Version: modernTeardownVersion, Authority: modernAuthorityDigest(authority),
		Servers: []ModernTeardownServer{home, cloud}}
}

// modernAuthorityDigest identifies an admission's authority.
func modernAuthorityDigest(authority ModernTeardownAuthority) string {
	data, err := json.Marshal(authority)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

// currentModernTeardownProgress is the job's record for this admission. A
// record of an earlier admission of the same job (every attempt admits the
// deletion again) is rebuilt for the current authority and keeps only what
// was removed.
func currentModernTeardownProgress(job *Job, authority ModernTeardownAuthority) ModernTeardownProgress {
	fresh := newModernTeardownProgress(authority, offlineRemovalServerIDs(job))
	raw, ok := job.Snapshot().Result[ModernTeardownResultField]
	if !ok {
		return fresh
	}
	data, err := json.Marshal(raw)
	var progress ModernTeardownProgress
	if err != nil || json.Unmarshal(data, &progress) != nil || progress.Version != modernTeardownVersion || len(progress.Servers) != 2 ||
		progress.Servers[0].Role != "home" || progress.Servers[1].Role != "cloud" {
		return fresh
	}
	if progress.Authority == fresh.Authority {
		return progress
	}
	removed := slices.Clone(progress.Removed)
	for _, row := range progress.Servers {
		for name, value := range map[string]string{"access": row.Access, "link": row.Link, "workloads": row.Workloads} {
			if value == ModernTeardownRemoved && !slices.Contains(removed, row.Role+"."+name) {
				removed = append(removed, row.Role+"."+name)
			}
		}
	}
	sort.Strings(removed)
	fresh.Removed = removed
	fresh.settleRemembered()
	return fresh
}

// settleRemembered reports a step an earlier attempt removed as removed when
// this attempt has nothing left to remove there.
func (progress *ModernTeardownProgress) settleRemembered() {
	for index := range progress.Servers {
		row := &progress.Servers[index]
		for name, field := range map[string]*string{"access": &row.Access, "link": &row.Link, "workloads": &row.Workloads} {
			if *field == ModernTeardownNone && slices.Contains(progress.Removed, row.Role+"."+name) {
				*field = ModernTeardownRemoved
			}
		}
	}
}

// modernRecordReached reports a rollout record that began or completed the
// phase or a later one.
func modernRecordReached(record *ModernRolloutCheckpoint, phase string) bool {
	order := []string{modernPhaseHome, modernPhaseMember, modernPhaseRenewal, modernPhaseLink,
		modernPhaseCloudPlan, modernPhaseHomeApply, modernPhaseCloudApply, modernPhaseVerify}
	target := slices.Index(order, phase)
	reached := func(name string) bool {
		index := slices.Index(order, name)
		return index >= 0 && index >= target
	}
	if reached(record.Current) {
		return true
	}
	for _, name := range record.Completed {
		if reached(name) {
			return true
		}
	}
	return false
}

// ModernRolloutServers are the servers the newest Modern rollout record of
// the history names for Home and the Cloud.
func ModernRolloutServers(history []controlplane.Job) (home, cloud string) {
	var newest *controlplane.Job
	var record *ModernRolloutCheckpoint
	for index := range history {
		job := &history[index]
		if job.Type != string(JobTypeDeploy) {
			continue
		}
		candidate := modernCheckpointFromValue(job.Result[ModernRolloutField])
		if candidate == nil {
			continue
		}
		if newest == nil || historyJobTime(job).After(historyJobTime(newest)) ||
			(historyJobTime(job).Equal(historyJobTime(newest)) && job.ID > newest.ID) {
			newest, record = job, candidate
		}
	}
	if record == nil {
		return "", ""
	}
	return strings.TrimSpace(record.HomeServerID), strings.TrimSpace(record.CloudServerID)
}

// modernTeardown runs one destroy job's Modern phase.
type modernTeardown struct {
	ctx       context.Context
	cfg       *ProvisionConfig
	job       *Job
	q         *Queue
	authority ModernTeardownAuthority
	release   stackkitrelease.Release
	progress  ModernTeardownProgress
}

func (t *modernTeardown) home() *ModernTeardownServer  { return &t.progress.Servers[0] }
func (t *modernTeardown) cloud() *ModernTeardownServer { return &t.progress.Servers[1] }

// save writes the record into the job result and to the job store, so the
// deletion screen shows it and a crash keeps what was done.
func (t *modernTeardown) save() error {
	t.progress.settleRemembered()
	progress := t.progress
	progress.Servers = append([]ModernTeardownServer(nil), t.progress.Servers...)
	t.job.mutateResult(func(result map[string]interface{}) { result[ModernTeardownResultField] = progress })
	if t.q == nil {
		return nil
	}
	syncer := t.q.executionSnapshotSyncer()
	if syncer == nil {
		return nil
	}
	return syncer(t.ctx, t.job.Snapshot())
}

// modernTeardownError ends a Modern deletion with the reason of one server.
type modernTeardownError struct {
	Role, Reason string
	Retryable    bool
	Err          error
}

func (e *modernTeardownError) Error() string {
	if e.Role == "both" {
		return fmt.Sprintf("%s: %v", e.Reason, e.Err)
	}
	return fmt.Sprintf("%s: the %s server: %v", e.Reason, e.Role, e.Err)
}
func (e *modernTeardownError) Unwrap() error { return e.Err }

// runModernTeardown runs the Modern phase of a destroy job: Home revokes the
// Cloud member, each node removes its half of every link, then the Cloud's
// workloads are removed. Home's workloads follow in the local teardown. Each
// step is idempotent; a step this job finished is not repeated.
func runModernTeardown(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue) error {
	authority, ok, err := boundModernTeardownAuthority(job)
	if err != nil || !ok {
		return err
	}
	t := &modernTeardown{ctx: ctx, cfg: cfg, job: job, q: q, authority: authority}
	t.progress = currentModernTeardownProgress(job, authority)
	// A step that failed in an earlier run of this job runs again; a finished
	// one does not.
	for i := range t.progress.Servers {
		row := &t.progress.Servers[i]
		for _, field := range []*string{&row.Access, &row.Link, &row.Workloads} {
			if *field == ModernTeardownFailed {
				*field = ModernTeardownPending
				row.Reason = ""
			}
		}
	}
	if err := t.save(); err != nil {
		return err
	}
	if cfg == nil || cfg.StackKitCommander == nil {
		return errors.New("typed StackKits dispatcher is not configured for the Modern teardown")
	}
	release, err := TargetStackKitReleaseForStack(ctx, authority.TenantID, authority.KitDeploymentID)
	if err != nil {
		return fmt.Errorf("resolve pinned StackKits release for the Modern teardown: %w", err)
	}
	if release == nil {
		return errors.New("pinned StackKits release is missing for the Modern teardown")
	}
	t.release = *release
	if err := t.preflight(); err != nil {
		return err
	}
	if q != nil {
		q.UpdateProgress(job.ID, 6, "Ending the cloud server's access to your home network...")
	}
	home, cloud := t.home(), t.cloud()
	if home.Access == ModernTeardownPending {
		state, err := t.step("home", t.authority.Home, stackkitcommand.HandoffMemberRevoke, modernCloudNodeRef)
		if err != nil {
			return t.fail(home, err)
		}
		home.Access = state
		if err := t.save(); err != nil {
			return err
		}
	}
	if q != nil {
		q.UpdateProgress(job.ID, 7, "Removing the connection between home and cloud...")
	}
	for _, side := range []struct {
		row  *ModernTeardownServer
		node ModernTeardownNode
	}{{home, t.authority.Home}, {cloud, t.authority.Cloud}} {
		if side.row.Link != ModernTeardownPending {
			continue
		}
		state := ModernTeardownNone
		for _, fabricRef := range t.authority.FabricRefs {
			outcome, err := t.step(side.row.Role, side.node, stackkitcommand.HandoffLinkRemove, fabricRef)
			if err != nil {
				return t.fail(side.row, err)
			}
			if outcome == ModernTeardownRemoved {
				state = ModernTeardownRemoved
			}
		}
		side.row.Link = state
		if err := t.save(); err != nil {
			return err
		}
	}
	if cloud.Workloads == ModernTeardownPending {
		if q != nil {
			q.UpdateProgress(job.ID, 8, "Removing the apps on the cloud server...")
		}
		if t.authority.CloudApplyUnrecorded {
			// Admission refuses this while the Cloud answers; nobody knows
			// what the Apply installed, so nothing is claimed removed.
			return t.fail(cloud, &modernTeardownError{Role: "cloud", Reason: ModernReasonCloudApplyUnrecorded, Err: ErrModernCloudApplyUnrecorded})
		}
		if t.authority.CloudWorkloads == nil {
			cloud.Workloads = ModernTeardownNone
		} else if err := t.removeCloudWorkloads(); err != nil {
			return t.fail(cloud, &modernTeardownError{Role: "cloud", Reason: "workload_removal_failed", Err: err})
		} else {
			cloud.Workloads = ModernTeardownRemoved
		}
		if err := t.save(); err != nil {
			return err
		}
	}
	return nil
}

// preflight refuses older Guards and a node whose approved agent changed
// since admission, before any command.
func (t *modernTeardown) preflight() error {
	nodes := make([]stackkitcommand.ModernLinkNode, 0, 2)
	rows := map[string]*ModernTeardownServer{}
	for _, side := range []struct {
		row  *ModernTeardownServer
		node ModernTeardownNode
	}{{t.home(), t.authority.Home}, {t.cloud(), t.authority.Cloud}} {
		if !modernTeardownRowPending(*side.row) {
			continue
		}
		if t.cfg.StackKitNodeAgents == nil {
			return errors.New("the Modern nodes cannot be resolved: no node agent authority is configured")
		}
		agent, err := t.cfg.StackKitNodeAgents(t.ctx, t.authority.TenantID, t.authority.OwnerID, t.authority.KitDeploymentID, side.node.NodeRef)
		if err != nil {
			return t.fail(side.row, &modernTeardownError{Role: side.row.Role, Reason: stackkitcommand.LinkReasonNodeUnavailable, Retryable: true, Err: err})
		}
		if agent.AgentID != side.node.AgentID || agent.ServerID != side.node.ServerID {
			return t.fail(side.row, &modernTeardownError{Role: side.row.Role, Reason: stackkitcommand.LinkReasonNodeMismatch,
				Err: fmt.Errorf("node %s is held by another agent than at the deletion request; request the deletion again", side.node.NodeRef)})
		}
		nodes = append(nodes, stackkitcommand.ModernLinkNode{NodeRef: side.node.NodeRef, ServerID: side.node.ServerID, Capabilities: agent.StackKitCapabilities})
		rows[side.node.ServerID] = side.row
	}
	if len(nodes) == 0 {
		return nil
	}
	err := stackkitcommand.ModernLinkPreflight(t.release.Receipt().Version, nodes)
	var refusal *stackkitcommand.ModernLinkRefusal
	if errors.As(err, &refusal) && refusal.Reason == stackkitcommand.LinkReasonGuardUpdateRequired {
		for _, serverID := range refusal.Servers {
			if row := rows[serverID]; row != nil {
				row.Reason = refusal.Reason
			}
		}
		_ = t.save()
		return &modernTeardownError{Role: "both", Reason: refusal.Reason, Err: err}
	}
	if err != nil {
		return &modernTeardownError{Role: "both", Reason: stackkitcommand.LinkReasonStackKitsUnavailable, Err: err}
	}
	return nil
}

// modernTeardownRowPending reports a server with a step still to run.
func modernTeardownRowPending(row ModernTeardownServer) bool {
	return row.Access == ModernTeardownPending || row.Link == ModernTeardownPending || row.Workloads == ModernTeardownPending
}

// removeCloudWorkloads removes every workload the Cloud's Apply recorded,
// keeping its data. Removing a removed workload again succeeds, so an
// interrupted deletion repeats all of them.
func (t *modernTeardown) removeCloudWorkloads() error {
	node := func(node ModernTeardownNode) modernNode {
		return modernNode{NodeRef: node.NodeRef, AgentID: node.AgentID, ServerID: node.ServerID}
	}
	seam := &modernRolloutSeam{Home: node(t.authority.Home), Cloud: node(t.authority.Cloud)}
	// A grant expires, so a repeated deletion asks Home for a new one.
	attempt := strconv.FormatInt(time.Now().UnixNano(), 36)
	for _, server := range t.authority.CloudWorkloads.Servers {
		for _, workload := range localTeardownRemovalOrder(server.Workloads) {
			step := func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error) {
				request.AgentID, request.NodeRef = node.AgentID, node.NodeRef
				request.HandoffStep, request.HandoffRef, request.HandoffRef2, request.HandoffDocument = name, ref, ref2, document
				if node.NodeRef == modernCloudNodeRef {
					request.SpecPath = defaultStackKitSpecPath
				}
				// Hashed: a command id has 128 characters, and some names are long.
				id := sha256.Sum256([]byte(attempt + "/" + name + "/" + workload.WorkloadRef))
				result, err := dispatchModernHandoff(t.ctx, t.cfg.StackKitCommander, fmt.Sprintf("%s-td-%x", t.job.ID, id[:8]), request, t.release)
				return result, modernNodeFailure(err, modernLinkPhaseTeardown, name, node, modernFailureLinkStep)
			}
			if err := removeModernCloudWorkload(seam, t.handoffRequest(), workload.WorkloadRef, step); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *modernTeardown) handoffRequest() StackKitLifecycleRequest {
	return StackKitLifecycleRequest{
		StackID: t.authority.KitDeploymentID, StackKitInstanceID: t.authority.StackKitInstanceID,
		TenantID: t.authority.TenantID, OwnerID: t.authority.OwnerID,
		Operation: StackKitLifecycleFederationHandoff, OwnerApproved: true, StackKit: t.authority.StackKit,
	}
}

// step runs one hand-off step on one node and returns removed, or none when
// the node held nothing (a member Home never pinned; a Cloud that never joined
// holds no link custody).
func (t *modernTeardown) step(role string, node ModernTeardownNode, name, ref string) (string, error) {
	request := t.handoffRequest()
	request.AgentID, request.NodeRef, request.HandoffStep, request.HandoffRef = node.AgentID, node.NodeRef, name, ref
	commandID := t.job.ID + "-teardown-" + role + "-" + name
	if name == stackkitcommand.HandoffLinkRemove {
		commandID += "-" + strings.TrimPrefix(ref, "federation-link-fabric://sha256/")[:12]
	}
	result, err := dispatchModernHandoff(t.ctx, t.cfg.StackKitCommander, commandID, request, t.release)
	if err == nil {
		if name == stackkitcommand.HandoffLinkRemove && result.Link != nil && result.Link.AlreadyAbsent {
			return ModernTeardownNone, nil
		}
		return ModernTeardownRemoved, nil
	}
	failure := modernNodeFailure(err, modernLinkPhaseTeardown, name, modernNode{NodeRef: node.NodeRef, AgentID: node.AgentID, ServerID: node.ServerID}, modernFailureLinkStep)
	var linkErr *modernLinkError
	if errors.As(failure, &linkErr) {
		switch {
		case name == stackkitcommand.HandoffMemberRevoke && linkErr.Reason == "member_join_unpinned":
			// Home never pinned the member: there is no access to revoke.
			return ModernTeardownNone, nil
		case name == stackkitcommand.HandoffLinkRemove && role == "cloud" && linkErr.Reason == "link_custody_unavailable" && !t.authority.LinkStarted:
			// No rollout reached the link phase (it stopped at the member
			// admission or join at the latest): no link was ever created,
			// so a Cloud without member custody holds nothing to remove.
			return ModernTeardownNone, nil
		}
		return "", &modernTeardownError{Role: role, Reason: linkErr.Reason, Retryable: linkErr.Retryable, Err: failure}
	}
	return "", &modernTeardownError{Role: role, Reason: stackkitcommand.LinkReasonStepFailed, Err: failure}
}

// fail records the failed row and returns the error.
func (t *modernTeardown) fail(row *ModernTeardownServer, err error) error {
	reason := stackkitcommand.LinkReasonStepFailed
	var teardownErr *modernTeardownError
	if errors.As(err, &teardownErr) {
		reason = teardownErr.Reason
	}
	for _, field := range []*string{&row.Access, &row.Link, &row.Workloads} {
		if *field == ModernTeardownPending {
			*field = ModernTeardownFailed
			break
		}
	}
	row.Reason = reason
	if saveErr := t.save(); saveErr != nil {
		return errors.Join(err, saveErr)
	}
	return err
}

// recordModernHomeWorkloads records how the local teardown ended for Home's
// workloads, when the destroy job is a Modern one.
func recordModernHomeWorkloads(ctx context.Context, job *Job, q *Queue, state, reason string) error {
	authority, ok, err := boundModernTeardownAuthority(job)
	if err != nil || !ok {
		return err
	}
	t := &modernTeardown{ctx: ctx, job: job, q: q, authority: authority, progress: currentModernTeardownProgress(job, authority)}
	home := t.home()
	if home.Workloads != ModernTeardownPending && home.Workloads != ModernTeardownFailed {
		return nil
	}
	home.Workloads, home.Reason = state, reason
	return t.save()
}
