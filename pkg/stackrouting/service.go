package stackrouting

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

var dnsLabelPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

const cloudflareDNSProvider = "cloudflare"

type Service struct {
	Stacks     controlplane.StackStore
	Servers    controlplane.ServerRuntimeStore
	Store      Store
	Leases     ManagedLeaseLister
	Dispatcher RolloutDispatcher
}

func (s Service) Get(ctx context.Context, principal Principal, stackID string) (*View, error) {
	stack, err := s.requireOwnedStack(ctx, principal, stackID)
	if err != nil {
		return nil, err
	}
	state, err := s.requireStore().Get(ctx, principal.TenantID, stack.ID)
	if err != nil {
		return nil, err
	}
	if state.OwnerSubjectID != principal.OwnerSubjectID {
		return nil, ErrForbidden
	}
	return viewFor(state, false), nil
}

func (s Service) Ensure(ctx context.Context, principal Principal, stackID string, input EnsureInput, opts MutationOptions) (*View, error) {
	stack, err := s.requireOwnedStack(ctx, principal, stackID)
	if err != nil {
		return nil, err
	}
	input, err = normalizeEnsureInput(input)
	if err != nil {
		return nil, err
	}
	key, err := normalizeIdempotencyKey(opts.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	// The routing is part of what a rollout carries to the server, so it is not
	// saved while the owner's choice for the refused settings waits or the
	// home's address changes.
	if err := controlplane.RequireNoOpenChange(stack.Config); err != nil {
		return nil, err
	}
	plan, current, judged, err := s.planDomainRouting(ctx, principal, stack, input.Domain)
	if err != nil {
		return nil, err
	}
	if opts.ExpectedRevision == nil {
		// The write is refused when the routing changed since it was judged. A
		// replay still answers first: the store reads the receipt before this.
		opts.ExpectedRevision = &judged
	}
	if _, err = s.resolveRoutingServer(ctx, principal, stack, input); err != nil {
		return nil, err
	}
	result, err := s.persistDesiredRouting(ctx, principal, stack.ID, input, plan, current, key, opts.ExpectedRevision)
	if err != nil {
		return nil, err
	}
	// A durable idempotency receipt is the complete result of the original
	// mutation. Pending and terminal replays are observation-only. A receipt
	// still at not_requested may recover a lost dispatch response through the
	// dispatcher's own durable key; retrying a failed rollout requires a new key.
	if result.Replay && !recoverableUndispatchedReplay(result.State, input.EnsureRollout) {
		return viewFor(result.State, true), nil
	}
	if !input.EnsureRollout || rolloutAlreadyAccepted(result.State) {
		return viewFor(result.State, result.Replay), nil
	}
	result.State, err = s.dispatchRoutingRollout(ctx, principal, stack.ID, input, key, result.State)
	if err != nil {
		return nil, err
	}
	return viewFor(result.State, result.Replay), nil
}

// RemoveAdditionalDomain detaches a previously connected additional custom
// domain from stack_routing_desired so lapsed/deleted/disconnected domains stop
// driving TLS monitoring and future rollouts. The homelab's primary sign-in
// domain stays untouched (D-2026-12-16-07).
func (s Service) RemoveAdditionalDomain(ctx context.Context, principal Principal, stackID string, input RemoveAdditionalDomainInput, opts MutationOptions) (*View, error) {
	stack, err := s.requireOwnedStack(ctx, principal, stackID)
	if err != nil {
		return nil, err
	}
	domain := normalizeDomainName(input.Domain)
	if err := validateDomain(domain); err != nil {
		return nil, err
	}
	key, err := normalizeIdempotencyKey(opts.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if err := controlplane.RequireNoOpenChange(stack.Config); err != nil {
		return nil, err
	}
	current, err := s.requireStore().Get(ctx, principal.TenantID, stack.ID)
	if err != nil {
		return nil, err
	}
	if current.OwnerSubjectID != principal.OwnerSubjectID {
		return nil, ErrForbidden
	}
	if normalizeDomainName(current.Domain) == domain {
		return nil, ErrHomeAddressFixed
	}
	wasAttached := current.hasAdditionalDomain(domain)
	alreadyRemoved := hasDomainInSlice(current.RemovedAdditionalDomains, domain)
	if !wasAttached && !alreadyRemoved {
		return nil, ErrNotFound
	}
	if !alreadyRemoved && current.RolloutStatus != RolloutCompleted && len(current.RemovedAdditionalDomains) >= maxRemovedAdditionalDomains {
		return nil, fmt.Errorf("%w: pending removed domains must complete rollout before detaching another domain", ErrInvalid)
	}
	if opts.ExpectedRevision == nil {
		rev := current.Revision
		opts.ExpectedRevision = &rev
	}
	nextAdditional := removeAdditionalDomain(current.AdditionalDomains, domain)
	nextRemoved := appendRemovedAdditionalDomain(current.RemovedAdditionalDomains, domain, current.RolloutStatus == RolloutCompleted)
	prunedExpectations, err := pruneDomainExpectations(current.Expectations, current.Domain, domain, additionalDomainNamesFromSlice(nextAdditional))
	if err != nil {
		return nil, err
	}
	nextState := DesiredState{
		TenantID:                 principal.TenantID,
		StackID:                  stack.ID,
		OwnerSubjectID:           principal.OwnerSubjectID,
		ServerID:                 current.ServerID,
		LeaseID:                  current.LeaseID,
		Mode:                     current.Mode,
		Domain:                   current.Domain,
		AdditionalDomains:        nextAdditional,
		RemovedAdditionalDomains: nextRemoved,
		Provenance:               current.Provenance,
		Expectations:             prunedExpectations,
		RolloutStatus:            RolloutNotRequested,
	}
	hash, err := removeRequestHash(principal, stack.ID, RemoveAdditionalDomainInput{Domain: domain, EnsureRollout: input.EnsureRollout})
	if err != nil {
		return nil, fmt.Errorf("%w: hash routing removal request: %v", ErrUnavailable, err)
	}
	result, err := s.requireStore().Put(ctx, PutRequest{
		DesiredState:         nextState,
		IdempotencyKey:       key,
		RequestHash:          hash,
		ExpectedRevision:     opts.ExpectedRevision,
		PreserveExpectations: false,
	})
	if err != nil {
		return nil, err
	}
	if result == nil || result.State == nil {
		return nil, fmt.Errorf("%w: routing store returned no desired state", ErrUnavailable)
	}
	if result.Replay && !recoverableUndispatchedReplay(result.State, input.EnsureRollout) {
		return viewFor(result.State, true), nil
	}
	if !input.EnsureRollout || rolloutAlreadyAccepted(result.State) {
		return viewFor(result.State, result.Replay), nil
	}
	result.State, err = s.dispatchRoutingRollout(ctx, principal, stack.ID, EnsureInput{
		ServerID: current.ServerID,
		LeaseID:  current.LeaseID,
	}, key, result.State)
	if err != nil {
		return nil, err
	}
	return viewFor(result.State, result.Replay), nil
}

func (s Service) ListTargets(ctx context.Context, principal Principal, stackID string) ([]Target, error) {
	stack, err := s.requireOwnedStack(ctx, principal, stackID)
	if err != nil {
		return nil, err
	}
	leases, err := s.listManagedLeases(ctx, principal)
	if err != nil {
		return nil, err
	}
	return s.managedTargets(ctx, principal, stack.ID, leases), nil
}

func (s Service) requireOwnedStack(ctx context.Context, principal Principal, stackID string) (*controlplane.Stack, error) {
	principal.TenantID = strings.TrimSpace(principal.TenantID)
	principal.OwnerSubjectID = strings.TrimSpace(principal.OwnerSubjectID)
	stackID = strings.TrimSpace(stackID)
	if principal.TenantID == "" || principal.OwnerSubjectID == "" || stackID == "" {
		return nil, fmt.Errorf("%w: tenant, owner, and stack id are required", ErrInvalid)
	}
	if s.Stacks == nil {
		return nil, fmt.Errorf("%w: stack store is not configured", ErrUnavailable)
	}
	stack, err := s.Stacks.GetStack(ctx, principal.TenantID, stackID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("%w: load stack: %v", ErrUnavailable, err)
	}
	if stack.OwnerSubjectID != principal.OwnerSubjectID {
		return nil, ErrForbidden
	}
	return stack, nil
}

func (s Service) requireStore() Store {
	if s.Store == nil {
		return unavailableStore{}
	}
	return s.Store
}

type unavailableStore struct{}

func (unavailableStore) Get(context.Context, string, string) (*DesiredState, error) {
	return nil, fmt.Errorf("%w: routing store is not configured", ErrUnavailable)
}

func (unavailableStore) Put(context.Context, PutRequest) (*PutResult, error) {
	return nil, fmt.Errorf("%w: routing store is not configured", ErrUnavailable)
}

func (unavailableStore) MarkRolloutDispatched(context.Context, string, string, int64, string) (*DesiredState, error) {
	return nil, fmt.Errorf("%w: routing store is not configured", ErrUnavailable)
}

func (unavailableStore) MarkRolloutFinished(context.Context, string, string, int64, string, string, string) (*DesiredState, error) {
	return nil, fmt.Errorf("%w: routing store is not configured", ErrUnavailable)
}
