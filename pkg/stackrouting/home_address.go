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
const managedAddressParent = "kombify.me"

var (
	// ErrHomePending: the owner has no home with exactly one active managed
	// main server yet.
	ErrHomePending = errors.New("stackrouting: no home can take the domain yet")
	// ErrHomeChoiceRequired: several homes could take the domain. Nothing
	// picks one for the owner.
	ErrHomeChoiceRequired = errors.New("stackrouting: several homes could take the domain")
	// ErrHomeAddressFixed: the home was set up at another address. StackKits
	// binds the home's sign-in to that address and refuses a rollout that moves
	// it, and a saved routing would stop every later rollout of the home too.
	ErrHomeAddressFixed = errors.New("stackrouting: the home keeps the address it was set up with")
)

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
			if desired != nil && desired.Domain == domain {
				return nil, ErrHomePending
			}
			continue
		}
		if !addressOpenFor(stack, desired, domain) {
			fixed = true
			continue
		}
		home := HomeForDomain{Target: targets[0]}
		if desired != nil {
			home.Revision, home.RolloutStatus, home.RolloutJobID = desired.Revision, desired.RolloutStatus, desired.RolloutJobID
			if desired.Domain == domain {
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

// requireOpenAddress refuses a routing that would move a home away from the
// address it was set up with, before anything is saved. It returns the routing
// revision it judged, so the write can insist on exactly that state.
func (s Service) requireOpenAddress(ctx context.Context, principal Principal, stack *controlplane.Stack, domain string) (int64, error) {
	desired, err := s.desiredRouting(ctx, principal, stack.ID)
	if err != nil {
		return 0, err
	}
	if !addressOpenFor(stack, desired, domain) {
		return 0, ErrHomeAddressFixed
	}
	if desired == nil {
		return 0, nil
	}
	return desired.Revision, nil
}

// addressOpenFor reports whether a home can serve domain as its address.
//
// A saved routing alone fixes nothing: StackKits binds the address when a
// rollout sets the home up. So a home whose accepted rollout names the domain
// is open, and one whose accepted rollout names another domain is not. A
// routing that names the domain but was never accepted counts only while the
// home is not running: a running home was set up at the address its setup has,
// and a row saved before this rule would start a rollout StackKits refuses.
// Without an accepted rollout a home is open for the address its setup has, for
// a kombify.me address while it has none, and for any domain before its first
// rollout: the orchestrator leaves "pending" before it hands the first job out.
func addressOpenFor(stack *controlplane.Stack, desired *DesiredState, domain string) bool {
	status := strings.ToLower(strings.TrimSpace(stack.Status))
	if desired != nil {
		accepted := rolloutAlreadyAccepted(desired)
		if desired.Domain == domain && (accepted || status != "running") {
			return true
		}
		if accepted && desired.Domain != domain {
			return false
		}
	}
	base := setupDomainBase(stack.Config)
	if base == domain {
		return true
	}
	if (base == "" || base == managedAddressParent) && strings.HasSuffix(domain, "."+managedAddressParent) {
		return true
	}
	switch status {
	case "draft", "pending":
		return true
	default:
		return false
	}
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
