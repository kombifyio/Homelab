package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/auth/relocation"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
)

// WorkloadRelocationInput names existing deployments only. Paths, node
// identities and source reachability are resolved from current authorities.
type WorkloadRelocationInput struct {
	// Engine is coolify (PaaS projects) or native (one installed use case or
	// one application, moved with the StackKits application transfer).
	Engine             string   `json:"engine,omitempty"`
	UseCase            string   `json:"use_case,omitempty"`
	Workloads          []string `json:"workloads,omitempty"`
	SourceStackID      string   `json:"source_stack_id"`
	SourceAgentID      string   `json:"source_agent_id"`
	DestinationStackID string   `json:"destination_stack_id"`
	DestinationAgentID string   `json:"destination_agent_id"`
	Projects           []string `json:"projects,omitempty"`
	ResourceUUIDs      []string `json:"resource_uuids,omitempty"`
	WalletItemID       string   `json:"wallet_item_id"`
	DomainSwitches     []string `json:"domain_switches,omitempty"`
}

func (o *Orchestrator) transferRelayAvailable() bool {
	if o == nil {
		return false
	}
	o.mu.RLock()
	relay := o.cfg.TransferRelay
	o.mu.RUnlock()
	return relay != nil && strings.TrimSpace(relay.BaseURL()) != ""
}

func (o *Orchestrator) relocationNode(ctx context.Context, tenant, owner, stackID, agentID string, resolveAddress, allowRelayFallback bool) (jobs.WorkloadRelocationNode, string, error) {
	node, stack, runtime, err := o.relocationNodeAuthority(ctx, tenant, owner, stackID, agentID)
	if err != nil || !resolveAddress {
		return node, "", err
	}
	host, _ := runtime.Metadata["host"].(map[string]any)
	ip, err := o.relocationObservedAddress(ctx, stack, runtime, host)
	if err != nil {
		return node, "", err
	}
	if !ip.IsValid() {
		if allowRelayFallback && o.transferRelayAvailable() {
			return node, "", nil
		}
		return node, "", fmt.Errorf("%w: current Guard source address is unavailable", ErrStackKitLifecycleUnavailable)
	}
	if allowRelayFallback && !jobs.IsDirectlyRoutablePublicIP(ip.String()) && o.transferRelayAvailable() {
		return node, "", nil
	}
	return node, ip.String(), nil
}

func (o *Orchestrator) relocationNodeAuthority(ctx context.Context, tenant, owner, stackID, agentID string) (jobs.WorkloadRelocationNode, *orchestratorStack, *controlplane.ServerRuntime, error) {
	var node jobs.WorkloadRelocationNode
	stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenant, OwnerID: owner})
	if err != nil {
		return node, nil, nil, err
	}
	if stack.tenantID != tenant || stack.ownerID != owner {
		return node, nil, nil, controlplane.ErrNotFound
	}
	if stackStringValue(stack, jobs.StackKitModeField) != jobs.StackKitModeAdvanced || stack.stackKitInstanceID == "" {
		return node, nil, nil, fmt.Errorf("%w: relocation requires an enrolled Advanced deployment", ErrStackKitLifecycleUnavailable)
	}
	if o.cfg.AdvancedIssuer == nil {
		return node, nil, nil, ErrStackKitLifecycleUnavailable
	}
	trust, err := o.cfg.AdvancedIssuer.TrustBindingFor(ctx, tenant, stackID)
	if err != nil || trust.StackID != stack.stackKitInstanceID || trust.OwnerRef == "" {
		return node, nil, nil, ErrStackKitLifecycleUnavailable
	}
	binding, err := o.admitStackKitLifecycleAgent(ctx, stack, agentID)
	if err != nil {
		return node, nil, nil, err
	}
	rollout := stackKitRolloutBinding(stack)
	if rollout.StackKit == "" || rollout.SpecPath == "" || binding.ServerID == "" {
		return node, nil, nil, ErrStackKitLifecycleUnavailable
	}
	store := o.canonicalServerRuntimeStore()
	if store == nil {
		return node, nil, nil, ErrStackKitLifecycleUnavailable
	}
	runtime, err := store.GetServerRuntime(ctx, tenant, binding.ServerID)
	if err != nil || runtime == nil || runtime.OwnerSubjectID != owner || runtime.StackID != stackID || runtime.WorkerID != binding.WorkerID || !serverRuntimeAllowsStackDeploy(stack, *runtime, time.Now().UTC()) {
		return node, nil, nil, ErrStackKitLifecycleUnavailable
	}
	if err := o.authorizeApplicationOperation(ctx, tenant, owner, runtime.ID); err != nil {
		return node, nil, nil, err
	}
	normalized := jobs.ApplyStackKitRolloutDefaults(jobs.StackKitLifecycleRequest{StackID: stackID, TenantID: tenant, OwnerID: owner, AgentID: binding.AgentID}, rollout, stackKitCatalogRef(stack))
	node = jobs.WorkloadRelocationNode{OwnerRef: trust.OwnerRef, StackID: stackID, StackKitInstanceID: stack.stackKitInstanceID, AgentID: binding.AgentID, NodeID: binding.NodeID, NodeRef: binding.NodeRef, StackKit: normalized.StackKit, StackName: normalized.StackName, WorkingDirectory: normalized.WorkingDirectory, SpecPath: normalized.SpecPath}
	if err := jobs.RequireStackKitNode(node.StackKit, node.NodeRef); err != nil {
		return node, nil, nil, err
	}
	return node, stack, runtime, nil
}

func (o *Orchestrator) relocationObservedAddress(ctx context.Context, stack *orchestratorStack, runtime *controlplane.ServerRuntime, host map[string]any) (netip.Addr, error) {
	ip, _ := netip.ParseAddr(strings.TrimSpace(stringFromAny(host["public_ip"])))
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsMulticast() {
		return netip.Addr{}, nil
	}
	if runtime.LeaseID != "" {
		lease, err := o.exactManagedRuntimeLeaseForStack(ctx, stack, runtime.LeaseID)
		if err != nil || lease == nil {
			return netip.Addr{}, ErrManagedRuntimeLeaseNotNativeActive
		}
		providerIP, err := netip.ParseAddr(lease.Metadata["runtime_public_ip"])
		if err != nil || providerIP != ip {
			return netip.Addr{}, fmt.Errorf("observed Guard address differs from current provider lease")
		}
	}
	return ip, nil
}

func (o *Orchestrator) WorkloadRelocationPublishes(ctx context.Context, tenant, owner string, input WorkloadRelocationInput) (bool, error) {
	hosts, err := relocation.PublicHosts(input.DomainSwitches)
	if err != nil || len(hosts) == 0 {
		return false, err
	}
	if _, _, err := o.relocationNode(ctx, tenant, owner, input.SourceStackID, input.SourceAgentID, false, false); err != nil {
		return false, err
	}
	_, stack, runtime, err := o.relocationNodeAuthority(ctx, tenant, owner, input.DestinationStackID, input.DestinationAgentID)
	if err != nil {
		return false, err
	}
	return o.relocationDestinationPublishes(ctx, stack, runtime, hosts)
}

func (o *Orchestrator) relocationDestinationPublishes(ctx context.Context, stack *orchestratorStack, runtime *controlplane.ServerRuntime, hosts []string) (bool, error) {
	host, _ := runtime.Metadata["host"].(map[string]any)
	ip, err := o.relocationObservedAddress(ctx, stack, runtime, host)
	if err != nil {
		return false, err
	}
	if runtime.LeaseID != "" && !ip.IsValid() {
		return false, fmt.Errorf("%w: destination provider address is unverified", ErrStackKitLifecycleUnavailable)
	}
	publicAddresses := map[netip.Addr]struct{}{}
	addAddress := func(address netip.Addr) {
		address = address.Unmap()
		if jobs.IsDirectlyRoutablePublicIP(address.String()) {
			publicAddresses[address] = struct{}{}
		}
	}
	addAddress(ip)
	switch observed := host["public_ips"].(type) {
	case []any:
		for _, raw := range observed {
			address, _ := netip.ParseAddr(stringFromAny(raw))
			addAddress(address)
		}
	case []string:
		for _, raw := range observed {
			address, _ := netip.ParseAddr(raw)
			addAddress(address)
		}
	}
	if len(publicAddresses) == 0 {
		privateIP, _ := netip.ParseAddr(strings.TrimSpace(stringFromAny(host["private_ip"])))
		if ip.IsValid() || (privateIP.IsGlobalUnicast() && !jobs.IsDirectlyRoutablePublicIP(privateIP.Unmap().String())) {
			return false, nil
		}
		return false, fmt.Errorf("%w: destination address is unverified", ErrStackKitLifecycleUnavailable)
	}
	publishes, err := relocation.Publishes(ctx, hosts, publicAddresses, net.DefaultResolver.LookupNetIP)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrStackKitLifecycleUnavailable, err)
	}
	return publishes, nil
}

func (o *Orchestrator) EnqueueWorkloadRelocation(ctx context.Context, tenant, owner, key string, input WorkloadRelocationInput, gatewayApprovalRequired bool) (string, error) {
	if o == nil || o.jobStore == nil || o.StackKitCommander() == nil {
		return "", ErrStackKitLifecycleUnavailable
	}
	if len(key) < 8 || len(key) > 128 || strings.TrimSpace(key) != key || strings.ContainsAny(key, "\r\n\x00") {
		return "", fmt.Errorf("one bounded Idempotency-Key is required")
	}
	intent, err := json.Marshal(struct {
		WorkloadRelocationInput
		OwnerApproved bool `json:"owner_approved"`
	}{WorkloadRelocationInput: input, OwnerApproved: true})
	if err != nil {
		return "", err
	}
	intentDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(intent))
	id := fmt.Sprintf("relocation-%x", sha256.Sum256([]byte(tenant+"\x00"+owner+"\x00"+key)))
	if existing, err := o.jobWithPayload(ctx, tenant, id); err == nil {
		if existing.Type != string(jobs.JobTypeWorkloadRelocation) || existing.StackID != input.SourceStackID || existing.Result["relocation_request_sha256"] != intentDigest || existing.Payload["owner_id"] != owner {
			return "", controlplane.ErrConflict
		}
		return id, nil // Never redispatch an uncertain or completed semantic move.
	} else if !errors.Is(err, controlplane.ErrNotFound) {
		return "", err
	}
	for _, stackID := range []string{input.SourceStackID, input.DestinationStackID} {
		stack, err := o.findStackForJob(ctx, stackID, ProvisionStackOptions{RequestContext: ctx, TenantID: tenant, OwnerID: owner})
		if err != nil {
			return "", err
		}
		if err := controlplane.RequireNoOpenChange(stack.config); err != nil {
			return "", err
		}
	}
	isNative := input.Engine == jobs.RelocationEngineNative
	if isNative && !jobs.NativeMoveCommandChannelSupported(o.StackKitCommander()) {
		// The move protocol needs the fenced, durable command channel
		// (APPLICATION-MOVE-UNWIND.md, section 5.3): refused before a job exists.
		return "", jobs.ErrNativeMoveCommandChannelUnfenced
	}
	if !jobs.RelocationCommandChannelFenced(o.StackKitCommander()) {
		// Neither resolve nor abort could settle this move later.
		return "", jobs.ErrRelocationCommandChannelUnfenced
	}
	source, address, err := o.relocationNode(ctx, tenant, owner, input.SourceStackID, input.SourceAgentID, true, isNative)
	if err != nil {
		return "", err
	}
	// A native move uses direct TCP:8124 when both nodes have directly routable
	// public IPs, and falls back to the encrypted HTTPS ciphertext relay when
	// either node sits behind NAT.
	destination, destinationAddress, err := o.relocationNode(ctx, tenant, owner, input.DestinationStackID, input.DestinationAgentID, isNative, isNative)
	if err != nil {
		return "", err
	}
	if isNative && source.StackID == destination.StackID {
		if err := o.admitModernRelocation(ctx, tenant, owner, &source, &destination); err != nil {
			return "", err
		}
	}
	if isNative && (!jobs.IsDirectlyRoutablePublicIP(address) || !jobs.IsDirectlyRoutablePublicIP(destinationAddress)) && !o.transferRelayAvailable() {
		return "", fmt.Errorf("%w: native relocation requires directly routable public IPs on both nodes or an active transfer relay", ErrStackKitLifecycleUnavailable)
	}
	req, err := jobs.NormalizeWorkloadRelocationRequest(jobs.WorkloadRelocationRequest{TenantID: tenant, OwnerID: owner, Engine: input.Engine, UseCase: input.UseCase, Workloads: input.Workloads, DestinationAddress: destinationAddress,
		Source: source, Destination: destination, Projects: input.Projects, ResourceUUIDs: input.ResourceUUIDs, SourceAddress: address, WalletItemID: input.WalletItemID, DomainSwitches: input.DomainSwitches, OwnerApproved: true})
	if err != nil {
		return "", err
	}
	if gatewayApprovalRequired {
		publishes, err := o.WorkloadRelocationPublishes(ctx, tenant, owner, input)
		if err != nil {
			return "", err
		}
		if err := relocation.RequireApproval(ctx, publishes); err != nil {
			return "", err
		}
	}
	payload, err := jobs.WorkloadRelocationPayload(req)
	if err != nil {
		return "", err
	}
	payload["tenant_id"], payload["owner_id"], payload["agent_id"] = tenant, owner, source.AgentID
	payload["execution_targets"] = []controlplane.ExecutionTarget{{StackID: source.StackID, AgentID: source.AgentID}, {StackID: destination.StackID, AgentID: destination.AgentID}}
	job := &jobs.Job{ID: id, Type: jobs.JobTypeWorkloadRelocation, TargetType: targetTypeStack, TargetID: source.StackID, TargetName: source.StackName, Payload: payload, Result: map[string]any{"relocation_request_sha256": intentDigest}, MaxAttempts: 1}
	jobs.CaptureJobAuthorization(ctx, job, tenant, owner)
	_, err = o.jobStore.CreateJob(ctx, controlplane.UpsertJobRequest{ID: id, TenantID: tenant, StackID: source.StackID, Type: string(job.Type), State: persistentStatePending, Payload: job.Payload, Result: job.Result, ScheduledFor: time.Now().UTC()})
	if err != nil {
		if existing, readErr := o.jobWithPayload(ctx, tenant, id); readErr == nil && existing.Type == string(jobs.JobTypeWorkloadRelocation) && existing.StackID == input.SourceStackID && existing.Result["relocation_request_sha256"] == intentDigest && existing.Payload["owner_id"] == owner {
			return id, nil
		}
		return "", err
	}
	if err := o.enqueueWithSync(job, tenant); err != nil {
		return "", err
	}
	return id, nil
}

func (o *Orchestrator) InspectWorkloadRelocation(ctx context.Context, tenant, owner, stackID, id string, resolve bool) (map[string]any, error) {
	return o.recoverWorkloadRelocation(ctx, tenant, owner, stackID, id, resolve, false)
}
func (o *Orchestrator) AbortWorkloadRelocation(ctx context.Context, tenant, owner, stackID, id string) (map[string]any, error) {
	return o.recoverWorkloadRelocation(ctx, tenant, owner, stackID, id, true, true)
}
func (o *Orchestrator) recoverWorkloadRelocation(ctx context.Context, tenant, owner, stackID, id string, resolve, abort bool) (map[string]any, error) {
	if o == nil || o.jobStore == nil {
		return nil, ErrStackKitLifecycleUnavailable
	}
	job, err := o.jobWithPayload(ctx, tenant, id)
	if err != nil {
		return nil, err
	}
	if job.Type != string(jobs.JobTypeWorkloadRelocation) || job.StackID != stackID || job.Payload["owner_id"] != owner {
		return nil, controlplane.ErrNotFound
	}
	var request jobs.WorkloadRelocationRequest
	raw, err := json.Marshal(job.Payload["workload_relocation"])
	if err != nil || json.Unmarshal(raw, &request) != nil {
		return nil, controlplane.ErrConflict
	}
	if request.TenantID != tenant || request.OwnerID != owner {
		return nil, controlplane.ErrNotFound
	}
	if request.Engine == jobs.RelocationEngineNative {
		// A native move reports its own durable outcome. It is never resumed
		// or repeated from here: each node resolves its side through its own
		// transfer journal.
		if resolve || abort {
			return nil, fmt.Errorf("%w: a native move resolves through its node transfer journals", controlplane.ErrConflict)
		}
		outcome, _ := job.Result["workload_relocation"].(map[string]any)
		return map[string]any{"job_id": id, "state": job.State, "engine": jobs.RelocationEngineNative, "workload_relocation": outcome, "source_retained": true, "resolved": false}, nil
	}
	// Reading a move, closing it and taking it back are part of no plan.
	ctx = middleware.WithStepWithoutPlan(ctx)
	for _, side := range []struct {
		node   jobs.WorkloadRelocationNode
		source bool
	}{{request.Source, true}, {request.Destination, false}} {
		current, _, err := o.relocationNode(ctx, tenant, owner, side.node.StackID, side.node.AgentID, side.source, false)
		if err != nil {
			return nil, err
		}
		if current.NodeID != side.node.NodeID || current.NodeRef != side.node.NodeRef || current.StackKitInstanceID != side.node.StackKitInstanceID || current.OwnerRef != side.node.OwnerRef || current.WorkingDirectory != side.node.WorkingDirectory || current.SpecPath != side.node.SpecPath {
			return nil, controlplane.ErrConflict
		}
	}
	outcome, ok := job.Result["workload_relocation"].(map[string]any)
	if !ok {
		return nil, controlplane.ErrConflict
	}
	plan, ok := outcome["plan_json"].(string)
	if !ok || plan == "" {
		return nil, fmt.Errorf("move has no admitted plan checkpoint")
	}
	if resolve && (job.State == "running" || (outcome["state"] != "transferring" && outcome["state"] != "destination_verification_required" && outcome["state"] != "transfer_receipt_incomplete" && outcome["state"] != "moved" && outcome["state"] != "aborted")) {
		return nil, controlplane.ErrConflict
	}
	if abort && outcome["state"] == "moved" {
		return nil, controlplane.ErrConflict
	}
	var recoveryStore controlplane.WorkloadRelocationResolutionStore
	var claimID string
	if resolve {
		var ok bool
		recoveryStore, ok = o.jobStore.(controlplane.WorkloadRelocationResolutionStore)
		if !ok {
			return nil, ErrStackKitLifecycleUnavailable
		}
		if !jobs.RelocationCommandChannelFenced(o.StackKitCommander()) {
			// Such a channel could deliver a command after the claim was lost:
			// refused before anything is claimed or sent.
			return nil, fmt.Errorf("%w: %w", ErrStackKitLifecycleUnavailable, agentcontrol.ErrExecutionFenceUnavailable)
		}
		claimID, err = recoveryStore.ClaimWorkloadRelocationRecovery(ctx, controlplane.WorkloadRelocationResolution{TenantID: tenant, OwnerID: owner, JobID: id, PlanSHA256: stringFromAny(outcome["plan_sha256"])})
		if err != nil {
			return nil, err
		}
		// Every command of this recovery is enqueued only while this one claim
		// holds the job.
		ctx = agentcontrol.WithExecutionFence(ctx, agentcontrol.ExecutionFence{TenantID: tenant, JobID: id, OwnerID: claimID})
		recoveryCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ctx = recoveryCtx
		done := make(chan struct{})
		defer close(done)
		go func() {
			ticker := time.NewTicker(25 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-recoveryCtx.Done():
					return
				case <-ticker.C:
					if err := recoveryStore.RenewWorkloadRelocationRecovery(recoveryCtx, tenant, id, claimID); err != nil {
						cancel()
						return
					}
				}
			}
		}()
		defer func() {
			cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = recoveryStore.FailWorkloadRelocationRecovery(cleanup, tenant, id, claimID, "Recovery did not reach a durable verified resolution; operation fence retained")
		}()
	}
	var proof map[string]any
	resolvedOutcome := "moved"
	if abort {
		if outcome["state"] == "moved" {
			return nil, controlplane.ErrConflict
		}
		proof, err = jobs.AbortWorkloadRelocation(ctx, o.StackKitCommander(), request, id, []byte(plan), stringFromAny(outcome["release_version"]), stringFromAny(outcome["release_archive_sha256"]))
		resolvedOutcome = "aborted"
	} else if outcome["state"] == "aborted" {
		proof, err = jobs.ReadbackAbortedWorkloadRelocation(ctx, o.StackKitCommander(), request, id, []byte(plan), stringFromAny(outcome["release_version"]), stringFromAny(outcome["release_archive_sha256"]))
		resolvedOutcome = "aborted"
	} else {
		proof, err = jobs.ReadbackWorkloadRelocation(ctx, o.StackKitCommander(), request, id, []byte(plan), stringFromAny(outcome["release_version"]), stringFromAny(outcome["release_archive_sha256"]))
	}
	if err != nil {
		return nil, err
	}
	if resolve {
		job, err = recoveryStore.ResolveWorkloadRelocation(ctx, controlplane.WorkloadRelocationResolution{TenantID: tenant, OwnerID: owner, JobID: id, PlanSHA256: stringFromAny(outcome["plan_sha256"]), Proof: proof, Outcome: resolvedOutcome, ClaimID: claimID, At: time.Now().UTC()})
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{"job_id": id, "state": job.State, "node_verification": proof, "source_retained": true, "resolved": resolve}, nil
}
