package tenantguard

import (
	"context"
	"errors"

	"github.com/kombifyio/homelab/internal/preenrollment"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
)

const (
	// ReasonPlanRequired says that the owner in person acts on their own server
	// or homelab and only the plan is missing. The next step is the plan page,
	// never a retry.
	ReasonPlanRequired = "plan_required"
	// ReasonOwnerDecides says that a household member asked for a change that
	// only the owner of the homelab makes. A plan of the member changes nothing.
	ReasonOwnerDecides = "owner_decides"
	// ReasonAccessDenied is every other definitive denial, above all the server
	// of another person.
	ReasonAccessDenied = "inventory_access_denied"

	// ChangeEntitlement is the signed right to change a running homelab. Every
	// paid plan carries it and no free account does (D-2026-11-10-02).
	ChangeEntitlement = "homelab.inventory.operate"

	adminEntitlement = "homelab.inventory.admin"
)

var (
	// ErrPlanRequired marks a refusal whose only cause is the missing plan.
	ErrPlanRequired = errors.New("a kombify plan is required")
	// ErrOwnerDecides marks the refusal of a household member.
	ErrOwnerDecides = errors.New("the owner of this homelab decides about changes")
	// ErrAccessDenied marks a definitive policy denial.
	ErrAccessDenied = errors.New("inventory access denied")
)

// PlanMissing reports that the person at the keyboard, and not an agent, a tool
// key or the shared demo account, holds no plan with the entitlement. Only an
// identity the Gateway signed can say so: a self-hosted installation has none
// and is never asked for a plan. It says nothing about who owns a server.
func PlanMissing(ctx context.Context, tenantID, subjectID, entitlement string) bool {
	if !middleware.OwnerInPerson(ctx) || preenrollment.AgentCall(ctx) || demoguard.IsDemoSubject(tenantID, subjectID) {
		return false
	}
	grants, _, _ := middleware.AuthorizedEntitlementsFromContext(ctx)
	return !grants.Has(entitlement) && !grants.Has(adminEntitlement)
}

// RequireChangePlan refuses a change of the caller's own running homelab before
// anything is reserved, prepared or written when only the plan is missing. The
// caller has already proved that the homelab is theirs.
func RequireChangePlan(ctx context.Context, tenantID, ownerID string) error {
	if !PlanMissing(ctx, tenantID, ownerID, ChangeEntitlement) {
		return nil
	}
	return PlanDenial(ChangeEntitlement)
}

// PlanDenial is the one answer to a missing plan. Every feature is in every
// paid plan, so it names a plan and never a feature.
func PlanDenial(required string) *httpx.APIError {
	guidance := PlanGuidance()
	return httpx.NewForbiddenError(guidance.Title, ksapi.StructuredError{
		ErrorCode: "entitlement_required", ReasonCode: ReasonPlanRequired,
		RequiredFeatures: []string{required}, MissingFeatures: []string{required}, Guidance: guidance,
	}.Details())
}

// PlanGuidance is the person-facing part of every plan refusal.
func PlanGuidance() ksapi.UserGuidance {
	return ksapi.UserGuidance{
		Title:     "This needs a kombify plan",
		Body:      "Your homelab keeps running as it is. To change it here you need a plan.",
		NextSteps: []string{"Choose a plan in kombify Cloud, then continue here."},
	}
}

func ownerDenial(reason string) *httpx.APIError {
	return httpx.NewForbiddenError("The owner of this homelab decides about changes", ksapi.StructuredError{
		ErrorCode: "access_denied", ReasonCode: reason,
		Guidance: ksapi.UserGuidance{
			Title:     "The owner decides",
			Body:      "Only the owner of this homelab can change it.",
			NextSteps: []string{"Ask the owner to make this change."},
		},
	}.Details())
}

// accessRefusal answers a definitive authorization refusal, or nil when err is
// none. An unavailable policy is none: it stays a retryable failure.
func accessRefusal(err error) *httpx.APIError {
	switch {
	case errors.Is(err, ErrPlanRequired):
		return PlanDenial(ChangeEntitlement)
	case errors.Is(err, ErrOwnerDecides):
		return ownerDenial(ReasonOwnerDecides)
	case errors.Is(err, ErrAccessDenied):
		return ownerDenial(ReasonAccessDenied)
	default:
		return nil
	}
}
