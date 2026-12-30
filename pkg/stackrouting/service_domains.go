package stackrouting

import (
	"context"
	"fmt"
	"strings"
)

const maxRemovedAdditionalDomains = 64

func (s Service) persistDesiredRouting(ctx context.Context, principal Principal, stackID string, input EnsureInput, plan domainPlan, current *DesiredState, idempotencyKey string, expectedRevision *int64) (*PutResult, error) {
	primaryDomain := input.Domain
	primaryProvenance := input.Provenance
	var additional []AdditionalDomain
	var removed []string
	if current != nil {
		removed = append([]string(nil), current.RemovedAdditionalDomains...)
	}
	switch plan.kind {
	case domainPlanAdditional:
		primaryDomain = plan.primaryDomain
		if current != nil && normalizeDomainName(current.Domain) == primaryDomain {
			primaryProvenance = current.Provenance
			additional = mergeAdditionalDomain(current.AdditionalDomains, AdditionalDomain{
				Domain:     input.Domain,
				Provenance: input.Provenance,
			})
		} else {
			primaryProvenance = primarySetupProvenance(primaryDomain)
			additional = []AdditionalDomain{{Domain: input.Domain, Provenance: input.Provenance}}
		}
		removed = removeDomainFromSlice(removed, input.Domain)
		if len(additional) > maxAdditionalDomains {
			return nil, fmt.Errorf("%w: at most %d additional domains may be connected to one homelab", ErrInvalid, maxAdditionalDomains)
		}
	default:
		if current != nil && normalizeDomainName(current.Domain) == primaryDomain && len(current.AdditionalDomains) > 0 {
			additional = cloneAdditionalDomains(current.AdditionalDomains)
		}
	}
	expected, err := NormalizeExpectations(Expectations{}, primaryDomain)
	if err != nil {
		return nil, err
	}
	if input.Expectations != nil {
		expected, err = NormalizeExpectations(*input.Expectations, primaryDomain, additionalDomainNamesFromSlice(additional)...)
		if err != nil {
			return nil, err
		}
	}
	state := DesiredState{
		TenantID:                 principal.TenantID,
		StackID:                  stackID,
		OwnerSubjectID:           principal.OwnerSubjectID,
		ServerID:                 input.ServerID,
		LeaseID:                  input.LeaseID,
		Mode:                     input.Mode,
		Domain:                   primaryDomain,
		AdditionalDomains:        additional,
		RemovedAdditionalDomains: removed,
		Provenance:               primaryProvenance,
		Expectations:             expected,
		RolloutStatus:            RolloutNotRequested,
	}
	hash, err := requestHash(principal, stackID, input)
	if err != nil {
		return nil, fmt.Errorf("%w: hash routing request: %v", ErrUnavailable, err)
	}
	result, err := s.requireStore().Put(ctx, PutRequest{
		DesiredState: state, IdempotencyKey: idempotencyKey,
		RequestHash: hash, ExpectedRevision: expectedRevision,
		PreserveExpectations: input.Expectations == nil,
	})
	if err != nil {
		return nil, err
	}
	if result == nil || result.State == nil {
		return nil, fmt.Errorf("%w: routing store returned no desired state", ErrUnavailable)
	}
	return result, nil
}

func primarySetupProvenance(domain string) Provenance {
	if domain == managedAddressParent || isManagedAddressDomain(domain) {
		return Provenance{Source: "stack_setup", DNSProvider: "kombify"}
	}
	return Provenance{Source: "stack_setup", DNSProvider: "external"}
}

func mergeAdditionalDomain(existing []AdditionalDomain, next AdditionalDomain) []AdditionalDomain {
	next.Domain = normalizeDomainName(next.Domain)
	out := make([]AdditionalDomain, 0, len(existing)+1)
	replaced := false
	for _, item := range existing {
		item.Domain = normalizeDomainName(item.Domain)
		if item.Domain == "" {
			continue
		}
		if item.Domain == next.Domain {
			if !replaced {
				out = append(out, next)
				replaced = true
			}
			continue
		}
		out = append(out, item)
	}
	if !replaced {
		out = append(out, next)
	}
	return out
}

func cloneAdditionalDomains(in []AdditionalDomain) []AdditionalDomain {
	if len(in) == 0 {
		return nil
	}
	out := make([]AdditionalDomain, len(in))
	copy(out, in)
	return out
}

func additionalDomainNamesFromSlice(in []AdditionalDomain) []string {
	if len(in) == 0 {
		return nil
	}
	names := make([]string, 0, len(in))
	for _, item := range in {
		if name := normalizeDomainName(item.Domain); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func removeAdditionalDomain(existing []AdditionalDomain, target string) []AdditionalDomain {
	target = normalizeDomainName(target)
	if len(existing) == 0 {
		return nil
	}
	out := make([]AdditionalDomain, 0, len(existing))
	for _, item := range existing {
		if normalizeDomainName(item.Domain) == target {
			continue
		}
		out = append(out, item)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func hasDomainInSlice(values []string, target string) bool {
	target = normalizeDomainName(target)
	for _, item := range values {
		if normalizeDomainName(item) == target {
			return true
		}
	}
	return false
}

func removeDomainFromSlice(values []string, target string) []string {
	target = normalizeDomainName(target)
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, item := range values {
		name := normalizeDomainName(item)
		if name == "" || name == target {
			continue
		}
		out = append(out, name)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func appendRemovedAdditionalDomain(existing []string, domain string, allowPruneReconciled bool) []string {
	domain = normalizeDomainName(domain)
	out := make([]string, 0, len(existing)+1)
	alreadyPresent := false
	for _, item := range existing {
		name := normalizeDomainName(item)
		if name == "" {
			continue
		}
		if name == domain {
			alreadyPresent = true
		}
		out = append(out, name)
	}
	if alreadyPresent {
		return out
	}
	out = append(out, domain)
	if allowPruneReconciled && len(out) > maxRemovedAdditionalDomains {
		out = out[len(out)-maxRemovedAdditionalDomains:]
	}
	return out
}

func pruneDomainExpectations(in Expectations, primaryDomain, removedDomain string, remainingAdditional []string) (Expectations, error) {
	pruned := CloneExpectations(in)
	filteredDNS := make([]DNSRecord, 0, len(pruned.DNS))
	for _, rec := range pruned.DNS {
		name := normalizeDomainName(rec.Name)
		if name == removedDomain || strings.HasSuffix(name, "."+removedDomain) {
			continue
		}
		filteredDNS = append(filteredDNS, rec)
	}
	pruned.DNS = filteredDNS
	tlsHost := normalizeDomainName(pruned.TLS.Hostname)
	if tlsHost == removedDomain || strings.HasSuffix(tlsHost, "."+removedDomain) {
		pruned.TLS = TLSExpectation{Hostname: primaryDomain}
	}
	return NormalizeExpectations(pruned, primaryDomain, remainingAdditional...)
}
