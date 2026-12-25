package jobs

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// The phase checkpoints of a Modern rollout (design
// docs/plans/modern-homelab-fabric-end-to-end.md 6.6, brief
// modern-homelab-brief-s6a1-two-host-rollout.md). They live in the deploy job
// result; a retry of a failed rollout receives the failed job's record from
// the orchestrator (never from the request) and resumes at the first
// unfinished phase. Every carried phase is checked again on the node before
// it is skipped, and every attempt signs and installs a new lease.
const (
	// ModernRolloutField is the deploy job result's record of the phases.
	ModernRolloutField = "modern_rollout"
	// ModernRolloutResumeField carries, in a retry's payload, the record of
	// the failed rollout the retry replaces.
	ModernRolloutResumeField = "modern_rollout_resume"

	modernRolloutVersion = "homelab.modern-rollout/v1"
)

// The phases in their order. home is 5.1 step 3 with the binding; member is
// step 4 (join, or the plan update of 4.3 when the member is already
// admitted), followed by the member's identity renewal; link is step 5;
// cloud_plan, the two Applies and verify are step 6. cloud_plan and verify
// always run: they are the proof that both nodes hold Home's plan and that
// the link works. cloud_apply always runs too: cloud_plan generates the Cloud's
// files again, and Verify accepts only an Apply of that generation.
const (
	modernPhaseHome       = "home"
	modernPhaseMember     = "member"
	modernPhaseRenewal    = "identity_renewal"
	modernPhaseLink       = "link"
	modernPhaseCloudPlan  = "cloud_plan"
	modernPhaseHomeApply  = "home_apply"
	modernPhaseCloudApply = "cloud_apply"
	modernPhaseVerify     = "verify"
)

// modernResumablePhases are the phases a retry may carry, in order. A retry
// carries the longest prefix the failed rollout completed.
var modernResumablePhases = []string{modernPhaseHome, modernPhaseMember, modernPhaseRenewal, modernPhaseLink, modernPhaseHomeApply}

// How the member phase ended.
const (
	// modernMemberJoined: the host joined in this rollout.
	modernMemberJoined = "joined"
	// modernMemberRejoined: the host had joined this exact admission in
	// an earlier rollout.
	modernMemberRejoined = "already_joined"
	// modernMemberUpdated: the host moved to this admission with the plan
	// update of 4.3.
	modernMemberUpdated = "updated"
)

// How the identity renewal ended.
const (
	// modernRenewalNotNeeded: the member joined in this rollout and has no
	// identity bundle yet.
	modernRenewalNotNeeded = "not_needed"
	// modernRenewalNotJoined: the member is admitted but the person has not
	// confirmed it at home yet (S6a2 runs the identity join).
	modernRenewalNotJoined = "not_joined"
	modernRenewalRenewed   = "renewed"
)

// Why a carried record was not resumed.
const (
	modernResumeOtherRollout = "other_rollout"
	modernResumeHomePlan     = "home_plan_changed"
)

// ModernRolloutBinding is the public part of the binding the record carries.
type ModernRolloutBinding struct {
	FabricRef    string `json:"fabric_ref"`
	BindingHash  string `json:"binding_hash"`
	StackID      string `json:"stack_id"`
	HomeNodeRef  string `json:"home_node_ref"`
	CloudNodeRef string `json:"cloud_node_ref"`
	HomeAddress  string `json:"home_address"`
	CloudAddress string `json:"cloud_address"`
}

// ModernRolloutCheckpoint is the record of one Modern rollout. It names only
// public facts: ids, hashes, addresses and phase names.
type ModernRolloutCheckpoint struct {
	Version         string `json:"version"`
	JobID           string `json:"job_id"`
	Release         string `json:"release"`
	ReleaseArchive  string `json:"release_archive_sha256"`
	ReleaseIndex    string `json:"release_index_sha256"`
	CandidateSHA256 string `json:"candidate_sha256"`
	// OperationsSHA256 is the digest of the Guard's operations executable in
	// the Inventory Home generated from. Both nodes refuse an Apply of a plan
	// that names another one, so a Guard update ends the resume.
	OperationsSHA256 string                `json:"operations_sha256,omitempty"`
	HomeAgentID      string                `json:"home_agent_id"`
	HomeServerID     string                `json:"home_server_id"`
	CloudAgentID     string                `json:"cloud_agent_id"`
	CloudServerID    string                `json:"cloud_server_id"`
	CloudAddress     string                `json:"cloud_address"`
	PlanHash         string                `json:"plan_hash,omitempty"`
	Binding          *ModernRolloutBinding `json:"binding,omitempty"`
	Member           string                `json:"member,omitempty"`
	IdentityRenewal  string                `json:"identity_renewal,omitempty"`
	HomeApplyStatus  string                `json:"home_apply_status,omitempty"`
	LeaseIssuedAt    string                `json:"lease_issued_at,omitempty"`
	LeaseNotAfter    string                `json:"lease_not_after,omitempty"`
	MemberIdentity   string                `json:"member_identity,omitempty"`
	// CertificateValidUntil and BundleExpiresAt are the windows of the member
	// evidence certificate and identity bundle this rollout issued (RFC
	// 3339); the link renewal (S7) renews both before they run out.
	CertificateValidUntil string `json:"certificate_valid_until,omitempty"`
	BundleExpiresAt       string `json:"bundle_expires_at,omitempty"`
	// CloudApplyJob is the job whose Cloud Apply this record's cloud_apply
	// stands for: this job once its Cloud Apply began.
	// Deletion reads the Cloud's Apply output from that job (S6b).
	CloudApplyJob string `json:"cloud_apply_job,omitempty"`
	// Retired names the retirements of a later change this rollout
	// finished ("<node>/<workload>"); a retry of the change skips them.
	Retired       []string `json:"retired,omitempty"`
	Completed     []string `json:"completed"`
	Current       string   `json:"current,omitempty"`
	ResumedFrom   string   `json:"resumed_from,omitempty"`
	ResumeRefused string   `json:"resume_refused,omitempty"`
}

func (record ModernRolloutCheckpoint) resultMap() map[string]interface{} {
	raw, err := json.Marshal(record)
	if err != nil {
		return nil
	}
	var result map[string]interface{}
	if json.Unmarshal(raw, &result) != nil {
		return nil
	}
	return result
}

// modernCheckpointFromValue decodes a carried record; nil when it is absent
// or not a record.
func modernCheckpointFromValue(value interface{}) *ModernRolloutCheckpoint {
	if value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var record ModernRolloutCheckpoint
	if json.Unmarshal(raw, &record) != nil || record.Version != modernRolloutVersion {
		return nil
	}
	return &record
}

// modernCandidateSHA256 is the digest of the candidate StackSpec Home is
// initialized with; a retry resumes only the same candidate.
func modernCandidateSHA256(candidate []byte) string {
	sum := sha256.Sum256(candidate)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// modernOperationsSHA256 is the operations executable digest of Home's channel
// in the rollout's Inventory; empty when it names none.
func modernOperationsSHA256(inventory []byte) string {
	var document struct {
		ExecutionChannels map[string]struct {
			NodeRef           string `json:"nodeRef"`
			OperationsProcess struct {
				ExecutableSHA256 string `json:"executableSha256"`
			} `json:"operationsProcess"`
		} `json:"executionChannels"`
	}
	if json.Unmarshal(inventory, &document) != nil {
		return ""
	}
	for _, channel := range document.ExecutionChannels {
		if channel.NodeRef == modernHomeNodeRef {
			return channel.OperationsProcess.ExecutableSHA256
		}
	}
	return ""
}

// modernAttempt is one Modern rollout's progress: its own record, published
// into the job result at every phase boundary, and the carried record of the
// failed rollout it resumes, if any.
type modernAttempt struct {
	mu      sync.Mutex
	record  ModernRolloutCheckpoint
	carried *ModernRolloutCheckpoint
	// rerun is set once a resumable phase runs again: every later phase runs
	// too.
	rerun   bool
	publish func(map[string]interface{})
}

// newModernAttempt starts the record of this rollout and admits the carried
// record only for the same rollout: the same release (version, archive and
// release index digests), candidate, operations executable, nodes and Cloud
// address, a complete binding and plan hash, and a home phase.
func newModernAttempt(jobID string, seam *modernRolloutSeam, release stackkitrelease.Release, candidate, inventory []byte) *modernAttempt {
	attempt := &modernAttempt{publish: seam.Publish, record: ModernRolloutCheckpoint{
		Version: modernRolloutVersion, JobID: jobID, Release: release.Receipt().Version,
		ReleaseArchive: release.Receipt().ArchiveSHA256, ReleaseIndex: release.Receipt().IndexSHA256,
		CandidateSHA256: modernCandidateSHA256(candidate), OperationsSHA256: modernOperationsSHA256(inventory),
		HomeAgentID: seam.Home.AgentID, HomeServerID: seam.Home.ServerID,
		CloudAgentID: seam.Cloud.AgentID, CloudServerID: seam.Cloud.ServerID, CloudAddress: seam.CloudAddress,
		Completed: []string{},
	}}
	if carried := seam.Resume; carried != nil {
		if modernCarriedRecordMatches(attempt.record, *carried) {
			attempt.carried = carried
			attempt.record.ResumedFrom = carried.JobID
		} else {
			attempt.record.ResumeRefused = modernResumeOtherRollout
		}
	}
	attempt.flush()
	return attempt
}

func modernCarriedRecordMatches(current, carried ModernRolloutCheckpoint) bool {
	binding := carried.Binding
	return carried.Version == modernRolloutVersion && strings.TrimSpace(carried.JobID) != "" && carried.JobID != current.JobID &&
		carried.Release == current.Release && carried.CandidateSHA256 == current.CandidateSHA256 &&
		carried.OperationsSHA256 == current.OperationsSHA256 &&
		// The same version names one published artifact; the digests prove it.
		current.ReleaseArchive != "" && current.ReleaseIndex != "" &&
		carried.ReleaseArchive == current.ReleaseArchive && carried.ReleaseIndex == current.ReleaseIndex &&
		carried.HomeAgentID == current.HomeAgentID && carried.HomeServerID == current.HomeServerID &&
		carried.CloudAgentID == current.CloudAgentID && carried.CloudServerID == current.CloudServerID &&
		carried.CloudAddress == current.CloudAddress &&
		resolvedPlanHashPattern.MatchString(carried.PlanHash) &&
		binding != nil && binding.FabricRef != "" && binding.BindingHash != "" && binding.StackID != "" &&
		binding.HomeNodeRef == modernHomeNodeRef && binding.CloudNodeRef == modernCloudNodeRef &&
		binding.HomeAddress != "" && binding.CloudAddress != "" &&
		firstModernResumable(carried.Completed) == modernPhaseHome
}

// firstModernResumable is the first resumable phase a record completed; a
// later change's retire phase comes before it.
func firstModernResumable(completed []string) string {
	for _, name := range completed {
		if slices.Contains(modernResumablePhases, name) {
			return name
		}
	}
	return ""
}

// federationBinding is the carried binding as the link phase holds it.
func (binding ModernRolloutBinding) federationBinding() FederationBinding {
	return FederationBinding{FabricRef: binding.FabricRef, BindingHash: binding.BindingHash, StackID: binding.StackID,
		HomeNodeRef: binding.HomeNodeRef, CloudNodeRef: binding.CloudNodeRef, HomeAddress: binding.HomeAddress, CloudAddress: binding.CloudAddress}
}

// modernBindingRecord is the public part of an issued binding.
func modernBindingRecord(binding FederationBinding) *ModernRolloutBinding {
	return &ModernRolloutBinding{FabricRef: binding.FabricRef, BindingHash: binding.BindingHash, StackID: binding.StackID,
		HomeNodeRef: binding.HomeNodeRef, CloudNodeRef: binding.CloudNodeRef, HomeAddress: binding.HomeAddress, CloudAddress: binding.CloudAddress}
}

// carries reports whether this attempt skips phase because the failed rollout
// completed it and every resumable phase before it.
func (a *modernAttempt) carries(phase string) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.carried == nil || a.rerun {
		return false
	}
	completed := slices.DeleteFunc(append([]string(nil), a.carried.Completed...), func(name string) bool {
		return !slices.Contains(modernResumablePhases, name)
	})
	for index, name := range modernResumablePhases {
		if index >= len(completed) || completed[index] != name {
			return false
		}
		if name == phase {
			return true
		}
	}
	return false
}

// refuseResume drops the carried record: the rollout runs every phase.
func (a *modernAttempt) refuseResume(reason string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.carried, a.record.ResumedFrom, a.record.ResumeRefused = nil, "", reason
	a.mu.Unlock()
	a.flush()
}

// begin marks phase as the one running now. A resumable phase that runs
// again ends the resume: every later phase runs too.
func (a *modernAttempt) begin(phase string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.record.Current = phase
	if slices.Contains(modernResumablePhases, phase) {
		a.rerun = true
	}
	a.mu.Unlock()
	a.flush()
}

// show marks phase as the one running now without ending the resume: a
// carried phase being checked, or the new lease of a carried link.
func (a *modernAttempt) show(phase string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.record.Current = phase
	a.mu.Unlock()
	a.flush()
}

// complete records phase as done in this attempt.
func (a *modernAttempt) complete(phase string, update func(*ModernRolloutCheckpoint)) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if update != nil {
		update(&a.record)
	}
	if !slices.Contains(a.record.Completed, phase) {
		a.record.Completed = append(a.record.Completed, phase)
	}
	a.mu.Unlock()
	a.flush()
}

// carry records a carried phase as done without running it, with the facts
// the failed rollout recorded for it.
func (a *modernAttempt) carry(phase string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	carried := a.carried
	a.mu.Unlock()
	if carried == nil {
		return
	}
	a.complete(phase, func(record *ModernRolloutCheckpoint) {
		switch phase {
		case modernPhaseHome:
			binding := *carried.Binding
			record.PlanHash, record.Binding = carried.PlanHash, &binding
		case modernPhaseMember:
			record.Member, record.CertificateValidUntil = carried.Member, carried.CertificateValidUntil
		case modernPhaseRenewal:
			record.IdentityRenewal, record.BundleExpiresAt = carried.IdentityRenewal, carried.BundleExpiresAt
		case modernPhaseHomeApply:
			record.HomeApplyStatus = carried.HomeApplyStatus
		}
	})
}

// note records facts on this attempt's record without completing a phase.
func (a *modernAttempt) note(update func(*ModernRolloutCheckpoint)) {
	if a == nil || update == nil {
		return
	}
	a.mu.Lock()
	update(&a.record)
	a.mu.Unlock()
	a.flush()
}

// truncate keeps only the completed phases before phase: a later check proved
// that phase's result wrong, so the next retry runs it again.
func (a *modernAttempt) truncate(phase string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if index := slices.Index(a.record.Completed, phase); index >= 0 {
		a.record.Completed = a.record.Completed[:index]
	}
	a.mu.Unlock()
	a.flush()
}

// reopen drops phase and every phase after it from the carried record, so
// this attempt runs them again: the node needs that work although the failed
// rollout finished it.
func (a *modernAttempt) reopen(phase string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.carried != nil {
		carried := *a.carried
		if index := slices.Index(carried.Completed, phase); index >= 0 {
			carried.Completed = append([]string(nil), carried.Completed[:index]...)
		}
		a.carried = &carried
	}
	a.mu.Unlock()
}

// carriedRecord is the record this attempt resumes; nil for a full rollout.
func (a *modernAttempt) carriedRecord() *ModernRolloutCheckpoint {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.carried
}

// snapshot is a copy of this attempt's record.
func (a *modernAttempt) snapshot() ModernRolloutCheckpoint {
	a.mu.Lock()
	defer a.mu.Unlock()
	record := a.record
	record.Completed = append([]string(nil), a.record.Completed...)
	return record
}

func (a *modernAttempt) flush() {
	if a == nil || a.publish == nil {
		return
	}
	a.publish(a.snapshot().resultMap())
}
