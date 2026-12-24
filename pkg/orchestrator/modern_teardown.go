package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// modernHomelabKit is the catalog slug of Modern Homelab.
const modernHomelabKit = "modern-homelab"

// ModernTeardownRefusal is a destroy admission refusal of a Modern Homelab:
// a Guard too old for the link steps, or a home server without an approved
// agent. Servers names the servers it is about.
type ModernTeardownRefusal struct {
	Code    string
	Servers []OfflineServerSummary
	Message string
}

func (e *ModernTeardownRefusal) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// modernTeardown is a Modern destroy's admission: its authority and the
// servers, beside those holding port claims, the owner may confirm gone.
type modernTeardown struct {
	authority jobs.ModernTeardownAuthority
	nodes     map[string]jobs.StackKitNodeAgent
}

// serverIDs are the bound servers of the stack's two nodes.
func (m *modernTeardown) serverIDs() []string {
	if m == nil {
		return nil
	}
	ids := make([]string, 0, 2)
	for _, node := range []jobs.ModernTeardownNode{m.authority.Home, m.authority.Cloud} {
		if node.Bound() {
			ids = append(ids, node.ServerID)
		}
	}
	return ids
}

// modernTeardownAdmission builds the Modern authority of a destroy. It is nil
// for every other kit and for a stack no Modern rollout ever started on (the
// deletion stays the local one). A stack with a Modern rollout record is
// refused, never deleted locally, while the link steps are unreleased
// (MinFederationLinkKeyRelease empty) or its pinned release cannot run them.
func (o *Orchestrator) modernTeardownAdmission(ctx context.Context, stack *orchestratorStack, snapshot portinventory.TeardownSnapshot) (*modernTeardown, error) {
	return o.modernTeardownAdmissionGate(ctx, stack, snapshot, stackkitcommand.MinFederationLinkKeyRelease != "")
}

// modernTeardownAdmissionGate is modernTeardownAdmission with the release
// state of the link steps as a parameter.
func (o *Orchestrator) modernTeardownAdmissionGate(ctx context.Context, stack *orchestratorStack, snapshot portinventory.TeardownSnapshot, linksReleased bool) (*modernTeardown, error) {
	kit := strings.TrimSpace(firstNonEmptyString(stackKitRolloutBinding(stack).StackKit, stackKitCatalogRef(stack)))
	if !strings.EqualFold(kit, modernHomelabKit) {
		return nil, nil
	}
	if o.jobStore == nil {
		return nil, errors.New("the job history of the Modern Homelab is not available")
	}
	history, err := o.jobStore.ListJobsByStack(ctx, stack.tenantID, stack.id, jobs.NoApplyJobScanLimit)
	if err != nil {
		return nil, fmt.Errorf("read the jobs of stack %s: %w", stack.id, err)
	}
	if len(history) >= jobs.NoApplyJobScanLimit {
		return nil, fmt.Errorf("the job history of the Modern Homelab is too long to find every link (%d jobs read)", len(history))
	}
	if !modernRolloutStarted(history) {
		return nil, nil
	}
	release, err := jobs.TargetStackKitReleaseForStack(ctx, stack.tenantID, stack.id)
	if err != nil {
		return nil, fmt.Errorf("resolve the pinned StackKits release of the Modern Homelab: %w", err)
	}
	if !linksReleased || release == nil || stackkitcommand.ModernLinkPreflight(release.Receipt().Version, nil) != nil {
		// A rollout reached the nodes, but the pinned release cannot remove
		// what it made: deleting locally would leave the cloud server's
		// access behind.
		return nil, &ModernTeardownRefusal{Code: stackkitcommand.LinkReasonStackKitsUnavailable,
			Message: "the StackKits release of this Modern Homelab cannot remove the connection between home and cloud; update StackKits on the homelab first"}
	}
	homeServerID, cloudServerID := jobs.ModernRolloutServers(history)
	nodes := map[string]jobs.StackKitNodeAgent{}
	resolved := map[string]jobs.ModernTeardownNode{}
	for _, nodeRef := range []string{jobs.ModernHomeNodeRef, jobs.ModernCloudNodeRef} {
		agent, err := o.resolveStackKitNodeAgent(ctx, stack.tenantID, stack.ownerID, stack.id, nodeRef)
		if err != nil {
			return nil, fmt.Errorf("resolve the Modern %s node: %w", nodeRef, err)
		}
		node := jobs.ModernTeardownNode{NodeRef: nodeRef}
		if agent.AgentID != "" && agent.ServerID != "" {
			node.ServerID, node.AgentID = agent.ServerID, agent.AgentID
			nodes[nodeRef] = agent
		} else {
			recorded := homeServerID
			if nodeRef == jobs.ModernCloudNodeRef {
				recorded = cloudServerID
			}
			retired, err := o.modernServerRetired(ctx, stack, recorded)
			if err != nil {
				return nil, err
			}
			if retired {
				node.ServerID, node.Retired = recorded, true
			}
		}
		resolved[nodeRef] = node
	}
	if home := resolved[jobs.ModernHomeNodeRef]; !home.Bound() && !home.Retired {
		return nil, &ModernTeardownRefusal{Code: stackkitcommand.LinkReasonNodeUnavailable,
			Message: "the home server of this Modern Homelab has no approved agent, so it cannot end the cloud server's access; connect it again, or remove it under Servers"}
	}
	bindings, err := o.localStackKitTeardownNodeBindings(ctx, stack, kit)
	if err != nil {
		return nil, fmt.Errorf("bind the Modern Homelab nodes: %w", err)
	}
	authority, err := jobs.NewModernTeardownAuthority(jobs.ModernTeardownInput{
		KitDeploymentID: stack.id, StackKitInstanceID: stack.stackKitInstanceID, TenantID: stack.tenantID, OwnerID: stack.ownerID,
		StackKit: kit, Home: resolved[jobs.ModernHomeNodeRef], Cloud: resolved[jobs.ModernCloudNodeRef],
		History: history, Snapshot: snapshot, Bindings: bindings,
	})
	if errors.Is(err, jobs.ErrModernTeardownNotNeeded) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("bind the Modern Homelab teardown: %w", err)
	}
	return &modernTeardown{authority: authority, nodes: nodes}, nil
}

// modernServerRetired reports a node's recorded server whose custody provably
// ended: retired after a confirmed absence, detached by its owner, being
// decommissioned, or no longer in the registry. A server that merely has no
// resolvable agent right now is not retired.
func (o *Orchestrator) modernServerRetired(ctx context.Context, stack *orchestratorStack, serverID string) (bool, error) {
	if serverID == "" || o.offlineServers == nil {
		return false, nil
	}
	server, err := o.offlineServers.GetServerRuntime(ctx, stack.tenantID, serverID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the Modern Homelab's server %s: %w", serverID, err)
	}
	if strings.TrimSpace(server.OwnerSubjectID) != stack.ownerID {
		return false, fmt.Errorf("server %s does not belong to the owner of stack %s", serverID, stack.id)
	}
	return serverCustodyEnded(*server), nil
}

// refuseUnremovableCloudApps refuses a deletion that cannot remove the apps of
// a Cloud that still answers: its Apply has no recorded result, so nobody
// knows what it installed, or Home, which signs every removal there, is gone.
// Claiming the apps removed would be false. A Cloud confirmed gone, retired or
// without its agent is left as it is and shown so.
func refuseUnremovableCloudApps(modern *modernTeardown, gone map[string]struct{}) error {
	if modern == nil || !modern.authority.Cloud.Bound() {
		return nil
	}
	if _, isGone := gone[modern.authority.Cloud.ServerID]; isGone {
		return nil
	}
	if !modern.authority.CloudApplyUnrecorded {
		_, homeGone := gone[modern.authority.Home.ServerID]
		if modern.authority.CloudWorkloads == nil || (modern.authority.Home.Bound() && !homeGone) {
			return nil
		}
		return &ModernTeardownRefusal{Code: stackkitcommand.LinkReasonNodeUnavailable,
			Message: "the home server is gone, and only it can sign the removal of the apps on the cloud server; restore the home server, or remove the cloud server under Servers and delete the homelab then (its apps stay on it)"}
	}
	return &ModernTeardownRefusal{Code: jobs.ModernReasonCloudApplyUnrecorded,
		Message: "the cloud server's last rollout never reported what it installed; run the rollout again, or remove the cloud server under Servers and delete the homelab then (its apps stay on it)"}
}

// modernRolloutStarted reports a stack with a Modern rollout record.
func modernRolloutStarted(history []controlplane.Job) bool {
	for index := range history {
		if history[index].Type == string(jobs.JobTypeDeploy) && history[index].Result[jobs.ModernRolloutField] != nil {
			return true
		}
	}
	return false
}

// refuseOutdatedGuards refuses the destroy when a server that will receive a
// link step runs a Guard without the link capabilities: older Guards get
// guard_update_required before anything changes.
func (o *Orchestrator) refuseOutdatedGuards(ctx context.Context, stack *orchestratorStack, modern *modernTeardown, gone map[string]struct{}) error {
	if modern == nil {
		return nil
	}
	release, err := jobs.TargetStackKitReleaseForStack(ctx, stack.tenantID, stack.id)
	if err != nil || release == nil {
		return fmt.Errorf("resolve the pinned StackKits release of the Modern Homelab: %w", err)
	}
	linkNodes := make([]stackkitcommand.ModernLinkNode, 0, 2)
	for nodeRef, agent := range modern.nodes {
		if _, isGone := gone[agent.ServerID]; isGone {
			continue
		}
		linkNodes = append(linkNodes, stackkitcommand.ModernLinkNode{NodeRef: nodeRef, ServerID: agent.ServerID, Capabilities: agent.StackKitCapabilities})
	}
	if len(linkNodes) == 0 {
		return nil
	}
	err = stackkitcommand.ModernLinkPreflight(release.Receipt().Version, linkNodes)
	var refusal *stackkitcommand.ModernLinkRefusal
	if !errors.As(err, &refusal) {
		return err
	}
	servers := make([]OfflineServerSummary, 0, len(refusal.Servers))
	now := o.now().UTC()
	for _, serverID := range refusal.Servers {
		summary := OfflineServerSummary{ID: serverID, Name: serverID}
		if o.offlineServers != nil {
			if server, readErr := o.offlineServers.GetServerRuntime(ctx, stack.tenantID, serverID); readErr == nil && server != nil {
				summary = summarizeOfflineServer(*server, now)
			}
		}
		servers = append(servers, summary)
	}
	return &ModernTeardownRefusal{Code: refusal.Reason, Servers: servers,
		Message: "update Guard on the named server before this Modern Homelab is deleted"}
}

// modernApplyRecorded reports a failed Modern rollout that recorded Home's
// Apply: Home holds that Apply's workloads although the rollout failed later
// (at the Cloud's Apply or at Verify).
func modernApplyRecorded(job *controlplane.Job) bool {
	if job.Type != string(jobs.JobTypeDeploy) || job.Result[jobs.ModernRolloutField] == nil ||
		!strings.EqualFold(strings.TrimSpace(job.State), string(jobs.JobStateFailed)) {
		return false
	}
	outputs, _ := job.Result[stackKitOutputKey].(map[string]any)
	apply, _ := outputs["apply"].(map[string]any)
	workloads, _ := apply["appliedWorkloads"].([]any)
	return len(workloads) > 0
}
