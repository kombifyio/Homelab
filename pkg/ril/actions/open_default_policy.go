package actions

import (
	"slices"
	"strings"

	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
)

// The two closed sets below are Homelab's own statement of the StackKits
// repair policy (kombify-StackKits internal/diagnose/repair_policy.go,
// ADR-0051, D-2026-11-20-06, D-2026-12-11-02 Rules 6 and 7). They are
// restated, never imported: that package belongs to the StackKits module and
// is unreachable from this one, and a card's own read path must stay
// authoritative without another product's process. Before 1.0 both sides move
// in the same change, so a repair action added there is added here too.

// selfHealOpenDefaultActions is the closed allowlist of reversible,
// non-destructive repairs an agent runs without per-card human approval.
// gc-dangling-images is the disk-pressure self-heal of D-2026-12-11-02 Rule 7:
// a host out of disk space is a server error, so the agent reclaims dangling
// images and build cache instead of asking the owner to free space by hand. It
// stays bounded by the 2/signature/hour circuit breaker and by owner
// narrowing, neither of which this projection decides.
var selfHealOpenDefaultActions = []string{
	"restart-service",
	"reconcile-compose",
	"reload-router",
	"renew-tls",
	"retry-appsetup",
	"reconcile-coolify-proxy",
	"gc-dangling-images",
}

// selfHealGuardedActions is the closed set of repairs that delete data, cross
// a custody or security boundary, or widen ingress. Each needs fresh human
// approval every time and is never an open default.
var selfHealGuardedActions = []string{
	"wipe-volume",
	"clear-active-lease",
	"rotate-app-key",
	"restore-over-live",
	"widen-ingress",
	"bind-new-public-domain",
	"delete-resource",
}

// Closed reason codes of one self-heal verdict. They are read-side facts, not
// inputs of any decision.
const (
	SelfHealReasonOpenDefaultReversible = "open_default_reversible_repair"
	SelfHealReasonGuardedAction         = "guarded_human_approval_action"
	SelfHealReasonUnknownAction         = "unknown_repair_action"
	SelfHealReasonConnectorBound        = "connector_bound_card"
	SelfHealReasonDelegatedGrant        = "delegated_grant_required"
	SelfHealReasonHighStakesApproval    = "high_stakes_approval_class"
	SelfHealReasonAdoptionConsent       = "adoption_consent_required"
)

// SelfHealPolicy is the deterministic open-default verdict of exactly one
// card. OpenDefaultAllowed and RequiresHumanApproval are always opposites: a
// card either self-heals by the open default or it waits for a person.
type SelfHealPolicy struct {
	OpenDefaultAllowed    bool
	RequiresHumanApproval bool
	Reason                string
}

// OpenDefaultSelfHealActions returns a copy of the closed reversible
// open-default repair allowlist.
func OpenDefaultSelfHealActions() []string {
	return slices.Clone(selfHealOpenDefaultActions)
}

// GuardedSelfHealActions returns a copy of the closed human-approval-only
// repair set.
func GuardedSelfHealActions() []string {
	return slices.Clone(selfHealGuardedActions)
}

// EvaluateOpenDefaultSelfHealPolicy is the pure, deterministic and
// fail-closed verdict published as a card's open_default_allowed and
// requires_human_approval. It reads only the card's own governed template and
// its own approval record, takes no clock, request, environment or owner
// policy, and can widen nothing:
//
//   - the primitive is an exact member of the closed open-default repair set,
//   - the card binds no connector and carries no delegated grant (a connector
//     grant is a standing permission to mutate another system, so a card that
//     needs one is never open default),
//   - and the card's approval record is not a high-stakes ceremony.
//
// Every other card — guarded/destructive, unknown or empty primitive, any
// connector or grant binding, any high-stakes approval class — requires human
// approval. Callers must treat the zero verdict as "requires approval".
func EvaluateOpenDefaultSelfHealPolicy(card *GovernedCard) SelfHealPolicy {
	guarded := SelfHealPolicy{OpenDefaultAllowed: false, RequiresHumanApproval: true}
	if card == nil {
		guarded.Reason = SelfHealReasonUnknownAction
		return guarded
	}
	primitive := strings.TrimSpace(card.Template.Primitive.ID)
	switch {
	case slices.Contains(selfHealGuardedActions, primitive):
		guarded.Reason = SelfHealReasonGuardedAction
		return guarded
	case !slices.Contains(selfHealOpenDefaultActions, primitive):
		guarded.Reason = SelfHealReasonUnknownAction
		return guarded
	case card.Template.ConnectorBinding != nil:
		guarded.Reason = SelfHealReasonConnectorBound
		return guarded
	case card.Template.Grant != nil:
		guarded.Reason = SelfHealReasonDelegatedGrant
		return guarded
	case highStakesApprovalClass(card.Approval):
		guarded.Reason = SelfHealReasonHighStakesApproval
		return guarded
	case primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef) != "" && strings.TrimSpace(card.Template.ConsentDigest) == "":
		guarded.Reason = SelfHealReasonAdoptionConsent
		return guarded
	}
	return SelfHealPolicy{
		OpenDefaultAllowed:    true,
		RequiresHumanApproval: false,
		Reason:                SelfHealReasonOpenDefaultReversible,
	}
}

// highStakesApprovalClass reports whether the card carries the one ceremony of
// the closed rilaction approval set that outranks the acting agent's own
// equipment. break-glass is the owner's emergency override; a card that needed
// it never reports an open default. The other two classes (owner step-up, and
// the agent-equipment decision every executor-bound card carries) describe who
// answered, not a higher stake, so they leave the verdict unchanged.
//
// ActionTemplate deliberately has no approval-class field: a class can never
// arrive with the card's creation payload, only be stamped by this authority
// when it approves the card.
func highStakesApprovalClass(approval *ApprovalRecord) bool {
	return approval != nil && approval.Class == rilaction.ApprovalClassBreakGlass
}

// StampCardProjections writes the authoritative read-side projections onto the
// card (open-default self-heal verdict and, for adopted-application restarts,
// the post-restart functional-check status derived solely from closed evidence
// summary codes). Never accepts caller-supplied values.
func (c *GovernedCard) StampCardProjections() {
	if c == nil {
		return
	}
	policy := EvaluateOpenDefaultSelfHealPolicy(c)
	c.OpenDefaultAllowed = policy.OpenDefaultAllowed
	c.RequiresHumanApproval = policy.RequiresHumanApproval
	c.FunctionalCheckStatus, c.PostRestartFunctionalCheckStatus = DeriveAdoptedRestartFunctionalCheckStatus(c)
}

func (c *GovernedCard) stampSelfHealPolicy() {
	c.StampCardProjections()
}

const (
	functionalCheckNotRun   = "not_run"
	functionalCheckPending  = "pending"
	functionalCheckRunning  = "running"
	functionalCheckPassed   = "passed"
	functionalCheckFailed   = "failed"
	functionalCheckUnknown  = "unknown"
	evidenceStatusSucceeded = "succeeded"
)

var functionalCheckSummaryCodeMap = map[string]string{
	"functional-check-passed":  functionalCheckPassed,
	"functional-check-failed":  functionalCheckFailed,
	"functional-check-pending": functionalCheckPending,
	"functional-check-running": functionalCheckRunning,
	"functional-check-not-run": functionalCheckNotRun,
	"functional-check-unknown": functionalCheckUnknown,
}

func functionalCheckFromSummaryCodes(codes []string) (string, bool) {
	for _, code := range codes {
		if status, ok := functionalCheckSummaryCodeMap[code]; ok {
			return status, true
		}
	}
	return "", false
}

// DeriveAdoptedRestartFunctionalCheckStatus derives the closed functional-check
// status ("not_run", "pending", "running", "passed", "failed", "unknown") for
// an adopted-application restart-service card from its persisted evidence and
// status. Native StackKits services return ("", "").
func DeriveAdoptedRestartFunctionalCheckStatus(card *GovernedCard) (current, postRestart string) {
	if card == nil || card.Template.Primitive.ID != restartServicePrimitive ||
		primitives.InputValue(card.Template.Inputs, primitives.InputApplicationRef) == "" {
		return "", ""
	}
	if card.Evidence != nil {
		if status, ok := functionalCheckFromSummaryCodes(card.Evidence.SummaryCodes); ok {
			return status, status
		}
		if card.Evidence.Status == evidenceStatusSucceeded {
			return functionalCheckPending, functionalCheckPending
		}
		return functionalCheckNotRun, functionalCheckNotRun
	}
	switch card.Status {
	case string(StatusExecuting):
		return functionalCheckPending, ""
	case cardVerifying:
		return functionalCheckRunning, ""
	case string(StatusCompleted):
		return functionalCheckPending, functionalCheckPending
	case string(StatusFailed):
		return functionalCheckNotRun, functionalCheckNotRun
	default:
		return functionalCheckNotRun, ""
	}
}

// validateNativeRestart re-evaluates the persisted template before the
// Gateway round trip and again under the row lock. The short-lived equipment
// grant belongs to the execution request, never to the original template.
// Connector-bound cards keep their separate live projection check.
func validateNativeRestart(card, observed *GovernedCard, frozen *rilaction.Request) error {
	native := card.Template.Primitive.ID == "restart-service" && card.Template.ConnectorBinding == nil
	wasNative := observed.Template.Primitive.ID == "restart-service" && observed.Template.ConnectorBinding == nil
	if !native && !wasNative {
		return nil
	}
	if !native || !wasNative || card.CardRevision < 1 || card.CardRevision != observed.CardRevision ||
		card.ServerID != observed.ServerID || card.Template.Primitive != observed.Template.Primitive {
		return ErrCardConflict
	}
	verdict := EvaluateOpenDefaultSelfHealPolicy(card)
	if !verdict.OpenDefaultAllowed || verdict.RequiresHumanApproval {
		return ErrApprovalRequired
	}
	if frozen == nil {
		// Never overwrite an approval that appeared while the Decision was
		// being issued, even when it would leave the read-side verdict open.
		if card.Approval != nil || card.Status != "awaiting_approval" {
			return ErrApprovalRequired
		}
		return nil
	}
	profile, ok := primitives.For(card.Template.Primitive)
	approval := card.Approval
	if !ok || approval == nil || !restartApprovedBy(card, approval, profile) || strings.TrimSpace(approval.AuditCorrelation) == "" ||
		approval.binding() != frozen.Approval {
		return ErrCardConflict
	}
	// The Decision ID is stored on the approval, outside the request binding.
	// A concurrent first admission may have no approval on the initial read.
	if observed.Status == "executing" || observed.Status == "verifying" {
		if observed.Approval == nil || observed.Approval.AuditCorrelation != approval.AuditCorrelation {
			return ErrCardConflict
		}
	}
	if rilaction.ValidateRequestShape(*frozen) != nil ||
		len(frozen.Grant.Scopes) != 1 || frozen.Grant.Scopes[0] != profile.GrantScope ||
		frozen.Target != card.Template.Target || !sameInputs(frozen.Inputs, card.Template.Inputs) ||
		frozen.ResolvedPlanHash != card.Template.ResolvedPlanHash || frozen.EvidenceSinkRef != card.Template.EvidenceSinkRef ||
		frozen.Primitive != card.Template.Primitive || frozen.ActionCardID != card.ID ||
		frozen.TenantID != card.TenantID || frozen.StackID != card.Template.StackID ||
		frozen.ExecutionID != card.ExecutionID || frozen.TraceID != card.TraceID || frozen.IdempotencyKey != card.IdempotencyKey {
		return ErrCardConflict
	}
	return nil
}

// restartApprovedBy accepts the equipment answer the Gateway issued, or the
// Owner of the card who approved it on their own self-hosted Homelab. An
// automatic restart has no person, so the second never holds for it.
func restartApprovedBy(card *GovernedCard, approval *ApprovalRecord, profile primitives.Profile) bool {
	switch approval.Class {
	case rilaction.ApprovalClassAgentEquipment:
		return approval.ActorSubjectID == profile.EquipmentPolicyID()
	case rilaction.ApprovalClassOwnerStepUp:
		return card.OwnerSubjectID != "" && approval.ActorSubjectID == card.OwnerSubjectID && !IsManagedRestart(card.ID)
	default:
		return false
	}
}
