// Package federationfabric issues the opaque inter-site link binding of a
// managed Modern deployment. For the requirement the Home node compiled it
// authors the ExternalFederationLinkBinding Home adopts and returns it with
// its fabric reference. It holds no link key: each node makes its own
// WireGuard key with `stackkit federation link key`, and Homelab only relays
// the nodes' public statements and Home's lease between them. The custody
// evidence therefore commits to tenant, stack, requirements hash and both
// tunnel addresses, never to a key, because the keys come after the binding.
package federationfabric

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/kombifyio/stackkits/pkg/federationbinding"
)

// tunnelPrefix is the StackKits contract range of tunnel addresses
// (198.18.0.0/15, RFC 2544): never a home LAN, never routed publicly. Each
// stack gets one /30 of it; the node refuses an address any existing route
// or interface address of the host covers.
var tunnelPrefix = netip.MustParsePrefix("198.18.0.0/15")

// Issuer authors bindings. Now and Random exist for deterministic tests.
type Issuer struct {
	Now    func() time.Time
	Random func([]byte) error
}

// NewIssuer returns an issuer on the wall clock and the system random source.
func NewIssuer() *Issuer {
	return &Issuer{
		Now: time.Now,
		Random: func(buffer []byte) error {
			_, err := rand.Read(buffer)
			return err
		},
	}
}

// IssueRequest is everything one binding is authored from.
type IssueRequest struct {
	TenantID string
	// StackID is Homelab's deployment id; the fabric reference is stable per
	// tenant and deployment.
	StackID string
	// SpecStackID is the stackId of the committed StackSpec; the Home node's
	// requirement must name exactly it.
	SpecStackID      string
	Requirement      []byte
	StackKitsVersion string
	CandidateDigest  string
}

// Binding is one issued inter-site link binding.
type Binding struct {
	JSON                  []byte
	BindingRef            string
	BindingHash           string
	FabricRef             string
	CustodyAttestationRef string
	// StackID is the binding's stackId, the committed StackSpec's, which
	// every statement and lease of the link names.
	StackID string
	// HomeNodeRef and CloudNodeRef are the requirement's target nodes, the
	// peer node references each side's link bind reports.
	HomeNodeRef, CloudNodeRef string
}

// target is one side of the requirement.
type target struct {
	siteRef, nodeRef string
}

// Issue validates the requirement and the stack identity and authors the
// binding. It refuses a requirement of another stack or with other than one
// Home and one Cloud node.
func (issuer *Issuer) Issue(request IssueRequest) (Binding, error) {
	if issuer == nil || issuer.Now == nil || issuer.Random == nil {
		return Binding{}, errors.New("federation binding issuer is not initialized")
	}
	if strings.TrimSpace(request.TenantID) == "" || strings.TrimSpace(request.StackID) == "" {
		return Binding{}, errors.New("a federation link binding needs exact tenant and deployment identity")
	}
	requirement, home, cloud, err := decodeRequirement(request.Requirement, request.SpecStackID)
	if err != nil {
		return Binding{}, err
	}
	var wire struct {
		RequirementsHash string `json:"requirementsHash"`
	}
	if err = json.Unmarshal(request.Requirement, &wire); err != nil || strings.TrimSpace(wire.RequirementsHash) == "" {
		return Binding{}, errors.New("the link requirement names no requirements hash")
	}
	nonce := make([]byte, 32)
	if err = issuer.Random(nonce); err != nil {
		return Binding{}, fmt.Errorf("draw binding nonce: %w", err)
	}
	homeAddress, cloudAddress := TunnelAddresses(request.TenantID, request.StackID)
	document, err := federationbinding.Build(requirement, federationbinding.Input{
		BindingEvidence: nonce,
		FabricEvidence:  fabricEvidence(request.TenantID, request.StackID),
		// The custody attestation commits to the stack, the requirement and
		// both tunnel addresses; it names no key.
		CustodyEvidence:  stable("custody-link-v2", request.TenantID, request.StackID, wire.RequirementsHash, homeAddress, cloudAddress),
		StackKitsVersion: request.StackKitsVersion,
		CandidateDigest:  request.CandidateDigest,
		IssuedAt:         issuer.Now().UTC().Truncate(time.Second),
	})
	if err != nil {
		return Binding{}, fmt.Errorf("build the federation link binding: %w", err)
	}
	binding := Binding{HomeNodeRef: home.nodeRef, CloudNodeRef: cloud.nodeRef}
	if binding.JSON, err = json.Marshal(document); err != nil {
		return Binding{}, fmt.Errorf("encode the federation link binding: %w", err)
	}
	binding.BindingRef, _ = document["bindingRef"].(string)
	binding.BindingHash, _ = document["bindingHash"].(string)
	binding.FabricRef, _ = document["fabricRef"].(string)
	binding.CustodyAttestationRef, _ = document["custodyAttestationRef"].(string)
	binding.StackID, _ = document["stackId"].(string)
	if binding.BindingHash == "" || binding.CustodyAttestationRef == "" || binding.FabricRef != FabricRef(request.TenantID, request.StackID) ||
		binding.StackID == "" || binding.StackID != request.SpecStackID {
		return Binding{}, errors.New("the federation link binding names no fabric, custody or committed stack")
	}
	return binding, nil
}

// FabricRef is the stable fabric reference of one tenant's deployment, the
// value link-remove takes.
func FabricRef(tenantID, stackID string) string {
	ref, err := federationbinding.OpaqueReference(federationbinding.SchemeFabric, fabricEvidence(tenantID, stackID))
	if err != nil {
		return ""
	}
	return ref
}

func fabricEvidence(tenantID, stackID string) []byte {
	return stable("fabric", tenantID, stackID)
}

// decodeRequirement reads the Home node's requirement and its two targets:
// exactly one Home and one Cloud site, one node each, for the committed stack.
func decodeRequirement(raw []byte, specStackID string) (federationbinding.Document, target, target, error) {
	var requirement federationbinding.Document
	if err := json.Unmarshal(raw, &requirement); err != nil {
		return nil, target{}, target{}, fmt.Errorf("decode the node's link requirement: %w", err)
	}
	var wire struct {
		StackID       string   `json:"stackId"`
		HomeSiteRefs  []string `json:"homeSiteRefs"`
		CloudSiteRefs []string `json:"cloudSiteRefs"`
		TargetNodes   []struct {
			SiteRef string `json:"siteRef"`
			NodeRef string `json:"nodeRef"`
		} `json:"targetNodes"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, target{}, target{}, fmt.Errorf("decode the node's link requirement: %w", err)
	}
	if strings.TrimSpace(specStackID) == "" || wire.StackID != specStackID {
		return nil, target{}, target{}, errors.New("the link requirement names another stack than the committed StackSpec")
	}
	if len(wire.HomeSiteRefs) != 1 || len(wire.CloudSiteRefs) != 1 || len(wire.TargetNodes) != 2 || wire.HomeSiteRefs[0] == wire.CloudSiteRefs[0] {
		return nil, target{}, target{}, errors.New("the link requirement must name exactly one Home and one Cloud node")
	}
	var home, cloud target
	for _, node := range wire.TargetNodes {
		switch node.SiteRef {
		case wire.HomeSiteRefs[0]:
			home = target{siteRef: node.SiteRef, nodeRef: node.NodeRef}
		case wire.CloudSiteRefs[0]:
			cloud = target{siteRef: node.SiteRef, nodeRef: node.NodeRef}
		}
	}
	if home.nodeRef == "" || cloud.nodeRef == "" || home.nodeRef == cloud.nodeRef {
		return nil, target{}, target{}, errors.New("the link requirement must name one distinct node per site")
	}
	return requirement, home, cloud, nil
}

// TunnelAddresses returns the Home and Cloud tunnel addresses of one stack:
// .1 and .2 of a /30 inside 198.18.0.0/15 chosen by a 15-bit hash of tenant
// and deployment. Uniqueness matters per host, which runs one Modern link;
// the node refuses an address the host already routes.
func TunnelAddresses(tenantID, stackID string) (string, string) {
	sum := stable("tunnel-subnet-v2", tenantID, stackID)
	block := uint32(binary.BigEndian.Uint16(sum[:2]) & 0x7fff)
	base := binary.BigEndian.Uint32(tunnelPrefix.Addr().AsSlice()) + block*4
	var home, cloud [4]byte
	binary.BigEndian.PutUint32(home[:], base+1)
	binary.BigEndian.PutUint32(cloud[:], base+2)
	return netip.AddrFrom4(home).String(), netip.AddrFrom4(cloud).String()
}

func stable(label string, parts ...string) []byte {
	digest := sha256.New()
	_, _ = digest.Write([]byte("homelab.federation-fabric/v1\x00" + label))
	for _, part := range parts {
		_, _ = digest.Write([]byte{0})
		_, _ = digest.Write([]byte(part))
	}
	return digest.Sum(nil)
}
