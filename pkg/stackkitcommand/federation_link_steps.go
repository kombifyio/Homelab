package stackkitcommand

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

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

// Reasons a Modern link refusal reports in the deploy job result.
const (
	LinkReasonStepFailed             = "link_step_failed"
	LinkReasonAddressCollision       = "link_address_collision"
	LinkReasonFabricMismatch         = "link_fabric_mismatch"
	LinkReasonMemberRevokeIncomplete = "member_revoke_incomplete"
	LinkReasonGuardUpdateRequired    = "guard_update_required"
	LinkReasonStackKitsUnavailable   = "stackkits_link_unavailable"
	LinkReasonIssuerUnavailable      = "link_issuer_unavailable"
	LinkReasonCloudNoPublicAddress   = "modern_cloud_no_public_address"
	// LinkReasonNodeUnavailable: a Modern node has no approved agent or
	// server binding, or its lookup failed.
	LinkReasonNodeUnavailable = "modern_node_unavailable"
	// LinkReasonNodeMismatch: the resolved Home node is not the agent and
	// server this rollout was enrolled on.
	LinkReasonNodeMismatch = "modern_node_mismatch"
)

// LinkRefusalClass says what a link refusal means for a new attempt.
type LinkRefusalClass string

const (
	// LinkClassRetry: a new attempt (a new rollout job) can succeed.
	LinkClassRetry LinkRefusalClass = "retry"
	// LinkClassTrust: a key, pin or signature other than the expected one.
	LinkClassTrust LinkRefusalClass = "trust"
	// LinkClassContract: Homelab sent something the node does not accept, the
	// node's custody is unusable, or the refusal is not one Homelab knows.
	LinkClassContract LinkRefusalClass = "contract"
	// LinkClassPerson: the host needs a person (an address collision).
	LinkClassPerson LinkRefusalClass = "person"
	// LinkClassAbsent: nothing to do on this node.
	LinkClassAbsent LinkRefusalClass = "absent"
)

// Retryable reports whether a new attempt can succeed.
func (class LinkRefusalClass) Retryable() bool { return class == LinkClassRetry }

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

// HandoffRefs are a dispatched step's references.
type HandoffRefs struct {
	Ref, Ref2 string
}

// LinkFacts are the public facts one link step reports, projected from the
// StackKits result. Only the fields of the step's projection are set; the
// Document fields are read from the step's signed output document and never
// projected.
type LinkFacts struct {
	Step string

	FabricRef     string
	Interface     string
	SiteKind      string
	PublicKey     string
	KeyGeneration int

	PeerNodeRef   string
	PeerPublicKey string
	Bound         bool
	Unchanged     bool

	IssuedAt       string
	NotAfter       string
	Kernel         string
	TimeoutSeconds int64

	Removed       bool
	AlreadyAbsent bool

	Outcome             string
	Node                string
	KeyID               string
	PinState            string
	JoinedServerRemoved bool
	LinkFlushed         bool

	PlanHash      string
	AdmittedAt    string
	EvidenceKeyID string
	HomeKeyID     string

	// DocumentStackID, DocumentNodeRef and DocumentBindingHash are the
	// document's own stack, node and binding (node: statements and evidence-key
	// requests; binding: statements and leases), which the caller compares
	// with the binding of its attempt.
	DocumentStackID     string
	DocumentNodeRef     string
	DocumentBindingHash string
}

// linkFactFields addresses each projected fact by its JSON name.
var linkFactFields = map[string]func(*LinkFacts) any{
	"fabricRef":           func(f *LinkFacts) any { return &f.FabricRef },
	"interface":           func(f *LinkFacts) any { return &f.Interface },
	"siteKind":            func(f *LinkFacts) any { return &f.SiteKind },
	"publicKey":           func(f *LinkFacts) any { return &f.PublicKey },
	"keyGeneration":       func(f *LinkFacts) any { return &f.KeyGeneration },
	"peerNodeRef":         func(f *LinkFacts) any { return &f.PeerNodeRef },
	"peerPublicKey":       func(f *LinkFacts) any { return &f.PeerPublicKey },
	"bound":               func(f *LinkFacts) any { return &f.Bound },
	"unchanged":           func(f *LinkFacts) any { return &f.Unchanged },
	"issuedAt":            func(f *LinkFacts) any { return &f.IssuedAt },
	"notAfter":            func(f *LinkFacts) any { return &f.NotAfter },
	"kernel":              func(f *LinkFacts) any { return &f.Kernel },
	"timeoutSeconds":      func(f *LinkFacts) any { return &f.TimeoutSeconds },
	"removed":             func(f *LinkFacts) any { return &f.Removed },
	"alreadyAbsent":       func(f *LinkFacts) any { return &f.AlreadyAbsent },
	"outcome":             func(f *LinkFacts) any { return &f.Outcome },
	"node":                func(f *LinkFacts) any { return &f.Node },
	"keyId":               func(f *LinkFacts) any { return &f.KeyID },
	"pinState":            func(f *LinkFacts) any { return &f.PinState },
	"joinedServerRemoved": func(f *LinkFacts) any { return &f.JoinedServerRemoved },
	"linkFlushed":         func(f *LinkFacts) any { return &f.LinkFlushed },
	"planHash":            func(f *LinkFacts) any { return &f.PlanHash },
	"admittedAt":          func(f *LinkFacts) any { return &f.AdmittedAt },
	"evidenceKeyId":       func(f *LinkFacts) any { return &f.EvidenceKeyID },
	"homeKeyId":           func(f *LinkFacts) any { return &f.HomeKeyID },
}

// linkStepProjection names the facts each step projects into `linkFacts`.
// statement and lease are not facts: they travel as the hand-off document.
var linkStepProjection = map[string][]string{
	HandoffLinkKeyHome:      {"fabricRef", "interface", "siteKind", "publicKey", "keyGeneration"},
	HandoffLinkKeyCloud:     {"fabricRef", "interface", "siteKind", "publicKey", "keyGeneration"},
	HandoffLinkBindHome:     {"fabricRef", "interface", "siteKind", "peerNodeRef", "peerPublicKey", "bound", "unchanged"},
	HandoffLinkBindCloud:    {"fabricRef", "interface", "siteKind", "peerNodeRef", "peerPublicKey", "bound", "unchanged"},
	HandoffLinkLeaseSign:    {"fabricRef", "issuedAt", "notAfter"},
	HandoffLinkLeaseInstall: {"fabricRef", "issuedAt", "notAfter", "kernel", "timeoutSeconds"},
	HandoffLinkRemove:       {"fabricRef", "removed", "alreadyAbsent"},
	HandoffMemberRevoke:     {"outcome", "node", "keyId", "pinState", "joinedServerRemoved", "linkFlushed"},
	HandoffMemberUpdatePlan: {"planHash", "admittedAt", "evidenceKeyId", "homeKeyId"},
}

// The S1b wire `data` of each step, every field in StackKits' order. A field
// StackKits adds later is refused until this table names it.
type (
	linkKeyWire struct {
		FabricRef     string          `json:"fabricRef"`
		Interface     string          `json:"interface"`
		SiteKind      string          `json:"siteKind"`
		PublicKey     string          `json:"publicKey"`
		KeyGeneration int             `json:"keyGeneration"`
		Statement     json.RawMessage `json:"statement"`
	}
	linkBindWire struct {
		FabricRef     string `json:"fabricRef"`
		Interface     string `json:"interface"`
		SiteKind      string `json:"siteKind"`
		PeerNodeRef   string `json:"peerNodeRef"`
		PeerPublicKey string `json:"peerPublicKey"`
		Bound         bool   `json:"bound"`
		Unchanged     bool   `json:"unchanged"`
	}
	linkLeaseSignWire struct {
		FabricRef string          `json:"fabricRef"`
		IssuedAt  string          `json:"issuedAt"`
		NotAfter  string          `json:"notAfter"`
		Lease     json.RawMessage `json:"lease"`
	}
	linkLeaseInstallWire struct {
		FabricRef      string `json:"fabricRef"`
		IssuedAt       string `json:"issuedAt"`
		NotAfter       string `json:"notAfter"`
		Kernel         string `json:"kernel"`
		TimeoutSeconds int64  `json:"timeoutSeconds"`
	}
	linkRemoveWire struct {
		FabricRef     string `json:"fabricRef"`
		Interface     string `json:"interface"`
		Removed       bool   `json:"removed"`
		AlreadyAbsent bool   `json:"alreadyAbsent"`
	}
	memberRevokeWire struct {
		SchemaVersion       string `json:"schemaVersion"`
		Outcome             string `json:"outcome"`
		Node                string `json:"node"`
		StackID             string `json:"stackId"`
		KeyID               string `json:"keyId"`
		PinState            string `json:"pinState"`
		JoinedServerRemoved bool   `json:"joinedServerRemoved"`
		LinkFlushed         bool   `json:"linkFlushed"`
	}
	memberLocalBindingWire struct {
		SiteRef    string `json:"siteRef"`
		NodeRef    string `json:"nodeRef"`
		ChannelRef string `json:"executionChannelRef"`
	}
	memberUpdatePlanWire struct {
		SchemaVersion          string          `json:"schemaVersion"`
		StackID                string          `json:"stackId"`
		PlanHash               string          `json:"planHash"`
		LocalBinding           json.RawMessage `json:"localBinding"`
		HomeKeyID              string          `json:"homeKeyId"`
		AdmittedAt             string          `json:"admittedAt"`
		EvidenceKeyRequestPath string          `json:"evidenceKeyRequestPath"`
		EvidenceKeyID          string          `json:"evidenceKeyId"`
	}
)

var (
	linkKeyWireFields          = []string{"fabricRef", "interface", "siteKind", "publicKey", "keyGeneration", "statement"}
	linkBindWireFields         = []string{"fabricRef", "interface", "siteKind", "peerNodeRef", "peerPublicKey", "bound", "unchanged"}
	linkLeaseSignWireFields    = []string{"fabricRef", "issuedAt", "notAfter", "lease"}
	linkLeaseInstallWireFields = []string{"fabricRef", "issuedAt", "notAfter", "kernel", "timeoutSeconds"}
	linkRemoveWireFields       = []string{"fabricRef", "interface", "removed", "alreadyAbsent"}
	memberRevokeWireFields     = []string{"schemaVersion", "outcome", "node", "stackId", "keyId", "pinState", "joinedServerRemoved", "linkFlushed"}
	memberLocalBindingFields   = []string{"siteRef", "nodeRef", "executionChannelRef"}
	memberUpdatePlanWireFields = []string{"schemaVersion", "stackId", "planHash", "localBinding", "homeKeyId", "admittedAt", "evidenceKeyRequestPath", "evidenceKeyId"}
)

// The signed documents a link step returns (StackKits nativehost
// FederationLinkStatement and FederationLinkLease, fleetmember
// EvidenceKeyRequest). The Hub cannot verify their signatures (the nodes hold
// the keys and verify them); it checks that each names exactly what the
// step's facts say, so no inconsistent document is stored or relayed.
const (
	linkStatementSchema = "stackkit.federation-link-key/v1"
	linkLeaseSchema     = "stackkit.federation-link-lease/v1"
	// The identity of a member evidence-key request (StackKits fleetmember
	// EvidenceKeyRequestAPIVersion, EvidenceKeyRequestKind and localevidence
	// MemberEvidenceCapability).
	memberKeyRequestAPIVersion = "stackkit.member-evidence-key-request/v1"
	memberKeyRequestKind       = "MemberEvidenceKeyRequest"
	memberKeyRequestCapability = "evidence-attestation"
	// FederationLinkLeaseMin and FederationLinkLeaseMax bound a lease window
	// (StackKits nativehost FederationLinkLeaseMin and FederationLinkLeaseMax).
	FederationLinkLeaseMin = 2 * time.Minute
	FederationLinkLeaseMax = 24 * time.Hour
)

type (
	linkSignatureWire struct {
		OwnerRef string `json:"ownerRef,omitempty"`
		KeyID    string `json:"keyId"`
		Value    string `json:"value"`
	}
	linkStatementWire struct {
		Schema        string          `json:"schema"`
		StackID       string          `json:"stackId"`
		FabricRef     string          `json:"fabricRef"`
		BindingHash   string          `json:"bindingHash"`
		SiteRef       string          `json:"siteRef"`
		NodeRef       string          `json:"nodeRef"`
		SiteKind      string          `json:"siteKind"`
		PublicKey     string          `json:"publicKey"`
		KeyGeneration int             `json:"keyGeneration"`
		HomeAddress   string          `json:"homeAddress,omitempty"`
		CloudAddress  string          `json:"cloudAddress,omitempty"`
		ServicePort   int             `json:"servicePort,omitempty"`
		IssuedAt      string          `json:"issuedAt"`
		Signature     json.RawMessage `json:"signature"`
	}
	linkLeaseWire struct {
		Schema      string          `json:"schema"`
		StackID     string          `json:"stackId"`
		FabricRef   string          `json:"fabricRef"`
		BindingHash string          `json:"bindingHash"`
		IssuedAt    string          `json:"issuedAt"`
		NotAfter    string          `json:"notAfter"`
		Signature   json.RawMessage `json:"signature"`
	}
	memberEvidenceKeyRequestWire struct {
		APIVersion      string          `json:"apiVersion"`
		Kind            string          `json:"kind"`
		StackID         string          `json:"stackId"`
		PlanHash        string          `json:"planHash"`
		AdmissionDigest string          `json:"admissionDigest"`
		Authority       json.RawMessage `json:"authority"`
		Member          json.RawMessage `json:"member"`
		HomeKeyID       string          `json:"homeKeyId"`
		Capability      string          `json:"capability"`
		Key             json.RawMessage `json:"key"`
		RequestedAt     string          `json:"requestedAt"`
		Proof           json.RawMessage `json:"proof"`
	}
	memberExecutionBindingWire struct {
		SiteRef    string `json:"siteRef"`
		SiteKind   string `json:"siteKind"`
		NodeRef    string `json:"nodeRef"`
		ChannelRef string `json:"executionChannelRef"`
	}
	memberEvidenceKeyWire struct {
		KeyID     string `json:"keyId"`
		PublicKey string `json:"publicKey"`
	}
)

var (
	linkStatementFields         = []string{"schema", "stackId", "fabricRef", "bindingHash", "siteRef", "nodeRef", "siteKind", "publicKey", "keyGeneration", "issuedAt", "signature"}
	linkStatementHomeFields     = []string{"homeAddress", "cloudAddress", "servicePort"}
	linkLeaseFields             = []string{"schema", "stackId", "fabricRef", "bindingHash", "issuedAt", "notAfter", "signature"}
	linkSignatureFields         = []string{"keyId", "value"}
	memberKeyRequestFields      = []string{"apiVersion", "kind", "stackId", "planHash", "admissionDigest", "authority", "member", "homeKeyId", "capability", "key", "requestedAt", "proof"}
	memberExecutionFields       = []string{"siteRef", "siteKind", "nodeRef", "executionChannelRef"}
	memberEvidenceKeyFields     = []string{"keyId", "publicKey"}
	linkSignatureOwnedFields    = []string{"ownerRef", "keyId", "value"}
	linkStatementSiteKindOfStep = map[string]string{HandoffLinkKeyHome: "home", HandoffLinkKeyCloud: "cloud", HandoffLinkBindHome: "home", HandoffLinkBindCloud: "cloud"}
)

// closedJSONFields decodes raw as one JSON object whose key set is exactly
// names, with no null value. Present zero values (false, 0, "") pass; a
// missing or extra key does not.
func closedJSONFields(raw []byte, names []string) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return nil, errors.New("is not one JSON object")
	}
	if len(fields) != len(names) {
		return nil, fmt.Errorf("has %d fields, not the %d of the contract", len(fields), len(names))
	}
	for _, name := range names {
		value, ok := fields[name]
		if !ok {
			return nil, fmt.Errorf("has no %s", name)
		}
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return nil, fmt.Errorf("has a null %s", name)
		}
	}
	return fields, nil
}

// decodeClosedJSON applies closedJSONFields, then decodes raw strictly into
// target.
func decodeClosedJSON(raw []byte, names []string, target any) error {
	if _, err := closedJSONFields(raw, names); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return fmt.Errorf("does not decode: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("carries trailing data")
	}
	return nil
}

// sameJSON reports two JSON documents equal after compaction.
func sameJSON(left, right []byte) bool {
	var a, b bytes.Buffer
	return len(bytes.TrimSpace(left)) != 0 && json.Compact(&a, left) == nil && json.Compact(&b, right) == nil && bytes.Equal(a.Bytes(), b.Bytes())
}

// DecodeLinkStepData decodes the StackKits result `data` of one link step
// strictly into its S1b wire shape, checks that a statement or lease equals
// the --out document, and returns the projected public facts after
// verifyLinkFacts. The Guard runs it before a result leaves the node.
//
//nolint:gocyclo // one closed case per step of the table
func DecodeLinkStepData(step string, refs HandoffRefs, data, document []byte) (LinkFacts, error) {
	facts := LinkFacts{Step: step}
	fail := func(format string, args ...any) (LinkFacts, error) {
		return LinkFacts{}, fmt.Errorf("StackKit inter-site link step %s result "+format, append([]any{step}, args...)...)
	}
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud:
		var wire linkKeyWire
		if err := decodeClosedJSON(data, linkKeyWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		if !sameJSON(wire.Statement, document) {
			return fail("statement differs from its output file")
		}
		facts.FabricRef, facts.Interface, facts.SiteKind, facts.PublicKey, facts.KeyGeneration =
			wire.FabricRef, wire.Interface, wire.SiteKind, wire.PublicKey, wire.KeyGeneration
	case HandoffLinkBindHome, HandoffLinkBindCloud:
		var wire linkBindWire
		if err := decodeClosedJSON(data, linkBindWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.FabricRef, facts.Interface, facts.SiteKind, facts.PeerNodeRef, facts.PeerPublicKey, facts.Bound, facts.Unchanged =
			wire.FabricRef, wire.Interface, wire.SiteKind, wire.PeerNodeRef, wire.PeerPublicKey, wire.Bound, wire.Unchanged
	case HandoffLinkLeaseSign:
		var wire linkLeaseSignWire
		if err := decodeClosedJSON(data, linkLeaseSignWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		if !sameJSON(wire.Lease, document) {
			return fail("lease differs from its output file")
		}
		facts.FabricRef, facts.IssuedAt, facts.NotAfter = wire.FabricRef, wire.IssuedAt, wire.NotAfter
	case HandoffLinkLeaseInstall:
		var wire linkLeaseInstallWire
		if err := decodeClosedJSON(data, linkLeaseInstallWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.FabricRef, facts.IssuedAt, facts.NotAfter, facts.Kernel, facts.TimeoutSeconds =
			wire.FabricRef, wire.IssuedAt, wire.NotAfter, wire.Kernel, wire.TimeoutSeconds
	case HandoffLinkRemove:
		var wire linkRemoveWire
		if err := decodeClosedJSON(data, linkRemoveWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.FabricRef, facts.Removed, facts.AlreadyAbsent = wire.FabricRef, wire.Removed, wire.AlreadyAbsent
	case HandoffMemberRevoke:
		var wire memberRevokeWire
		if err := decodeClosedJSON(data, memberRevokeWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		facts.Outcome, facts.Node, facts.KeyID, facts.PinState, facts.JoinedServerRemoved, facts.LinkFlushed =
			wire.Outcome, wire.Node, wire.KeyID, wire.PinState, wire.JoinedServerRemoved, wire.LinkFlushed
	case HandoffMemberUpdatePlan:
		var wire memberUpdatePlanWire
		if err := decodeClosedJSON(data, memberUpdatePlanWireFields, &wire); err != nil {
			return fail("%v", err)
		}
		var binding memberLocalBindingWire
		if err := decodeClosedJSON(wire.LocalBinding, memberLocalBindingFields, &binding); err != nil {
			return fail("local binding %v", err)
		}
		switch {
		case binding.SiteRef == "" || binding.NodeRef == "" || binding.ChannelRef == "":
			return fail("local binding is incomplete")
		case wire.EvidenceKeyRequestPath != MemberEvidenceKeyRequestPath:
			return fail("names another evidence-key request path")
		case strings.TrimSpace(wire.StackID) == "":
			return fail("names no stack")
		}
		facts.PlanHash, facts.AdmittedAt, facts.EvidenceKeyID, facts.HomeKeyID = wire.PlanHash, wire.AdmittedAt, wire.EvidenceKeyID, wire.HomeKeyID
	default:
		return LinkFacts{}, fmt.Errorf("StackKit federation hand-off step %q is not an inter-site link step", step)
	}
	return verifyLinkFacts(step, refs, facts, document)
}

// VerifyLinkFacts is the Hub's reading of one link step's result: the strict
// projection, the same invariants the Guard applied before sending it, and
// the signed document checked against the facts. A peer that reports
// inconsistent facts or a document that names anything else is refused
// before the result is stored or relayed.
func VerifyLinkFacts(step string, refs HandoffRefs, raw, document []byte) (LinkFacts, error) {
	facts, err := DecodeLinkFacts(step, raw)
	if err != nil {
		return LinkFacts{}, err
	}
	return verifyLinkFacts(step, refs, facts, document)
}

// verifyLinkFacts applies checkLinkFacts and checkLinkDocument; both sides
// run it, so the Guard never sends what the Hub would refuse.
func verifyLinkFacts(step string, refs HandoffRefs, facts LinkFacts, document []byte) (LinkFacts, error) {
	if err := checkLinkFacts(step, refs, facts); err != nil {
		return LinkFacts{}, err
	}
	if err := checkLinkDocument(step, refs, &facts, document); err != nil {
		return LinkFacts{}, err
	}
	return facts, nil
}

// checkLinkFacts holds the invariants of one step's projected facts: the
// generation and role of a key, a bound and successful result, an ordered
// lease window within StackKits' bounds, and the references the step was
// dispatched with.
//
//nolint:gocyclo // one closed case per step of the table
func checkLinkFacts(step string, refs HandoffRefs, facts LinkFacts) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("StackKit inter-site link step %s result "+format, append([]any{step}, args...)...)
	}
	if facts.Step != step {
		return fail("answers another step")
	}
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud:
		switch {
		case facts.SiteKind != linkStatementSiteKindOfStep[step]:
			return fail("names site kind %q", facts.SiteKind)
		case facts.KeyGeneration != 1:
			return fail("names key generation %d", facts.KeyGeneration)
		case !linkFabricRefPattern.MatchString(facts.FabricRef) || strings.TrimSpace(facts.Interface) == "" || strings.TrimSpace(facts.PublicKey) == "":
			return fail("names no fabric, interface or public key")
		}
	case HandoffLinkBindHome, HandoffLinkBindCloud:
		switch {
		case !facts.Bound:
			return fail("is not bound")
		case facts.SiteKind != linkStatementSiteKindOfStep[step]:
			return fail("names site kind %q", facts.SiteKind)
		case !linkFabricRefPattern.MatchString(facts.FabricRef) || strings.TrimSpace(facts.Interface) == "" ||
			strings.TrimSpace(facts.PeerNodeRef) == "" || strings.TrimSpace(facts.PeerPublicKey) == "":
			return fail("names no fabric, interface, peer node or peer key")
		}
	case HandoffLinkLeaseSign, HandoffLinkLeaseInstall:
		switch {
		case !linkFabricRefPattern.MatchString(facts.FabricRef):
			return fail("names no fabric")
		case !linkLeaseWindowValid(facts.IssuedAt, facts.NotAfter):
			return fail("lease window is not ordered within %s to %s", FederationLinkLeaseMin, FederationLinkLeaseMax)
		}
		if step == HandoffLinkLeaseInstall {
			switch {
			case facts.Kernel == LinkKernelPendingApply && facts.TimeoutSeconds == 0:
			case facts.Kernel == "installed" && facts.TimeoutSeconds >= 1 && facts.TimeoutSeconds <= int64(FederationLinkLeaseMax/time.Second):
			default:
				return fail("names kernel %q with timeout %d", facts.Kernel, facts.TimeoutSeconds)
			}
		}
	case HandoffLinkRemove:
		switch {
		case !facts.Removed:
			return fail("is not removed")
		case refs.Ref == "" || facts.FabricRef != refs.Ref:
			return fail("names another fabric")
		}
	case HandoffMemberRevoke:
		switch {
		case refs.Ref == "" || facts.Node != refs.Ref:
			return fail("names another node")
		case facts.PinState != "revoked":
			return fail("names pin state %q", facts.PinState)
		case facts.Outcome != "revoked" && facts.Outcome != "already-revoked":
			return fail("names outcome %q", facts.Outcome)
		}
	case HandoffMemberUpdatePlan:
		admitted, err := time.Parse(time.RFC3339Nano, facts.AdmittedAt)
		switch {
		case !handoffKeyIDPattern.MatchString(facts.HomeKeyID):
			return fail("names no Home owner key id")
		case strings.TrimSpace(facts.PlanHash) == "" || strings.TrimSpace(facts.EvidenceKeyID) == "":
			return fail("names no plan or evidence key")
		case err != nil || admitted.IsZero():
			return fail("names no admission time")
		}
	default:
		return fmt.Errorf("StackKit federation hand-off step %q is not an inter-site link step", step)
	}
	return nil
}

// checkLinkDocument checks the signed document a step returned against its
// facts and records the document's stack, node and binding in them. A step
// that returns no document must return none.
//
//nolint:gocyclo // one closed case per document kind
func checkLinkDocument(step string, refs HandoffRefs, facts *LinkFacts, document []byte) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("StackKit inter-site link step %s document "+format, append([]any{step}, args...)...)
	}
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud:
		var statement linkStatementWire
		optional := []string(nil)
		if step == HandoffLinkKeyHome {
			optional = linkStatementHomeFields
		}
		if err := decodeClosedJSON(document, append(slices.Clone(linkStatementFields), optional...), &statement); err != nil {
			return fail("%v", err)
		}
		if err := checkLinkSignature(statement.Signature, false); err != nil {
			return fail("%v", err)
		}
		switch {
		case statement.Schema != linkStatementSchema:
			return fail("names schema %q", statement.Schema)
		case statement.FabricRef != facts.FabricRef || statement.SiteKind != facts.SiteKind ||
			statement.PublicKey != facts.PublicKey || statement.KeyGeneration != facts.KeyGeneration:
			return fail("names another fabric, site kind, key or generation than its result")
		case strings.TrimSpace(statement.StackID) == "" || strings.TrimSpace(statement.SiteRef) == "" ||
			strings.TrimSpace(statement.NodeRef) == "" || strings.TrimSpace(statement.BindingHash) == "":
			return fail("names no stack, site, node or binding")
		case !linkTimeValid(statement.IssuedAt):
			return fail("names no issue time")
		// Home keeps the proposed /30 when it is free on Home and otherwise
		// signs the next free one (S2b); the Cloud takes the addresses from
		// this statement.
		case step == HandoffLinkKeyHome && (!validLinkTunnelAddresses(statement.HomeAddress, statement.CloudAddress) ||
			statement.ServicePort != FederationLinkServicePort):
			return fail("names no valid tunnel addresses or another port than the step")
		}
		facts.DocumentStackID, facts.DocumentNodeRef, facts.DocumentBindingHash = statement.StackID, statement.NodeRef, statement.BindingHash
	case HandoffLinkLeaseSign:
		var lease linkLeaseWire
		if err := decodeClosedJSON(document, linkLeaseFields, &lease); err != nil {
			return fail("%v", err)
		}
		if err := checkLinkSignature(lease.Signature, true); err != nil {
			return fail("%v", err)
		}
		switch {
		case lease.Schema != linkLeaseSchema:
			return fail("names schema %q", lease.Schema)
		case lease.FabricRef != facts.FabricRef || lease.IssuedAt != facts.IssuedAt || lease.NotAfter != facts.NotAfter:
			return fail("names another fabric or window than its result")
		case strings.TrimSpace(lease.StackID) == "" || strings.TrimSpace(lease.BindingHash) == "":
			return fail("names no stack or binding")
		}
		facts.DocumentStackID, facts.DocumentBindingHash = lease.StackID, lease.BindingHash
	case HandoffMemberUpdatePlan:
		request, member, err := decodeMemberKeyRequest(document)
		if err != nil {
			return fail("%v", err)
		}
		if request.PlanHash != facts.PlanHash || request.HomeKeyID != facts.HomeKeyID || request.keyID != facts.EvidenceKeyID {
			return fail("names another plan, Home key or evidence key than its result")
		}
		facts.DocumentStackID, facts.DocumentNodeRef = request.StackID, member.NodeRef
	default:
		if len(document) != 0 {
			return fail("is not one this step returns")
		}
	}
	return nil
}

// memberKeyRequest is a decoded evidence-key request with its key's id.
type memberKeyRequest struct {
	memberEvidenceKeyRequestWire
	keyID string
}

// decodeMemberKeyRequest reads the whole evidence-key request contract
// (StackKits fleetmember DecodeEvidenceKeyRequest) except the proof's
// signature, which Home verifies: its closed fields, a key id derived from the
// key, a proof by that key, the Home and Cloud bindings and the admission.
func decodeMemberKeyRequest(document []byte) (memberKeyRequest, memberExecutionBindingWire, error) {
	var request memberKeyRequest
	var authority, member memberExecutionBindingWire
	var key memberEvidenceKeyWire
	var proof linkSignatureWire
	fail := func(format string, args ...any) (memberKeyRequest, memberExecutionBindingWire, error) {
		return memberKeyRequest{}, memberExecutionBindingWire{}, fmt.Errorf("evidence-key request "+format, args...)
	}
	if err := decodeClosedJSON(document, memberKeyRequestFields, &request.memberEvidenceKeyRequestWire); err != nil {
		return fail("%v", err)
	}
	for _, part := range []struct {
		name   string
		raw    json.RawMessage
		fields []string
		target any
	}{
		{"authority", request.Authority, memberExecutionFields, &authority},
		{"member", request.Member, memberExecutionFields, &member},
		{"key", request.Key, memberEvidenceKeyFields, &key},
		{"proof", request.Proof, linkSignatureFields, &proof},
	} {
		if err := decodeClosedJSON(part.raw, part.fields, part.target); err != nil {
			return fail("%s %v", part.name, err)
		}
	}
	public, err := base64.RawStdEncoding.Strict().DecodeString(key.PublicKey)
	digest := sha256.Sum256(public)
	switch {
	case request.APIVersion != memberKeyRequestAPIVersion || request.Kind != memberKeyRequestKind || request.Capability != memberKeyRequestCapability:
		return fail("has another contract identity or capability")
	case strings.TrimSpace(request.StackID) == "" || strings.TrimSpace(request.PlanHash) == "" || strings.TrimSpace(request.AdmissionDigest) == "":
		return fail("names no stack, plan or admission")
	case !handoffKeyIDPattern.MatchString(request.HomeKeyID) || !linkTimeValid(request.RequestedAt):
		return fail("names no Home owner key or request time")
	case !completeMemberBinding(authority, "home") || !completeMemberBinding(member, "cloud") ||
		authority.SiteRef == member.SiteRef || authority.NodeRef == member.NodeRef:
		return fail("names no Home authority and Cloud member")
	case err != nil || len(public) != ed25519.PublicKeySize || key.KeyID != "ed25519://sha256/"+hex.EncodeToString(digest[:]):
		return fail("carries a key its key id is not derived from")
	case proof.KeyID != key.KeyID || proof.Value == "":
		return fail("carries no proof by its key")
	}
	request.keyID = key.KeyID
	return request, member, nil
}

func completeMemberBinding(binding memberExecutionBindingWire, siteKind string) bool {
	return binding.SiteKind == siteKind && strings.TrimSpace(binding.SiteRef) != "" &&
		strings.TrimSpace(binding.NodeRef) != "" && strings.TrimSpace(binding.ChannelRef) != ""
}

// checkLinkSignature checks a signature object's closed shape: keyId and
// value, and ownerRef when the signer is an owner key. A lease always names
// its owner.
func checkLinkSignature(raw json.RawMessage, owned bool) error {
	var signature linkSignatureWire
	err := decodeClosedJSON(raw, linkSignatureOwnedFields, &signature)
	if err != nil && !owned {
		signature = linkSignatureWire{}
		err = decodeClosedJSON(raw, linkSignatureFields, &signature)
	}
	if err != nil {
		return fmt.Errorf("signature %v", err)
	}
	if signature.KeyID == "" || signature.Value == "" || (owned && signature.OwnerRef == "") {
		return errors.New("carries no signature")
	}
	return nil
}

func linkTimeValid(value string) bool {
	_, err := time.Parse(time.RFC3339Nano, value)
	return err == nil
}

// linkLeaseWindowValid reports an ordered lease window of StackKits' length.
func linkLeaseWindowValid(issuedAt, notAfter string) bool {
	issued, issuedErr := time.Parse(time.RFC3339Nano, issuedAt)
	until, untilErr := time.Parse(time.RFC3339Nano, notAfter)
	if issuedErr != nil || untilErr != nil {
		return false
	}
	window := until.Sub(issued)
	return window >= FederationLinkLeaseMin && window <= FederationLinkLeaseMax
}

// EncodeLinkFacts renders the step's projection: exactly its fields, zero
// values included.
func EncodeLinkFacts(facts LinkFacts) (json.RawMessage, error) {
	names, ok := linkStepProjection[facts.Step]
	if !ok {
		return nil, fmt.Errorf("StackKit federation hand-off step %q has no link facts", facts.Step)
	}
	projection := make(map[string]any, len(names))
	for _, name := range names {
		projection[name] = linkFactFields[name](&facts)
	}
	return json.Marshal(projection)
}

// DecodeLinkFacts reads the projection of one step strictly: exactly its
// fields, none null, each of its own type. It checks no invariant; the Hub
// reads a result through VerifyLinkFacts.
func DecodeLinkFacts(step string, raw []byte) (LinkFacts, error) {
	names, ok := linkStepProjection[step]
	if !ok {
		return LinkFacts{}, fmt.Errorf("StackKit federation hand-off step %q has no link facts", step)
	}
	fields, err := closedJSONFields(raw, names)
	if err != nil {
		return LinkFacts{}, fmt.Errorf("StackKit inter-site link facts of %s %v", step, err)
	}
	facts := LinkFacts{Step: step}
	for _, name := range names {
		if err := json.Unmarshal(fields[name], linkFactFields[name](&facts)); err != nil {
			return LinkFacts{}, fmt.Errorf("StackKit inter-site link fact %s of %s is not of its type", name, step)
		}
	}
	return facts, nil
}

// LinkAttempt is what the rollout holds from this attempt to check each link
// step's facts against.
type LinkAttempt struct {
	// FabricRef is FabricRef(tenant, stack); BindingHash and StackID are
	// those of the binding Home adopted in this attempt.
	FabricRef, BindingHash, StackID string
	// HomeNodeRef and CloudNodeRef are the requirement's target nodes.
	HomeNodeRef, CloudNodeRef string
	// HomePublicKey and CloudPublicKey are L1's and L2's publicKey.
	HomePublicKey, CloudPublicKey string
	// LeaseIssuedAt and LeaseNotAfter are L5's.
	LeaseIssuedAt, LeaseNotAfter string
	// AdmissionHomeKeyID is the HomeKeyID of the member-admit result whose
	// admission member-update-plan received; HomePlanHash is Home's plan
	// after it adopted the binding, the plan that admission names.
	AdmissionHomeKeyID, HomePlanHash string
}

// CheckLinkStepFacts holds the caller-side invariants of the step table. A
// failure is link_fabric_mismatch (contract).
//
//nolint:gocyclo // one closed case per step of the table
func CheckLinkStepFacts(step string, facts LinkFacts, held LinkAttempt) error {
	mismatch := func(what string) error {
		return fmt.Errorf("%s: the %s result %s", LinkReasonFabricMismatch, step, what)
	}
	if facts.Step != step {
		return mismatch("answers another step")
	}
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud, HandoffLinkBindHome, HandoffLinkBindCloud, HandoffLinkLeaseSign, HandoffLinkLeaseInstall:
		if held.FabricRef == "" || facts.FabricRef != held.FabricRef {
			return mismatch("names another fabric than this stack's")
		}
	}
	switch step {
	case HandoffLinkKeyHome, HandoffLinkKeyCloud:
		node := held.HomeNodeRef
		if step == HandoffLinkKeyCloud {
			node = held.CloudNodeRef
		}
		if node == "" || facts.DocumentNodeRef != node || held.BindingHash == "" || facts.DocumentBindingHash != held.BindingHash ||
			held.StackID == "" || facts.DocumentStackID != held.StackID {
			return mismatch("signed a statement for another node, binding or stack than this attempt's")
		}
	case HandoffLinkBindHome:
		if held.CloudNodeRef == "" || facts.PeerNodeRef != held.CloudNodeRef || held.CloudPublicKey == "" || facts.PeerPublicKey != held.CloudPublicKey {
			return mismatch("bound another peer than the Cloud's statement")
		}
	case HandoffLinkBindCloud:
		if held.HomeNodeRef == "" || facts.PeerNodeRef != held.HomeNodeRef || held.HomePublicKey == "" || facts.PeerPublicKey != held.HomePublicKey {
			return mismatch("bound another peer than Home's statement")
		}
	case HandoffLinkLeaseSign:
		if held.BindingHash == "" || facts.DocumentBindingHash != held.BindingHash || held.StackID == "" || facts.DocumentStackID != held.StackID {
			return mismatch("signed a lease for another binding or stack than this attempt's")
		}
	case HandoffLinkLeaseInstall:
		if held.LeaseIssuedAt == "" || facts.IssuedAt != held.LeaseIssuedAt || facts.NotAfter != held.LeaseNotAfter {
			return mismatch("installed another lease than this attempt signed")
		}
	case HandoffMemberUpdatePlan:
		switch {
		case held.AdmissionHomeKeyID == "" || facts.HomeKeyID != held.AdmissionHomeKeyID:
			return mismatch("names another Home owner key than the admission")
		case held.HomePlanHash == "" || facts.PlanHash != held.HomePlanHash:
			return mismatch("moved the member to another plan than Home's")
		case held.StackID == "" || facts.DocumentStackID != held.StackID || held.CloudNodeRef == "" || facts.DocumentNodeRef != held.CloudNodeRef:
			return mismatch("requests a key for another stack or member than this attempt's")
		}
	}
	return nil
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

// linkRefusalCodes are the closed refusal codes and their class on every step
// (member_join_unpinned on member-revoke is the one exception).
var linkRefusalCodes = map[string]LinkRefusalClass{
	"link_statement_stale": LinkClassRetry, "link_key_missing": LinkClassRetry, "link_not_bound": LinkClassRetry,
	"link_statement_binding": LinkClassRetry,
	"link_lease_future":      LinkClassRetry, "link_lease_replayed": LinkClassRetry, "link_lease_expired": LinkClassRetry,
	"link_lease_readback": LinkClassRetry, "link_lease_missing": LinkClassRetry,
	"member_plan_update_not_newer": LinkClassRetry,
	// Another StackKits step held the link or the member pin lock (S2b).
	"link_lock_busy":       LinkClassRetry,
	"member_join_unpinned": LinkClassTrust, "member_key_pinned": LinkClassTrust, "member_revoked": LinkClassTrust,
	"member_join_certificate":  LinkClassTrust,
	"link_statement_signature": LinkClassTrust, "link_statement_key": LinkClassTrust, "link_peer_key_changed": LinkClassTrust,
	"link_lease_signature": LinkClassTrust, "link_lease_binding": LinkClassTrust, "link_lease_window": LinkClassTrust,
	"link_lease_invalid": LinkClassTrust, "link_custody_invalid": LinkClassTrust,
	"member_plan_update_other_member": LinkClassTrust,
	"link_statement_invalid":          LinkClassContract, "link_binding_missing": LinkClassContract,
	"link_custody_unavailable": LinkClassContract, "link_addresses_invalid": LinkClassContract,
	"link_endpoint_invalid": LinkClassContract, "member_plan_update_inventory_format": LinkClassContract,
	LinkReasonFabricMismatch:   LinkClassContract,
	LinkReasonAddressCollision: LinkClassPerson,
	// Verify on a Modern node (StackKits nativehost federation_link_verify):
	// UDP 51820 does not reach the Cloud server, or the release has no relay.
	"link_handshake_timeout": LinkClassPerson, "link_dataplane_missing": LinkClassContract,
	// A policy-routing VPN at home takes the tunnel's traffic (design 8 row 22).
	"link_vpn_policy_routing": LinkClassPerson,
	// The member identity renewal (StackKits identity): Home refused to renew,
	// or the member refused Home's renewal.
	"member_join_renewal": LinkClassContract, "member_join_renewal_install": LinkClassTrust,
	// The member identity join (StackKits I1, brief S6a2): the Cloud's request
	// or install, and Home's checks before and after the step-up.
	"member_join_request": LinkClassContract, "member_join_signature": LinkClassTrust,
	"member_join_uncertified": LinkClassTrust, "member_join_install": LinkClassRetry,
	// The Cloud member's sign-in state in its Verify (StackKits I1 matrix 2):
	// a state that is not recent or a clock apart comes back by itself; the
	// others need the person.
	"member_identity_stale": LinkClassRetry, "member_identity_clock": LinkClassRetry,
	"member_identity_refused": LinkClassTrust, "member_identity_expired": LinkClassTrust,
	"member_identity_invalid": LinkClassTrust, "member_identity_unverified": LinkClassTrust,
	"member_identity_unreadable": LinkClassContract,
}

// memberRevokeIncompletePhrase is how StackKits reports a revocation whose
// link or joined-server cleanup did not finish; it carries no code.
const memberRevokeIncompletePhrase = "; run the revocation again"

// ClassifyLinkRefusal maps the text of a failed link step, or of an Apply on a
// Modern node, to its closed reason and class. The first closed code found as
// `<code>:` at the start of the text, of a line, or after ": " wins, in text
// order. Only when none matched, and only on member-revoke, the phrase
// "; run the revocation again" is member_revoke_incomplete. Anything else is
// link_step_failed and not retryable.
func ClassifyLinkRefusal(step, text string) (string, LinkRefusalClass) {
	code, at := "", -1
	for candidate := range linkRefusalCodes {
		if index := firstLinkCodeIndex(text, candidate); index >= 0 && (at < 0 || index < at) {
			code, at = candidate, index
		}
	}
	if code != "" {
		if step == HandoffMemberRevoke && code == "member_join_unpinned" {
			return code, LinkClassAbsent
		}
		return code, linkRefusalCodes[code]
	}
	if step == HandoffMemberRevoke && strings.Contains(text, memberRevokeIncompletePhrase) {
		return LinkReasonMemberRevokeIncomplete, LinkClassRetry
	}
	return LinkReasonStepFailed, LinkClassContract
}

// firstLinkCodeIndex is the first position of `code:` that starts the text,
// a line, or follows ": "; -1 when there is none.
func firstLinkCodeIndex(text, code string) int {
	needle := code + ":"
	for offset := 0; offset < len(text); {
		index := strings.Index(text[offset:], needle)
		if index < 0 {
			return -1
		}
		index += offset
		if index == 0 || text[index-1] == '\n' || (index >= 2 && text[index-2:index] == ": ") {
			return index
		}
		offset = index + 1
	}
	return -1
}

// missingCapabilityPrefix marks a stored refusal of a command to a Guard that
// does not advertise a capability the command requires.
const missingCapabilityPrefix = "missing_capability: "

// FormatMissingCapability is the stored text of a missing-capability refusal:
// `missing_capability: <capability>: agent "<id>" does not advertise
// <capability>`.
func FormatMissingCapability(agentID, capability string) string {
	return missingCapabilityPrefix + capability + ": " + fmt.Sprintf("agent %q does not advertise %s", agentID, capability)
}

// ParseMissingCapability reads FormatMissingCapability back; any other text
// does not match.
func ParseMissingCapability(text string) (string, string, bool) {
	rest, ok := strings.CutPrefix(text, missingCapabilityPrefix)
	if !ok {
		return "", "", false
	}
	capability, message, ok := strings.Cut(rest, ": ")
	if !ok || capability == "" || strings.ContainsAny(capability, " \t\r\n\"") {
		return "", "", false
	}
	quoted, ok := strings.CutPrefix(message, "agent ")
	if !ok {
		return "", "", false
	}
	literal, err := strconv.QuotedPrefix(quoted)
	if err != nil || quoted[len(literal):] != " does not advertise "+capability {
		return "", "", false
	}
	agentID, err := strconv.Unquote(literal)
	if err != nil || FormatMissingCapability(agentID, capability) != text {
		return "", "", false
	}
	return agentID, capability, true
}
