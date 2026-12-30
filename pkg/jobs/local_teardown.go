package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/stackkits/pkg/workloadremoval"
)

const (
	LocalStackKitTeardownAuthorityResultField = "local_stackkit_teardown_authority"
	LocalStackKitRemovalEvidenceResultField   = "local_stackkit_removal_evidence"
	localStackKitTeardownAuthorityVersion     = "homelab.local-stackkit-teardown-authority/v2"

	// RuntimeListenerPlanHashResultField names the result field in which a rollout records the
	// resolved plan hash of the port-claim generation it reserved.
	RuntimeListenerPlanHashResultField = "runtime_listener_plan_hash"
)

// LocalStackKitTeardownAuthority is the durable, secret-free correlation
// between one completed StackKits Apply and the workload removals required
// before Homelab may release host-port claims for that exact plan.
//
// PlanHash is the plan the Apply reports for the node it ran on; the removal evidence
// is bound to it. ResolvedPlanHash is the plan hash of the port-claim generation the same
// rollout reserved. The two are different hashes for a real rollout (the generation carries
// the resolved plan its listeners were derived from), so each is compared with its own
// counterpart. When a rollout recorded no generation hash, the generation must carry PlanHash.
type LocalStackKitTeardownAuthority struct {
	SchemaVersion        string                                 `json:"schema_version"`
	KitDeploymentID      string                                 `json:"kit_deployment_id"`
	StackKitInstanceID   string                                 `json:"stackkit_instance_id"`
	TenantID             string                                 `json:"tenant_id"`
	OwnerID              string                                 `json:"owner_id"`
	StackKit             string                                 `json:"stackkit"`
	PlanHash             string                                 `json:"plan_hash"`
	ResolvedPlanHash     string                                 `json:"resolved_plan_hash,omitempty"`
	AppliedRequestDigest string                                 `json:"applied_request_digest"`
	Servers              []LocalStackKitTeardownServerAuthority `json:"servers"`
	// SpecPath is the StackSpec the rollout applied (the bound spec after an
	// address bind). Removal resolves that same document, or the node would
	// compare its plan with another intent (binding_mismatch at resolvedPlan).
	// Empty in an authority recorded before this field keeps the default.
	SpecPath string `json:"spec_path,omitempty"`
	// WorkingDirectory is the folder of the home on its server, from the
	// stack's binding. Empty names the folder Homelab installs into.
	WorkingDirectory string `json:"working_directory,omitempty"`
}

type LocalStackKitTeardownServerAuthority struct {
	ServerID  string                                   `json:"server_id"`
	AgentID   string                                   `json:"agent_id"`
	Workloads []LocalStackKitTeardownWorkloadAuthority `json:"workloads"`
}

type LocalStackKitTeardownWorkloadAuthority struct {
	WorkloadRef         string   `json:"workload_ref"`
	RequirementID       string   `json:"requirement_id"`
	InstanceRef         string   `json:"instance_ref"`
	RuntimeOwnerRef     string   `json:"runtime_owner_ref"`
	SiteRef             string   `json:"site_ref"`
	NodeRef             string   `json:"node_ref"`
	ExecutionChannelRef string   `json:"execution_channel_ref"`
	ArtifactDigests     []string `json:"artifact_digests"`
}

type LocalStackKitTeardownNodeBinding struct {
	NodeRef  string
	ServerID string
	AgentID  string
}

func BuildLocalStackKitTeardownAuthority(kitDeploymentID, stackKitInstanceID, tenantID, ownerID string, runtimeSummary map[string]any, snapshot portinventory.TeardownSnapshot, bindings []LocalStackKitTeardownNodeBinding) (LocalStackKitTeardownAuthority, error) {
	kitDeploymentID, stackKitInstanceID = strings.TrimSpace(kitDeploymentID), strings.TrimSpace(stackKitInstanceID)
	tenantID, ownerID = strings.TrimSpace(tenantID), strings.TrimSpace(ownerID)
	if err := portinventory.ValidateTeardownSnapshot(snapshot); err != nil || snapshot.KitDeploymentID != kitDeploymentID || snapshot.TenantID != tenantID || snapshot.OwnerSubjectID != ownerID {
		return LocalStackKitTeardownAuthority{}, errors.New("local StackKits teardown snapshot does not match the stack authority")
	}
	outputs := mapFromInterface(runtimeSummary[metadataKeyStackKitOutputs])
	apply := mapFromInterface(outputs["apply"])
	stackKit := strings.TrimSpace(stringFromInterface(runtimeSummary[metadataKeyStackKitCatalogRef]))
	servers, err := appliedWorkloadServers(apply["appliedWorkloads"], snapshot, bindings, stackKit)
	if err != nil {
		return LocalStackKitTeardownAuthority{}, err
	}
	authority := LocalStackKitTeardownAuthority{
		SchemaVersion:   localStackKitTeardownAuthorityVersion,
		KitDeploymentID: kitDeploymentID, StackKitInstanceID: stackKitInstanceID,
		TenantID: tenantID, OwnerID: ownerID,
		StackKit:             stackKit,
		PlanHash:             strings.TrimSpace(stringFromInterface(apply["planHash"])),
		ResolvedPlanHash:     strings.TrimSpace(stringFromInterface(runtimeSummary[RuntimeListenerPlanHashResultField])),
		AppliedRequestDigest: strings.TrimSpace(stringFromInterface(apply["appliedRequestDigest"])),
		Servers:              servers,
	}
	if err := authority.Validate(); err != nil {
		return LocalStackKitTeardownAuthority{}, err
	}
	return authority, nil
}

func DecodeLocalStackKitTeardownAuthority(value any) (LocalStackKitTeardownAuthority, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return LocalStackKitTeardownAuthority{}, fmt.Errorf("encode local StackKits teardown authority: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var authority LocalStackKitTeardownAuthority
	if err := decoder.Decode(&authority); err != nil {
		return LocalStackKitTeardownAuthority{}, fmt.Errorf("decode local StackKits teardown authority: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return LocalStackKitTeardownAuthority{}, errors.New("local StackKits teardown authority contains trailing data")
	}
	if err := authority.Validate(); err != nil {
		return LocalStackKitTeardownAuthority{}, err
	}
	return authority, nil
}

func (authority LocalStackKitTeardownAuthority) Validate() error {
	for _, value := range []string{
		authority.KitDeploymentID, authority.StackKitInstanceID, authority.TenantID,
		authority.OwnerID, authority.StackKit,
	} {
		if value == "" || value != strings.TrimSpace(value) {
			return errors.New("local StackKits teardown authority identity is incomplete")
		}
	}
	if authority.SchemaVersion != localStackKitTeardownAuthorityVersion ||
		!resolvedPlanHashPattern.MatchString(authority.PlanHash) ||
		(authority.ResolvedPlanHash != "" && !resolvedPlanHashPattern.MatchString(authority.ResolvedPlanHash)) ||
		!resolvedPlanHashPattern.MatchString(authority.AppliedRequestDigest) || len(authority.Servers) == 0 {
		return errors.New("local StackKits teardown authority Apply identity is invalid")
	}
	previousServer := ""
	seenPlacements := map[string]struct{}{}
	for _, server := range authority.Servers {
		if server.ServerID == "" || server.AgentID == "" || server.ServerID != strings.TrimSpace(server.ServerID) ||
			server.AgentID != strings.TrimSpace(server.AgentID) || server.ServerID <= previousServer || len(server.Workloads) == 0 {
			return errors.New("local StackKits teardown authority server partitions are not canonical")
		}
		previousServer = server.ServerID
		previousWorkload := ""
		for _, workload := range server.Workloads {
			key, err := validateLocalTeardownWorkload(workload)
			if err != nil || key <= previousWorkload {
				return errors.New("local StackKits teardown authority workloads are not canonical")
			}
			if _, duplicate := seenPlacements[key]; duplicate {
				return errors.New("local StackKits teardown authority repeats a workload placement")
			}
			seenPlacements[key] = struct{}{}
			previousWorkload = key
		}
	}
	return nil
}

func validateLocalTeardownWorkload(workload LocalStackKitTeardownWorkloadAuthority) (string, error) {
	for _, value := range []string{workload.WorkloadRef, workload.RequirementID, workload.InstanceRef, workload.RuntimeOwnerRef,
		workload.SiteRef, workload.NodeRef, workload.ExecutionChannelRef} {
		if value == "" || value != strings.TrimSpace(value) {
			return "", errors.New("local StackKits teardown workload identity is incomplete")
		}
	}
	if workload.WorkloadRef != strings.ToLower(workload.WorkloadRef) || len(workload.ArtifactDigests) == 0 || !sort.StringsAreSorted(workload.ArtifactDigests) {
		return "", errors.New("local StackKits teardown workload identity is invalid")
	}
	for index, digest := range workload.ArtifactDigests {
		if !resolvedPlanHashPattern.MatchString(digest) || (index > 0 && digest == workload.ArtifactDigests[index-1]) {
			return "", errors.New("local StackKits teardown workload artifacts are invalid")
		}
	}
	return strings.Join([]string{workload.WorkloadRef, workload.RequirementID, workload.InstanceRef, workload.NodeRef}, "\x00"), nil
}

func appliedWorkloadServers(value any, snapshot portinventory.TeardownSnapshot, bindings []LocalStackKitTeardownNodeBinding, stackKit string) ([]LocalStackKitTeardownServerAuthority, error) {
	items, ok := value.([]interface{})
	if !ok || len(items) == 0 {
		return nil, ErrLocalTeardownNoAppliedWorkloads
	}
	byNode := make(map[string]LocalStackKitTeardownNodeBinding, len(bindings))
	for _, binding := range bindings {
		binding.NodeRef = strings.TrimSpace(binding.NodeRef)
		binding.ServerID = strings.TrimSpace(binding.ServerID)
		binding.AgentID = strings.TrimSpace(binding.AgentID)
		if binding.NodeRef == "" || binding.ServerID == "" || binding.AgentID == "" {
			return nil, errors.New("local StackKits teardown node binding is incomplete")
		}
		if existing, duplicate := byNode[binding.NodeRef]; duplicate && existing != binding {
			return nil, errors.New("local StackKits teardown node binding is ambiguous")
		}
		byNode[binding.NodeRef] = binding
	}
	for _, generation := range snapshot.Generations {
		for _, nodeRef := range generation.NodeRefs {
			binding, exists := byNode[nodeRef]
			if !exists || binding.ServerID != generation.ServerID {
				return nil, errors.New("local StackKits teardown snapshot has no exact node/server custody")
			}
		}
	}
	servers := map[string]*LocalStackKitTeardownServerAuthority{}
	for _, item := range items {
		workload := mapFromInterface(item)
		base := LocalStackKitTeardownWorkloadAuthority{
			WorkloadRef: strings.TrimSpace(stringFromInterface(workload["workloadRef"])), RequirementID: strings.TrimSpace(stringFromInterface(workload["requirementId"])),
			InstanceRef: strings.TrimSpace(stringFromInterface(workload["instanceRef"])), RuntimeOwnerRef: strings.TrimSpace(stringFromInterface(workload["runtimeOwnerRef"])),
		}
		artifacts, artifactErr := appliedWorkloadArtifacts(workload["artifacts"])
		placements, placementErr := appliedWorkloadPlacements(workload["placements"], stackKit)
		if artifactErr != nil || placementErr != nil || len(artifacts) == 0 || len(placements) == 0 {
			return nil, errors.New("local StackKits teardown authority has an invalid applied workload")
		}
		for _, placement := range placements {
			binding, exists := byNode[placement.NodeRef]
			if !exists {
				return nil, errors.New("local StackKits teardown workload has no exact node custody")
			}
			partition := servers[binding.ServerID]
			if partition == nil {
				partition = &LocalStackKitTeardownServerAuthority{ServerID: binding.ServerID, AgentID: binding.AgentID}
				servers[binding.ServerID] = partition
			} else if partition.AgentID != binding.AgentID {
				return nil, errors.New("local StackKits teardown server has ambiguous agent custody")
			}
			candidate := base
			candidate.SiteRef, candidate.NodeRef, candidate.ExecutionChannelRef = placement.SiteRef, placement.NodeRef, placement.ExecutionChannelRef
			candidate.ArtifactDigests = append([]string(nil), artifacts...)
			partition.Workloads = append(partition.Workloads, candidate)
		}
	}
	result := make([]LocalStackKitTeardownServerAuthority, 0, len(servers))
	for _, server := range servers {
		sort.Slice(server.Workloads, func(i, j int) bool {
			left, _ := validateLocalTeardownWorkload(server.Workloads[i])
			right, _ := validateLocalTeardownWorkload(server.Workloads[j])
			return left < right
		})
		result = append(result, *server)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ServerID < result[j].ServerID })
	return result, nil
}

func appliedWorkloadArtifacts(value any) ([]string, error) {
	items, ok := value.([]interface{})
	if !ok || len(items) == 0 {
		return nil, errors.New("applied workload has no artifacts")
	}
	digests := make([]string, 0, len(items))
	for _, item := range items {
		digest := strings.TrimSpace(stringFromInterface(mapFromInterface(item)["digest"]))
		if !resolvedPlanHashPattern.MatchString(digest) {
			return nil, errors.New("applied workload has an invalid artifact digest")
		}
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for index := 1; index < len(digests); index++ {
		if digests[index] == digests[index-1] {
			return nil, errors.New("applied workload repeats an artifact digest")
		}
	}
	return digests, nil
}

// appliedWorkloadPlacements reads the placements of one applied workload. StackKits
// reports an execution channel only for nodes behind an external host binding
// (the field is omitted otherwise), so a node the stack's own agent applied locally
// carries none. Its channel is then the one Homelab named when it dispatched the
// Apply: the kit's exact local execution binding, accepted only when the placement's
// Site and node are exactly that binding's. A channel the output does name is kept as
// reported, and a placement that matches no binding stays refused.
func appliedWorkloadPlacements(value any, stackKit string) ([]localExecutionBinding, error) {
	items, ok := value.([]interface{})
	if !ok || len(items) == 0 {
		return nil, errors.New("applied workload has no placements")
	}
	placements := make([]localExecutionBinding, 0, len(items))
	for _, item := range items {
		mapped := mapFromInterface(item)
		placement := localExecutionBinding{
			SiteRef: strings.TrimSpace(stringFromInterface(mapped["siteRef"])), NodeRef: strings.TrimSpace(stringFromInterface(mapped["nodeRef"])),
			ExecutionChannelRef: strings.TrimSpace(stringFromInterface(mapped["executionChannelRef"])),
		}
		if placement.SiteRef == "" || placement.NodeRef == "" {
			return nil, errors.New("applied workload has an incomplete placement")
		}
		if placement.ExecutionChannelRef == "" {
			local, err := localExecutionBindingForNode(stackKit, placement.NodeRef)
			if err != nil || local.SiteRef != placement.SiteRef || local.NodeRef != placement.NodeRef || local.ExecutionChannelRef == "" {
				return nil, errors.New("applied workload has an incomplete placement")
			}
			placement.ExecutionChannelRef = local.ExecutionChannelRef
		}
		placements = append(placements, placement)
	}
	sort.Slice(placements, func(i, j int) bool {
		return strings.Join([]string{placements[i].SiteRef, placements[i].NodeRef, placements[i].ExecutionChannelRef}, "\x00") <
			strings.Join([]string{placements[j].SiteRef, placements[j].NodeRef, placements[j].ExecutionChannelRef}, "\x00")
	})
	for index := 1; index < len(placements); index++ {
		if placements[index] == placements[index-1] {
			return nil, errors.New("applied workload repeats a placement")
		}
	}
	return placements, nil
}

func removeLocalStackKitWorkloads(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, snapshot portinventory.TeardownSnapshot) error {
	if cfg == nil || cfg.StackKitCommander == nil {
		return errors.New("typed StackKits dispatcher is not configured for local teardown")
	}
	if _, err := boundLocalStackKitTeardownAuthority(job, snapshot); err != nil {
		return err
	}
	release, err := TargetStackKitReleaseForStack(ctx, snapshot.TenantID, snapshot.KitDeploymentID)
	if err != nil {
		return fmt.Errorf("resolve pinned StackKits release for local teardown: %w", err)
	}
	if release == nil {
		return errors.New("pinned StackKits release is missing for local teardown")
	}
	return removeLocalStackKitWorkloadsWithRelease(ctx, cfg, job, q, snapshot, *release)
}

func removeLocalStackKitWorkloadsWithRelease(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, snapshot portinventory.TeardownSnapshot, release stackkitrelease.Release) error {
	if cfg == nil || cfg.StackKitCommander == nil {
		return errors.New("typed StackKits dispatcher is not configured for local teardown")
	}
	authority, err := boundLocalStackKitTeardownAuthority(job, snapshot)
	if err != nil {
		return err
	}
	// A server the owner confirmed gone has no node to remove from: its
	// custody ends through the offline removal evidence, so it is neither
	// dispatched to nor expected in the persisted removal evidence.
	if offline := offlineRemovalServerIDs(job); len(offline) > 0 {
		reachable := make([]LocalStackKitTeardownServerAuthority, 0, len(authority.Servers))
		for _, server := range authority.Servers {
			if _, gone := offline[server.ServerID]; !gone {
				reachable = append(reachable, server)
			}
		}
		authority.Servers = reachable
		recordHomeAddressOfGoneServers(job)
	}
	if err := withdrawHomeAddresses(ctx, cfg, job, authority.Servers, snapshot.TenantID, release); err != nil {
		return err
	}
	return removeTeardownWorkloads(ctx, cfg, job, q, authority, release, LocalStackKitRemovalEvidenceResultField, job.ID)
}

// removeTeardownWorkloads removes every workload of one Apply authority on its
// nodes and records StackKits' removal evidence in evidenceField. Each server's
// part of the authority is first bound to the Apply the server holds now
// (currentTeardownAuthority). A job that already holds that evidence only
// validates it. Command ids are <commandPrefix>-applied-<n> and
// <commandPrefix>-remove-<n>.
func removeTeardownWorkloads(ctx context.Context, cfg *ProvisionConfig, job *Job, q *Queue, authority LocalStackKitTeardownAuthority, release stackkitrelease.Release, evidenceField, commandPrefix string) error {
	if persisted, exists := job.Snapshot().Result[evidenceField]; exists {
		return validatePersistedLocalRemovalEvidence(job, authority, persisted)
	}
	current := make([]LocalStackKitTeardownAuthority, 0, len(authority.Servers))
	for index, server := range authority.Servers {
		bound, err := currentTeardownAuthority(ctx, cfg, job, authority.onServer(server), release, fmt.Sprintf("%s-applied-%d", commandPrefix, index+1))
		if err != nil {
			return err
		}
		current = append(current, bound)
	}
	// Stored before the first removal: a process that dies during the removals
	// keeps the Apply their evidence is bound to.
	if q != nil {
		if syncer := q.executionSnapshotSyncer(); syncer != nil {
			if err := syncer(ctx, job.Snapshot()); err != nil {
				return fmt.Errorf("store the Apply the servers hold before their removal: %w", err)
			}
		}
	}
	evidenceSet := make([]interface{}, 0)
	commandIndex := 0
	for _, authority := range current {
		server := authority.Servers[0]
		for _, workload := range localTeardownRemovalOrder(server.Workloads) {
			commandIndex++
			request, err := NormalizeStackKitLifecycleRequest(StackKitLifecycleRequest{
				StackID: authority.KitDeploymentID, StackKitInstanceID: authority.StackKitInstanceID,
				TenantID: authority.TenantID, OwnerID: authority.OwnerID, AgentID: server.AgentID,
				Operation: StackKitLifecycleRemove, OwnerApproved: true, StackKit: authority.StackKit,
				NodeRef: workload.NodeRef, WorkloadRef: workload.WorkloadRef, SpecPath: authority.SpecPath,
				WorkingDirectory: authority.WorkingDirectory,
			})
			if err != nil {
				return err
			}
			command, err := stackKitLifecycleCommand(fmt.Sprintf("%s-remove-%d", commandPrefix, commandIndex), request, release)
			if err != nil {
				return err
			}
			command.LocalSiteRef, command.LocalNodeRef, command.LocalExecutionChannelRef = workload.SiteRef, workload.NodeRef, workload.ExecutionChannelRef
			result, err := sendStackKitCommandBoundedForTenant(ctx, cfg.StackKitCommander, authority.TenantID, server.AgentID, command)
			if err != nil {
				return fmt.Errorf("typed StackKits remove dispatch failed: %w", err)
			}
			if result == nil || !result.Success {
				diagnosis := inspectLocalRemovalBinding(ctx, cfg.StackKitCommander, request, release, command.CommandId, authority.PlanHash, result)
				return recordLocalStackKitRemovalFailure(job, command.CommandId, server, workload, result, diagnosis)
			}
			normalized, err := normalizeStackKitLifecycleResult(request, result)
			if err != nil {
				return err
			}
			persisted := mapFromInterface(normalized["removal_evidence"])
			data, err := json.Marshal(persisted)
			if err != nil {
				return err
			}
			evidence, err := workloadremoval.ParseEvidence(data)
			if err != nil {
				return err
			}
			if !localRemovalEvidenceMatches(authority, workload, evidence) {
				return errors.New("StackKits removal evidence does not match the durable Apply authority")
			}
			evidenceSet = append(evidenceSet, persisted)
		}
	}
	job.mutateResult(func(result map[string]interface{}) {
		result[evidenceField] = evidenceSet
	})
	return nil
}

func validatePersistedLocalRemovalEvidence(job *Job, authority LocalStackKitTeardownAuthority, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode durable StackKits removal evidence: %w", err)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("decode durable StackKits removal evidence: %w", err)
	}
	type placement struct {
		authority LocalStackKitTeardownAuthority
		workload  LocalStackKitTeardownWorkloadAuthority
	}
	expected := make(map[string]placement)
	for _, server := range authority.Servers {
		bound := authority.onServer(server)
		if stored, ok, err := storedTeardownAuthority(job, bound); err != nil {
			return err
		} else if ok {
			bound = stored
		}
		for _, workload := range bound.Servers[0].Workloads {
			expected[localTeardownWorkloadKey(workload)] = placement{authority: bound, workload: workload}
		}
	}
	if len(entries) != len(expected) {
		return errors.New("durable StackKits removal evidence does not cover every workload placement")
	}
	for _, entry := range entries {
		evidence, err := workloadremoval.ParseEvidence(entry)
		if err != nil {
			return fmt.Errorf("validate durable StackKits removal evidence: %w", err)
		}
		key := strings.Join([]string{evidence.Authority.WorkloadRef, evidence.Authority.RequirementID, evidence.Authority.InstanceRef, evidence.Authority.NodeRef}, "\x00")
		removed, exists := expected[key]
		if !exists || !localRemovalEvidenceMatches(removed.authority, removed.workload, evidence) {
			return errors.New("durable StackKits removal evidence does not match the Apply authority")
		}
		delete(expected, key)
	}
	if len(expected) != 0 {
		return errors.New("durable StackKits removal evidence is incomplete")
	}
	return nil
}

func localTeardownWorkloadKey(workload LocalStackKitTeardownWorkloadAuthority) string {
	return strings.Join([]string{workload.WorkloadRef, workload.RequirementID, workload.InstanceRef, workload.NodeRef}, "\x00")
}

func localRemovalEvidenceMatches(authority LocalStackKitTeardownAuthority, workload LocalStackKitTeardownWorkloadAuthority, evidence workloadremoval.Evidence) bool {
	if evidence.Authority.PlanHash != authority.PlanHash || evidence.Authority.AppliedRequestDigest != authority.AppliedRequestDigest ||
		evidence.Authority.WorkloadRef != workload.WorkloadRef || evidence.Authority.RequirementID != workload.RequirementID ||
		evidence.Authority.InstanceRef != workload.InstanceRef || evidence.Authority.RuntimeOwnerRef != workload.RuntimeOwnerRef ||
		evidence.Authority.SiteRef != workload.SiteRef || evidence.Authority.NodeRef != workload.NodeRef ||
		evidence.Authority.ExecutionChannelRef != workload.ExecutionChannelRef {
		return false
	}
	for _, digest := range workload.ArtifactDigests {
		if evidence.Authority.ArtifactDigest == digest {
			return true
		}
	}
	return false
}

func boundLocalStackKitTeardownAuthority(job *Job, snapshot portinventory.TeardownSnapshot) (LocalStackKitTeardownAuthority, error) {
	if job == nil {
		return LocalStackKitTeardownAuthority{}, errors.New("local StackKits teardown job is missing")
	}
	rawAuthority, ok := job.Snapshot().Result[LocalStackKitTeardownAuthorityResultField]
	if !ok {
		return LocalStackKitTeardownAuthority{}, errors.New("durable local StackKits teardown authority is missing")
	}
	authority, err := DecodeLocalStackKitTeardownAuthority(rawAuthority)
	if err != nil {
		return LocalStackKitTeardownAuthority{}, err
	}
	if authority.KitDeploymentID != job.TargetID || authority.TenantID != payloadString(job.Payload, tenantIDField) ||
		authority.OwnerID != payloadString(job.Payload, "owner_id") {
		return LocalStackKitTeardownAuthority{}, errors.New("local StackKits teardown authority does not match the destroy job")
	}
	servers := make(map[string]LocalStackKitTeardownServerAuthority, len(authority.Servers))
	for _, server := range authority.Servers {
		servers[server.ServerID] = server
	}
	generationPlanHash := authority.PlanHash
	if authority.ResolvedPlanHash != "" {
		generationPlanHash = authority.ResolvedPlanHash
	}
	offline := offlineRemovalServerIDs(job)
	for _, generation := range snapshot.Generations {
		if _, gone := offline[generation.ServerID]; gone {
			continue
		}
		server, exists := servers[generation.ServerID]
		if generation.ResolvedPlanHash != generationPlanHash || !exists {
			return LocalStackKitTeardownAuthority{}, errors.New("local StackKits teardown authority does not cover every port-claim generation")
		}
		for _, nodeRef := range generation.NodeRefs {
			covered := false
			for _, workload := range server.Workloads {
				if workload.NodeRef == nodeRef {
					covered = true
					break
				}
			}
			if !covered {
				return LocalStackKitTeardownAuthority{}, errors.New("local StackKits teardown authority does not cover every port-claim node")
			}
		}
	}
	return authority, nil
}

// LocalStackKitRemovalFailureResultField holds what the node reported when a
// StackKits remove of one workload failed, so the cause is on the destroy job
// and not only in the node's own log.
const LocalStackKitRemovalFailureResultField = "local_stackkit_removal_failure"

// localRemovalStderrBound caps the node stderr recorded on the destroy job: the
// head and the tail of it, because a CLI names its refusal first and its last
// error at the end.
const localRemovalStderrBound = 1024

// localRemovalStderrBriefBound caps the share of it that rides in the error text.
const localRemovalStderrBriefBound = 256

// recordLocalStackKitRemovalFailure stores the exit code and the bounded,
// redacted stderr of a failed node-side remove on the destroy job and returns
// the error that names them. Redaction runs on the whole text before it is
// cut, so a secret straddling the cut is never half shown. A binding-mismatch
// refusal also carries the node's current PLAN binding (diagnosis).
func recordLocalStackKitRemovalFailure(job *Job, commandID string, server LocalStackKitTeardownServerAuthority, workload LocalStackKitTeardownWorkloadAuthority, result *agentpb.StackKitResult, diagnosis map[string]interface{}) error {
	exitCode, stderr := int32(-1), ""
	if result != nil {
		exitCode, stderr = result.ExitCode, boundedRedactedNodeStderr(result.Stderr, localRemovalStderrBound)
	}
	failure := map[string]interface{}{
		"workload_ref": workload.WorkloadRef,
		"node_ref":     workload.NodeRef,
		"server_id":    server.ServerID,
		"command_id":   commandID,
		"exit_code":    exitCode,
		"stderr":       stderr,
		"result_seen":  result != nil,
	}
	if diagnosis != nil {
		failure[localRemovalCurrentPlanField] = diagnosis
	}
	job.mutateResult(func(jobResult map[string]interface{}) {
		jobResult[LocalStackKitRemovalFailureResultField] = failure
	})
	message := fmt.Sprintf("StackKits remove failed for workload %q (exit code %d)", workload.WorkloadRef, exitCode)
	if brief := boundedRedactedNodeStderr(stderr, localRemovalStderrBriefBound); brief != "" {
		message += ": " + brief
	}
	return errors.New(message)
}

func boundedRedactedNodeStderr(stderr string, bound int) string {
	text := strings.ToValidUTF8(strings.TrimSpace(secrets.Redact(stderr)), "")
	if len(text) <= 2*bound {
		return text
	}
	head := strings.ToValidUTF8(text[:bound], "")
	tail := strings.ToValidUTF8(text[len(text)-bound:], "")
	return head + "\n...[truncated]...\n" + tail
}

// localTeardownRemovalOrder keeps the canonical authority order but removes the
// core workload of the server last: StackKits refuses to remove the core while
// another stackkit-* workload still runs on the node. A Modern Homelab has the
// Basement core at Home and the Cloud core on its Cloud server.
func localTeardownRemovalOrder(workloads []LocalStackKitTeardownWorkloadAuthority) []LocalStackKitTeardownWorkloadAuthority {
	ordered := make([]LocalStackKitTeardownWorkloadAuthority, 0, len(workloads))
	var last []LocalStackKitTeardownWorkloadAuthority
	for _, workload := range workloads {
		if workload.WorkloadRef == "basement-core" || workload.WorkloadRef == "cloud-core" {
			last = append(last, workload)
			continue
		}
		ordered = append(ordered, workload)
	}
	return append(ordered, last...)
}
