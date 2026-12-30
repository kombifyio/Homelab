package stackkitcommand

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// The inter-site link of a Modern Homelab (design
// docs/plans/modern-homelab-fabric-end-to-end.md, revision 5). Each node makes
// its own WireGuard link key; Homelab only relays the public statements and
// the lease Home signs between the two nodes, as closed hand-off steps through
// the pinned StackKits CLI. Homelab never draws, holds or seals a link key.
const (
	// FederationLinkCapability marks a Guard whose agent maps the link steps
	// below to their argv, collects their documents and facts, and no longer
	// knows the sealed-delivery steps link-import and link-bind. v4 enables
	// the link release gate (MinFederationLinkKeyRelease) so an older Guard
	// compiled with an empty gate (v3, guard-v0.63.14) gets guard_update_required
	// at preflight instead of refusing link-key-home mid-rollout.
	FederationLinkCapability = "stackkit.federation-link.v4"
	// MinFederationLinkKeyRelease is the lowest StackKits release whose CLI
	// the link step table is released against. While it is empty every link
	// step and every Modern rollout is refused before the first command. v0.69.14
	// is the first release that also keeps an app with its own secrets off the
	// Cloud member and removes a Modern app after a change of the server's
	// capacity (platform-zfxjx0.7, S8).
	MinFederationLinkKeyRelease = "v0.69.14"
	// FederationLinkListenPort is the one UDP port the Cloud side listens on
	// (StackKits nativehost.FederationLinkListenPort).
	FederationLinkListenPort = 51820
	// FederationLinkServicePort is the one TCP service the link admits, which
	// Home's statement names (StackKits nativehost.FederationLinkServicePort).
	FederationLinkServicePort = 18087
	// LinkKernelPendingApply is the lease install result of a node whose
	// kernel link is not up: its next Apply creates it from the lease.
	LinkKernelPendingApply = "pending-apply"

	HandoffLinkKeyHome      = "link-key-home"
	HandoffLinkKeyCloud     = "link-key-cloud"
	HandoffLinkBindHome     = "link-bind-home"
	HandoffLinkBindCloud    = "link-bind-cloud"
	HandoffLinkLeaseSign    = "link-lease-sign"
	HandoffLinkLeaseInstall = "link-lease-install"
	HandoffLinkRemove       = "link-remove"
	HandoffMemberRevoke     = "member-revoke"
	HandoffMemberUpdatePlan = "member-update-plan"

	// MemberEvidenceKeyRequestPath is the workspace file `fleet join` and
	// `fleet update-plan` write the member's evidence-key request to.
	MemberEvidenceKeyRequestPath = ".stackkit/fleet/member-evidence-key-request.json"
)

var (
	linkIPv4LiteralPattern = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){3}$`)
	linkFabricRefPattern   = regexp.MustCompile(`^federation-link-fabric://sha256/[0-9a-f]{64}$`)
	linkTunnelPrefix       = netip.MustParsePrefix("198.18.0.0/15")

	federationLinkSteps = []string{
		HandoffLinkKeyHome, HandoffLinkKeyCloud, HandoffLinkBindHome, HandoffLinkBindCloud, HandoffLinkLeaseSign,
		HandoffLinkLeaseInstall, HandoffLinkRemove, HandoffMemberRevoke, HandoffMemberUpdatePlan,
	}
)

func init() {
	handoffSteps = append(handoffSteps,
		HandoffStep{Name: HandoffLinkKeyHome, Authority: true, RefPattern: linkIPv4LiteralPattern, AuxPattern: linkIPv4LiteralPattern, ProducesDocument: true},
		HandoffStep{Name: HandoffLinkKeyCloud, ProducesDocument: true},
		HandoffStep{Name: HandoffLinkBindHome, Authority: true, RefPattern: linkIPv4LiteralPattern, NeedsDocument: true},
		HandoffStep{Name: HandoffLinkBindCloud, NeedsDocument: true},
		HandoffStep{Name: HandoffLinkLeaseSign, Authority: true, ProducesDocument: true},
		// Installed on Home, then on the Cloud; marked Authority=false.
		HandoffStep{Name: HandoffLinkLeaseInstall, NeedsDocument: true},
		// Runs on either node; marked Authority=false.
		HandoffStep{Name: HandoffLinkRemove, RefPattern: linkFabricRefPattern},
		HandoffStep{Name: HandoffMemberRevoke, Authority: true, RefPattern: handoffNodePattern},
		HandoffStep{Name: HandoffMemberUpdatePlan, NeedsDocument: true, ProducesDocument: true},
	)
}

// IsFederationLinkStep reports a step of the inter-site link table.
func IsFederationLinkStep(step string) bool {
	return slices.Contains(federationLinkSteps, step)
}

// federationLinkReleaseGate refuses every link step while gate is empty and
// below it otherwise. The table is released as a whole.
func federationLinkReleaseGate(gate, release string) error {
	if gate == "" {
		return errors.New("StackKit inter-site link steps are in no released StackKits yet")
	}
	if !ReleaseAtLeast(release, gate) {
		return fmt.Errorf("StackKit inter-site link steps need StackKits %s or newer", gate)
	}
	return nil
}

// FederationLinkArgs renders one link step as the pinned CLI argv after the
// agent's prefix. file is the workspace-relative input document, out the
// workspace-relative file the step writes its document to. Every word is a
// constant or a validated reference.
func FederationLinkArgs(command *agentpb.StackKitCommand, file, out string) ([]string, error) {
	switch command.HandoffStep {
	case HandoffLinkKeyHome:
		if !validLinkTunnelAddresses(command.HandoffRef, command.HandoffRef2) {
			return nil, errors.New("StackKit inter-site link tunnel addresses are invalid")
		}
		return []string{"federation", "link", "key", "--out", out, "--home-address", command.HandoffRef, "--cloud-address", command.HandoffRef2}, nil
	case HandoffLinkKeyCloud:
		return []string{"federation", "link", "key", "--out", out}, nil
	case HandoffLinkBindHome:
		if !ValidLinkPeerAddress(command.HandoffRef) {
			return nil, errors.New("StackKit inter-site link peer address is invalid")
		}
		endpoint := command.HandoffRef + ":" + strconv.Itoa(FederationLinkListenPort)
		return []string{"federation", "link", "bind", "--peer-statement", file, "--peer-endpoint", endpoint}, nil
	case HandoffLinkBindCloud:
		return []string{"federation", "link", "bind", "--peer-statement", file}, nil
	case HandoffLinkLeaseSign:
		return []string{"federation", "link", "lease", "sign", "--out", out}, nil
	case HandoffLinkLeaseInstall:
		return []string{"federation", "link", "lease", "install", "--lease", file}, nil
	case HandoffLinkRemove:
		if !linkFabricRefPattern.MatchString(command.HandoffRef) {
			return nil, errors.New("StackKit inter-site link fabric reference is invalid")
		}
		return []string{"federation", "link", "remove", "--fabric-ref", command.HandoffRef}, nil
	case HandoffMemberRevoke:
		if !handoffNodePattern.MatchString(command.HandoffRef) {
			return nil, errors.New("StackKit member node reference is invalid")
		}
		return []string{"fleet", "revoke-member-key", "--node", command.HandoffRef}, nil
	case HandoffMemberUpdatePlan:
		return []string{"fleet", "update-plan", file}, nil
	}
	return nil, fmt.Errorf("StackKit inter-site link step %q has no command", command.HandoffStep)
}

// FederationLinkOutputPath is the workspace-relative file a link step writes
// its document to; empty when it produces none. The link-key and lease-sign
// outputs are fresh per command; the member-update-plan request lives where
// `fleet join` writes it.
func FederationLinkOutputPath(step string) string {
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud, HandoffLinkLeaseSign:
		return ".stackkit/federation-link-handoff/" + step + ".json"
	case HandoffMemberUpdatePlan:
		return MemberEvidenceKeyRequestPath
	}
	return ""
}
