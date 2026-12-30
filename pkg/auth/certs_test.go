// Package auth provides mTLS certificate management testing.
package auth

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestVerifyAgentCert_InvalidSignature tests rejection of cert not signed by CA.
func TestVerifyAgentCert_InvalidSignature(t *testing.T) {
	cm := setupTestCertManager(t)

	// Create a self-signed certificate (not signed by CA)
	privateKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "fake-agent"},
		NotBefore:    time.Now(),
		NotAfter:     time.Now().AddDate(1, 0, 0),
	}
	certDER, _ := x509.CreateCertificate(rand.Reader, template, template, &privateKey.PublicKey, privateKey)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	_, err := cm.VerifyAgentCert(certPEM)
	if err == nil {
		t.Error("Expected error for certificate not signed by CA")
	}
}

// TestVerifyAgentCert_Expired tests rejection of expired certificate.
func TestVerifyAgentCert_Expired(t *testing.T) {
	cm := setupTestCertManager(t)

	// Generate a certificate that's already expired
	privateKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "expired-agent"},
		NotBefore:    time.Now().AddDate(-2, 0, 0),
		NotAfter:     time.Now().AddDate(-1, 0, 0), // Expired 1 year ago
	}
	certDER, _ := x509.CreateCertificate(rand.Reader, template, cm.caCert, &privateKey.PublicKey, cm.caKey)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})

	_, err := cm.VerifyAgentCert(certPEM)
	if err == nil {
		t.Error("Expected error for expired certificate")
	}
}

// TestVerifyAgentCert_Revoked tests rejection of revoked certificate.
func TestVerifyAgentCert_Revoked(t *testing.T) {
	cm := setupTestCertManager(t)

	cert, err := cm.GenerateAgentCert("agent-revoked", 365)
	if err != nil {
		t.Fatalf("GenerateAgentCert failed: %v", err)
	}

	// Revoke the certificate
	if err := cm.RevokeCert(cert.Serial); err != nil {
		t.Fatalf("RevokeCert failed: %v", err)
	}

	// Verify should now fail
	_, err = cm.VerifyAgentCert(cert.CertPEM)
	if err == nil {
		t.Error("Expected error for revoked certificate")
	}
}

// TestRevokeCert_Persistence tests that revocation persists to disk.
func TestRevokeCert_Persistence(t *testing.T) {
	tmpDir := t.TempDir()
	caDir := filepath.Join(tmpDir, "ca")

	cm1, err := NewCertManager(caDir)
	if err != nil {
		t.Fatalf("NewCertManager failed: %v", err)
	}

	testSerial := "persistence-test-123"
	if err := cm1.RevokeCert(testSerial); err != nil {
		t.Fatalf("RevokeCert failed: %v", err)
	}

	// Verify file exists
	revokedPath := filepath.Join(caDir, "revoked.txt")
	if _, err := os.Stat(revokedPath); err != nil {
		t.Errorf("Revoked list file not created: %v", err)
	}

	// Create new manager and verify revocation persisted
	cm2, err := NewCertManager(caDir)
	if err != nil {
		t.Fatalf("Second NewCertManager failed: %v", err)
	}

	if !cm2.IsRevoked(testSerial) {
		t.Error("Revocation did not persist to disk")
	}
}

// setupTestCertManager creates a CertManager with a temp directory for testing.
func setupTestCertManager(t *testing.T) *CertManager {
	t.Helper()
	tmpDir := t.TempDir()
	cm, err := NewCertManager(filepath.Join(tmpDir, "ca"))
	if err != nil {
		t.Fatalf("Failed to create test CertManager: %v", err)
	}
	return cm
}
