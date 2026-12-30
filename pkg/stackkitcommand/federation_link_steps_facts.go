package stackkitcommand

import (
	"fmt"
	"strings"
	"time"
)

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
