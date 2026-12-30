package stackrouting

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

// managedAddressParent is the platform's own address domain. A setup keeps it
// as a placeholder until its first rollout binds an install zone below it.
const (
	managedAddressParent = "kombify.me"
	managedSignInParent  = "kombifyid.com"
	localOnlyDomain      = "lab.home"
	maxAdditionalDomains = 16
)

var (
	// ErrHomePending: the owner has no home with exactly one active managed
	// main server yet.
	ErrHomePending = errors.New("stackrouting: no home can take the domain yet")
	// ErrHomeChoiceRequired: several homes could take the domain. Nothing
	// picks one for the owner.
	ErrHomeChoiceRequired = errors.New("stackrouting: several homes could take the domain")
	// ErrHomeAddressFixed: the home cannot replace its address and has no bound
	// primary address beside which the requested domain can be added.
	ErrHomeAddressFixed = errors.New("stackrouting: the home keeps the address it was set up with")
)

type domainPlanKind int

const (
	domainPlanRefused domainPlanKind = iota
	domainPlanOverlap
	domainPlanPrimary
	domainPlanAdditional
)

type domainPlan struct {
	kind          domainPlanKind
	primaryDomain string
}

// HomeForDomain is the one home a domain of its owner can be connected to, with
// the revision and rollout an attach has to name to act on this exact state.
type HomeForDomain struct {
	Target
	Revision int64
	// RolloutStatus is empty before the first routing.
	RolloutStatus string
	RolloutJobID  string
}

// FindHomeForDomain names the owner's home for a domain. It reads only: the
// caller sends the complete target back to connect the domain.
func (s Service) FindHomeForDomain(ctx context.Context, principal Principal, domain string) (*HomeForDomain, error) {
	principal.TenantID = strings.TrimSpace(principal.TenantID)
	principal.OwnerSubjectID = strings.TrimSpace(principal.OwnerSubjectID)
	domain = normalizeDomainName(domain)
	if principal.TenantID == "" || principal.OwnerSubjectID == "" {
		return nil, fmt.Errorf("%w: tenant and owner are required", ErrInvalid)
	}
	if err := validateDomain(domain); err != nil {
		return nil, err
	}
	if s.Stacks == nil {
		return nil, fmt.Errorf("%w: stack store is not configured", ErrUnavailable)
	}
	leases, err := s.listManagedLeases(ctx, principal)
	if err != nil {
		return nil, err
	}
	stacks, err := s.Stacks.ListStacksByTenant(ctx, principal.TenantID)
	if err != nil {
		return nil, fmt.Errorf("%w: load stacks: %v", ErrUnavailable, err)
	}
	var open []HomeForDomain
	fixed := false
	overlap := false
	for i := range stacks {
		stack := &stacks[i]
		if stack.OwnerSubjectID != principal.OwnerSubjectID || stack.DeletedAt != nil {
			continue
		}
		desired, err := s.desiredRouting(ctx, principal, stack.ID)
		if err != nil {
			return nil, err
		}
		targets := s.managedTargets(ctx, principal, stack.ID, leases)
		if len(targets) != 1 {
			// No main server yet, or a replacement in progress with two. A home
			// that already has the domain keeps it meanwhile; no other home does.
			if desired != nil && desired.HasDomain(domain) {
				return nil, ErrHomePending
			}
			continue
		}
		switch planDomainForHome(stack, desired, domain).kind {
		case domainPlanRefused:
			fixed = true
			continue
		case domainPlanOverlap:
			overlap = true
			continue
		}
		home := HomeForDomain{Target: targets[0]}
		if desired != nil {
			home.Revision, home.RolloutStatus, home.RolloutJobID = desired.Revision, desired.RolloutStatus, desired.RolloutJobID
			if desired.HasDomain(domain) {
				return &home, nil
			}
		}
		open = append(open, home)
	}
	switch {
	case len(open) == 1:
		return &open[0], nil
	case len(open) > 1:
		return nil, ErrHomeChoiceRequired
	case overlap:
		return nil, fmt.Errorf("%w: domain overlaps an existing address of this homelab", ErrInvalid)
	case fixed:
		return nil, ErrHomeAddressFixed
	default:
		return nil, ErrHomePending
	}
}

func (s Service) desiredRouting(ctx context.Context, principal Principal, stackID string) (*DesiredState, error) {
	desired, err := s.requireStore().Get(ctx, principal.TenantID, stackID)
	if errors.Is(err, ErrNotFound) {
		return nil, nil
	}
	return desired, err
}

// planDomainRouting resolves whether domain sets the home's primary address or
// is added beside its fixed primary address (D-2026-12-16-07), before anything
// is saved. It returns the current state and revision it judged so the write
// can insist on exactly that state.
func (s Service) planDomainRouting(ctx context.Context, principal Principal, stack *controlplane.Stack, domain string) (domainPlan, *DesiredState, int64, error) {
	desired, err := s.desiredRouting(ctx, principal, stack.ID)
	if err != nil {
		return domainPlan{}, nil, 0, err
	}
	plan := planDomainForHome(stack, desired, domain)
	switch plan.kind {
	case domainPlanOverlap:
		return domainPlan{}, nil, 0, fmt.Errorf("%w: domain overlaps an existing address of this homelab", ErrInvalid)
	case domainPlanRefused:
		return domainPlan{}, nil, 0, ErrHomeAddressFixed
	}
	if desired == nil {
		return plan, nil, 0, nil
	}
	return plan, desired, desired.Revision, nil
}

// planDomainForHome decides how a home serves domain:
//   - Before the home's first accepted rollout (draft/pending, or matching its
//     own setup domain, or assigning a kombify.me zone to a home still carrying
//     the unallocated kombify.me placeholder), domain can be set as the primary
//     address.
//   - Once the home is already set up at a bound primary address (an accepted
//     rollout domain, a bound stack_spec_v2 domain, or the authoritative
//     kombify_me_address_zone recorded in RuntimeSummary after rollout), its
//     sign-in address stays fixed and a non-overlapping custom domain is added
//     beside it as an additional address (D-2026-12-16-07, platform-do1401).
//     Legacy split-prefix homes have no owned zone and stay refused.
//   - Any additional domain that overlaps the primary domain, another
//     additional domain, or an existing route host is refused so Hub/service/
//     sign-in host collisions can never be persisted.
//   - A home that failed or is running with only the unallocated kombify.me
//     placeholder and no recorded managed address binding has no bound primary
//     address to add beside and stays refused for custom domains.
func planDomainForHome(stack *controlplane.Stack, desired *DesiredState, domain string) domainPlan {
	domain = normalizeDomainName(domain)
	if domain == "" || isSignInParentDomain(domain) || isReservedCustomDomain(domain) {
		return domainPlan{kind: domainPlanRefused}
	}
	status := strings.ToLower(strings.TrimSpace(stack.Status))
	base := setupDomainBase(stack.Config)
	boundPrimary := boundPrimaryDomain(stack)
	if desired != nil {
		accepted := rolloutAlreadyAccepted(desired)
		desiredPrimary := normalizeDomainName(desired.Domain)
		primaryLocked := accepted || len(desired.AdditionalDomains) > 0 || len(desired.RemovedAdditionalDomains) > 0
		if desiredPrimary == domain && (primaryLocked || status != "running") {
			return domainPlan{kind: domainPlanPrimary, primaryDomain: domain}
		}
		if desired.hasAdditionalDomain(domain) && desiredPrimary != "" && (primaryLocked || isUsableFixedPrimary(desiredPrimary) || boundPrimary != "") {
			return domainPlan{kind: domainPlanAdditional, primaryDomain: desiredPrimary}
		}
		if primaryLocked && desiredPrimary != "" && desiredPrimary != domain {
			return planAdditionalBeside(stack, desired, desiredPrimary, domain)
		}
	}
	if base == domain && base != managedAddressParent && !isLocalOnlyDomain(base) {
		return domainPlan{kind: domainPlanPrimary, primaryDomain: domain}
	}
	// A home still carrying the unallocated kombify.me placeholder (and no
	// recorded bound zone/prefix) can take an explicit <zone>.kombify.me
	// allocation, including recovery from a failed/running placeholder rollout.
	if boundPrimary == "" && (base == "" || base == managedAddressParent) && isManagedAddressDomain(domain) {
		return domainPlan{kind: domainPlanPrimary, primaryDomain: domain}
	}
	switch status {
	case "draft", "pending":
		if domain == managedAddressParent {
			return domainPlan{kind: domainPlanRefused}
		}
		return domainPlan{kind: domainPlanPrimary, primaryDomain: domain}
	default:
		if boundPrimary != "" {
			if boundPrimary == domain {
				return domainPlan{kind: domainPlanPrimary, primaryDomain: boundPrimary}
			}
			return planAdditionalBeside(stack, desired, boundPrimary, domain)
		}
		return domainPlan{kind: domainPlanRefused}
	}
}

func planAdditionalBeside(stack *controlplane.Stack, desired *DesiredState, primary, domain string) domainPlan {
	if !canAddAsAdditionalDomain(domain) {
		return domainPlan{kind: domainPlanRefused}
	}
	if overlapsExistingAddresses(stack, desired, primary, domain) {
		return domainPlan{kind: domainPlanOverlap}
	}
	return domainPlan{kind: domainPlanAdditional, primaryDomain: primary}
}

// overlapsExistingAddresses reports whether adding domain would collide with
// the home's primary domain, another additional domain, or any existing route
// host (for example photos.<primary> or id.<primary>).
func overlapsExistingAddresses(stack *controlplane.Stack, desired *DesiredState, primary, domain string) bool {
	if domainsOverlap(domain, primary) {
		return true
	}
	if desired != nil {
		for _, extra := range desired.AdditionalDomains {
			other := normalizeDomainName(extra.Domain)
			if other != "" && other != domain && domainsOverlap(domain, other) {
				return true
			}
		}
	}
	for _, host := range setupRouteHosts(stack.Config) {
		if domainsOverlap(domain, host) {
			return true
		}
	}
	return false
}

func domainsOverlap(a, b string) bool {
	a = normalizeDomainName(a)
	b = normalizeDomainName(b)
	if a == "" || b == "" {
		return false
	}
	return a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a)
}

// boundPrimaryDomain returns the authoritative primary address of an already
// set-up single-document home: first a non-placeholder stack_spec_v2 domain
// base, then the kombify_me_address_zone recorded in RuntimeSummary by a
// completed rollout. Legacy two-document split-prefix homes without a zone stay
// refused so no rollout can fail on split-file CAS.
func boundPrimaryDomain(stack *controlplane.Stack) string {
	if stack == nil {
		return ""
	}
	if base := setupDomainBase(stack.Config); isUsableFixedPrimary(base) {
		return base
	}
	if zone := normalizeDomainName(anyString(stack.RuntimeSummary["kombify_me_address_zone"])); isUsableFixedPrimary(zone) {
		return zone
	}
	return ""
}

func setupRouteHosts(config map[string]any) []string {
	spec := mapFromAny(config["stack_spec_v2"])
	routes := mapFromAny(spec["routes"])
	if len(routes) == 0 {
		return nil
	}
	hosts := make([]string, 0, len(routes))
	for _, raw := range routes {
		route := mapFromAny(raw)
		host := normalizeDomainName(anyString(route["host"]))
		if host != "" && !strings.HasSuffix(host, "."+managedAddressParent) && !strings.HasSuffix(host, ".invalid") {
			hosts = append(hosts, host)
		}
	}
	return hosts
}

func isManagedAddressDomain(domain string) bool {
	domain = normalizeDomainName(domain)
	return strings.HasSuffix(domain, "."+managedAddressParent)
}

func isSignInParentDomain(domain string) bool {
	domain = normalizeDomainName(domain)
	return domain == managedSignInParent || strings.HasSuffix(domain, "."+managedSignInParent)
}

func isLocalOnlyDomain(domain string) bool {
	domain = normalizeDomainName(domain)
	return domain == localOnlyDomain || strings.HasSuffix(domain, "."+localOnlyDomain)
}

func isReservedCustomDomain(domain string) bool {
	domain = normalizeDomainName(domain)
	return domain == "invalid" || strings.HasSuffix(domain, ".invalid") || isLocalOnlyDomain(domain)
}

func isUsableFixedPrimary(base string) bool {
	base = normalizeDomainName(base)
	return base != "" && base != managedAddressParent && !isSignInParentDomain(base) && !isReservedCustomDomain(base)
}

// canAddAsAdditionalDomain reports whether domain can be served as an
// additional custom domain beside a home's primary address. Platform-managed
// kombify.me zones, the bare kombify.me parent, sign-in domains, and local-only
// domains are never added as custom additional domains.
func canAddAsAdditionalDomain(domain string) bool {
	domain = normalizeDomainName(domain)
	if domain == "" || domain == managedAddressParent || isManagedAddressDomain(domain) {
		return false
	}
	return !isSignInParentDomain(domain) && !isReservedCustomDomain(domain)
}

// setupDomainBase reads network.domain.base of the stored StackSpec.
func setupDomainBase(config map[string]any) string {
	spec := mapFromAny(config["stack_spec_v2"])
	domain := mapFromAny(mapFromAny(spec["network"])["domain"])
	return normalizeDomainName(anyString(domain["base"]))
}

func normalizeDomainName(domain string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
}
