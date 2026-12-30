package jobs

import (
	"fmt"
	"strings"
)

// localExecutionBinding is the Site/node/channel triple one kit's owner runs.
//
// Homelab sent the basement triple for every kit, so a cloud-kit rollout
// named a binding its own plan does not contain and StackKits rejected it. The
// values mirror each kit's authoring.standaloneOwner in the StackKits CUE
// authority -- basement-kit/stackfile.cue:212-214 and
// cloud-kit/stackfile.cue:200-204 -- and the site and node are cross-checked
// against the resolved plan at dispatch, so drift surfaces instead of applying
// silently. An unknown kit fails closed rather than inheriting basement.
type localExecutionBinding struct {
	SiteRef             string
	NodeRef             string
	ExecutionChannelRef string
}

// cloudSiteRef names the cloud site of a kit, not the provider that hosts it.
const cloudSiteRef = "cloud"

// localExecutionBindings lists each kit's nodes. The first entry is the
// authority node the managed rollout runs on. A one-node kit has no other
// choice, so its binding never depends on the agent's hostname. A multi-node kit
// binds the exact node its addressed agent owns and refuses anything else.
//
// modern-homelab mirrors modern-homelab/stackfile.cue (standaloneOwner for
// home-main, the cloud-edge node) and the StackKits modern-two-host fixture
// (`local-<node>` channels). Advanced Mode is Homelab-only, so Homelab
// dispatches each node's phases to the agent that owns the node.
var localExecutionBindings = map[string][]localExecutionBinding{
	DefaultBasementKitRef: {{SiteRef: homeSiteRef, NodeRef: "main", ExecutionChannelRef: "local-home-main"}},
	DefaultCloudKitRef:    {{SiteRef: cloudSiteRef, NodeRef: "cloud-main", ExecutionChannelRef: "host-channel-cloud-main"}},
	ModernHomelabStackKit: {
		{SiteRef: homeSiteRef, NodeRef: "home-main", ExecutionChannelRef: "local-home-main"},
		{SiteRef: cloudSiteRef, NodeRef: "cloud-edge", ExecutionChannelRef: "local-cloud-edge"},
	},
}

func localExecutionNodes(stackKit string) ([]localExecutionBinding, error) {
	nodes, ok := localExecutionBindings[strings.ToLower(strings.TrimSpace(stackKit))]
	if !ok {
		return nil, fmt.Errorf(
			"no local execution binding is known for StackKit %q; apply refuses an unnamed Site, node, and channel",
			stackKit,
		)
	}
	return nodes, nil
}

// localExecutionBindingFor returns the kit's primary (authority) node binding.
func localExecutionBindingFor(stackKit string) (localExecutionBinding, error) {
	nodes, err := localExecutionNodes(stackKit)
	if err != nil {
		return localExecutionBinding{}, err
	}
	return nodes[0], nil
}

// localExecutionBindingForNode returns the binding of the node an agent owns.
// A multi-node kit fails closed for an empty or unknown node; a one-node kit
// returns its only binding.
func localExecutionBindingForNode(stackKit, nodeRef string) (localExecutionBinding, error) {
	nodes, err := localExecutionNodes(stackKit)
	if err != nil {
		return localExecutionBinding{}, err
	}
	if len(nodes) == 1 {
		return nodes[0], nil
	}
	nodeRef = strings.TrimSpace(nodeRef)
	for _, node := range nodes {
		if node.NodeRef == nodeRef {
			return node, nil
		}
	}
	return localExecutionBinding{}, fmt.Errorf(
		"StackKit %q is multi-node and the addressed agent owns no node of it (node %q); dispatch refuses an unbound node",
		stackKit, nodeRef,
	)
}

// StackKitNodeRefForAgent resolves the node of a kit that the agent known by
// hostname owns, by the rule dispatch uses (localExecutionBindingForNode): a
// one-node kit has one node whatever its host is called, a multi-node kit
// needs the host name to spell the node. A node it cannot resolve is refused.
func StackKitNodeRefForAgent(stackKit, hostname string) (string, error) {
	binding, err := localExecutionBindingForNode(stackKit, hostname)
	if err != nil {
		return "", err
	}
	return binding.NodeRef, nil
}

// RequireStackKitNode reports whether nodeRef is a node the kit can dispatch
// to. It is the admission form of localExecutionBindingForNode.
func RequireStackKitNode(stackKit, nodeRef string) error {
	_, err := localExecutionBindingForNode(stackKit, nodeRef)
	return err
}

// IsStackKitAuthorityNode reports whether nodeRef is the node whole-stack
// operations (drift) address: any node of a one-node kit, the authority node of
// a multi-node kit.
func IsStackKitAuthorityNode(stackKit, nodeRef string) bool {
	nodes, err := localExecutionNodes(stackKit)
	return err == nil && (len(nodes) == 1 || nodes[0].NodeRef == strings.TrimSpace(nodeRef))
}

// isOnlyKitNode reports whether nodeRef is the node of a one-node kit.
func isOnlyKitNode(nodeRef string) bool { return isKitNode(nodeRef, true) }

// isNodeBesideOthers reports whether nodeRef is a node of a multi-node kit.
func isNodeBesideOthers(nodeRef string) bool { return isKitNode(nodeRef, false) }

func isKitNode(nodeRef string, only bool) bool {
	for _, nodes := range localExecutionBindings {
		for _, node := range nodes {
			if node.NodeRef == nodeRef && (len(nodes) == 1) == only {
				return true
			}
		}
	}
	return false
}

// PrimaryStackKitNodeRef is the node the managed rollout agent owns.
func PrimaryStackKitNodeRef(stackKit string) string {
	binding, err := localExecutionBindingFor(stackKit)
	if err != nil {
		return ""
	}
	return binding.NodeRef
}
