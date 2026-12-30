package jobs

import (
	"context"
	"net/netip"
	"strings"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// StackKitNodeInventoryFacts carries the Guard-observed host facts of one
// enrolled node. Only observed, non-zero values are emitted into StackKits
// inventory.json so remote Fleet members that never locally probe themselves
// satisfy runtime admission without fabricating capacity.
type StackKitNodeInventoryFacts struct {
	Arch        string
	AMD64Level  int
	CPUCores    int
	RAMGB       int
	StorageGB   int
	SiteAddress string
}

func (f *StackKitNodeInventoryFacts) inventoryMap(siteKind string) map[string]any {
	if f == nil {
		return nil
	}
	out := map[string]any{}
	if arch := strings.TrimSpace(f.Arch); arch != "" {
		out["arch"] = arch
	}
	if f.AMD64Level >= 1 && f.AMD64Level <= 4 {
		out["amd64MicroarchitectureLevel"] = f.AMD64Level
	}
	if f.CPUCores > 0 {
		out["cpuCores"] = f.CPUCores
	}
	if f.RAMGB > 0 {
		out["ramGB"] = f.RAMGB
	}
	if f.StorageGB > 0 {
		out["storageGB"] = f.StorageGB
	}
	if addr := strings.TrimSpace(f.SiteAddress); addr != "" {
		out["siteAddress"] = addr
	}
	if len(out) == 0 {
		return nil
	}
	if kind := strings.TrimSpace(siteKind); kind != "" {
		out["observedSiteKind"] = kind
	}
	return out
}

// StackKitNodeAgent is the approved agent that owns one node of a stack: its
// server, the StackKit capabilities its Guard last reported (the stored
// heartbeat list), and the Guard-observed host inventory facts when available.
type StackKitNodeAgent struct {
	AgentID              string
	ServerID             string
	StackKitCapabilities []string
	Facts                *StackKitNodeInventoryFacts
}

// StackKitNodeAgentResolver resolves the enrolled agent that owns one node of a
// stack. Core binds each agent to the node its host name spells; a node with no
// approved agent, or with more than one, is an error and never a guess. A node
// without an approved agent returns an empty AgentID.
type StackKitNodeAgentResolver func(ctx context.Context, tenantID, ownerID, stackID, nodeRef string) (StackKitNodeAgent, error)

// StackKitServerPublicIPv4Resolver reads a tenant server's public IPv4 from
// its runtime record (ServerPublicIPv4); false when it has none.
type StackKitServerPublicIPv4Resolver func(ctx context.Context, tenantID, ownerID, serverID string) (netip.Addr, bool, error)

// FederationBindingRequest is what the binding issuer authors one inter-site
// link binding from.
type FederationBindingRequest struct {
	TenantID string
	StackID  string
	// SpecStackID is the committed StackSpec's stackId; the Home node's
	// requirement must name exactly it.
	SpecStackID      string
	Requirement      []byte
	StackKitsVersion string
	CandidateDigest  string
}

// FederationBinding is one issued binding with the public facts the link
// phase checks the nodes' results against.
type FederationBinding struct {
	JSON        []byte
	FabricRef   string
	BindingHash string
	// StackID is the binding's stackId (the committed StackSpec's), which
	// each statement and lease names.
	StackID string
	// HomeNodeRef and CloudNodeRef are the requirement's target nodes.
	HomeNodeRef, CloudNodeRef string
	// HomeAddress and CloudAddress are the stack's tunnel addresses, .1 and
	// .2 of one /30 inside 198.18.0.0/15.
	HomeAddress, CloudAddress string
}

// FederationBindingIssuer authors the opaque inter-site link binding Home
// adopts. It holds no link key: each node makes its own, and Homelab only
// relays the nodes' public statements and Home's lease between them.
type FederationBindingIssuer interface {
	Issue(context.Context, FederationBindingRequest) (FederationBinding, error)
}

// modernNode is one node of a Modern rollout, resolved before any command.
type modernNode struct {
	NodeRef  string
	AgentID  string
	ServerID string
	Facts    *StackKitNodeInventoryFacts
}

// modernRolloutSeam is set only by the managed Modern rollout. It is not an
// operator input and never travels in a job payload.
type modernRolloutSeam struct {
	Home, Cloud modernNode
	// CloudAddress is the Cloud server's public IPv4 Home's link points at.
	CloudAddress     string
	Issuer           FederationBindingIssuer
	StackKitsVersion string
	CandidateDigest  string
	// Resume is the record of the failed rollout this retry replaces, as the
	// orchestrator copied it from that validated job; nil for a new rollout.
	Resume *ModernRolloutCheckpoint
	// Publish writes this rollout's record into the job result.
	Publish func(map[string]interface{})
	// Persist writes the job, with this rollout's record, to the job store
	// before the member and link phases change a node (S6b).
	Persist func() error
	// Change is the later desired-state change this rollout carries out;
	// nil for the founding rollout.
	Change *ModernChange
	// attempt is this rollout's progress once the sequence started.
	attempt *modernAttempt
}

// modernCloudNode is the Cloud member after bring-up: its agent and the plan
// hash it computed from the Inventory Home admitted.
type modernCloudNode struct {
	request  StackKitLifecycleRequest
	node     modernNode
	planHash string
}

// modernHandoffStep dispatches one hand-off step on one node.
type modernHandoffStep func(node modernNode, request StackKitLifecycleRequest, name, ref, ref2 string, document []byte) (stackkitcommand.HandoffResult, error)
