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
	"errors"
	"fmt"
	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/unifier"

	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/logger"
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

// The superseded certificate is revoked only after the node confirmed the
// install of its replacement, never before.
func TestOriginCertificateReissueRevokesTheOldOneAfterTheNodeInstall(t *testing.T) {
	rollout, node, ca, store := originRollout(t, []string{"app-auth.kombify.me", "o-203-0-113-10-443.origin.kombify.me"})
	release := releaseWithAdvancedCatalog(t)
	if _, err := rollout.run(context.Background(), node, "job-1", originBase(), release); err != nil {
		t.Fatal(err)
	}
	ca.events = nil

	rollout.hosts = []string{"app-auth.kombify.me", "app-photos.kombify.me", "o-203-0-113-10-443.origin.kombify.me"}
	if _, err := rollout.run(context.Background(), node, "job-2", originBase(), release); err != nil {
		t.Fatal(err)
	}
	want := "node:request,issue:cf-cert-2,node:install,revoke:cf-cert-1"
	if got := strings.Join(ca.events, ","); got != want {
		t.Fatalf("sequence = %s, want %s", got, want)
	}
	if custody, _ := store.Get(context.Background(), "tenant-1", "stack-1"); custody.CertificateID != "cf-cert-2" || len(custody.RetiredIDs) != 0 {
		t.Fatalf("custody = %+v, want the new id and nothing left to revoke", custody)
	}
}

// originAwareSender answers the origin certificate operations like a node and
// forwards every other command to the wrapped sender.
type originAwareSender struct {
	inner StackKitCommandSender
	node  *originNode
}

func (s originAwareSender) SendStackKitCommand(ctx context.Context, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_REQUEST ||
		command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_ADVANCED_ORIGIN_CERTIFICATE_INSTALL {
		return s.node.SendStackKitCommand(ctx, agentID, command)
	}
	return s.inner.SendStackKitCommand(ctx, agentID, command)
}

func newOriginAwareSender(inner StackKitCommandSender) (StackKitCommandSender, *originca.Service) {
	ca := &recordingCA{}
	return originAwareSender{inner: inner, node: &originNode{ca: ca}}, originca.NewService(ca, nil, &memoryOriginStore{})
}

// A node whose release predates ADR-0047 renders its own ACME router: the
// managed rollout must not dispatch an origin-certificate operation that
// release cannot serve (the rollout used to fail before apply).
func TestManagedRolloutSkipsOriginCertificateOnNodeACMEReleases(t *testing.T) {
	configureTestStackKitRelease(t)
	catalogPath := filepath.Join(os.Getenv(stackKitReleaseCacheEnv), stackkitrelease.AdvancedOperationsFileName)
	raw, err := os.ReadFile(catalogPath) // #nosec G304 -- test temp dir.
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]interface{}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	kept := []interface{}{}
	for _, entry := range document["operations"].([]interface{}) {
		if !strings.HasPrefix(fmt.Sprint(entry.(map[string]interface{})["operation"]), "public-tls.origin-certificate.") {
			kept = append(kept, entry)
		}
	}
	document["operations"] = kept
	if raw, err = json.Marshal(document); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catalogPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	release, err := configuredTargetStackKitRelease()
	if err != nil || release == nil {
		t.Fatalf("release: %v", err)
	}
	queue := NewQueue(1, logger.New("error", ""))
	t.Cleanup(queue.Stop)
	job := &Job{ID: "job-node-acme", TargetID: "stack-1", Result: map[string]interface{}{}}
	queue.jobs[job.ID] = job
	rollout := &deployRollout{cfg: &ProvisionConfig{}, job: job, q: queue, routeHosts: []string{"demo.kombify.me"}}

	hook, err := rollout.managedOriginCertificate(*release)
	if err != nil || hook != nil {
		t.Fatalf("node-ACME release must skip the origin certificate, got hook=%v err=%v", hook, err)
	}
}

// An origin certificate that cannot be installed must not stop the stack: the
// rollout applies, completes degraded and names public TLS for the repair.
func TestManagedRolloutCompletesDegradedWhenTheOriginCertificateFails(t *testing.T) {
	sender := &recordingStackKitCommandSender{applyStatus: "applied"}
	request := typedStackKitApplyRequest()
	hosts := []string{"app-auth.kombify.me", "o-203-0-113-10-443.origin.kombify.me"}
	request.originCertificate = &managedOriginCertificate{
		service: originca.NewService(nil, &originca.TokenMissingError{}, &memoryOriginStore{}),
		issuer:  staticAdvancedIssuer{}, hosts: hosts,
	}

	result, err := runTypedStackKitApplySequence(context.Background(), sender, "job-1", request, releaseWithAdvancedCatalog(t))
	if err != nil {
		t.Fatalf("rollout failed instead of completing degraded: %v", err)
	}
	applied := false
	for _, command := range sender.commands {
		applied = applied || command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY
	}
	if !applied || resultString(result, "status") != "completed_degraded" {
		t.Fatalf("applied=%v status=%q, want apply dispatched and completed_degraded", applied, resultString(result, "status"))
	}
	if repair := DegradedPublicTLSHosts(result); !slices.Contains(repair, "app-auth.kombify.me") {
		t.Fatalf("degraded public TLS hosts = %v, want the route hostnames for the repair", repair)
	}
}

// degradedApplySender answers APPLY like a StackKits release whose ledger
// completed degraded: a non-zero exit with the public TLS unit waiting for its
// origin certificate.
type degradedApplySender struct{ recordingStackKitCommandSender }

func (s *degradedApplySender) SendStackKitCommand(ctx context.Context, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	result, err := s.recordingStackKitCommandSender.SendStackKitCommand(ctx, agentID, command)
	if err != nil || command.Operation != agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY {
		return result, err
	}
	result.Success, result.ExitCode = false, 1
	result.CommandResultJson, _ = json.Marshal(map[string]interface{}{
		"schemaVersion": "stackkit.command-result/v1", "command": "stackkit apply", "status": "failed",
		"data": map[string]interface{}{
			"schemaVersion": "stackkit.apply-result/v2", "status": "completed_degraded",
			"outcomes": map[string]interface{}{"overall": "completed_degraded", "units": []interface{}{map[string]interface{}{
				"subject": map[string]interface{}{"moduleRef": "stackkits-public-tls-contract", "requirementId": "public-tls"},
				"outcome": "degraded", "failure": map[string]interface{}{"class": "origin_certificate_missing", "retryable": true},
			}}},
		},
	})
	return result, nil
}

// StackKits exits non-zero while a unit is incomplete; a ledger that says the
// core applied completes the rollout degraded with the unit named for repair.
func TestManagedRolloutCompletesDegradedWhenStackKitsReportsADegradedApply(t *testing.T) {
	sender, service := newOriginAwareSender(&degradedApplySender{})
	request := typedStackKitApplyRequest()
	request.originCertificate = &managedOriginCertificate{service: service, issuer: staticAdvancedIssuer{},
		hosts: []string{"app-auth.kombify.me", "o-203-0-113-10-443.origin.kombify.me"}}

	result, err := runTypedStackKitApplySequence(context.Background(), sender, "job-1", request, releaseWithAdvancedCatalog(t))
	if err != nil {
		t.Fatalf("a degraded StackKits Apply failed the rollout: %v", err)
	}
	if resultString(result, "status") != "completed_degraded" || !slices.Contains(DegradedPublicTLSHosts(result), "app-auth.kombify.me") {
		t.Fatalf("status=%q public TLS hosts=%v, want completed_degraded with public TLS named for repair", resultString(result, "status"), DegradedPublicTLSHosts(result))
	}
}

// A unit StackKits could not classify reaches the error report with its own
// failure message, redacted, so an unknown_failure stays diagnosable.
func TestIncompleteApplyReportsTheUnitFailureMessage(t *testing.T) {
	proof := runtimeActionProof("stackkit_rollout", map[string]interface{}{
		"status": "completed_degraded",
		"command_result": map[string]interface{}{"data": map[string]interface{}{
			"outcomes": map[string]interface{}{"overall": "completed_degraded", "units": []interface{}{
				map[string]interface{}{"subject": map[string]interface{}{"workloadRef": "photos"}, "outcome": "applied"},
				map[string]interface{}{
					"subject": map[string]interface{}{"workloadRef": "media"}, "outcome": "failed",
					"failure": map[string]interface{}{"class": "unknown_failure", "message": "not a named component"},
				},
				map[string]interface{}{
					"subject": map[string]interface{}{"workloadRef": "files", "requirementId": "files-runtime"},
					"outcome": "failed", "failure": map[string]interface{}{
						"class": "unknown_failure", "code": "executor-failed",
						"message": "compose up files: pull https://registry.example/cloudreve failed for owner@example.com",
					},
				},
			}},
		}},
	}, "applied")
	components := []interface{}{map[string]interface{}{"component": "files", "reason_code": "unknown_failure"}}
	failure := applyUnitFailures(proof, components)
	if !strings.HasPrefix(failure, "files [executor-failed]: compose up files") || strings.Contains(failure, "media") {
		t.Fatalf("apply failure = %q, want only the named files unit with its code and message", failure)
	}
	reported := stringFromInterface(safeJobCorrelationContext(map[string]interface{}{applyFailureField: failure})[applyFailureField])
	if !strings.Contains(reported, "compose up files") || strings.Contains(reported, "owner@example.com") || strings.Contains(reported, "registry.example") {
		t.Fatalf("reported apply failure = %q, want the message with address and URL redacted", reported)
	}
	if applyUnitFailures(runtimeActionProof("stackkit_rollout", map[string]interface{}{"status": "applied"}, "applied"), components) != "" {
		t.Fatal("an Apply without incomplete units reported a unit failure")
	}
}

// The origin certificate install only writes the certificate: the repair must
// dispatch apply again, bound to the node's re-planned generation and the
// stack's recorded StackSpec, so the node seals its degraded Apply.
func TestPublicTLSRepairRedispatchesApplyAfterTheCertificateInstall(t *testing.T) {
	inner := &recordingStackKitCommandSender{applyStatus: "applied"}
	sender, service := newOriginAwareSender(inner)
	cfg := StackKitLifecycleConfig{Sender: sender, AdvancedIssuer: staticAdvancedIssuer{}, OriginCertificates: service}
	request := originBase()
	request.Operation = StackKitLifecyclePublicTLSRepair
	request.OriginHosts = []string{"app-auth.kombify.me", "o-203-0-113-10-443.origin.kombify.me"}
	request.OwnerApproved = true
	request.StackKit, request.SpecPath, request.WorkingDirectory = "cloud-kit", "stack-spec.bound.yaml", "/opt/stackkit"

	result, err := runAdvancedStackKitLifecycle(context.Background(), cfg, releaseWithAdvancedCatalog(t), "job-1-a1", request)
	if err != nil {
		t.Fatalf("repair: %v", err)
	}
	if result["success"] != true || len(result[DegradedComponentsResultField].([]interface{})) != 0 {
		t.Fatalf("result = %v, want a sealed repair without degraded components", result)
	}
	var apply *agentpb.StackKitCommand
	for _, command := range inner.commands {
		if command.Operation == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLY {
			apply = command
		}
	}
	if apply == nil || apply.ExpectedPlanHash == "" || apply.SpecPath != "stack-spec.bound.yaml" {
		t.Fatalf("apply = %+v, want it dispatched with the planned hash and the bound StackSpec", apply)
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

func TestJobAdmissionDiscardsInjectedAuthorityAndSupportsResultScope(t *testing.T) {
	job := &Job{ID: "job-1", Type: JobTypeDeploy, TargetID: "stack-1", Result: map[string]interface{}{"tenant_id": "tenant", "owner_id": "owner"}}
	ctx := identity.NewContext(t.Context(), &identity.Identity{UserID: "owner", OrgID: "tenant"})
	ctx = middleware.WithMembershipEntitlements(ctx, "homelab.inventory.read")
	CaptureJobAuthorization(ctx, job, "tenant", "owner")
	grants, _, ok := middleware.AuthorizedEntitlementsFromContext(contextWithJobAuthorization(context.Background(), job))
	if !ok || !grants.Has("homelab.inventory.read") || grants.Has("homelab.inventory.operate") {
		t.Fatal("result-scoped job did not receive its exact read grant")
	}
	// Re-admission always replaces an imported reserved field, even when the
	// caller has no authority. Persisted recovery inputs are server-owned rows.
	CaptureJobAuthorization(context.Background(), job, "tenant", "owner")
	if _, _, ok := middleware.AuthorizedEntitlementsFromContext(contextWithJobAuthorization(context.Background(), job)); ok {
		t.Fatal("untrusted payload retained authority at admission")
	}
}

type fakePendingHomeAddressStore struct {
	mu            sync.Mutex
	state         PendingHomeAddressState
	committedDom  string
	committedMail string
	commitCalls   int
	commitSpec    map[string]any
}

func (f *fakePendingHomeAddressStore) InspectPendingHomeAddress(_ context.Context, _, _, _, _ string) (PendingHomeAddressState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, nil
}

func (f *fakePendingHomeAddressStore) CommitPendingHomeAddress(_ context.Context, _, _, _, domain, email string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitCalls++
	f.committedDom = domain
	f.committedMail = email
	f.state.Pending = false
	f.state.Domain = domain
	f.state.Email = email
	if f.commitSpec != nil {
		f.state.SpecV2 = f.commitSpec
	}
	return f.state.SpecV2, nil
}

type fakeHomeAddressSender struct {
	mu      sync.Mutex
	answer  stackkitcommand.HomeAddress
	calls   int
	lastOps []agentpb.StackKitOperation
}

func (f *fakeHomeAddressSender) SendStackKitCommand(_ context.Context, _ string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.lastOps = append(f.lastOps, command.Operation)
	raw, err := stackkitcommand.HomeAddressEnvelope(f.answer)
	if err != nil {
		return nil, err
	}
	return &agentpb.StackKitResult{
		CommandId:                  command.CommandId,
		Release:                    command.Release,
		Success:                    true,
		CommandResultSchemaVersion: stackkitcommand.CommandResultVersion,
		EventsSchemaVersion:        stackkitcommand.RolloutEventVersion,
		CommandResultJson:          raw,
	}, nil
}

func pendingV2SpecFixture(domain string) map[string]any {
	return map[string]any{
		"apiVersion": "kombify.io/v2alpha1",
		"kind":       "StackSpec",
		"kit":        map[string]any{"slug": "basement-kit"},
		"metadata":   map[string]any{"name": "My Home"},
		"network":    map[string]any{"domain": map[string]any{"base": domain}},
		"routes": map[string]any{
			"hub": map[string]any{"host": domain, "exposure": "remote"},
		},
	}
}

func TestEnsurePendingHomeAddressResolvedBackoffDeadlineEmailAndCommit(t *testing.T) {
	configureTestStackKitRelease(t)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	prevNow := pendingHomeAddressNow
	prevDeadline := pendingHomeAddressWaitDeadline
	pendingHomeAddressNow = func() time.Time { return now }
	pendingHomeAddressWaitDeadline = 24 * time.Hour
	t.Cleanup(func() {
		pendingHomeAddressNow = prevNow
		pendingHomeAddressWaitDeadline = prevDeadline
	})

	q := NewQueue(1, logger.Default())
	store := &fakePendingHomeAddressStore{
		state: PendingHomeAddressState{
			Pending:    true,
			SpecV2:     pendingV2SpecFixture(specv2.InstallZonePreview),
			Domain:     specv2.InstallZonePreview,
			OwnerEmail: "  owner@example.com  ",
			StackName:  "My Home",
			AgentID:    "agent-1",
		},
		commitSpec: pendingV2SpecFixture("myhome.kombify.me"),
	}
	sender := &fakeHomeAddressSender{
		answer: stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressWaiting, Email: "owner@example.com"},
	}
	cfg := &ProvisionConfig{
		PendingHomeAddress: store,
		StackKitCommander:  sender,
	}
	job := &Job{
		ID:       "job-home-addr",
		Type:     JobTypeProvision,
		TargetID: "stack-1",
		Payload: map[string]interface{}{
			payloadKeyStackSpecV2: pendingV2SpecFixture(specv2.InstallZonePreview),
			"spec": map[string]interface{}{
				payloadKeyStackSpecV2: pendingV2SpecFixture(specv2.InstallZonePreview),
				"domain":              specv2.InstallZonePreview,
				"domain_base":         specv2.InstallZonePreview,
			},
			"intent_raw": "name: my-home\nkit: basement-kit\nnetwork:\n  domain: sh.kombify.me\nmetadata:\n  domain_base: sh.kombify.me\n",
		},
		Result: map[string]interface{}{
			leaseIDField:        "lease-1",
			operationIDField:    "op-1",
			"runtime_server_id": "srv-1",
		},
	}
	req := AutoDeployAdmissionRequest{TenantID: "t1", OwnerID: "u1", StackID: "stack-1"}

	// 1. Verify stepped backoff progression: 5s -> 10s -> 20s -> 30s -> 60s -> 60s.
	wantDelays := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second, 60 * time.Second, 60 * time.Second}
	for i, want := range wantDelays {
		err := ensurePendingHomeAddressResolved(t.Context(), cfg, job, q, req)
		waitErr, ok := asJobWaitError(err)
		if !ok || waitErr.Reason != WaitReasonHomeAddressConfirmation {
			t.Fatalf("poll %d: err = %v, want JobWaitError(%s)", i+1, err, WaitReasonHomeAddressConfirmation)
		}
		if waitErr.ResumeAfter != want {
			t.Fatalf("poll %d: ResumeAfter = %s, want %s", i+1, waitErr.ResumeAfter, want)
		}
		now = now.Add(waitErr.ResumeAfter)
	}

	// 2. Mismatched confirmed email must NOT commit.
	sender.answer = stackkitcommand.HomeAddress{
		State:  stackkitcommand.HomeAddressConfirmed,
		Domain: "stolen.kombify.me",
		Email:  "intruder@example.com",
	}
	err := ensurePendingHomeAddressResolved(t.Context(), cfg, job, q, req)
	waitErr, ok := asJobWaitError(err)
	if !ok || waitErr.Reason != WaitReasonHomeAddressConfirmation {
		t.Fatalf("email mismatch: err = %v, want wait", err)
	}
	if store.commitCalls != 0 {
		t.Fatalf("email mismatch committed %d times, want 0", store.commitCalls)
	}
	if got := stringFromMap(job.Snapshot().Result, "home_address_state"); got != "email_mismatch" {
		t.Fatalf("email mismatch home_address_state = %q (cause=%v), want email_mismatch", got, waitErr.Cause)
	}

	// 3. Matching email (case-insensitive + whitespace) commits, updates intent_raw,
	//    and returns a short replay wait so disk artifacts are rewritten before deploy.
	sender.answer = stackkitcommand.HomeAddress{
		State:  stackkitcommand.HomeAddressConfirmed,
		Domain: "myhome.kombify.me",
		Email:  "OWNER@Example.com",
	}
	err = ensurePendingHomeAddressResolved(t.Context(), cfg, job, q, req)
	waitErr, ok = asJobWaitError(err)
	if !ok || waitErr.Reason != WaitReasonHomeAddressConfirmation || waitErr.ResumeAfter != pendingHomeAddressResolutionReplayDelay {
		t.Fatalf("commit replay wait: err = %v, want short JobWaitError(%s)", err, pendingHomeAddressResolutionReplayDelay)
	}
	if store.commitCalls != 1 || store.committedDom != "myhome.kombify.me" {
		t.Fatalf("commit = (%d, %q), want (1, myhome.kombify.me)", store.commitCalls, store.committedDom)
	}
	snap := job.Snapshot()
	if payloadDomainIsInstallZonePreview(snap.Payload) {
		t.Fatalf("payload still contains placeholder after commit: %#v", snap.Payload)
	}
	if raw, _ := snap.Payload["intent_raw"].(string); strings.Contains(raw, specv2.InstallZonePreview) || !strings.Contains(raw, "myhome.kombify.me") {
		t.Fatalf("intent_raw not updated after commit:\n%s", raw)
	}
	// On the following replay, ensurePendingHomeAddressResolved passes through cleanly.
	if err := ensurePendingHomeAddressResolved(t.Context(), cfg, job, q, req); err != nil {
		t.Fatalf("post-commit replay returned error: %v", err)
	}

	// 4. Deadline expiry stops cleanly without polling the guest again.
	expiredJob := &Job{
		ID:       "job-expired",
		Type:     JobTypeProvision,
		TargetID: "stack-expired",
		Payload:  map[string]interface{}{payloadKeyStackSpecV2: pendingV2SpecFixture(specv2.InstallZonePreview)},
		Result: map[string]interface{}{
			leaseIDField:                      "lease-exp",
			operationIDField:                  "op-exp",
			"runtime_server_id":               "srv-exp",
			homeAddressWaitStartedAtResultKey: now.Add(-25 * time.Hour).Format(time.RFC3339Nano),
		},
	}
	expiredStore := &fakePendingHomeAddressStore{
		state: PendingHomeAddressState{Pending: true, Domain: specv2.InstallZonePreview, OwnerEmail: "owner@example.com", AgentID: "agent-1"},
	}
	callsBefore := sender.calls
	err = ensurePendingHomeAddressResolved(t.Context(), &ProvisionConfig{PendingHomeAddress: expiredStore, StackKitCommander: sender}, expiredJob, q, req)
	if !errors.Is(err, ErrPendingHomeAddressTimeout) {
		t.Fatalf("expired wait err = %v, want ErrPendingHomeAddressTimeout", err)
	}
	if sender.calls != callsBefore {
		t.Fatalf("expired wait polled guest %d extra times, want 0", sender.calls-callsBefore)
	}
	if got := stringFromMap(expiredJob.Snapshot().Result, "home_address_reason"); got != HomeAddressConfirmationTimeoutReason {
		t.Fatalf("expired home_address_reason = %q, want %q", got, HomeAddressConfirmationTimeoutReason)
	}
}

func TestDeploySpecHasUnresolvedInstallZonePreviewChecksAllInputs(t *testing.T) {
	dir := t.TempDir()
	persister, err := unifier.NewSpecPersisterWithPath(dir)
	if err != nil {
		t.Fatalf("NewSpecPersisterWithPath: %v", err)
	}
	cleanPayload := map[string]interface{}{payloadKeyStackSpecV2: pendingV2SpecFixture("myhome.kombify.me")}
	cleanKomb := &core.KombinationSpec{Name: "myhome", Network: core.NetworkSpec{Domain: "myhome.kombify.me"}}

	if deploySpecHasUnresolvedInstallZonePreview(persister, cleanKomb, cleanPayload) {
		t.Fatal("clean deploy inputs flagged as unresolved placeholder")
	}
	if !deploySpecHasUnresolvedInstallZonePreview(persister, &core.KombinationSpec{Network: core.NetworkSpec{Domain: specv2.InstallZonePreview}}, cleanPayload) {
		t.Fatal("kombSpec.Network.Domain placeholder was not rejected")
	}
	if !deploySpecHasUnresolvedInstallZonePreview(persister, &core.KombinationSpec{Metadata: map[string]string{"domain_base": "sh.kombify.me"}}, cleanPayload) {
		t.Fatal("kombSpec.Metadata placeholder was not rejected")
	}
	projectedPath := filepath.Join(filepath.Dir(persister.GetStackSpecPath()), projectedStackSpecFilename)
	rawProj, _ := json.Marshal(pendingV2SpecFixture(specv2.InstallZonePreview))
	if err := os.WriteFile(projectedPath, rawProj, 0o600); err != nil {
		t.Fatalf("write projected spec: %v", err)
	}
	if !deploySpecHasUnresolvedInstallZonePreview(persister, cleanKomb, cleanPayload) {
		t.Fatal("projected v2 spec on disk with sh.kombify.me was not rejected")
	}
	rawCleanProj, _ := json.Marshal(pendingV2SpecFixture("myhome.kombify.me"))
	if err := os.WriteFile(projectedPath, rawCleanProj, 0o600); err != nil {
		t.Fatalf("write clean projected spec: %v", err)
	}
	if _, _, err := persister.SaveStackSpecBytes([]byte("domain: sh.kombify.me\n")); err != nil {
		t.Fatalf("SaveStackSpecBytes: %v", err)
	}
	if !deploySpecHasUnresolvedInstallZonePreview(persister, cleanKomb, cleanPayload) {
		t.Fatal("stack-spec.yaml on disk with sh.kombify.me was not rejected")
	}
	if _, _, err := persister.SaveStackSpecBytes([]byte("domain: myhome.kombify.me\n")); err != nil {
		t.Fatalf("SaveStackSpecBytes clean: %v", err)
	}
	if deploySpecHasUnresolvedInstallZonePreview(persister, cleanKomb, cleanPayload) {
		t.Fatal("fully resolved disk + payload inputs were still rejected")
	}
}

// teardownInventory answers only what a removal asks of the port authority.
type teardownInventory struct {
	portinventory.LifecycleAuthority
}

func (teardownInventory) ReleaseTeardownSnapshot(context.Context, portinventory.TeardownSnapshot) error {
	return nil
}

func sealedTeardownSnapshot(t *testing.T, serverIDs ...string) portinventory.TeardownSnapshot {
	t.Helper()
	snapshot := portinventory.TeardownSnapshot{
		APIVersion: portinventory.TeardownSnapshotAPIVersion, TenantID: "tenant", OwnerSubjectID: "owner", KitDeploymentID: "stack",
		Generations: []portinventory.TeardownGeneration{},
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, serverID := range serverIDs {
		snapshot.Generations = append(snapshot.Generations, portinventory.TeardownGeneration{
			GenerationRef: portinventory.GenerationRef{
				ServerRef: portinventory.ServerRef{TenantID: "tenant", ServerID: serverID, ServerGeneration: 1},
				StackID:   "stack", ResolvedPlanHash: digest,
			},
			ClaimSetDigest: digest, NodeRefs: []string{"home"},
		})
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	snapshot.SnapshotDigest = fmt.Sprintf("sha256:%x", sha256.Sum256(raw))
	return snapshot
}

// Removing a home gives its own kombify.me address up, which cannot be taken
// back. Only the entry of a home its owner detached goes without it: there the
// home keeps running.
func TestRemovalKeepsTheAddressOnlyOfAHomeItsOwnerDetached(t *testing.T) {
	t.Setenv("KOMBIFY_ME_API_KEY", "")
	server := func(id string, disconnected bool) OfflineRemovalServerEvidence {
		return OfflineRemovalServerEvidence{ServerID: id, AgentID: "agent-" + id, OwnerDisconnected: disconnected}
	}
	for name, tc := range map[string]struct {
		claims   []string
		evidence []OfflineRemovalServerEvidence
		giveUp   bool // the owner says the detached server no longer exists
		none     bool // the home has no address of its own
		kept     bool
	}{
		"detached":                         {claims: []string{"home"}, evidence: []OfflineRemovalServerEvidence{server("home", true)}, kept: true},
		"detached, given up":               {claims: []string{"home"}, evidence: []OfflineRemovalServerEvidence{server("home", true)}, giveUp: true},
		"detached without an address":      {claims: []string{"home"}, evidence: []OfflineRemovalServerEvidence{server("home", true)}, none: true},
		"confirmed gone":                   {claims: []string{"home"}, evidence: []OfflineRemovalServerEvidence{server("home", false)}},
		"one of two home servers detached": {claims: []string{"home", "second"}, evidence: []OfflineRemovalServerEvidence{server("home", true), server("second", false)}},
	} {
		t.Run(name, func(t *testing.T) {
			evidence, err := NewOfflineRemovalEvidence("stack", "tenant", "owner", time.Now(), tc.evidence)
			if err != nil {
				t.Fatal(err)
			}
			released, retired, recorded := 0, 0, 0
			q := NewQueue(1, nil)
			job := &Job{
				ID: "job", Type: JobTypeDestroy, TargetID: "stack",
				Payload: map[string]interface{}{tenantIDField: "tenant", "owner_id": "owner", ManagedRuntimeDecommissionRequiredField: false},
				Result: map[string]interface{}{
					PortTeardownSnapshotResultField:   sealedTeardownSnapshot(t, tc.claims...),
					OfflineRemovalEvidenceResultField: evidence,
				},
			}
			handler := DestroyHandler(&ProvisionConfig{
				WorkDir: t.TempDir(), PortInventory: teardownInventory{},
				AddressRelease: func(context.Context, string, string, string) error { released++; return nil },
				AddressKeep:    func(context.Context, string, string, string) (bool, error) { recorded++; return !tc.none, nil },
				OfflineServerRetirer: func(context.Context, OfflineServerRetireRequest) (OfflineServerRetireResult, error) {
					retired++
					return OfflineServerRetireResult{}, nil
				},
			})
			if tc.giveUp {
				job.Payload[ReleaseAddressPayloadField] = true
			}
			if err := handler(t.Context(), job, q); err != nil {
				t.Fatalf("removal failed: %v", err)
			}
			if keptField := job.Snapshot().Result[HomeAddressKeptResultField] == true; keptField != tc.kept || (released == 0) != (tc.kept || tc.none) || (recorded == 1) != (tc.kept || tc.none) || retired != len(tc.evidence) {
				t.Fatalf("kept=%v released=%d retired=%d, want kept=%v", keptField, released, retired, tc.kept)
			}
		})
	}

	// A Modern Homelab's cloud server holds no port claims: detaching only that
	// one is no reason to keep the address of the home that is removed.
	cloudOnly := OfflineRemovalEvidence{Servers: []OfflineRemovalServerEvidence{server("cloud", true)}}
	if cloudOnly.HomeDisconnected(sealedTeardownSnapshot(t, "home")) || cloudOnly.HomeDisconnected(sealedTeardownSnapshot(t)) {
		t.Fatal("a detached cloud server counted as a detached home")
	}

	// Evidence that does not belong to this removal gives nothing up.
	released := false
	foreign, err := NewOfflineRemovalEvidence("other-stack", "tenant", "owner", time.Now(), []OfflineRemovalServerEvidence{server("home", true)})
	if err != nil {
		t.Fatal(err)
	}
	job := &Job{
		ID: "job", Type: JobTypeDestroy, TargetID: "stack",
		Payload: map[string]interface{}{tenantIDField: "tenant", "owner_id": "owner", ManagedRuntimeDecommissionRequiredField: false},
		Result: map[string]interface{}{
			PortTeardownSnapshotResultField: sealedTeardownSnapshot(t, "home"), OfflineRemovalEvidenceResultField: foreign,
		},
	}
	err = DestroyHandler(&ProvisionConfig{
		WorkDir: t.TempDir(), PortInventory: teardownInventory{},
		AddressRelease: func(context.Context, string, string, string) error { released = true; return nil },
	})(t.Context(), job, NewQueue(1, nil))
	if err == nil || released {
		t.Fatalf("unreadable evidence: err=%v released=%v", err, released)
	}
}

// A home that was taken over again from a server its owner had detached holds
// its address only on that server: Homelab's enrollment stayed with the record
// removed before. In kombify Cloud only such a home is asked for its address.
func TestRemovalOfATakenOverHomeLetsItsServerGiveTheAddressBack(t *testing.T) {
	t.Setenv("KOMBIFY_ME_INSTALL_ZONES", "true")
	t.Setenv("KOMBIFY_ME_API_KEY", "test-key")
	for name, takenOver := range map[string]bool{"taken over": true, "set up here": false} {
		t.Run(name, func(t *testing.T) {
			sender := &fakeHomeAddressSender{answer: stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressNone}}
			job := &Job{ID: "job", Type: JobTypeDestroy, TargetID: "stack", Result: map[string]interface{}{}}
			if takenOver {
				job.Result[TakenOverHomeResultField] = true
			}
			err := withdrawHomeAddresses(t.Context(), &ProvisionConfig{StackKitCommander: sender}, job,
				[]LocalStackKitTeardownServerAuthority{{ServerID: "home", AgentID: "agent"}}, "tenant", releaseWithAdvancedCatalog(t))
			asked := slices.Equal(sender.lastOps, []agentpb.StackKitOperation{agentpb.StackKitOperation_STACKKIT_OPERATION_HOME_ADDRESS_WITHDRAW})
			if err != nil || asked != takenOver || !asked && sender.calls != 0 {
				t.Fatalf("operations = %v, %v; want asked=%v", sender.lastOps, err, takenOver)
			}
		})
	}
}
