package httpguard

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

type connectorExecutor func(*agentpb.StackKitCommand) *agentpb.StackKitResult

// Invalid offers never enter the journal. Acknowledge their rejection using
// an in-memory transport so these tests cannot leave the process.
type rejectionSink struct{}

func (rejectionSink) RoundTrip(req *http.Request) (*http.Response, error) {
	var request durableRequest
	if err := json.NewDecoder(req.Body).Decode(&request); err != nil {
		return nil, err
	}
	data, err := json.Marshal(map[string]any{"data": guardbinding.Acknowledgement{Acknowledged: true, Revision: request.Report.Revision, Digest: request.Report.Digest}})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
}

func (f connectorExecutor) Execute(_ context.Context, command *agentpb.StackKitCommand) *agentpb.StackKitResult {
	return f(command)
}

func recoveryCommand(t *testing.T) *agentpb.StackKitCommand {
	t.Helper()
	var request stackkitcommand.ConnectorRequest
	hash := "sha256:" + strings.Repeat("3", 64)
	request.SchemaVersion = stackkitcommand.ApplicationConnectorRequestSchema
	request.Connector.Action = "ensure"
	request.Connector.ExpectedGuard = "guard:srv/worker"
	request.Connector.EnableAssistIfMissing = true
	request.Connector.Binding = stackkitcommand.ConnectorSource{
		ResourceID: "service", ServiceRevision: 9, ContainerID: strings.Repeat("1", 64), ImageDigest: hash,
		Node: stackkitcommand.ConnectorNode{SiteRef: "site", NodeRef: "node", ExecutionChannelRef: "channel"},
	}
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	return &agentpb.StackKitCommand{
		CommandId: "job-1", ApplicationOperationId: "job-1", OwnerApproved: true,
		TimeoutSeconds: 300, OutputDirectory: "deploy",
		Operation:        agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR,
		Release:          &agentpb.StackKitReleasePin{Version: "v0.64.18", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)},
		WorkingDirectory: "/opt/stackkit", SpecPath: "stackkit.yaml", StackkitInstanceId: "sk-home", ServiceKey: "smart-home",
		LocalSiteRef: "site", LocalNodeRef: "node", LocalExecutionChannelRef: "channel", ApplicationConnectorRequestJson: encoded, ExpectedPlanHash: hash,
	}
}

func signedConnectorOffer(t *testing.T, signer *guardbinding.Signer, cmd *agentpb.StackKitCommand) *offeredCommand {
	t.Helper()
	if err := stackkitcommand.ValidateCommand(cmd); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := guardbinding.CanonicalDigest(raw)
	if err != nil {
		t.Fatal(err)
	}
	binding := guardbinding.Binding{CommandID: cmd.CommandId, TenantID: "tenant", WorkerID: "worker", ServerID: "srv", Operation: cmd.Operation.String(), ContractVersion: guardbinding.ContractVersion,
		PayloadDigest: digest, AuthorityExpiresAt: time.Now().UTC().Add(time.Minute)}
	if err = signer.Sign(&binding); err != nil {
		t.Fatal(err)
	}
	return &offeredCommand{command: cmd, raw: raw, binding: &binding}
}

func interruptedConnector(t *testing.T, original *agentpb.StackKitCommand, observe connectorExecutor) (*durableOps, *guardbinding.Signer, *agentpb.StackKitCommand) {
	t.Helper()
	signer, err := guardbinding.NewSignerFromSeed(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	client := &Client{cfg: Config{TenantID: "tenant", RuntimeAgentID: "worker", ServerID: "srv", BindingSigningKeys: signer.PublicKeys()},
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	client.cfg.CommandResultURL = "https://control.test/result"
	client.httpClient = &http.Client{Transport: rejectionSink{}}
	client.cfg.CommandExecutor = connectorExecutor(func(cmd *agentpb.StackKitCommand) *agentpb.StackKitResult {
		return guardbinding.UnknownOutcomeResult(cmd.CommandId, "executor_lost_after_start")
	})
	options := DurableOptions{Dir: filepath.Join(t.TempDir(), "journal")}
	client.EnableDurableOperations(options)
	d := client.durable
	if d.store == nil {
		t.Fatal(d.openErr)
	}
	d.handleOffered(t.Context(), signedConnectorOffer(t, signer, original))
	if len(unsettledMutations(d.store, "")) != 1 {
		t.Fatal("the lost response did not fence the worker")
	}
	if err = d.store.Close(); err != nil {
		t.Fatal(err)
	}
	// Reopen the real journal as a new Guard process would.
	client.cfg.CommandExecutor = observe
	client.EnableDurableOperations(options)
	d = client.durable
	if d.store == nil {
		t.Fatal(d.openErr)
	}
	t.Cleanup(func() { _ = d.store.Close() })
	d.recoverInterrupted()
	read := proto.Clone(original).(*agentpb.StackKitCommand)
	read.CommandId = original.CommandId + "-read-1770000000000000000"
	read.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY
	read.DryRun = true
	read.OwnerApproved = false
	return d, signer, read
}

func connectorDenial(cmd *agentpb.StackKitCommand) *agentpb.StackKitResult {
	const denied = `{"schemaVersion":"stackkit.command-result/v1","command":"stackkit setup connector","status":"denied","data":{"schemaVersion":"stackkit.actionable-error/v1","code":"stackkit_command_failed","reasonCode":"home_assistant_connector_not_started","retryable":false}}`
	return &agentpb.StackKitResult{CommandId: cmd.CommandId, Release: cmd.Release, ExitCode: 1, CommandResultSchemaVersion: stackkitcommand.CommandResultVersion, EventsSchemaVersion: stackkitcommand.RolloutEventVersion, CommandResultJson: []byte(denied)}
}

func checkSettledConnector(t *testing.T, d *durableOps, originalID, resolution string) {
	t.Helper()
	entry, ok := d.store.Entry(originalID)
	if !ok || len(unsettledMutations(d.store, "")) != 0 {
		t.Fatal("the original change still fences the next operation")
	}
	// Re-delivery must start with the unknown outcome, even when a read
	// has already settled it. Exercise the actual control-plane revision gate.
	committed := guardbinding.Committed{State: "dispatched"}
	for _, r := range entry.Results {
		report := guardbinding.ResultReport{State: string(r.State), Reason: r.Reason, Revision: r.Revision, PriorDigest: r.PriorDigest, Digest: r.Digest, Resolution: r.Resolution}
		if denial := report.Check(originalID, nil); denial != nil {
			t.Fatal(denial)
		}
		submission := guardbinding.Submission{Report: report}
		if duplicate, denial := guardbinding.AcceptRevision(committed, submission); denial != nil || duplicate {
			t.Fatalf("revision %d refused: %v", r.Revision, denial)
		}
		committed = guardbinding.Committed{State: "outcome_unknown", Revision: r.Revision, Digest: r.Digest}
		repeated := committed
		repeated.SameRevisionDigest = r.Digest
		if duplicate, denial := guardbinding.AcceptRevision(repeated, submission); denial != nil || !duplicate {
			t.Fatal("lost acknowledgment was not idempotent")
		}
	}
	last, _ := entry.Latest()
	if last.State != journal.ReportResolved || last.Resolution != resolution || last.Open() {
		t.Fatalf("wrong resolution %s", last.Resolution)
	}
}

func TestConnectorRecoveryDefiniteRefusal(t *testing.T) {
	original := recoveryCommand(t)
	d, signer, read := interruptedConnector(t, original, connectorDenial)
	if !stackkitcommand.ConnectorRefusedBeforeChange(read, connectorDenial(read)) {
		t.Fatal("the CLI refusal was not authoritative")
	}
	offer := signedConnectorOffer(t, signer, read)
	d.handleOffered(t.Context(), offer)
	checkSettledConnector(t, d, original.CommandId, guardbinding.ResolutionNotApplied)
	prior, _ := d.store.Entry(original.CommandId)
	d.handleOffered(t.Context(), offer)
	current, _ := d.store.Entry(original.CommandId)
	if len(prior.Results) != len(current.Results) {
		t.Fatal("replay settled the same operation twice")
	}
}

// The node supplies the pinned CLI attestation. The fixture models its wire
// response, while signing real Guard commands and using the production journal.
func connectorReceipt(t *testing.T, cmd *agentpb.StackKitCommand) *agentpb.StackKitResult {
	t.Helper()
	result, _ := connectorReceiptAt(t, cmd, time.Now().UTC())
	if err := stackkitcommand.ValidateResult(result, cmd); err != nil {
		t.Fatal(err)
	}
	return result
}

func connectorReceiptAt(t *testing.T, cmd *agentpb.StackKitCommand, now time.Time) (*agentpb.StackKitResult, string) {
	t.Helper()
	request, err := stackkitcommand.DecodeConnectorRequest(cmd.ApplicationConnectorRequestJson)
	if err != nil {
		t.Fatal(err)
	}
	hash := func(raw []byte) string { sum := sha256.Sum256(raw); return "sha256:" + hex.EncodeToString(sum[:]) }
	b := request.Connector.Binding
	var signed stackkitcommand.ConnectorSignedReceipt
	signed.Signature = stackkitcommand.ConnectorSignature{OwnerRef: "owner", KeyID: "fixture", Value: "test"}
	s := &signed.Result
	s.APIVersion = "stackkit.application-setup-result/v1"
	s.WorkloadRef = "smart-home"
	s.OperationID = cmd.ApplicationOperationId
	s.ActionRef = "home-assistant-owner-bootstrap"
	s.ApplyResultHash = hash([]byte("apply"))
	s.ArtifactDigest = hash([]byte("artifact"))
	s.Authority.PlanHash = cmd.ExpectedPlanHash
	s.Authority.LifecycleContractHash = hash([]byte("contract"))
	s.Authority.LifecycleVersion = "1"
	s.Authority.PackageRef = "home"
	s.InstanceRef = "application"
	s.AccountRef = "owner-local"
	s.ApplicationVersion = "2026.9.4"
	s.Initialized = true
	s.AdminLoginVerified = true
	s.OnboardingComplete = true
	s.VerifiedAt = now
	s.HomeAssistantConnector.MCPSetup = "present"
	s.HomeAssistantConnector.VerifiedLocalDeployment = stackkitcommand.ConnectorDeployment{Node: b.Node, InstanceRef: s.InstanceRef, ContainerID: b.ContainerID, ImageDigest: b.ImageDigest}
	issuer := &s.HomeAssistantConnector.Issuer
	issuer.OwnerRef = signed.Signature.OwnerRef
	issuer.HAUserID = s.AccountRef
	issuer.HAVersion = s.ApplicationVersion
	issuer.RequestedBinding = b
	issuer.GuardIdentity = request.Connector.ExpectedGuard
	issuer.Status = "active"
	issuer.SecretRef = stackkitcommand.ApplicationConnectorRefPrefix + strings.Repeat("2", 64)
	issuer.ObservedAt = now
	issuer.ExpiresAt = now.Add(time.Hour)
	issuer.Signature = signed.Signature
	raw, err := json.Marshal(signed)
	if err != nil {
		t.Fatal(err)
	}
	evidence := stackkitcommand.ApplicationConnectorEvidence{
		SchemaVersion: stackkitcommand.ApplicationConnectorResultSchema, SignatureVerified: true,
		ReceiptBase64: base64.StdEncoding.EncodeToString(raw), ReceiptDigest: hash(raw),
		CurrentLocalDeployment: s.HomeAssistantConnector.VerifiedLocalDeployment, CurrentIssuer: issuer,
	}
	payload, err := json.Marshal(map[string]any{"schemaVersion": stackkitcommand.CommandResultVersion, "command": stackkitcommand.ResultCommandName(cmd.Operation), "status": "success", "data": evidence})
	if err != nil {
		t.Fatal(err)
	}
	result := &agentpb.StackKitResult{CommandId: cmd.CommandId, Release: cmd.Release, Success: true, StartedAtUnix: now.Unix(), FinishedAtUnix: now.Unix(),
		CommandResultSchemaVersion: stackkitcommand.CommandResultVersion, EventsSchemaVersion: stackkitcommand.RolloutEventVersion, CommandResultJson: payload, PinnedCliEvidenceVerified: true, PinnedCliEvidenceSha256: hash(payload)}
	return result, evidence.ReceiptDigest
}

func TestConnectorRecoveryAfterRestart(t *testing.T) {
	for _, maintenance := range []bool{false, true} {
		name := "owner change"
		original := recoveryCommand(t)
		if maintenance {
			name = "scheduled renewal"
			original.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY
			original.CommandId = "refresh-2"
			original.OwnerApproved = false
		}
		t.Run(name, func(t *testing.T) {
			observed := 0
			d, signer, read := interruptedConnector(t, original, func(cmd *agentpb.StackKitCommand) *agentpb.StackKitResult {
				if cmd.OwnerApproved || !cmd.DryRun || cmd.ApplicationOperationId != original.ApplicationOperationId {
					t.Fatal("replayed the change")
				}
				observed++
				return connectorReceipt(t, cmd)
			})
			// An outstanding operator escalation can itself be superseded.
			d.reconcileUnknown(t.Context())
			d.handleOffered(t.Context(), signedConnectorOffer(t, signer, read))
			if observed != 1 {
				t.Fatalf("expected one signed read, got %d", observed)
			}
			checkSettledConnector(t, d, original.CommandId, guardbinding.ResolutionObservedConverged)
		})
	}
}

func TestConnectorRecoveryRejectsMismatchedProof(t *testing.T) {
	for _, tc := range []string{"approval", "maintenance denial", "server", "worker", "tenant", "lost signature", "plan", "request", "job", "original", "release", "placement", "workspace", "old result", "unverified", "other response", "missing evidence", "ambiguous denial"} {
		t.Run(tc, func(t *testing.T) {
			original := recoveryCommand(t)
			if tc == "maintenance denial" {
				original.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY
				original.CommandId = "refresh-2"
				original.OwnerApproved = false
			}
			calls := 0
			d, signer, read := interruptedConnector(t, original, func(cmd *agentpb.StackKitCommand) *agentpb.StackKitResult {
				calls++
				if tc == "maintenance denial" {
					return connectorDenial(cmd)
				}
				if tc == "ambiguous denial" {
					denial := connectorDenial(cmd)
					denial.CommandResultJson = []byte(strings.Replace(string(denial.CommandResultJson), "home_assistant_connector_not_started", "authorization_failed", 1))
					return denial
				}
				result := connectorReceipt(t, cmd)
				switch tc {
				case "old result":
					result.FinishedAtUnix -= 300
				case "unverified":
					result.PinnedCliEvidenceVerified = false
				case "other response":
					result.CommandId = "elsewhere"
				case "missing evidence":
					result.CommandResultJson = nil
				}
				return result
			})
			switch tc {
			case "plan":
				read.ExpectedPlanHash = "sha256:" + strings.Repeat("f", 64)
			case "request":
				read.ApplicationConnectorRequestJson = []byte(strings.Replace(string(read.ApplicationConnectorRequestJson), "service\"", "changed\"", 1))
			case "job":
				read.CommandId = "other-read-93"
			case "original":
				read.ApplicationOperationId = "other"
			case "release":
				read.Release.Version = "v0.64.19"
			case "placement":
				read.LocalNodeRef = "other"
				read.ApplicationConnectorRequestJson = []byte(strings.Replace(string(read.ApplicationConnectorRequestJson), `"nodeRef":"node"`, `"nodeRef":"other"`, 1))
			case "workspace":
				read.WorkingDirectory = "/opt/other"
			}
			offer := signedConnectorOffer(t, signer, read)
			switch tc {
			case "server":
				offer.binding.ServerID = "wrong"
			case "worker":
				offer.binding.WorkerID = "wrong"
			case "tenant":
				offer.binding.TenantID = "wrong"
			case "lost signature":
				offer.binding.Signature = ""
			case "approval":
				read.OwnerApproved = true
			}
			if tc == "server" || tc == "worker" || tc == "tenant" {
				if err := signer.Sign(offer.binding); err != nil {
					t.Fatal(err)
				}
			}
			d.handleOffered(t.Context(), offer)
			if len(unsettledMutations(d.store, "")) != 1 {
				t.Fatal("an unrelated observation released the worker")
			}
			if tc == "old result" || tc == "other response" || tc == "unverified" || tc == "missing evidence" {
				entry, ok := d.store.Entry(read.CommandId)
				if !ok || entry.State != journal.StateOutcomeUnknown {
					t.Fatal("the job could accept an invalid read while the operation stays fenced")
				}
			}
			switch tc {
			case "old result", "unverified", "other response", "missing evidence", "ambiguous denial", "maintenance denial":
				if calls != 1 {
					t.Fatal("the test did not reach receipt validation")
				}
			default:
				if calls != 0 {
					t.Fatal("a mismatched read reached the executor")
				}
			}
		})
	}
}

// A renewal has already reached the host. A temporary provider outage must
// neither release its fence nor make the next authenticated read ineligible.
func TestConnectorRecoveryRenewalAfterFailedRead(t *testing.T) {
	original := recoveryCommand(t)
	original.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY
	original.CommandId = "refresh-2"
	original.OwnerApproved = false
	reads := 0
	d, signer, read := interruptedConnector(t, original, func(cmd *agentpb.StackKitCommand) *agentpb.StackKitResult {
		if !cmd.DryRun || cmd.OwnerApproved || cmd.ApplicationOperationId != original.ApplicationOperationId {
			t.Fatal("observation could repeat the renewal")
		}
		reads++
		if reads == 1 {
			return connectorDenial(cmd)
		}
		return connectorReceipt(t, cmd)
	})
	d.handleOffered(t.Context(), signedConnectorOffer(t, signer, read))
	if reads != 1 || len(unsettledMutations(d.store, "")) != 1 {
		t.Fatal("a failed observation cannot resolve a renewal")
	}
	next := proto.Clone(read).(*agentpb.StackKitCommand)
	next.CommandId = original.CommandId + "-read-1770000000000000001"
	d.handleOffered(t.Context(), signedConnectorOffer(t, signer, next))
	if reads != 2 {
		t.Fatal("the second signed read never reached the host")
	}
	checkSettledConnector(t, d, original.CommandId, guardbinding.ResolutionObservedConverged)
}

// Issuance is history. The first generation can have expired after a
// successful rotation. It must never become evidence of current access.
func TestConnectorRecoveryRetainedReceipt(t *testing.T) {
	cmd := recoveryCommand(t)
	for _, age := range []time.Duration{15 * time.Minute, 8 * 24 * time.Hour} {
		t.Run(age.String(), func(t *testing.T) {
			old, digest := connectorReceiptAt(t, cmd, time.Now().UTC().Add(-age))
			if err := stackkitcommand.ValidateResult(old, cmd); err == nil {
				t.Fatal("old result admitted as live")
			}
			receipt, err := stackkitcommand.RetainedApplicationConnectorReceipt(cmd, old, digest)
			if err != nil || receipt == "" {
				t.Fatalf("cannot request a current observation from the original setup: %v", err)
			}
			deny := func(command *agentpb.StackKitCommand, result *agentpb.StackKitResult, expected string) {
				t.Helper()
				if data, err := stackkitcommand.RetainedApplicationConnectorReceipt(command, result, expected); err == nil || data != "" {
					t.Fatal("unbound proof returned a receipt")
				}
			}
			deny(cmd, old, "sha256:"+strings.Repeat("0", 64))
			other := proto.Clone(cmd).(*agentpb.StackKitCommand)
			other.ApplicationOperationId = "other"
			deny(other, old, digest)
			other = proto.Clone(cmd).(*agentpb.StackKitCommand)
			other.Release.ArchiveSha256 = strings.Repeat("0", 64)
			deny(other, old, digest)
			for _, modify := range []func(*agentpb.StackKitResult){
				func(r *agentpb.StackKitResult) { r.FinishedAtUnix = time.Now().Unix() },
				func(r *agentpb.StackKitResult) { r.FinishedAtUnix = 0 },
				func(r *agentpb.StackKitResult) { r.FinishedAtUnix = r.StartedAtUnix - 1 },
				func(r *agentpb.StackKitResult) { r.CommandId = "other" },
				func(r *agentpb.StackKitResult) { r.PinnedCliEvidenceVerified = false },
				func(r *agentpb.StackKitResult) { r.CommandResultJson = append(r.CommandResultJson, ' ') },
			} {
				changed := proto.Clone(old).(*agentpb.StackKitResult)
				modify(changed)
				deny(cmd, changed, digest)
			}
		})
	}
}
