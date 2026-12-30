package stackkitcommand

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// validateFederationLinkCommand applies the release gate and the reference
// rules the step patterns cannot express.
func validateFederationLinkCommand(gate string, command *agentpb.StackKitCommand) error {
	release := ""
	if command.Release != nil {
		release = command.Release.Version
	}
	if err := federationLinkReleaseGate(gate, release); err != nil {
		return err
	}
	switch command.HandoffStep {
	case HandoffLinkKeyHome:
		if !validLinkTunnelAddresses(command.HandoffRef, command.HandoffRef2) {
			return fmt.Errorf("StackKit inter-site link tunnel addresses must be .1 and .2 of one /30 inside %s", linkTunnelPrefix)
		}
	case HandoffLinkBindHome:
		if !ValidLinkPeerAddress(command.HandoffRef) {
			return errors.New("StackKit inter-site link peer address must be one canonical, directly routable public IPv4 address")
		}
	}
	return nil
}

// validLinkTunnelAddresses reports two canonical dotted IPv4 addresses inside
// 198.18.0.0/15 that are .1 (Home) and .2 (Cloud) of one /30. StackKits
// decides; Homelab only refuses early.
func validLinkTunnelAddresses(home, cloud string) bool {
	homeAddr, homeOK := canonicalIPv4(home)
	cloudAddr, cloudOK := canonicalIPv4(cloud)
	if !homeOK || !cloudOK || !linkTunnelPrefix.Contains(homeAddr) || !linkTunnelPrefix.Contains(cloudAddr) {
		return false
	}
	octets := homeAddr.As4()
	return octets[3]%4 == 1 && homeAddr.Next() == cloudAddr
}

// ValidLinkPeerAddress reports the Cloud's public address as the link-bind-home
// step takes it: one canonical IPv4 literal (no whitespace, zone, port or
// mapped form) that another node can dial directly. The agent appends the
// listen port.
func ValidLinkPeerAddress(ref string) bool {
	addr, ok := canonicalIPv4(ref)
	return ok && DirectlyRoutablePublicIP(addr.String())
}

func canonicalIPv4(value string) (netip.Addr, bool) {
	addr, err := netip.ParseAddr(value)
	if err != nil || !addr.Is4() || addr.String() != value {
		return netip.Addr{}, false
	}
	return addr, true
}

var linkCGNATPrefix = netip.MustParsePrefix("100.64.0.0/10")

// linkNonGlobalPrefixes are special-purpose ranges no other node can dial:
// "this network", IETF protocol assignments, the three documentation
// networks, the retired 6to4 relay anycast, benchmarking, the reserved class E
// range, and on IPv6 the documentation prefixes, IPv4-compatible and
// IPv4-translated addresses, NAT64, discard-only, Teredo, benchmarking,
// ORCHID, 6to4 and the deprecated site-local range.
var linkNonGlobalPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("3fff::/20"),
	netip.MustParsePrefix("::/96"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:2::/48"),
	netip.MustParsePrefix("2001:10::/28"),
	netip.MustParsePrefix("2001:20::/28"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// DirectlyRoutablePublicIP reports whether raw is a globally routable public
// IP another node can dial directly: node-to-node TCP:8124 transfer and the
// Modern Homelab inter-site link. An IPv4-mapped IPv6 address is judged as
// the IPv4 address it carries; a zoned address names a local interface and is
// never routable.
func DirectlyRoutablePublicIP(raw string) bool {
	ip, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	// Checked before Unmap, which drops the zone of a mapped address.
	ip = ip.Unmap()
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() {
		return false
	}
	if ip.Is4() && linkCGNATPrefix.Contains(ip) {
		return false
	}
	for _, prefix := range linkNonGlobalPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// ModernLinkNode is one node of a Modern rollout at preflight: its server and
// the StackKit capabilities its Guard last reported (stored heartbeat list).
type ModernLinkNode struct {
	NodeRef      string
	ServerID     string
	Capabilities []string
}

// ModernLinkRefusal ends a Modern rollout before its first command.
type ModernLinkRefusal struct {
	Reason  string
	Servers []string
}

func (refusal *ModernLinkRefusal) Error() string {
	switch refusal.Reason {
	case LinkReasonGuardUpdateRequired:
		return fmt.Sprintf("%s: the Guard on server %s must be updated before a Modern Homelab rollout", refusal.Reason, strings.Join(refusal.Servers, ", "))
	case LinkReasonStackKitsUnavailable:
		return refusal.Reason + ": the pinned StackKits release has no released inter-site link steps"
	}
	return refusal.Reason
}

// ModernLinkPreflight checks, before a Modern rollout sends anything, the
// release gate and then that every node's Guard reports both federation
// capabilities. The per-command capability check stays the authority; this
// only moves the refusal before Home is touched.
func ModernLinkPreflight(release string, nodes []ModernLinkNode) error {
	return modernLinkPreflight(MinFederationLinkKeyRelease, release, nodes)
}

func modernLinkPreflight(gate, release string, nodes []ModernLinkNode) error {
	if federationLinkReleaseGate(gate, release) != nil {
		return &ModernLinkRefusal{Reason: LinkReasonStackKitsUnavailable}
	}
	var outdated []string
	for _, node := range nodes {
		if !slices.Contains(node.Capabilities, FederationHandoffCapability) || !slices.Contains(node.Capabilities, FederationLinkCapability) {
			outdated = append(outdated, node.ServerID)
		}
	}
	if len(outdated) != 0 {
		return &ModernLinkRefusal{Reason: LinkReasonGuardUpdateRequired, Servers: outdated}
	}
	return nil
}
