package stackkitcommand

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// The Cloud member's identity join of a Modern Homelab (design
// docs/plans/modern-homelab-fabric-end-to-end.md 5.1 steps 9 to 12 and 5.3,
// brief docs/plans/modern-homelab-brief-s6a2-confirm-at-home.md). The Cloud
// writes a request signed with its pinned member key, Home approves exactly
// that request after the person's passkey step-up in Home's Hub (Homelab
// cannot answer it) and signs the bundle, and the Cloud installs it. Homelab
// carries the three public documents and signs none of them.
const (
	// IdentityMemberJoinCapability marks a Guard whose agent maps the three
	// member join steps below.
	IdentityMemberJoinCapability = "stackkit.identity-member-join.v2"

	HandoffIdentityMemberJoinRequest = "identity-member-join-request"
	HandoffIdentityMemberJoinApprove = "identity-member-join-approve"
	HandoffIdentityMemberJoinInstall = "identity-member-join-install"

	// IdentityMemberJoinRequestSchema is StackKits identity
	// HomeMemberJoinRequestSchema.
	IdentityMemberJoinRequestSchema = "stackkit.homelab-member-join-request/v1"

	// The closed outcomes of `identity join install` and `install-renewal`
	// (StackKits identityJoinInstalled, identityJoinAlreadyInstalled).
	IdentityJoinInstalled        = "installed"
	IdentityJoinAlreadyInstalled = "already-installed"
)

func init() {
	handoffSteps = append(handoffSteps,
		HandoffStep{Name: HandoffIdentityMemberJoinRequest, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityMemberJoinApprove, Authority: true, NeedsDocument: true, ProducesDocument: true},
		HandoffStep{Name: HandoffIdentityMemberJoinInstall, NeedsDocument: true, ProducesDocument: true},
	)
	identityJoinSchemas[HandoffIdentityMemberJoinApprove] = IdentityMemberJoinRequestSchema
	identityJoinSchemas[HandoffIdentityMemberJoinInstall] = homeTrustBundleSchema
}

// IsIdentityMemberJoinStep reports one of the three member join steps. They
// ship with the inter-site link steps: the link release gate applies to them.
func IsIdentityMemberJoinStep(step string) bool {
	return step == HandoffIdentityMemberJoinRequest || step == HandoffIdentityMemberJoinApprove || step == HandoffIdentityMemberJoinInstall
}

// identityMemberJoinArgs renders one member join step as the pinned CLI argv.
func identityMemberJoinArgs(step, file, out string) ([]string, error) {
	switch step {
	case HandoffIdentityMemberJoinRequest:
		return []string{"identity", "join", "request", "--member", "--out", out}, nil
	case HandoffIdentityMemberJoinApprove:
		return []string{"identity", "join", "approve", "--member", "--request", file, "--out", out}, nil
	case HandoffIdentityMemberJoinInstall:
		return []string{"identity", "join", "install", "--member", "--bundle", file}, nil
	}
	return nil, fmt.Errorf("StackKit member join step %q has no command", step)
}

// MemberJoinRequestCode is the code the Hub shows beside the approval and the
// person compares: StackKits identity MemberKeyRequestCode over exactly the
// request bytes the Cloud wrote.
func MemberJoinRequestCode(raw []byte) string {
	sum := sha256.Sum256(raw)
	code := hex.EncodeToString(sum[:8])
	return code[0:4] + "-" + code[4:8] + "-" + code[8:12] + "-" + code[12:16]
}

// The closed field sets of a member join request and install report (StackKits
// identity HomeMemberJoinRequest and cmd identity join install).
var (
	memberJoinRequestFields   = []string{"schema", "stackId", "member", "memberKeyId", "clientKey", "requestedAt", "nonce", "signature"}
	memberJoinMemberFields    = []string{"siteRef", "nodeRef"}
	memberJoinSignatureFields = []string{"keyId", "value"}
	memberJoinInstallFields   = []string{"joined", "outcome", "authoritySiteRef", "hostnames", "expiresAt", "verificationState"}
)

// MemberJoinRequest is what Homelab reads from a member's request: whose it
// is, and the nonce and key Home's answer must name.
type MemberJoinRequest struct {
	StackID     string
	SiteRef     string
	NodeRef     string
	Nonce       string
	ClientKeyID string
	Code        string
}

// ParseMemberJoinRequest checks the Cloud's request against its complete
// public schema, closed at every level and with public keys only, before
// Homelab relays it, and that it names this stack, member site and node. Home
// verifies the signature, the pin and the certificate.
func ParseMemberJoinRequest(raw []byte, stackID, nodeRef string, sites MemberRenewalSites) (MemberJoinRequest, error) {
	fail := func(format string, args ...any) (MemberJoinRequest, error) {
		return MemberJoinRequest{}, fmt.Errorf("the member join request "+format, args...)
	}
	if err := rejectDuplicateJSONNames(raw); err != nil {
		return fail("%v", err)
	}
	var wire struct {
		Schema      string          `json:"schema"`
		StackID     string          `json:"stackId"`
		Member      json.RawMessage `json:"member"`
		MemberKeyID string          `json:"memberKeyId"`
		ClientKey   json.RawMessage `json:"clientKey"`
		RequestedAt string          `json:"requestedAt"`
		Nonce       string          `json:"nonce"`
		Signature   json.RawMessage `json:"signature"`
	}
	if err := decodeClosedJSON(raw, memberJoinRequestFields, &wire); err != nil {
		return fail("%v", err)
	}
	var member struct {
		SiteRef string `json:"siteRef"`
		NodeRef string `json:"nodeRef"`
	}
	if err := decodeClosedJSON(wire.Member, memberJoinMemberFields, &member); err != nil {
		return fail("member %v", err)
	}
	var signature struct {
		KeyID string `json:"keyId"`
		Value string `json:"value"`
	}
	if err := decodeClosedJSON(wire.Signature, memberJoinSignatureFields, &signature); err != nil {
		return fail("signature %v", err)
	}
	var key struct {
		KeyID string `json:"kid"`
	}
	if err := json.Unmarshal(wire.ClientKey, &key); err != nil {
		return fail("carries no client key")
	}
	if err := checkEd25519JWK(wire.ClientKey, key.KeyID); err != nil {
		return fail("client key %v", err)
	}
	requestedAt, err := time.Parse(time.RFC3339, wire.RequestedAt)
	switch {
	case wire.Schema != IdentityMemberJoinRequestSchema:
		return fail("is not a %s document", IdentityMemberJoinRequestSchema)
	case wire.StackID != stackID || member.NodeRef != nodeRef || sites.Member == "" || member.SiteRef != sites.Member:
		return fail("names %s/%s on %s, not %s/%s on %s", wire.StackID, member.NodeRef, member.SiteRef, stackID, nodeRef, sites.Member)
	case !plainToken(wire.MemberKeyID) || !plainToken(wire.Nonce) || !plainToken(signature.KeyID) || !plainToken(signature.Value):
		return fail("names no member key, nonce or signature")
	case err != nil || requestedAt.Location() != time.UTC:
		return fail("has no UTC time")
	}
	return MemberJoinRequest{StackID: wire.StackID, SiteRef: member.SiteRef, NodeRef: member.NodeRef, Nonce: wire.Nonce, ClientKeyID: key.KeyID, Code: MemberJoinRequestCode(raw)}, nil
}

// ParseMemberJoinBundle checks Home's answer to request like a renewed member
// bundle (ParseMemberRenewal), and that it answers exactly this request. The
// member verifies Home's signature against the Home key it pinned at fleet
// join.
func ParseMemberJoinBundle(raw []byte, request MemberJoinRequest, sites MemberRenewalSites) (MemberRenewal, error) {
	if request.StackID == "" || request.NodeRef == "" || request.Nonce == "" || request.ClientKeyID == "" || sites.Authority == "" || sites.Member == "" {
		return MemberRenewal{}, errors.New("Home's member bundle has no request to be checked against")
	}
	if err := rejectDuplicateJSONNames(raw); err != nil {
		return MemberRenewal{}, fmt.Errorf("Home's member bundle %v", err)
	}
	return parseMemberBundle("Home's member bundle", request.StackID+"/"+request.NodeRef, sites, raw, request.Nonce, request.ClientKeyID)
}

// MemberJoinInstalled is the member's install report.
type MemberJoinInstalled struct {
	Outcome   string
	ExpiresAt time.Time
}

// ParseMemberJoinInstalled accepts `identity join install --member`'s report
// only when it confirms the install of exactly the bundle Home signed.
func ParseMemberJoinInstalled(raw []byte, sites MemberRenewalSites, bundle MemberRenewal) (MemberJoinInstalled, error) {
	fail := func(format string, args ...any) (MemberJoinInstalled, error) {
		return MemberJoinInstalled{}, fmt.Errorf("the member's join install report "+format, args...)
	}
	if err := rejectDuplicateJSONNames(raw); err != nil {
		return fail("%v", err)
	}
	var wire struct {
		Joined            bool     `json:"joined"`
		Outcome           string   `json:"outcome"`
		AuthoritySiteRef  string   `json:"authoritySiteRef"`
		Hostnames         []string `json:"hostnames"`
		ExpiresAt         string   `json:"expiresAt"`
		VerificationState string   `json:"verificationState"`
	}
	if err := decodeClosedJSON(raw, memberJoinInstallFields, &wire); err != nil {
		return fail("%v", err)
	}
	expiresAt, err := time.Parse(time.RFC3339, wire.ExpiresAt)
	if !wire.Joined || !validRenewalInstallOutcome(wire.Outcome) || wire.AuthoritySiteRef != sites.Authority ||
		!slices.Equal(wire.Hostnames, bundle.Hostnames) || err != nil || !expiresAt.Equal(bundle.ExpiresAt) {
		return fail("does not confirm the bundle Home signed")
	}
	return MemberJoinInstalled{Outcome: wire.Outcome, ExpiresAt: expiresAt.UTC()}, nil
}

// memberRenewalInstallOutcomes are the outcomes an install-renewal report may
// name.
var memberRenewalInstallOutcomes = []string{IdentityJoinInstalled, IdentityJoinAlreadyInstalled}

func validRenewalInstallOutcome(outcome string) bool {
	return slices.Contains(memberRenewalInstallOutcomes, outcome)
}
