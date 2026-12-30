package jobs

import (
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
)

// AppliedReleaseResultField records, on a deploy result, the StackKits release
// the Apply command was addressed to: the server's own while Homelab withholds
// a newer one from it (AddressNodeStackKitRelease). A typed lifecycle result
// carries the node's own release report in "release" instead.
const AppliedReleaseResultField = "applied_stackkit_release"

func appliedReleaseResult(pin *agentpb.StackKitReleasePin) map[string]interface{} {
	return map[string]interface{}{
		"version": pin.GetVersion(), "archive_sha256": pin.GetArchiveSha256(), "release_index_sha256": pin.GetReleaseIndexSha256(),
	}
}

// Deploy sequences and runtime-convergence retries have their own command
// IDs. Preserve the successful attempt instead of reconstructing it from a job.
const appliedCommandResultField = "applied_stackkit_command_id"

// Applied-state reason codes (stack_applied_states.reason_code).
const (
	AppliedStateReasonLifecycleChange = "lifecycle_change_unverified"
	AppliedStateReasonChangeSetVerify = "lifecycle_change_verification_unavailable"
	AppliedStateReasonRolloutFailed   = "rollout_not_verified"
	AppliedStateReasonRolloutDegraded = "rollout_degraded"
	AppliedStateReasonDestroyed       = "kit_deployment_removed"
	AppliedStateReasonDriftDetected   = "drift_detected"
	AppliedStateReasonRelocatedInto   = "workloads_relocated_into"
)

// appliedStateMaxWorkloads is the per-node bound migration 210 enforces.
const appliedStateMaxWorkloads = 512

// Resolution of an applied workload against the use-case catalog of the
// release that applied it.
const (
	AppliedWorkloadResolved            = "catalog"
	AppliedWorkloadCatalogUnavailable  = "release_catalog_unavailable"
	AppliedWorkloadNotUseCase          = "not_a_use_case_workload"
	AppliedWorkloadAlternativeUnproved = "alternative_not_resolved"
)

// AppliedStateCatalog is the use-case catalog Homelab runs with and the
// archive digest of the pinned release it belongs to. It resolves workloads
// only of a result produced by exactly that release. Servers are the active
// servers of the job's deployment (AppliedStateActiveServers).
type AppliedStateCatalog struct {
	Servers []controlplane.ServerRuntime
	Catalog *stackkitrelease.UseCaseCatalog
	Release controlplane.AppliedRelease
}

func (catalog AppliedStateCatalog) matchesRelease(release controlplane.AppliedRelease) bool {
	return release.Version != "" && release.ArchiveSHA256 != "" && release.IndexSHA256 != "" &&
		release.Version == catalog.Release.Version && release.ArchiveSHA256 == catalog.Release.ArchiveSHA256 &&
		release.IndexSHA256 == catalog.Release.IndexSHA256
}

// AppliedStateChange is what one terminal job means for the applied-state
// records (platform-pi2zxk): at most one verification or confirmation of its
// own deployment, or invalidations of its deployment and of the deployments it
// moved workloads into. The observer fills Verification.ServerIDs.
type AppliedStateChange struct {
	Verification  *controlplane.AppliedStateVerification
	Invalidations []controlplane.AppliedStateInvalidation
	Confirmation  *controlplane.AppliedStateConfirmation
}

// appliedStateUnchangedOperations are the typed lifecycle operations that do
// not change which workloads and alternatives a node runs, or whether they
// run. Every other operation (apply, upgrade, rollback, remove,
// advanced_change_set, drift_reconcile, application_update, service start and
// stop, restore activation, address and network rebinds, ...) invalidates the
// record unless its own result carries a verified Apply summary. A new
// operation therefore invalidates by default.
var appliedStateUnchangedOperations = []string{
	StackKitLifecyclePlan, StackKitLifecycleGenerate, StackKitLifecycleVerify, StackKitLifecycleDriftDetect,
	StackKitLifecycleServiceLogs, StackKitLifecycleNetworkStatus, StackKitLifecycleBackupStatus,
	StackKitLifecycleServiceRestart,
	// monitoring_reconcile changes only the node's Uptime Kuma monitors, never a workload.
	StackKitLifecycleMonitoringReconcile,
	// application_setup changes settings inside an application, never which one runs.
	StackKitLifecycleApplicationSetup, StackKitLifecycleApplicationSetupPreview,
	StackKitLifecycleServicePilotLogSeed, StackKitLifecycleServicePilotLogClear,
	StackKitLifecycleBackupRun, StackKitLifecycleBackupConfigure, StackKitLifecycleBackupRestore,
	StackKitLifecycleBackupRestoreAbandon,
	StackKitLifecycleBackupTargetRecipient, StackKitLifecycleBackupTargetImport, StackKitLifecycleBackupTargetRebind,
	StackKitLifecycleRestoreDrill, StackKitLifecycleAdvancedTrustImport,
}

// AppliedStateUnchangedOperations returns the typed lifecycle operations a
// running job of which does not make the record "changing".
func AppliedStateUnchangedOperations() []string {
	return append([]string(nil), appliedStateUnchangedOperations...)
}

// AppliedStateUnchangedOutcomes are the operations and the refusals before any
// change that leave the record as it is (AppliedStateChangeForJob).
func AppliedStateUnchangedOutcomes() []string {
	return append(AppliedStateUnchangedOperations(), refusedBeforeChange...)
}

// appliedStateMutatingJobTypes change what a deployment runs outside the
// typed lifecycle job.
var appliedStateMutatingJobTypes = map[JobType]bool{
	JobTypeDeploy: true, JobTypeDestroy: true, JobTypeDriftResolve: true,
	JobTypeWorkloadRelocation: true, JobTypeSupportIONOSMemoryReplacement: true,
}

// AppliedStateChangeForJob classifies one terminal job. It reads only the
// job's own result: the record is written from a pinned StackKits result that
// carries a verified Apply summary, never from the saved spec. A job that
// cannot have changed a deployment (never started, dry run, an observation,
// a refusal before any change) changes nothing.
func AppliedStateChangeForJob(job JobSnapshot, catalog AppliedStateCatalog) (AppliedStateChange, bool) {
	tenantID := firstNonEmpty(stringFromInterface(job.Payload["tenant_id"]), stringFromInterface(job.Result["tenant_id"]))
	stackID := strings.TrimSpace(job.TargetID)
	if tenantID == "" || stackID == "" {
		return AppliedStateChange{}, false
	}
	observedAt := time.Now().UTC()
	if job.CompletedAt != nil && !job.CompletedAt.IsZero() {
		observedAt = job.CompletedAt.UTC()
	}
	invalidation := func(stack, nodeRef, operation, reason string, release controlplane.AppliedRelease) controlplane.AppliedStateInvalidation {
		return controlplane.AppliedStateInvalidation{
			TenantID: tenantID, StackID: stack, NodeRef: nodeRef, ReasonCode: reason, Release: release,
			SourceJobID: job.ID, SourceOperation: operation, ObservedAt: observedAt,
		}
	}
	invalidate := func(nodeRef, operation, reason string, release controlplane.AppliedRelease) (AppliedStateChange, bool) {
		return AppliedStateChange{Invalidations: []controlplane.AppliedStateInvalidation{
			invalidation(stackID, nodeRef, operation, reason, release),
		}}, true
	}
	verify := func(result map[string]interface{}, nodeRef, operation string, release controlplane.AppliedRelease, fromVerify bool) (AppliedStateChange, bool) {
		verification, ok := appliedStateVerification(job.ID, result, nodeRef, operation, release, catalog)
		if !ok {
			return AppliedStateChange{}, false
		}
		verification.TenantID, verification.StackID, verification.ObservedAt = tenantID, stackID, observedAt
		verification.FromVerify = fromVerify
		return AppliedStateChange{Verification: &verification}, true
	}
	switch job.Type {
	case JobTypeDriftCheck:
		if job.State != JobStateCompleted || job.StartedAt == nil {
			return AppliedStateChange{}, false
		}
		report := mapFromInterface(job.Result["drift_report"])
		hasDrift, known := report["has_drift"].(bool)
		status := stringFromInterface(job.Result["status"])
		switch {
		case status == string(DriftStatusDrifted) || stringFromInterface(report["status"]) == "drifted" || (known && hasDrift):
			return invalidate("", string(job.Type), AppliedStateReasonDriftDetected, controlplane.AppliedRelease{})
		case status == string(DriftStatusInSync) && known && appliedStateDriftClean(report):
			return AppliedStateChange{Confirmation: &controlplane.AppliedStateConfirmation{
				TenantID: tenantID, StackID: stackID, CheckedAt: job.StartedAt.UTC(),
			}}, true
		}
		return AppliedStateChange{}, false
	case JobTypeStackKitLifecycle:
		return appliedStateLifecycleChange(job, catalog.Servers, tenantID, stackID, invalidate, verify)
	}
	if !appliedStateMutatingJobTypes[job.Type] || job.StartedAt == nil {
		return AppliedStateChange{}, false
	}
	switch {
	case job.Type == JobTypeDestroy:
		return invalidate("", string(job.Type), AppliedStateReasonDestroyed, controlplane.AppliedRelease{})
	case job.Type == JobTypeWorkloadRelocation:
		// A relocation changes its own deployment and every deployment it
		// moves workloads into (its execution targets).
		change, _ := invalidate("", string(job.Type), AppliedStateReasonRolloutFailed, controlplane.AppliedRelease{})
		seen := map[string]bool{stackID: true}
		for _, target := range appliedStateList(job.Payload["execution_targets"]) {
			if other := stringFromInterface(mapFromInterface(target)["stack_id"]); other != "" && !seen[other] {
				seen[other] = true
				change.Invalidations = append(change.Invalidations,
					invalidation(other, "", string(job.Type), AppliedStateReasonRelocatedInto, controlplane.AppliedRelease{}))
			}
		}
		return change, true
	case job.Type != JobTypeDeploy || job.State != JobStateCompleted:
		return invalidate("", string(job.Type), AppliedStateReasonRolloutFailed, controlplane.AppliedRelease{})
	case len(appliedStateList(job.Result[DegradedComponentsResultField])) > 0:
		// A degraded rollout applied the core but not every component, and
		// the verified summary does not say which workload failed.
		return invalidate("", string(job.Type), AppliedStateReasonRolloutDegraded, controlplane.AppliedRelease{})
	}
	if change, ok := verify(job.Result, "", string(job.Type), appliedStateRelease(job.Result[AppliedReleaseResultField]), false); ok {
		return change, true
	}
	return invalidate("", string(job.Type), AppliedStateReasonRolloutFailed, controlplane.AppliedRelease{})
}

// appliedStateNodeRef is the StackSpec node a lifecycle job ran on. The job of
// a one-node kit names the server by its host name, while the result and the
// rollout's record name the kit's node; the record keeps one row per node, so
// both must use the node's name. A server that joined such a home has a node of
// its own, which its server record names. known is false when nothing says which
// row the job is about.
func appliedStateNodeRef(payload map[string]interface{}, servers []controlplane.ServerRuntime) (nodeRef string, known bool) {
	named := strings.TrimSpace(stringFromInterface(payload[nodeRefField]))
	kit := NormalizeStackKitRef(firstNonEmpty(stringFromInterface(payload[stackKitRecordKey]),
		stringFromInterface(payload["stackkit_catalog_ref"]), stringFromInterface(payload["catalog_ref"])))
	if named == "" || (isNodeBesideOthers(named) && kit != DefaultBasementKitRef && kit != DefaultCloudKitRef) {
		return named, true
	}
	agentID, joined := stringFromInterface(payload["agent_id"]), false
	for _, server := range servers {
		node := appliedStateServerNode(server)
		if agentID != "" && server.WorkerID == agentID && node != "" {
			return node, true
		}
		joined = joined || node == named
	}
	switch node, err := StackKitNodeRefForAgent(kit, named); {
	case joined:
		return named, true
	case len(servers) > 1:
		return named, false
	case err == nil:
		return node, true
	}
	// The job may not say its kit; the kits' node names are distinct.
	return named, kit == "" && isOnlyKitNode(named)
}

func appliedStateServerNode(server controlplane.ServerRuntime) string {
	return strings.TrimSpace(stringFromInterface(server.Metadata["spec_node_id"]))
}

// AppliedStateActiveServers are the servers that hold a deployment's nodes now.
func AppliedStateActiveServers(servers []controlplane.ServerRuntime, stackID string) []controlplane.ServerRuntime {
	var active []controlplane.ServerRuntime
	for _, server := range servers {
		if strings.TrimSpace(server.StackID) == stackID && server.DecommissionedAt == nil {
			active = append(active, server)
		}
	}
	return active
}

// AppliedStateChangeScope is the node StackChangeSince asks about. Jobs name
// the only server of a one-node kit by its host name, so there every job of the
// deployment counts; a node beside others has jobs that are not its own.
func AppliedStateChangeScope(nodeRef string, active []controlplane.ServerRuntime) string {
	if isNodeBesideOthers(nodeRef) || len(active) > 1 {
		return nodeRef
	}
	return ""
}

// appliedStateOnlyNode reports a result that covers the one node of a one-node
// kit in a deployment with one server.
func appliedStateOnlyNode(verification controlplane.AppliedStateVerification, active []controlplane.ServerRuntime) bool {
	only := verification.ScopeNodeRef
	for node := range verification.NodeWorkloads {
		if only != "" && node != only {
			return false
		}
		only = node
	}
	return len(active) == 1 && isOnlyKitNode(only)
}

func appliedStateLifecycleChange(
	job JobSnapshot,
	servers []controlplane.ServerRuntime,
	tenantID, stackID string,
	invalidate func(nodeRef, operation, reason string, release controlplane.AppliedRelease) (AppliedStateChange, bool),
	verify func(result map[string]interface{}, nodeRef, operation string, release controlplane.AppliedRelease, fromVerify bool) (AppliedStateChange, bool),
) (AppliedStateChange, bool) {
	operation := strings.ToLower(stringFromInterface(job.Payload["operation"]))
	nodeRef, known := appliedStateNodeRef(job.Payload, servers)
	if operation == "" || boolFromInterface(job.Payload["dry_run"]) {
		return AppliedStateChange{}, false
	}
	changed := nodeRef
	if !known {
		// Any row may be the changed one, so none stays verified.
		changed = ""
	}
	completed := job.State == JobStateCompleted && boolFromInterface(job.Result["success"])
	// The release the node ran this command with.
	release := appliedStateRelease(job.Result["release"])
	switch operation {
	case StackKitLifecycleVerify:
		// An online Verify proves the node's current Apply result against
		// its plan. It names its own release, not the one that applied, so it
		// only verifies a node whose recorded release is the same one.
		if !completed || nodeRef == "" || boolFromInterface(job.Payload["offline"]) || appliedStateVerifyOffline(job.Result) {
			return AppliedStateChange{}, false
		}
		return verify(job.Result, nodeRef, operation, release, true)
	case StackKitLifecycleDriftDetect:
		if !completed {
			return AppliedStateChange{}, false
		}
		report := mapFromInterface(job.Result["drift_report"])
		hasDrift, known := report["has_drift"].(bool)
		switch {
		case (known && hasDrift) || stringFromInterface(report["status"]) == "drifted":
			return invalidate(changed, operation, AppliedStateReasonDriftDetected, release)
		case known && job.StartedAt != nil && appliedStateDriftClean(report):
			return AppliedStateChange{Confirmation: &controlplane.AppliedStateConfirmation{
				TenantID: tenantID, StackID: stackID, NodeRef: nodeRef, CheckedAt: job.StartedAt.UTC(),
			}}, true
		}
		return AppliedStateChange{}, false
	}
	for _, unchanged := range appliedStateUnchangedOperations {
		if operation == unchanged {
			return AppliedStateChange{}, false
		}
	}
	if job.StartedAt == nil {
		return AppliedStateChange{}, false
	}
	if job.State == JobStateFailed && StackKitRefusedBeforeChange(stringFromInterface(job.Result["reason_code"])) {
		return AppliedStateChange{}, false
	}
	if operation == StackKitLifecycleHomeReach && HomeReachLeftHome(job.Result) {
		return AppliedStateChange{}, false
	}
	if operation == StackKitLifecycleApply && completed && known {
		if change, ok := verify(job.Result, nodeRef, operation, release, false); ok {
			return change, true
		}
	}
	if operation == StackKitLifecycleAdvancedChangeSet && completed {
		evidence := mapFromInterface(job.Result[advancedChangeSetVerificationField])
		verifiedNode := stringFromInterface(evidence["node_ref"])
		agentID := stringFromInterface(job.Payload["agent_id"])
		if verifiedNode != "" && (nodeRef == "" || nodeRef == verifiedNode) && agentID != "" {
			if change, ok := verify(evidence, verifiedNode, operation, release, false); ok {
				change.Verification.SourceAgentID = agentID
				return change, true
			}
		}
		return invalidate(changed, operation, AppliedStateReasonChangeSetVerify, release)
	}
	if operation == StackKitLifecycleUpgrade || operation == StackKitLifecycleRollback {
		// The node runs another release afterwards, or it is not known which.
		release = controlplane.AppliedRelease{}
	}
	return invalidate(changed, operation, AppliedStateReasonLifecycleChange, release)
}

// appliedStateDriftClean reads a drift report as clean only when it names no
// drift and its own status is neither drifted nor unknown.
func appliedStateDriftClean(report map[string]interface{}) bool {
	hasDrift, known := report["has_drift"].(bool)
	switch stringFromInterface(report["status"]) {
	case "", "drifted", "unknown":
		return false
	}
	return known && !hasDrift
}

func appliedStateRelease(value interface{}) controlplane.AppliedRelease {
	release := mapFromInterface(value)
	return controlplane.AppliedRelease{
		Version:       stringFromInterface(release["version"]),
		ArchiveSHA256: stringFromInterface(release["archive_sha256"]),
		IndexSHA256:   stringFromInterface(release["release_index_sha256"]),
	}
}

// appliedStateVerifyOffline reads the Verify report's own offline flag.
func appliedStateVerifyOffline(result map[string]interface{}) bool {
	data := mapFromInterface(mapFromInterface(result["command_result"])["data"])
	offline, ok := data["offline"].(bool)
	return !ok || offline
}

// appliedStateVerification projects the verified Apply summary of a result
// (stackkit.apply-result appliedWorkloads, the secret-free hash-bound
// projection the pinned CLI emits) into the record. A summary without its
// result hash is not a verified Apply.
func appliedStateVerification(jobID string, result map[string]interface{}, scopeNodeRef, operation string, release controlplane.AppliedRelease, catalog AppliedStateCatalog) (controlplane.AppliedStateVerification, bool) {
	apply := sanitizedStackKitApplySummary(result)
	resultHash := stringFromInterface(apply["resultHash"])
	// The evidence sanitizer drops a list it cannot keep whole (more than 128
	// entries), so a missing list is never read as "no workloads".
	appliedWorkloads, listed := apply["appliedWorkloads"].([]interface{})
	if resultHash == "" || !listed {
		return controlplane.AppliedStateVerification{}, false
	}
	if catalog.matchesRelease(release) {
		release.Edition = catalog.Release.Edition
	}
	verification := controlplane.AppliedStateVerification{
		ScopeNodeRef: scopeNodeRef, NodeWorkloads: map[string][]controlplane.AppliedWorkload{},
		Release: release, PlanHash: stringFromInterface(apply["planHash"]), ApplyResultHash: resultHash,
		SourceJobID: jobID, SourceOperation: operation,
		SourceCommandID: stringFromInterface(result[appliedCommandResultField]),
	}
	if at, err := time.Parse(time.RFC3339Nano, stringFromInterface(apply["appliedAt"])); err == nil {
		at = at.UTC()
		verification.AppliedAt = &at
	}
	resolve := appliedWorkloadResolver(catalog, release)
	type nodeWorkload struct{ node, workload string }
	modules := map[nodeWorkload]map[string]bool{}
	for _, item := range appliedWorkloads {
		workload := mapFromInterface(item)
		workloadRef := stringFromInterface(workload["workloadRef"])
		moduleRef, _, _ := strings.Cut(stringFromInterface(workload["requirementId"]), "/")
		if workloadRef == "" || moduleRef == "" {
			continue
		}
		for _, placement := range appliedStateList(workload["placements"]) {
			node := stringFromInterface(mapFromInterface(placement)["nodeRef"])
			if node == "" {
				continue
			}
			key := nodeWorkload{node, workloadRef}
			if modules[key] == nil {
				modules[key] = map[string]bool{}
			}
			modules[key][moduleRef] = true
		}
	}
	for key, set := range modules {
		refs := make([]string, 0, len(set))
		for ref := range set {
			refs = append(refs, ref)
		}
		sort.Strings(refs)
		entry := controlplane.AppliedWorkload{WorkloadRef: key.workload, ModuleRefs: refs, State: "applied"}
		entry.UseCase, entry.Alternative, entry.Resolution = resolve(key.workload, refs)
		verification.NodeWorkloads[key.node] = append(verification.NodeWorkloads[key.node], entry)
	}
	for node := range verification.NodeWorkloads {
		workloads := verification.NodeWorkloads[node]
		if len(workloads) > appliedStateMaxWorkloads {
			// Beyond the record's bound (migration 210) the node is not
			// recorded as verified; the caller invalidates instead.
			return controlplane.AppliedStateVerification{}, false
		}
		sort.Slice(workloads, func(i, j int) bool { return workloads[i].WorkloadRef < workloads[j].WorkloadRef })
	}
	if scopeNodeRef == "" && len(verification.NodeWorkloads) == 0 {
		return controlplane.AppliedStateVerification{}, false
	}
	verification.OnlyNode = appliedStateOnlyNode(verification, catalog.Servers)
	return verification, true
}

// appliedWorkloadResolver maps an applied workload to its use case and
// alternative with the catalog of the release that applied it: the workload
// is the use case's workloadRef or one of its add-on ids, and the alternative
// is the one whose modules contain every applied module. The catalog is used
// only when it belongs to the pinned release whose version and archive digest
// the result names; another release's catalog is never used.
func appliedWorkloadResolver(catalog AppliedStateCatalog, release controlplane.AppliedRelease) func(string, []string) (string, string, string) {
	same := catalog.Catalog != nil && catalog.matchesRelease(release) &&
		strings.TrimPrefix(strings.TrimSpace(catalog.Catalog.Release.Version), "v") == strings.TrimPrefix(strings.TrimSpace(release.Version), "v")
	return func(workloadRef string, moduleRefs []string) (string, string, string) {
		if !same {
			return "", "", AppliedWorkloadCatalogUnavailable
		}
		for _, useCase := range catalog.Catalog.UseCases {
			candidates := map[string][]stackkitrelease.UseCaseAlternative{}
			if useCase.WorkloadRef != "" {
				candidates[useCase.WorkloadRef] = useCase.Alternatives
			}
			for _, addOn := range useCase.AddOns {
				if addOn.ID != "" {
					candidates[addOn.ID] = addOn.Alternatives
				}
			}
			alternatives, ok := candidates[workloadRef]
			if !ok {
				continue
			}
			matched := ""
			for _, alternative := range alternatives {
				declared := map[string]bool{}
				for _, module := range alternative.Modules {
					declared[module.ID] = true
				}
				all := len(moduleRefs) > 0
				for _, ref := range moduleRefs {
					all = all && declared[ref]
				}
				if all {
					if matched != "" {
						return useCase.ID, "", AppliedWorkloadAlternativeUnproved
					}
					matched = alternative.ID
				}
			}
			if matched == "" {
				return useCase.ID, "", AppliedWorkloadAlternativeUnproved
			}
			return useCase.ID, matched, AppliedWorkloadResolved
		}
		return "", "", AppliedWorkloadNotUseCase
	}
}

// AppliedStateServerForNode names the server that holds nodeRef of a kit
// deployment now: the one active server of the deployment whose StackSpec
// node is nodeRef, or, when no server of it names a node, its only active
// server. It returns "" when that is not exactly one server.
func AppliedStateServerForNode(servers []controlplane.ServerRuntime, stackID, nodeRef string) string {
	var named, unnamed []string
	for _, server := range servers {
		if strings.TrimSpace(server.StackID) != stackID || server.DecommissionedAt != nil {
			continue
		}
		switch spec := strings.TrimSpace(stringFromInterface(server.Metadata["spec_node_id"])); {
		case spec == "":
			unnamed = append(unnamed, server.ID)
		case spec == nodeRef:
			named = append(named, server.ID)
		default:
			named = append(named, "")
		}
	}
	matches := []string{}
	for _, id := range named {
		if id != "" {
			matches = append(matches, id)
		}
	}
	switch {
	case len(matches) == 1:
		return matches[0]
	case len(matches) == 0 && len(named) == 0 && len(unnamed) == 1:
		return unnamed[0]
	}
	return ""
}

func appliedStateList(value interface{}) []interface{} {
	list, _ := value.([]interface{})
	return list
}
