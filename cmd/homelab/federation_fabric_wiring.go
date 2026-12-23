package main

import (
	"context"

	"github.com/kombifyio/homelab/internal/federationfabric"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// federationBindingAdapter is Homelab's inter-site link binding issuer for
// managed Modern deployments. It needs no secret: Homelab authors only the
// opaque binding Home adopts and holds no link key, so it is always wired.
type federationBindingAdapter struct {
	issuer *federationfabric.Issuer
}

func federationBindingIssuer() jobs.FederationBindingIssuer {
	return federationBindingAdapter{issuer: federationfabric.NewIssuer()}
}

func (adapter federationBindingAdapter) Issue(_ context.Context, request jobs.FederationBindingRequest) (jobs.FederationBinding, error) {
	binding, err := adapter.issuer.Issue(federationfabric.IssueRequest{
		TenantID: request.TenantID, StackID: request.StackID, SpecStackID: request.SpecStackID,
		Requirement: request.Requirement, StackKitsVersion: request.StackKitsVersion, CandidateDigest: request.CandidateDigest,
	})
	if err != nil {
		return jobs.FederationBinding{}, err
	}
	homeAddress, cloudAddress := federationfabric.TunnelAddresses(request.TenantID, request.StackID)
	return jobs.FederationBinding{
		JSON: binding.JSON, FabricRef: binding.FabricRef, BindingHash: binding.BindingHash, StackID: binding.StackID,
		HomeNodeRef: binding.HomeNodeRef, CloudNodeRef: binding.CloudNodeRef,
		HomeAddress: homeAddress, CloudAddress: cloudAddress,
	}, nil
}
