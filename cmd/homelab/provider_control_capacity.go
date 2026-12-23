package main

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

type providerControlCapacityPolicy struct {
	policy monthlyruntime.CapacityPolicyResolver
}

func newProviderControlCapacityPolicy(edition config.Edition) (providercontrol.CapacityPolicyResolver, error) {
	var authority monthlyruntime.CapacityAuthority
	var entitlements monthlyruntime.CommercialEntitlementResolver
	switch edition {
	case config.EditionSelfHostOSS:
		authority = monthlyruntime.CapacityAuthoritySelfHostOSS
	case config.EditionPreview, config.EditionSaaSStandalone, config.EditionSaaSEmbedded:
		authority = monthlyruntime.CapacityAuthoritySignedEdge
		entitlements = func(ctx context.Context, entitlement string) (bool, error) {
			grants, ok := middleware.SignedEntitlementsFromContext(ctx)
			if !ok {
				return false, fmt.Errorf("verified v2 commercial entitlement envelope is missing")
			}
			return grants.Has(entitlement), nil
		}
	default:
		return nil, fmt.Errorf("compose managed runtime capacity policy: unsupported edition %q", edition)
	}
	policy, err := monthlyruntime.NewManagedRuntimeCapacityPolicy(authority, entitlements)
	if err != nil {
		return nil, fmt.Errorf("compose managed runtime capacity policy: %w", err)
	}
	return providerControlCapacityPolicy{policy: policy}, nil
}

func (p providerControlCapacityPolicy) ResolveCapacity(
	ctx context.Context,
	request providercontrol.CapacityPolicyRequest,
) (providercontrol.CapacityGrant, error) {
	if p.policy == nil {
		return providercontrol.CapacityGrant{}, monthlyruntime.ErrCapacityPolicyInvalidConfiguration
	}
	if plan, ok := ctx.Value(ownOrderPlanKey{}).(ownOrderPlan); ok {
		return plan.capacity(request)
	}
	grant, err := p.policy.ResolveCapacity(ctx, monthlyruntime.CapacityPolicyRequest{
		TenantID: request.TenantID, OwnerSubjectID: request.OwnerSubjectID, ProviderID: request.ProviderID,
	})
	if err != nil {
		return providercontrol.CapacityGrant{}, err
	}
	return providercontrol.CapacityGrant{
		ScopeKind: grant.ScopeKind, ScopeID: grant.ScopeID,
		Mode: providercontrol.CapacityMode(grant.Mode), Limit: grant.Limit,
		DecisionSource: grant.DecisionSource,
	}, nil
}

var _ providercontrol.CapacityPolicyResolver = providerControlCapacityPolicy{}

const (
	envManagedDailyCreateLimit      = "HOMELAB_MANAGED_DAILY_CREATE_LIMIT"
	envManagedNewAccountRampHours   = "HOMELAB_MANAGED_NEW_ACCOUNT_RAMP_HOURS"
	envManagedCreateDisabled        = "HOMELAB_MANAGED_CREATE_DISABLED"
	envManagedDailyCreateExceptions = "HOMELAB_MANAGED_DAILY_CREATE_EXCEPTIONS"
	managedDailyCreateLimitCeiling  = 1000
	managedNewAccountRampMaxHours   = 24 * 365
)

// newProviderControlAbuseGuardrails composes the section 6.1 Managed VPS abuse
// policy for the edition. The commercial SaaS editions always enforce it, with
// the Pre-Beta defaults of one creation per account per day and a seven-day
// new-account ramp; a limit of 0 or a ramp of 0 hours is an explicit operator
// opt-out. HOMELAB_MANAGED_CREATE_DISABLED=true is the panic switch for fresh
// creates: it needs a process restart but no code deploy. Any malformed value
// fails composition instead of silently weakening the policy.
// HOMELAB_MANAGED_DAILY_CREATE_EXCEPTIONS names exact accounts (tenant and
// owner subject) with a bounded higher daily limit (D-2026-12-21-03); empty
// means none. selfhost-oss has no commercial abuse surface and gets none.
func newProviderControlAbuseGuardrails(edition config.Edition, getenv func(string) string) (providercontrol.AbuseGuardrails, error) {
	switch edition {
	case config.EditionSelfHostOSS:
		return providercontrol.AbuseGuardrails{}, nil
	case config.EditionPreview, config.EditionSaaSStandalone, config.EditionSaaSEmbedded:
	default:
		return providercontrol.AbuseGuardrails{}, fmt.Errorf("compose managed runtime abuse guardrails: unsupported edition %q", edition)
	}
	guardrails := providercontrol.DefaultAbuseGuardrails()
	if raw := strings.TrimSpace(getenv(envManagedDailyCreateLimit)); raw != "" {
		limit, err := strconv.Atoi(raw)
		if err != nil || limit < 0 || limit > managedDailyCreateLimitCeiling {
			return providercontrol.AbuseGuardrails{}, fmt.Errorf("compose managed runtime abuse guardrails: %s must be an integer from 0 to %d", envManagedDailyCreateLimit, managedDailyCreateLimitCeiling)
		}
		guardrails.DailyCreateLimit = limit
	}
	if raw := strings.TrimSpace(getenv(envManagedNewAccountRampHours)); raw != "" {
		hours, err := strconv.Atoi(raw)
		if err != nil || hours < 0 || hours > managedNewAccountRampMaxHours {
			return providercontrol.AbuseGuardrails{}, fmt.Errorf("compose managed runtime abuse guardrails: %s must be an integer from 0 to %d", envManagedNewAccountRampHours, managedNewAccountRampMaxHours)
		}
		guardrails.NewAccountRampWindow = time.Duration(hours) * time.Hour
	}
	if raw := strings.TrimSpace(getenv(envManagedCreateDisabled)); raw != "" {
		disabled, err := strconv.ParseBool(raw)
		if err != nil {
			return providercontrol.AbuseGuardrails{}, fmt.Errorf("compose managed runtime abuse guardrails: %s must be a boolean", envManagedCreateDisabled)
		}
		guardrails.CreateDisabled = disabled
	}
	exceptions, err := providercontrol.ParseManagedDailyCreateExceptions(getenv(envManagedDailyCreateExceptions))
	if err != nil {
		return providercontrol.AbuseGuardrails{}, fmt.Errorf("compose managed runtime abuse guardrails: %s: %w", envManagedDailyCreateExceptions, err)
	}
	guardrails.DailyCreateExceptions = exceptions
	return guardrails, nil
}
