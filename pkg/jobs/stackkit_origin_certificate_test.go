package jobs

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/middleware"

	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/originca"
)

type memoryOriginStore struct {
	mu      sync.Mutex
	records map[string]originca.Record
}

func (s *memoryOriginStore) key(tenantID, stackID string) string { return tenantID + "/" + stackID }
func (s *memoryOriginStore) Get(_ context.Context, tenantID, stackID string) (originca.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.records[s.key(tenantID, stackID)]
	if !ok {
		return originca.Record{}, originca.ErrNotFound
	}
	return record, nil
}
func (s *memoryOriginStore) Put(_ context.Context, record originca.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string]originca.Record{}
	}
	s.records[s.key(record.TenantID, record.StackID)] = record
	return nil
}
func (s *memoryOriginStore) MarkInstalled(_ context.Context, tenantID, stackID, id, sha string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.records[s.key(tenantID, stackID)]
	record.InstalledAt, record.CertificateSHA256 = at, sha
	s.records[s.key(tenantID, stackID)] = record
	return nil
}
func (s *memoryOriginStore) ClearRetired(_ context.Context, tenantID, stackID, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	record := s.records[s.key(tenantID, stackID)]
	kept := []string{}
	for _, retired := range record.RetiredIDs {
		if retired != id {
			kept = append(kept, retired)
		}
	}
	record.RetiredIDs = kept
	s.records[s.key(tenantID, stackID)] = record
	return nil
}
func (s *memoryOriginStore) Delete(_ context.Context, tenantID, stackID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, s.key(tenantID, stackID))
	return nil
}

// recordingCA signs the CSRs it is given, like Cloudflare, and records every
// call in order so the test can assert the sequence and the inputs.
type recordingCA struct {
	events []string
	inputs []string
	serial int64
}

func (ca *recordingCA) Issue(_ context.Context, hosts []string, csrPEM string) (originca.Certificate, error) {
	ca.inputs = append(ca.inputs, csrPEM)
	block, _ := pem.Decode([]byte(csrPEM))
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return originca.Certificate{}, err
	}
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca.serial++
	template := &x509.Certificate{
		SerialNumber: big.NewInt(ca.serial), Subject: pkix.Name{CommonName: "test origin ca"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(90 * 24 * time.Hour).Truncate(time.Second),
		DNSNames: hosts,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, csr.PublicKey, caKey)
	if err != nil {
		return originca.Certificate{}, err
	}
	id := fmt.Sprintf("cf-cert-%d", ca.serial)
	ca.events = append(ca.events, "issue:"+id)
	leaf, _ := x509.ParseCertificate(der)
	return originca.Certificate{ID: id, PEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), Hosts: hosts, ExpiresOn: leaf.NotAfter.UTC()}, nil
}

func (ca *recordingCA) Revoke(_ context.Context, id string) error {
	ca.events = append(ca.events, "revoke:"+id)
	return nil
}

// originNode is the node: it generates and keeps the key, returns only a CSR,
// and confirms an install of the certificate that matches its key.
type originNode struct {
	ca       *recordingCA
	key      *ecdsa.PrivateKey
	keyPEM   []byte
	commands []*agentpb.StackKitCommand
}

func (n *originNode) SendStackKitCommand(_ context.Context, _ string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	n.commands = append(n.commands, command)
	result := &agentpb.StackKitResult{CommandId: command.CommandId, Success: true, Release: command.Release, CommandResultSchemaVersion: "stackkit.command-result/v1"}
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST:
		n.ca.events = append(n.ca.events, "node:request")
		n.key, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		keyDER, _ := x509.MarshalECPrivateKey(n.key)
		n.keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
		csrDER, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: command.OriginHosts}, n.key)
		digest := sha256.Sum256(csrDER)
		result.CommandResultJson, _ = json.Marshal(map[string]interface{}{
			"schemaVersion": "stackkit.command-result/v1", "command": "stackkit advanced origin-certificate request", "status": "success",
			"data": map[string]interface{}{
				"schemaVersion": "stackkit.origin-certificate/v1", "phase": "request", "hosts": command.OriginHosts, "keyAlgorithm": "ecdsa-p256",
				"csrPem": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})), "csrSha256": "sha256:" + hex.EncodeToString(digest[:]),
			},
		})
	case agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL:
		n.ca.events = append(n.ca.events, "node:install")
		block, _ := pem.Decode(command.OriginCertificatePem)
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(leaf.Raw)
		result.CommandResultJson, _ = json.Marshal(map[string]interface{}{
			"schemaVersion": "stackkit.command-result/v1", "command": "stackkit advanced origin-certificate install", "status": "success",
			"data": map[string]interface{}{
				"schemaVersion": "stackkit.origin-certificate/v1", "phase": "install", "hosts": leaf.DNSNames, "serialHex": leaf.SerialNumber.Text(16),
				"notBefore": leaf.NotBefore.UTC().Format(time.RFC3339), "notAfter": leaf.NotAfter.UTC().Format(time.RFC3339),
				"certificateSha256": "sha256:" + hex.EncodeToString(digest[:]),
			},
		})
	default:
		return nil, fmt.Errorf("unexpected operation %s", command.Operation)
	}
	return result, nil
}

func originRollout(t *testing.T, hosts []string) (*managedOriginCertificate, *originNode, *recordingCA, *memoryOriginStore) {
	t.Helper()
	ca, store := &recordingCA{}, &memoryOriginStore{}
	return &managedOriginCertificate{service: originca.NewService(ca, nil, store), issuer: staticAdvancedIssuer{}, hosts: hosts}, &originNode{ca: ca}, ca, store
}

func originBase() StackKitLifecycleRequest {
	return StackKitLifecycleRequest{
		StackID: "stack-1", TenantID: "tenant-1", OwnerID: "owner-1", AgentID: "agent-1",
		StackKit: "basement-kit", SpecPath: "stack-spec.yaml",
	}
}

// The key exists on the node only. Everything Homelab hands to Cloudflare,
// persists in custody, sends to the node or returns in a result is a CSR, the
// public certificate or an id.
func TestOriginCertificateKeyNeverLeavesTheNode(t *testing.T) {
	hosts := []string{"app-auth.kombify.me", "app-id.kombify.me", "o-203-0-113-10-443.origin.kombify.me"}
	rollout, node, ca, store := originRollout(t, hosts)
	release := releaseWithAdvancedCatalog(t)

	result, err := rollout.run(context.Background(), node, "job-1", originBase(), release)
	if err != nil {
		t.Fatalf("origin certificate rollout: %v", err)
	}
	if len(node.keyPEM) == 0 {
		t.Fatal("the node generated no key")
	}
	custody, _ := store.Get(context.Background(), "tenant-1", "stack-1")
	encoded, _ := json.Marshal(map[string]interface{}{"custody": custody, "result": result, "ca": ca.inputs})
	for _, command := range node.commands {
		raw, _ := json.Marshal(command)
		encoded = append(encoded, raw...)
	}
	keyDER, _ := x509.MarshalECPrivateKey(node.key)
	rawScalar, _ := node.key.Bytes()
	if originca.ContainsPrivateKey(encoded) || bytes.Contains(encoded, keyDER) || strings.Contains(string(encoded), hex.EncodeToString(rawScalar)) {
		t.Fatal("private key material crossed the control plane")
	}
	if custody.CertificateID != "cf-cert-1" || custody.InstalledAt.IsZero() {
		t.Fatalf("custody = %+v, want the issued id recorded as installed", custody)
	}
}

func TestJobPayloadAuthoritySurvivesRequestAndRejectsTransplant(t *testing.T) {
	job := &Job{ID: "job-1", Type: JobTypeDeploy, TargetID: "stack-1", Payload: map[string]interface{}{"tenant_id": "tenant", "owner_id": "owner"}}
	request := identity.NewContext(t.Context(), &identity.Identity{UserID: "owner", OrgID: "tenant"})
	request = middleware.WithMembershipEntitlements(request, "homelab.inventory.operate", "homelab.inventory.provision")
	request = edgeauth.FlagsToContext(request, edgeauth.FlagSet{Flags: map[string]bool{"self.healing.enabled": true}})
	CaptureJobAuthorization(request, job, "tenant", "owner")
	data, err := json.Marshal(job)
	if err != nil {
		t.Fatal(err)
	}
	var restored Job
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	for _, current := range []*Job{job, &restored} {
		ctx := contextWithJobAuthorization(context.Background(), current)
		if _, present := edgeauth.FlagsFromContext(ctx); present {
			t.Fatal("worker inherited request flags")
		}
		grants, source, ok := middleware.AuthorizedEntitlementsFromContext(ctx)
		if !ok || source != middleware.EntitlementSourceJobPayload || !grants.Has("homelab.inventory.operate") || grants.Has("homelab.inventory.provision") {
			t.Fatal("job did not preserve its exact bounded operate grant")
		}
		if _, signed := middleware.SignedEntitlementsFromContext(ctx); signed {
			t.Fatal("job payload pretended to be an edge signature")
		}
	}
	for _, mutate := range []func(*Job){func(j *Job) { j.ID = "different" }, func(j *Job) { j.Type = JobTypeDestroy }, func(j *Job) { j.TargetID = "other-stack" }, func(j *Job) { j.Payload["tenant_id"] = "other" }, func(j *Job) { j.Payload["owner_id"] = "other" }} {
		var transplanted Job
		if err := json.Unmarshal(data, &transplanted); err != nil {
			t.Fatal(err)
		}
		mutate(&transplanted)
		if _, _, ok := middleware.AuthorizedEntitlementsFromContext(contextWithJobAuthorization(context.Background(), &transplanted)); ok {
			t.Fatal("transplanted job granted authority")
		}
	}
}
