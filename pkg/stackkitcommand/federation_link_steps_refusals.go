package stackkitcommand

import (
	"fmt"
	"strconv"
	"strings"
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

// KnownLinkReason accepts exact node refusals and local link-step reasons.
// In particular, arbitrary text containing a known code is not a reason.
func KnownLinkReason(code string) bool {
	switch code {
	case LinkReasonStepFailed, LinkReasonMemberRevokeIncomplete, LinkReasonGuardUpdateRequired,
		LinkReasonStackKitsUnavailable, LinkReasonIssuerUnavailable, LinkReasonCloudNoPublicAddress,
		LinkReasonNodeUnavailable, LinkReasonNodeMismatch:
		return true
	}
	_, ok := linkRefusalCodes[code]
	return ok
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
