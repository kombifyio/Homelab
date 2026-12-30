package auth

import (
	"crypto/x509"
	"encoding/pem"
	"testing"
)

func newTestCM(t *testing.T) *CertManager {
	t.Helper()
	cm, err := NewCertManager(t.TempDir())
	if err != nil {
		t.Fatalf("NewCertManager: %v", err)
	}
	return cm
}

func parseLeaf(t *testing.T, certPEM []byte) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode(certPEM)
	if block == nil {
		t.Fatal("failed to decode cert PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse cert: %v", err)
	}
	return cert
}

func TestGenerateAgentCertForTenant_BindsIdentity(t *testing.T) {
	cm := newTestCM(t)
	gc, err := cm.GenerateAgentCertForTenant("agent-1", "tenant-abc", 30)
	if err != nil {
		t.Fatalf("GenerateAgentCertForTenant: %v", err)
	}

	cert := parseLeaf(t, gc.CertPEM)
	// The gRPC Register handler binds CN==agent_id and Organization==tenant.
	if cert.Subject.CommonName != "agent-1" {
		t.Errorf("CN = %q, want agent-1", cert.Subject.CommonName)
	}
	if len(cert.Subject.Organization) != 1 || cert.Subject.Organization[0] != "tenant-abc" {
		t.Errorf("Organization = %v, want [tenant-abc]", cert.Subject.Organization)
	}
	// Must be a client-auth leaf.
	foundClientAuth := false
	for _, eku := range cert.ExtKeyUsage {
		if eku == x509.ExtKeyUsageClientAuth {
			foundClientAuth = true
		}
	}
	if !foundClientAuth {
		t.Error("agent cert missing ClientAuth EKU")
	}
	// Serial on the bundle must match the cert.
	if gc.Serial != cert.SerialNumber.String() {
		t.Errorf("bundle serial %q != cert serial %q", gc.Serial, cert.SerialNumber.String())
	}
	// The CA must accept its own leaf.
	if _, err := cm.VerifyAgentCert(gc.CertPEM); err != nil {
		t.Errorf("VerifyAgentCert rejected freshly issued cert: %v", err)
	}
}
