package main

import (
	"testing"

	"github.com/kombifyio/homelab/pkg/auth"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/grpcserver"
)

func TestHostedEditionsNeverIssueGRPCAgentIdentities(t *testing.T) {
	server := &grpcserver.Server{}
	certManager := &auth.CertManager{}
	for _, edition := range []config.Edition{config.EditionPreview, config.EditionSaaSStandalone, config.EditionSaaSEmbedded} {
		if issuer := editionAgentIdentityIssuer(edition, server, certManager, true); issuer != nil {
			t.Fatalf("edition %s issues gRPC agent identities with an agent CA configured", edition)
		}
	}
	if issuer := editionAgentIdentityIssuer(config.EditionSelfHostOSS, server, certManager, true); issuer == nil {
		t.Fatal("self-hosted edition lost gRPC agent identity issuance")
	}
}
