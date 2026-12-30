package orchestrator

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
)

// stackIsModernHomelab reports the Modern Homelab kit. Other kits keep the
// lease command channel exactly as it is.
func stackIsModernHomelab(stack *orchestratorStack) bool {
	if stack == nil {
		return false
	}
	kit := strings.TrimSpace(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)))
	return strings.EqualFold(kit, modernHomelabKit)
}

// modernNodeBinding is the recorded agent and server of both Modern nodes.
type modernNodeBinding struct {
	HomeAgentID   string
	HomeServerID  string
	CloudAgentID  string
	CloudServerID string
}

func (b modernNodeBinding) complete() bool {
	homeAgent := strings.TrimSpace(b.HomeAgentID)
	homeServer := strings.TrimSpace(b.HomeServerID)
	cloudAgent := strings.TrimSpace(b.CloudAgentID)
	cloudServer := strings.TrimSpace(b.CloudServerID)
	return homeAgent != "" && homeServer != "" && cloudAgent != "" && cloudServer != "" &&
		homeAgent != cloudAgent && homeServer != cloudServer
}

func modernNodeBindingFromRecord(record map[string]any) modernNodeBinding {
	return modernNodeBinding{
		HomeAgentID:   strings.TrimSpace(stringFromAny(record["home_agent_id"])),
		HomeServerID:  strings.TrimSpace(stringFromAny(record["home_server_id"])),
		CloudAgentID:  strings.TrimSpace(stringFromAny(record["cloud_agent_id"])),
		CloudServerID: strings.TrimSpace(stringFromAny(record["cloud_server_id"])),
	}
}

func (o *Orchestrator) liveModernNodeBinding(ctx context.Context, stack *orchestratorStack) (modernNodeBinding, error) {
	home, homeErr := o.resolveStackKitNodeAgent(ctx, stack.tenantID, stack.ownerID, stack.id, jobs.ModernHomeNodeRef)
	if homeErr != nil {
		return modernNodeBinding{}, homeErr
	}
	cloud, cloudErr := o.resolveStackKitNodeAgent(ctx, stack.tenantID, stack.ownerID, stack.id, jobs.ModernCloudNodeRef)
	if cloudErr != nil {
		return modernNodeBinding{}, cloudErr
	}
	binding := modernNodeBinding{
		HomeAgentID: home.AgentID, HomeServerID: home.ServerID,
		CloudAgentID: cloud.AgentID, CloudServerID: cloud.ServerID,
	}
	if !binding.complete() {
		return modernNodeBinding{}, fmt.Errorf("%w: the modern nodes are not two distinct enrolled servers", ErrRolloutRetryInvalid)
	}
	return binding, nil
}

// modernRetryBinding prefers the source job's recorded nodes. A rollout that
// stopped before it wrote them is bound to the servers enrolled now.
func (o *Orchestrator) modernRetryBinding(ctx context.Context, stack *orchestratorStack, source *controlplane.Job) (modernNodeBinding, error) {
	if source != nil {
		if record, ok := providerIdentityMap(source.Result[jobs.ModernRolloutField]); ok {
			recorded := modernNodeBindingFromRecord(record)
			if recorded.complete() {
				return recorded, nil
			}
		}
	}
	return o.liveModernNodeBinding(ctx, stack)
}

func (o *Orchestrator) requireModernNodesStillBound(ctx context.Context, stack *orchestratorStack, recorded modernNodeBinding) error {
	live, err := o.liveModernNodeBinding(ctx, stack)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrRolloutRetryInvalid, err)
	}
	if live != recorded {
		return fmt.Errorf("%w: the recorded modern nodes are no longer the enrolled servers", ErrRolloutRetryInvalid)
	}
	return nil
}

func rolloutRetrySourceLeaseID(source controlplane.Job) string {
	for _, candidate := range []string{
		strings.TrimSpace(stringFromAny(source.Result[enrollmentResumeGenericLeaseField])),
		strings.TrimSpace(stringFromAny(source.Result["runtime_lease_id"])),
		strings.TrimSpace(stringFromAny(source.Result[rolloutRetryLeaseField])),
		strings.TrimSpace(stringFromAny(source.Payload["lease_id"])),
	} {
		if candidate != "" {
			return candidate
		}
	}
	return ""
}

// modernNodeRetryDecision says whether a Modern retry is bound to its nodes
// instead of a lease. A lease whose server is Home stays on the lease path.
// A lease of the Cloud server, or no lease at all, is bound to the nodes.
// discoveredLease is a Home lease the request omitted; the lease path uses it.
func (o *Orchestrator) modernNodeRetryDecision(ctx context.Context, stack *orchestratorStack, req RolloutRetryRequest, source *controlplane.Job) (takeNode bool, binding modernNodeBinding, discoveredLease string, err error) {
	if source == nil || !stackIsModernHomelab(stack) {
		return false, modernNodeBinding{}, "", nil
	}
	binding, bindErr := o.modernRetryBinding(ctx, stack, source)
	requestLease := strings.TrimSpace(req.LeaseID)
	lease := requestLease
	if lease == "" {
		lease = rolloutRetrySourceLeaseID(*source)
	}
	leaseServer := runtimeidentity.LeaseServerID(lease)
	known := bindErr == nil && binding.complete()
	if lease != "" && known && leaseServer == binding.HomeServerID {
		if requestLease == "" {
			return false, binding, lease, nil
		}
		return false, modernNodeBinding{}, "", nil
	}
	if lease != "" && !known {
		return false, modernNodeBinding{}, "", nil
	}
	if !known {
		return false, modernNodeBinding{}, "", fmt.Errorf("%w: a modern rollout without its own lease is bound to the recorded home and cloud servers", ErrRolloutRetryInvalid)
	}
	return true, binding, "", nil
}

// withdrawnFirstSetup: the owner took the approval back before anything was
// sent. They may start the setup again with a new one.
func withdrawnFirstSetup(jobType, state string, result map[string]any) bool {
	_, withdrawn := jobs.ApplicationConsentJobMarks(result)
	return withdrawn && strings.EqualFold(strings.TrimSpace(jobType), string(jobs.JobTypeDeploy)) &&
		canonicalEnrollmentJobState(state) == string(jobs.JobStateCancelled)
}

// retryableDeploy: a failed deploy, or a canceled one that is unfinished like
// it. Only its own retry may finish a canceled Modern change (the deploy
// refuses everything else).
func retryableDeploy(source controlplane.Job, stackID string) bool {
	if strings.TrimSpace(source.StackID) != strings.TrimSpace(stackID) ||
		strings.ToLower(strings.TrimSpace(source.Type)) != string(jobs.JobTypeDeploy) {
		return false
	}
	switch canonicalEnrollmentJobState(source.State) {
	case string(jobs.JobStateFailed):
		return true
	case string(jobs.JobStateCancelled):
		change, err := jobs.ModernChangeFromPayload(source.Payload)
		return (err == nil && change != nil) || withdrawnFirstSetup(source.Type, source.State, source.Result)
	}
	return false
}

func validateModernNodeRetrySource(source controlplane.Job, stackID string) error {
	if !retryableDeploy(source, stackID) {
		return fmt.Errorf("%w: source job is not a failed deploy for this stack", ErrRolloutRetryInvalid)
	}
	return nil
}

func exactModernNodeRetryKey(stackID, sourceJobID string, binding modernNodeBinding) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{
		strings.TrimSpace(stackID), strings.TrimSpace(sourceJobID), "modern-nodes",
		strings.TrimSpace(binding.HomeServerID), strings.TrimSpace(binding.HomeAgentID),
		strings.TrimSpace(binding.CloudServerID), strings.TrimSpace(binding.CloudAgentID),
	}, "\x00")))
	return fmt.Sprintf("rollout-retry-%x", sum[:16])
}

// withoutManagedLeaseChannel copies a managed payload without the lease that
// would own the command channel. Home stays the enrolled target.
func withoutManagedLeaseChannel(payload map[string]interface{}) map[string]interface{} {
	next := map[string]interface{}{}
	for key, value := range payload {
		next[key] = value
	}
	for _, key := range []string{
		runtimeFieldLeaseID,
		runtimeFieldLane,
		runtimeFieldConnectionMode,
		runtimeFieldProvisionMode,
		runtimeFieldOfferingID,
		runtimeFieldLeaseProvider,
		runtimeFieldProviderRegion,
		runtimeFieldSimProviderID,
		runtimeFieldDesiredState,
		runtimeFieldBillingCadence,
		"billing_mode",
		runtimeFieldSSHHost,
		runtimeFieldSSHUser,
		runtimeFieldSSHPort,
		runtimeFieldPrivateIP,
		stackKitRuntimePublicIP,
	} {
		delete(next, key)
	}
	return next
}

func distinctWorkerServers(workers []map[string]any) int {
	seen := map[string]struct{}{}
	for _, worker := range workers {
		serverID := strings.TrimSpace(stringFromAny(worker["server_id"]))
		if serverID == "" {
			continue
		}
		seen[serverID] = struct{}{}
	}
	return len(seen)
}

// pinModernHomeCommandChannel keeps a Modern rollout addressed to Home.
// A leased Cloud server is not the command channel and does not drop Home.
// When the selected lease is Home, the existing lease path is unchanged.
// skipNarrowing reports that the caller must not bind the channel to a lease.
func (o *Orchestrator) pinModernHomeCommandChannel(
	ctx context.Context,
	stack *orchestratorStack,
	workers []map[string]any,
	managed map[string]interface{},
	managedRuntimeOK bool,
) ([]map[string]any, map[string]interface{}, bool, error) {
	if !stackIsModernHomelab(stack) {
		return workers, managed, false, nil
	}
	home, homeErr := o.resolveStackKitNodeAgent(ctx, stack.tenantID, stack.ownerID, stack.id, jobs.ModernHomeNodeRef)
	homeKnown := homeErr == nil && strings.TrimSpace(home.AgentID) != "" && strings.TrimSpace(home.ServerID) != ""
	leaseID := strings.TrimSpace(stringFromAny(managed[runtimeFieldLeaseID]))
	leaseServer := runtimeidentity.LeaseServerID(leaseID)
	foreignLease := homeKnown && leaseServer != "" && leaseServer != strings.TrimSpace(home.ServerID)
	if payloadHasManagedRuntimeLease(managed) && !managedRuntimeOK && !foreignLease {
		return nil, nil, false, ErrNoAssignedWorkers
	}
	if foreignLease {
		managed = withoutManagedLeaseChannel(managed)
		managedRuntimeOK = false
	}
	if homeKnown && !managedRuntimeOK {
		selected := make([]map[string]any, 0, 1)
		for _, worker := range workers {
			if strings.TrimSpace(stringFromAny(worker["server_id"])) == strings.TrimSpace(home.ServerID) {
				selected = append(selected, worker)
			}
		}
		if len(selected) == 0 {
			return nil, nil, false, ErrNoAssignedWorkers
		}
		if managed == nil {
			managed = map[string]interface{}{}
		}
		managed["server_id"] = strings.TrimSpace(home.ServerID)
		managed["runtime_agent_id"] = strings.TrimSpace(home.AgentID)
		return selected, managed, true, nil
	}
	if !homeKnown && !managedRuntimeOK && distinctWorkerServers(workers) > 1 {
		return nil, nil, false, ErrNoAssignedWorkers
	}
	return workers, managed, false, nil
}
