package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// A person's own order carries the plan the Gateway signed into that request.
// An order that Homelab sends itself, such as one that moves to the next
// provider, has no such request behind it. Homelab signs nothing in the
// person's name: it reads the same plan at its two sources, Administration for
// what the subscription grants and Cloud for how many servers it carries, and
// holds the order to the answer. The process that admits the order reads it.

// ownOrderPlan is the answer for one order, or why there is none. Nothing
// outside this package can put it into a context.
type ownOrderPlan struct {
	request    providercontrol.CapacityPolicyRequest
	servers    managedServerBudget
	validUntil time.Time
	err        error
}

type ownOrderPlanKey struct{}

// capacity answers the admission of the order the plan was read for.
func (p ownOrderPlan) capacity(request providercontrol.CapacityPolicyRequest) (providercontrol.CapacityGrant, error) {
	switch {
	case p.err != nil:
		return providercontrol.CapacityGrant{}, p.err
	case p.request != request:
		return providercontrol.CapacityGrant{}, errors.New("the plan was read for another order")
	case !time.Now().Before(p.validUntil):
		return providercontrol.CapacityGrant{}, errors.New("the plan was read too long ago")
	}
	return providercontrol.CapacityGrant{
		ScopeKind: monthlyruntime.CapacityScopeKindOwnerSubject, ScopeID: request.OwnerSubjectID,
		Mode: providercontrol.CapacityMode(p.servers.Mode), Limit: p.servers.Limit,
		// The database knows the budget of a plan under this one name.
		DecisionSource: monthlyruntime.CapacityDecisionSourceSignedRuntimeBudget,
	}, nil
}

// ownOrderPlans returns the reader of the plan behind an order that Homelab
// sends itself, or nil on an edition whose orders no plan limits. It reads
// before the admission opens its transaction, so no lock of the database waits
// for another service.
func ownOrderPlans(edition config.Edition, log *logger.Logger) func(context.Context, jobs.ManagedLeaseRequest) context.Context {
	if !edition.IsSaaS() {
		return nil
	}
	entitlements := newAdministrationEntitlements()
	budgets, err := newManagedAppBudgetReader()
	if err == nil && entitlements == nil {
		err = errors.New("administration entitlements are unreadable")
	}
	if err != nil && log != nil {
		log.Warn("managed_own_order_unavailable", "error", err)
	}
	return func(ctx context.Context, order jobs.ManagedLeaseRequest) context.Context {
		provider, _ := providercatalog.CanonicalProviderID(order.Provider)
		plan := ownOrderPlan{err: err, request: providercontrol.CapacityPolicyRequest{
			TenantID: strings.TrimSpace(order.TenantID), OwnerSubjectID: strings.TrimSpace(order.OwnerID), ProviderID: provider,
		}}
		if err == nil {
			plan.servers, plan.validUntil, plan.err = readOwnOrderPlan(ctx, entitlements, budgets, plan.request, order.Metadata)
		}
		if log != nil {
			log.Info("managed_own_order_plan", "tenant_id", order.TenantID, "stack_id", order.StackID,
				"provider", order.Provider, "generation", order.RuntimeSlotGeneration, "replaces", order.Replaces,
				"mode", plan.servers.Mode, "limit", plan.servers.Limit, "error", plan.err)
		}
		return context.WithValue(ctx, ownOrderPlanKey{}, plan)
	}
}

func readOwnOrderPlan(ctx context.Context, entitlements cloudEntitlementReader, budgets *managedAppBudgetReader, request providercontrol.CapacityPolicyRequest, metadata map[string]string) (managedServerBudget, time.Time, error) {
	granted, err := entitlements.Current(ctx, request.OwnerSubjectID, request.TenantID)
	if err != nil {
		return managedServerBudget{}, time.Time{}, err
	}
	denied := &monthlyruntime.CapacityPolicyDenialError{TenantID: request.TenantID, OwnerSubjectID: request.OwnerSubjectID, ProviderID: request.ProviderID}
	offeringID := string(monthlyruntime.OfferingIDFromMetadata(metadata))
	if decision := monthlyruntime.EvaluateManagedRuntimeOwnOrder(request.ProviderID, offeringID, granted); decision.Denied {
		denied.MissingFeatures = decision.MissingFeatures
		return managedServerBudget{}, time.Time{}, denied
	}
	answer, err := budgets.managedServers(ctx, request.TenantID, request.OwnerSubjectID)
	if err != nil {
		return managedServerBudget{}, time.Time{}, err
	}
	servers := answer.ManagedServers
	if servers == nil || servers.Mode == monthlyruntime.CapacityModeLimited && servers.Limit == 0 {
		return managedServerBudget{}, time.Time{}, denied
	}
	return *servers, answer.ValidUntil, nil
}

const managedServersScope = "entitlements.managed-servers:read"

// managedServerBudget is how many managed servers a plan carries, as the
// Gateway signs it into the owner's own requests.
type managedServerBudget struct {
	Mode  monthlyruntime.CapacityMode `json:"mode"`
	Limit int                         `json:"limit,omitempty"`
}

// managedServersAnswer is Cloud's answer to one request about one person in one
// organization. A plan without managed servers names none.
type managedServersAnswer struct {
	Subject           string               `json:"subject"`
	RequestedTenantID string               `json:"requested_tenant_id"`
	RequestID         string               `json:"request_id"`
	ManagedServers    *managedServerBudget `json:"managed_servers"`
	ValidUntil        time.Time            `json:"valid_until"`
}

func (r *managedAppBudgetReader) managedServers(ctx context.Context, tenantID, ownerID string) (managedServersAnswer, error) {
	var answer managedServersAnswer
	requestID, err := r.read(ctx, managedServersScope, ownerID, tenantID, &answer)
	if err != nil {
		return managedServersAnswer{}, err
	}
	now := time.Now()
	if answer.Subject != ownerID || answer.RequestedTenantID != tenantID || answer.RequestID != requestID ||
		!answer.ValidUntil.After(now) || answer.ValidUntil.After(now.Add(time.Minute)) {
		return managedServersAnswer{}, errors.New("cloud's answer about managed servers is another request's or no longer valid")
	}
	if servers := answer.ManagedServers; servers != nil {
		limited := servers.Mode == monthlyruntime.CapacityModeLimited && servers.Limit >= 0
		if unlimited := servers.Mode == monthlyruntime.CapacityModeUnlimited && servers.Limit == 0; !limited && !unlimited {
			return managedServersAnswer{}, fmt.Errorf("cloud's answer names managed servers in an unknown way (%q)", servers.Mode)
		}
	}
	return answer, nil
}
