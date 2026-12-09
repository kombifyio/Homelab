// Package securityupdate is the customer's security-update authorization:
// which security updates kombify may apply on the customer's behalf, per
// tenant with a per-server override (platform-d298i3).
//
// The policy is staged. It is stored and read, and every remote security
// action passes AuthorizeRemoteAction, which refuses any tier without a
// recorded legal approval of the Terms tier that covers it. No tier carries
// one yet, so no remote security action on a customer node is admitted.
//
// Boundaries that hold in every tier (CONSTITUTION.md rules 19 and 20,
// GUARD-RELIABILITY-SECURITY-TARGET.md §4.5):
//   - Advisories are information, never blocked: they reach the owner through
//     the authorized channels in every tier, `off` included.
//   - A node action runs only through the StackKit installed on that node.
//   - A node kombify cannot currently observe is `unknown`: it receives no
//     remote action and is never reported as protected.
package securityupdate

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Tier is one level of the customer's security-update authorization.
type Tier string

const (
	// Off is the default and what a missing, invalid or unreadable policy
	// means: kombify takes no security-update action on the customer's
	// behalf. Advisories are still shown and notified.
	Off Tier = "off"
	// AdvisoryOnly correlates advisories against the observed inventory and
	// offers the checked fix with one click; nothing changes without it.
	AdvisoryOnly Tier = "advisory_only"
	// AutomaticCheckedFixes applies fixes kombify checked (a verified
	// `tested` qualification for the node's exact tuple) in the maintenance
	// window with a checkpoint and automatic rollback (§4.5 Automatic).
	AutomaticCheckedFixes Tier = "automatic_checked_fixes"
	// OptOutCVSS7 would apply checked fixes for CVSS >= 7 unless the customer
	// opted out. Modelled only: not selectable, not approved.
	OptOutCVSS7 Tier = "opt_out_cvss7"
	// BreakGlass would fix or isolate a node under confirmed active
	// exploitation at once. Modelled only: not selectable, not approved.
	BreakGlass Tier = "break_glass"
)

// Inherit is the request value that removes a server's override so the
// server follows the tenant default again. It is never stored.
const Inherit = "inherit"

// Default is the tier of a tenant or server without a stored policy.
const Default = Off

// TierInfo describes one tier for the API and its agent tools.
type TierInfo struct {
	Tier Tier `json:"tier"`
	// Selectable is false for tiers that are modelled but not offered.
	Selectable bool `json:"selectable"`
	// RemoteAction is true for tiers that would let kombify act on a node
	// without the owner's click.
	RemoteAction bool `json:"remote_action"`
	// LegalApproval names the recorded decision row that approved the Terms
	// tier; empty while legal review is pending.
	LegalApproval string `json:"legal_approval,omitempty"`
}

// tiers is the closed catalogue, in the order of increasing authority.
var tiers = []TierInfo{
	{Tier: Off, Selectable: true},
	{Tier: AdvisoryOnly, Selectable: true},
	{Tier: AutomaticCheckedFixes, Selectable: true, RemoteAction: true},
	{Tier: OptOutCVSS7, RemoteAction: true},
	{Tier: BreakGlass, RemoteAction: true},
}

// legalApprovals maps a tier to the DECISIONS.md row that recorded the legal
// approval of its Terms text (for example "D-2027-01-15-02"). It is read from
// legal_approvals.json, the reviewed declaration, and changes only by a
// reviewed pull request after that row exists; it is empty until then, so
// AuthorizeRemoteAction refuses every remote security action.
var legalApprovals = map[Tier]string{}

// legalApprovalSchema is the only schema legal_approvals.json may declare.
const legalApprovalSchema = "homelab.security-update-legal-approvals/v1"

// legalDecisionRow is the shape of a DECISIONS.md row id.
var legalDecisionRow = regexp.MustCompile(`^D-\d{4}-\d{2}-\d{2}-\d{2}$`)

// legalApprovalDeclaration is the reviewed record of which Terms tiers legal
// has approved. It records no approval now; adding one is a data change in
// this file, never a code change in the guard.
//
//go:embed legal_approvals.json
var legalApprovalDeclaration []byte

func init() {
	approvals, err := parseLegalApprovals(legalApprovalDeclaration)
	if err != nil {
		// Fail closed: a declaration that cannot be read approves nothing.
		return
	}
	legalApprovals = approvals
}

// parseLegalApprovals reads the reviewed declaration. It admits only the exact
// schema, tiers of the catalog and DECISIONS.md row ids, and any unknown
// field, unknown tier or malformed row rejects the whole declaration, so a
// typo never activates a tier.
func parseLegalApprovals(raw []byte) (map[Tier]string, error) {
	approvals := map[Tier]string{}
	var declaration struct {
		Schema    string            `json:"schema"`
		Approvals map[string]string `json:"approvals"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&declaration); err != nil {
		return approvals, err
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return approvals, fmt.Errorf("legal approvals: trailing data after the declaration")
	}
	if declaration.Schema != legalApprovalSchema {
		return approvals, fmt.Errorf("legal approvals: schema %q is not %q", declaration.Schema, legalApprovalSchema)
	}
	for name, decision := range declaration.Approvals {
		tier := Tier(name)
		if !tierInCatalog(tier) {
			return map[Tier]string{}, fmt.Errorf("legal approvals: tier %q is not in the catalog", name)
		}
		if !legalDecisionRow.MatchString(decision) {
			return map[Tier]string{}, fmt.Errorf("legal approvals: tier %q names %q, not a DECISIONS.md row", name, decision)
		}
		approvals[tier] = decision
	}
	return approvals, nil
}

// tierInCatalog reports whether tier is one of the modeled tiers. It reads
// only the static catalog, so it is safe during package initialization.
func tierInCatalog(tier Tier) bool {
	for _, info := range tiers {
		if info.Tier == tier {
			return true
		}
	}
	return false
}

// Tiers returns the catalogue with each tier's recorded legal approval.
func Tiers() []TierInfo {
	out := make([]TierInfo, len(tiers))
	for i, info := range tiers {
		info.LegalApproval = legalApprovals[info.Tier]
		out[i] = info
	}
	return out
}

func lookup(tier Tier) (TierInfo, bool) {
	for _, info := range Tiers() {
		if info.Tier == tier {
			return info, true
		}
	}
	return TierInfo{}, false
}

// Known reports whether tier is in the catalogue.
func Known(tier Tier) bool {
	_, ok := lookup(tier)
	return ok
}

// ParseSelectable reads a tier a person or agent chose. It refuses unknown
// tiers and the modelled tiers that are not offered.
func ParseSelectable(value string) (Tier, error) {
	tier := Tier(strings.TrimSpace(value))
	info, ok := lookup(tier)
	switch {
	case !ok:
		return "", fmt.Errorf("unknown security-update tier %q", value)
	case !info.Selectable:
		return "", fmt.Errorf("security-update tier %q is not offered", value)
	}
	return tier, nil
}

// Stored reads a persisted tier; anything not selectable reads as Default.
func Stored(value string) Tier {
	tier, err := ParseSelectable(value)
	if err != nil {
		return Default
	}
	return tier
}

// Effective is the tier that governs a server: its override when set, else
// the tenant default, else Default.
func Effective(tenantDefault, serverOverride string) Tier {
	if strings.TrimSpace(serverOverride) != "" {
		return Stored(serverOverride)
	}
	return Stored(tenantDefault)
}

// Refusal reasons of AuthorizeRemoteAction.
const (
	ReasonTierUnknown            = "tier_unknown"
	ReasonTierNotSelectable      = "tier_not_selectable"
	ReasonTierGrantsNoAction     = "tier_grants_no_remote_action"
	ReasonTierNotLegallyApproved = "tier_not_legally_approved"
	ReasonNodeUnknown            = "node_unknown"
)

// ErrRemoteActionRefused is wrapped by every refusal.
var ErrRemoteActionRefused = errors.New("remote security action refused")

// RefusalError carries the reason a remote security action was refused.
type RefusalError struct {
	Tier   Tier
	Reason string
}

func (e *RefusalError) Error() string {
	return fmt.Sprintf("%s: tier %q: %s", ErrRemoteActionRefused, e.Tier, e.Reason)
}

func (e *RefusalError) Unwrap() error { return ErrRemoteActionRefused }

// RemoteActionRequest is one security action kombify would start on a node
// without the owner's click (a patch or an isolation).
type RemoteActionRequest struct {
	// Tier is the effective tier of the target server.
	Tier Tier
	// NodeObserved is true only when the node is connected with fresh
	// evidence; an offline or local-only node is `unknown`.
	NodeObserved bool
}

// AuthorizeRemoteAction is the single gate for every security action kombify
// would start on a customer node without the owner's click. It fails closed:
// it admits only a selectable tier that grants remote action, whose Terms
// text has a recorded legal approval, on a node with fresh evidence. Even an
// admitted action runs only through that node's StackKit.
func AuthorizeRemoteAction(req RemoteActionRequest) error {
	info, ok := lookup(req.Tier)
	switch {
	case !ok:
		return &RefusalError{Tier: req.Tier, Reason: ReasonTierUnknown}
	case !info.Selectable:
		return &RefusalError{Tier: req.Tier, Reason: ReasonTierNotSelectable}
	case !info.RemoteAction:
		return &RefusalError{Tier: req.Tier, Reason: ReasonTierGrantsNoAction}
	case strings.TrimSpace(info.LegalApproval) == "":
		return &RefusalError{Tier: req.Tier, Reason: ReasonTierNotLegallyApproved}
	case !req.NodeObserved:
		return &RefusalError{Tier: req.Tier, Reason: ReasonNodeUnknown}
	}
	return nil
}

// RefusalReason returns the reason of a refusal, or "" when err is nil.
func RefusalReason(err error) string {
	var refusal *RefusalError
	if errors.As(err, &refusal) {
		return refusal.Reason
	}
	if err != nil {
		return ReasonTierUnknown
	}
	return ""
}
