package orchestrator

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/appupdateauthority"
	"github.com/kombifyio/homelab/internal/notifications"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
	pgkdb "github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/db/backgroundlock"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Orchestrator tests of the move handler of homelab/docs/
// APPLICATION-MOVE-UNWIND.md (section 5, part 6 of section 17): a native move
// runs on the real Queue and the memory store against a fake durable command
// Hub that answers like the pinned CLI, and is stopped with
// Orchestrator.Stop(). A wrong row leaves an owner's application stopped on
// both servers, or sends a command after the move lost its execution.

const (
	moveTestTenant     = "tenant-move"
	moveTestOwner      = "owner-move"
	moveTestOwnerRef   = "owner/local/00112233445566778899aabbccddeeff"
	moveTestJobID      = "relocation-move-unwind-test"
	moveTestDestFP     = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	moveTestPlan       = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	moveTestSourcePlan = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
	moveTestArchiveHex = "3333333333333333333333333333333333333333333333333333333333333333"
	moveTestTransferID = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	moveTestConfigHash = "sha256:7777777777777777777777777777777777777777777777777777777777777777"
	moveTestSlotID     = "6666666666666666666666666666666666666666666666666666666666666666"
	moveTestConfig     = `{"immich":{"alternativeRef":"immich","moduleRef":"","settings":{},"profiles":{}}}`
)

func moveTestNodes() (jobs.WorkloadRelocationNode, jobs.WorkloadRelocationNode) {
	node := func(name string) jobs.WorkloadRelocationNode {
		return jobs.WorkloadRelocationNode{OwnerRef: moveTestOwnerRef, StackID: name + "-stack", StackKitInstanceID: name + "-instance", AgentID: name + "-agent",
			NodeID: name + "-node", NodeRef: name, StackKit: "basement-kit", StackName: name, WorkingDirectory: "/opt/stackkit", SpecPath: "stack-spec.yaml"}
	}
	return node("source"), node("destination")
}

// configureMoveTestRelease pins a release whose catalog lists the transfer
// configuration, receive and retire operations.
func configureMoveTestRelease(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	binary := filepath.Join(root, "stackkit")
	if err := os.WriteFile(binary, []byte("stand-in"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("stand-in"))
	pin, _ := json.Marshal(map[string]any{
		"schemaVersion": stackkitrelease.PinSchemaVersion, "kit": "basement-kit", "version": "v0.65.4",
		"platform":      map[string]string{"os": runtime.GOOS, "arch": runtime.GOARCH},
		"archiveSha256": strings.Repeat("a", 64), "indexSha256": strings.Repeat("b", 64),
		"binarySha256": hex.EncodeToString(digest[:]), "binaryPath": binary,
	})
	pinPath := filepath.Join(root, "stackkits-release-pin.json")
	if err := os.WriteFile(pinPath, pin, 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "internal", "stackkitrelease", "testdata", "advanced-operations-v0.50.0.json")) // #nosec G304 -- fixed repository fixture.
	if err != nil {
		t.Fatal(err)
	}
	var catalog map[string]any
	if decodeErr := json.Unmarshal(raw, &catalog); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	operations, _ := catalog["operations"].([]any)
	for _, operation := range []string{jobs.TransferConfigurationOperation, wire.OperationApplicationTransferReceive, wire.OperationApplicationTransferRetire} {
		operations = append(operations, map[string]any{"operation": operation, "status": "available", "command": "stackkit backup",
			"argv": []string{"backup", "transfer"}, "mutates": true})
	}
	catalog["operations"] = operations
	raw, _ = json.Marshal(catalog)
	if writeErr := os.WriteFile(filepath.Join(root, stackkitrelease.AdvancedOperationsFileName), raw, 0o600); writeErr != nil { // #nosec G703 -- test temp directory.
		t.Fatal(writeErr)
	}
	t.Setenv("HOMELAB_STACKKIT_RELEASE_PIN", pinPath)
	t.Setenv("HOMELAB_STACKKIT_RELEASE_CACHE", root)
	t.Setenv("HOMELAB_STACKKIT_RELEASE_BUNDLE", "")
	t.Setenv("HOMELAB_STACKKIT_TARGET_METADATA_DIR", "")
}

type moveTestIssuer struct{}

func (moveTestIssuer) TrustBundle() []byte { return []byte(`{}`) }
func (moveTestIssuer) RecordTrustBinding(context.Context, advancedissuer.TrustBinding) error {
	return nil
}
func (moveTestIssuer) TrustBindingFor(context.Context, string, string) (advancedissuer.TrustBinding, error) {
	return advancedissuer.TrustBinding{StackID: "source-instance", OwnerRef: moveTestOwnerRef}, nil
}
func (moveTestIssuer) Issue(_ context.Context, request advancedissuer.Request) (advancedissuer.Capability, error) {
	return advancedissuer.Capability{ID: "capability-retire", Operations: request.Operations, Raw: []byte(`{"allowedOperations":["` + strings.Join(request.Operations, `","`) + `"]}`)}, nil
}
func (moveTestIssuer) IssueTransferReceive(_ context.Context, request advancedissuer.Request, _ wire.TransferReceive) (advancedissuer.Capability, error) {
	return advancedissuer.Capability{ID: "capability-receive", Operations: request.Operations, Raw: []byte(`{"allowedOperations":["` + wire.OperationApplicationTransferReceive + `"]}`)}, nil
}

func moveTestPresignedURL(signature string) string {
	return "https://7720d069e0b29922cb33312282858497.eu.r2.cloudflarestorage.com/kombify-transfer-relay-eu/slots/" + strings.Repeat("a", 64) + ".age" +
		"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=" + strings.Repeat("c", 20) + "%2F20261216%2Fauto%2Fs3%2Faws4_request" +
		"&X-Amz-Date=20261216T230000Z&X-Amz-Expires=10800&X-Amz-SignedHeaders=host&X-Amz-Signature=" + strings.Repeat(signature, 64)
}

type moveTestRelay struct {
	mu       sync.Mutex
	released []string
	// inProcess makes it the in-process bearer-token relay.
	inProcess bool
}

func (r *moveTestRelay) BaseURL() string { return "https://api.kombify.io/v1/internal/transfer-relay" }
func (r *moveTestRelay) Presigned() bool { return !r.inProcess }
func (r *moveTestRelay) AllocateSlot(transferID, archive string, _ time.Duration, _ int64) (jobs.TransferRelaySlot, error) {
	if r.inProcess {
		url := "http://127.0.0.1:5260/api/v1/internal/transfer-relay/" + transferID + "/" + strings.TrimPrefix(archive, "sha256:")
		return jobs.TransferRelaySlot{TransferID: transferID, ArchiveSHA256: archive, UploadURL: url, DownloadURL: url,
			UploadToken: strings.Repeat("u", 43), DownloadToken: strings.Repeat("d", 43), MaxBytes: 10 << 30}, nil
	}
	return jobs.TransferRelaySlot{SlotID: moveTestSlotID, UploadURL: moveTestPresignedURL("1"), DownloadURL: moveTestPresignedURL("2"),
		Presigned: true, MaxBytes: 5 << 30, ExpiresAt: time.Now().Add(jobs.RelaySlotTTL)}, nil
}
func (r *moveTestRelay) ReleaseSlot(slot jobs.TransferRelaySlot) {
	r.mu.Lock()
	r.released = append(r.released, slot.SlotID+slot.TransferID)
	r.mu.Unlock()
}
func (r *moveTestRelay) releasedSlots() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.released...)
}

// moveTestSent is one command as it reached the Hub.
type moveTestSent struct {
	id, step, agent, fenceJob string
}

// moveTestHub is a durable command Hub: it enforces a context fence, keeps
// the rows the unwind reads back and answers each step like the pinned CLI.
type moveTestHub struct {
	t     *testing.T
	store *controlplane.MemoryStore
	mu    sync.Mutex
	rows  map[string]agentcontrol.CommandInspection
	sent  []moveTestSent
	// answer overrides the default answer of a step (step@node).
	answer map[string]func(command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error)
	// hold blocks the first command of a step until its context ends.
	hold string
	held chan struct{}
	// withdrawn lists the queued commands the reclaim withdrew.
	withdrawn []string
}

// queue leaves a queued command of the move on the Hub, as a concurrent copy
// that a Guard has not taken yet.
func (h *moveTestHub) queue(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rows[id] = agentcontrol.CommandInspection{Found: true, State: agentcontrol.CommandStateQueued, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute), Mutating: true}
}

// withdrawQueuedOf is the reclaim's withdrawal (section 6, item 5): every
// queued command of the job fails before dispatch.
func (h *moveTestHub) withdrawQueuedOf(_ context.Context, _, jobID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, row := range h.rows {
		if row.State == agentcontrol.CommandStateQueued && strings.HasPrefix(id, jobID+"-") {
			row.State, row.Error = agentcontrol.CommandStateFailed, "cancelled_before_dispatch: job execution reclaimed"
			h.rows[id] = row
			h.withdrawn = append(h.withdrawn, id)
		}
	}
	return nil
}

func newMoveTestHub(t *testing.T) *moveTestHub {
	return &moveTestHub{t: t, rows: map[string]agentcontrol.CommandInspection{}, answer: map[string]func(*agentpb.StackKitCommand) (*agentpb.StackKitResult, error){}, held: make(chan struct{})}
}

func (h *moveTestHub) SendStackKitCommand(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	return nil, errors.New("a move sends through the tenant Hub")
}

func (h *moveTestHub) EnforcesExecutionFence() bool { return true }

func moveTestStep(command *agentpb.StackKitCommand) string {
	if command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
		request, err := stackkitcommand.DecodeApplicationTransferRequest(command.ApplicationTransferJson)
		if err != nil {
			return "undecodable"
		}
		return request.Step
	}
	return strings.ToLower(strings.TrimPrefix(command.GetOperation().String(), "STACKKIT_OPERATION_"))
}

func (h *moveTestHub) SendStackKitCommandForTenant(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	fence, fenced := agentcontrol.ExecutionFenceFromContext(ctx)
	if !fenced || tenantID != moveTestTenant || fence.TenantID != tenantID || fence.OwnerID == "" {
		return nil, fmt.Errorf("%w: unfenced or foreign send", agentcontrol.ErrExecutionFenceUnavailable)
	}
	step := moveTestStep(command)
	node := strings.TrimSuffix(agentID, "-agent")
	if step == stackkitcommand.TransferStepAbort || step == stackkitcommand.TransferStepResume {
		h.requireRecorded(command.GetCommandId())
	}
	h.mu.Lock()
	h.sent = append(h.sent, moveTestSent{id: command.GetCommandId(), step: step + "@" + node, agent: agentID, fenceJob: fence.JobID})
	hold := h.hold == step+"@"+node
	if hold {
		h.hold = ""
	}
	answer := h.answer[step+"@"+node]
	h.mu.Unlock()
	if hold {
		close(h.held)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	var result *agentpb.StackKitResult
	var err error
	if answer != nil {
		result, err = answer(command)
	} else {
		result = h.defaultAnswer(command, step)
	}
	if err != nil {
		return nil, err
	}
	if command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
		h.mu.Lock()
		h.rows[command.GetCommandId()] = agentcontrol.CommandInspection{Found: true, State: agentcontrol.CommandStateCompleted, Result: result, Command: command,
			CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(15 * time.Minute), Mutating: true}
		h.mu.Unlock()
	}
	return result, nil
}

// requireRecorded checks Invariant A: an abort or resume reaches the Hub only
// after its id is committed on the move row.
func (h *moveTestHub) requireRecorded(id string) {
	row, err := h.store.GetJob(context.Background(), moveTestTenant, moveTestJobID)
	if err != nil {
		h.t.Errorf("read the move before %s: %v", id, err)
		return
	}
	outcome, _ := row.Result[jobs.WorkloadRelocationResultField].(map[string]any)
	unwind, _ := outcome["unwind"].(map[string]any)
	commands, _ := unwind["commands"].(map[string]any)
	for _, record := range commands {
		if fields, _ := record.(map[string]any); fields["id"] == id {
			return
		}
	}
	h.t.Errorf("command %s was sent before its record was committed on the move row", id)
}

func (h *moveTestHub) InspectStackKitCommandForTenant(_ context.Context, _, commandID string) (agentcontrol.CommandInspection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rows[commandID], nil
}

func (h *moveTestHub) WithdrawQueuedStackKitCommandForTenant(context.Context, string, string) (agentcontrol.CommandWithdrawal, error) {
	return agentcontrol.CommandWithdrawal{}, nil
}

func (h *moveTestHub) ListUnresolvedOutcomes(context.Context, string, string) ([]agentcontrol.UnresolvedOutcome, error) {
	return nil, nil
}

func (h *moveTestHub) steps() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []string{}
	for _, sent := range h.sent {
		out = append(out, sent.step)
	}
	return out
}

func (h *moveTestHub) sentCommands() []moveTestSent {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]moveTestSent(nil), h.sent...)
}

// transferResult is the Guard envelope of one transfer step.
func transferResult(command *agentpb.StackKitCommand, success bool, document json.RawMessage, cliError string) *agentpb.StackKitResult {
	request, _ := stackkitcommand.DecodeApplicationTransferRequest(command.ApplicationTransferJson)
	envelope, _ := json.Marshal(map[string]any{"command": stackkitcommand.ResultCommandName(command.Operation),
		"data": stackkitcommand.ApplicationTransferEvidence{Step: request.Step, Document: document, Error: cliError}})
	return &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: success, CommandResultJson: envelope, Stderr: cliError, Release: command.Release}
}

func moveTestPlanResult(command *agentpb.StackKitCommand, planHash string) *agentpb.StackKitResult {
	inspection, _ := json.Marshal(map[string]any{
		"apiVersion": "stackkit.plan-inspection/v1", "kind": "PlanInspection", "verifiedPhase": "generation",
		"binding":         map[string]any{"planHash": planHash},
		"readiness":       map[string]any{"generation": map[string]any{"status": "ready", "blockers": []string{}}},
		"executorInvoked": false,
	})
	receipt, _ := json.Marshal(map[string]any{"schemaVersion": "stackkit.command-result/v1", "command": "stackkit plan", "status": "success",
		"data": map[string]any{"output": string(inspection)}})
	return &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: true, CommandResultJson: receipt, Release: command.Release}
}

func moveTestDocument(value any) json.RawMessage {
	raw, _ := json.Marshal(value)
	return raw
}

func moveTestReceipt() json.RawMessage {
	var configuration map[string]any
	_ = json.Unmarshal([]byte(moveTestConfig), &configuration)
	return moveTestDocument(map[string]any{
		"apiVersion": "stackkit.application-transfer-export-receipt/v1",
		"export": map[string]any{
			"archiveSHA256": moveTestArchiveHex,
			"manifest": map[string]any{
				"entries": []map[string]any{{"path": "sources/0000/photo.jpg", "bytes": 4096}},
				"applicationTransfer": map[string]any{
					"id": moveTestTransferID, "mode": "migrate", "portableConfiguration": configuration,
					"runtimes": []map[string]any{{"workloadRef": "immich"}},
				},
			},
		},
		"sourceOperationId": moveTestJobID, "state": "held",
		"signature": map[string]any{"ownerRef": moveTestOwnerRef, "publicKey": base64.RawStdEncoding.EncodeToString(make([]byte, 32))},
	})
}

func moveTestOutcome(state string) json.RawMessage {
	outcome := map[string]any{"apiVersion": "stackkit.application-transfer-outcome/v1", "transferId": moveTestTransferID, "state": state,
		"destination": map[string]any{"signingFingerprint": moveTestDestFP, "planHash": moveTestPlan}}
	if state == "activated" {
		outcome["activationId"], outcome["readbackDigest"], outcome["portableConfigurationDigest"] = "activation-1", moveTestPlan, moveTestConfigHash
	}
	return moveTestDocument(outcome)
}

func (h *moveTestHub) defaultAnswer(command *agentpb.StackKitCommand, step string) *agentpb.StackKitResult {
	switch step {
	case "plan":
		if strings.HasPrefix(command.GetCommandId(), moveTestJobID+"-destination") {
			return moveTestPlanResult(command, moveTestPlan)
		}
		return moveTestPlanResult(command, moveTestSourcePlan)
	case stackkitcommand.TransferStepConfiguration:
		var configuration map[string]any
		_ = json.Unmarshal([]byte(moveTestConfig), &configuration)
		return transferResult(command, true, moveTestDocument(map[string]any{"apiVersion": "stackkit.application-transfer-configuration/v1",
			"workloads": []string{"immich"}, "configuration": configuration, "portableConfigurationDigest": moveTestConfigHash}), "")
	case stackkitcommand.TransferStepCandidate:
		return transferResult(command, true, moveTestDocument(map[string]any{"apiVersion": "stackkit.intent-change/v1", "specHash": moveTestPlan,
			"previousSpecHash": moveTestSourcePlan, "outcome": "candidate", "runtimeApplied": false,
			"previousCanonicalSpec": map[string]any{"workloads": map[string]any{"core": map[string]any{}}},
			"candidate_spec":        map[string]any{"workloads": map[string]any{"core": map[string]any{}, "immich": map[string]any{"alternative": "immich"}}}}), "")
	case stackkitcommand.TransferStepTarget:
		_, destination := moveTestNodes()
		return transferResult(command, true, moveTestDocument(map[string]any{"apiVersion": "stackkit.application-transfer-destination/v1",
			"destination": map[string]any{"ownerRef": destination.OwnerRef, "signingFingerprint": moveTestDestFP, "stackId": destination.StackKitInstanceID,
				"nodeRef": destination.NodeRef, "planHash": moveTestPlan, "nonce": "nonce-1", "portableConfigurationDigest": moveTestConfigHash}}), "")
	case stackkitcommand.TransferStepExport:
		return transferResult(command, true, moveTestReceipt(), "")
	case stackkitcommand.TransferStepImport:
		return transferResult(command, true, moveTestOutcome("activated"), "")
	case stackkitcommand.TransferStepAbort:
		return transferResult(command, true, moveTestOutcome("stopped"), "")
	case stackkitcommand.TransferStepResume:
		return transferResult(command, true, json.RawMessage(`{"sourceState":"running"}`), "")
	case stackkitcommand.TransferStepFinish:
		return transferResult(command, true, json.RawMessage(`{"sourceState":"retired"}`), "")
	case "apply":
		return &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: true, CommandResultJson: []byte(`{"command":"stackkit apply","status":"success"}`), Release: command.Release}
	default:
		if command.GetOperation() == agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_TRANSFER {
			return transferResult(command, true, json.RawMessage(`{"ok":true}`), "")
		}
		return &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: true, CommandResultJson: []byte(`{}`), Release: command.Release}
	}
}

// refuse answers a transfer step with a CLI refusal.
func refuse(text string) func(*agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	return func(command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
		return transferResult(command, false, nil, text), nil
	}
}

// moveTestUnwindStore gives the unwind job the memory store's rows, which
// keep their payload, under the recovery read the handler uses.
type moveTestUnwindStore struct{ *controlplane.MemoryStore }

func (s moveTestUnwindStore) GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error) {
	return s.GetJob(ctx, tenantID, jobID)
}

// moveTestHarness is one orchestrator with a source stack and a move.
type moveTestHarness struct {
	t     *testing.T
	orch  *Orchestrator
	store *controlplane.MemoryStore
	jobs  controlplane.JobStore
	hub   *moveTestHub
	relay *moveTestRelay
	stop  sync.Once
	// sourceAddress and destinationAddress make a direct move when both are
	// public.
	sourceAddress, destinationAddress string
}

// moveTestJobStore lets a test fail the durable write of one checkpoint.
type moveTestJobStore struct {
	*controlplane.MemoryStore
	// blockSync holds the first SyncJobSnapshot whose outcome state matches
	// until its context ends.
	mu        sync.Mutex
	blockSync string
	blocked   chan struct{}
	// failSync fails the first SyncJobSnapshot whose outcome it matches.
	failSync func(outcome map[string]any) bool
	// failTickedTerminal fails every terminal write of the progress sync
	// (no deadline), so only the shutdown flush (bounded) can land.
	failTickedTerminal bool
}

func (s *moveTestJobStore) SyncJobSnapshot(ctx context.Context, request controlplane.SyncJobSnapshotRequest) (*controlplane.Job, error) {
	outcome, _ := request.Job.Result[jobs.WorkloadRelocationResultField].(map[string]any)
	s.mu.Lock()
	block := s.blockSync != "" && outcome["state"] == s.blockSync && request.Job.ID == moveTestJobID
	if block {
		s.blockSync = ""
	}
	fail := s.failSync != nil && request.Job.ID == moveTestJobID && s.failSync(outcome)
	if fail {
		s.failSync = nil
	}
	if _, bounded := ctx.Deadline(); s.failTickedTerminal && !bounded && request.Job.State != "running" && request.Job.State != "pending" {
		fail = true
	}
	s.mu.Unlock()
	if fail {
		return nil, errors.New("the database write timed out")
	}
	if block {
		close(s.blocked)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return s.MemoryStore.SyncJobSnapshot(ctx, request)
}

func newMoveTestHarness(t *testing.T, sender jobs.StackKitCommandSender, store controlplane.JobStore, memory *controlplane.MemoryStore) *moveTestHarness {
	t.Helper()
	configureMoveTestRelease(t)
	h := &moveTestHarness{t: t, store: memory, jobs: store, relay: &moveTestRelay{}}
	if hub, ok := sender.(*moveTestHub); ok {
		h.hub = hub
		hub.store = memory
	}
	for _, stack := range []string{"source-stack", "destination-stack"} {
		if _, err := memory.CreateStack(t.Context(), controlplane.CreateStackRequest{ID: stack, TenantID: moveTestTenant, OwnerSubjectID: moveTestOwner, Name: stack, Status: "running"}); err != nil {
			t.Fatalf("CreateStack: %v", err)
		}
	}
	h.orch = New(&Config{Workers: 1, WorkDir: t.TempDir(), StackStore: memory, JobStore: store, AdvancedIssuer: moveTestIssuer{}, TransferRelay: h.relay}, nil)
	h.orch.ConfigureStackKitCommander(sender)
	h.orch.Start()
	t.Cleanup(h.stopOrchestrator)
	return h
}

func (h *moveTestHarness) stopOrchestrator() { h.stop.Do(h.orch.Stop) }

// start persists and enqueues the move as EnqueueWorkloadRelocation does.
func (h *moveTestHarness) start() {
	h.t.Helper()
	source, destination := moveTestNodes()
	req, err := jobs.NormalizeWorkloadRelocationRequest(jobs.WorkloadRelocationRequest{TenantID: moveTestTenant, OwnerID: moveTestOwner, Engine: jobs.RelocationEngineNative,
		UseCase: "photos", Source: source, Destination: destination, OwnerApproved: true, SourceAddress: h.sourceAddress, DestinationAddress: h.destinationAddress})
	if err != nil {
		h.t.Fatal(err)
	}
	payload, err := jobs.WorkloadRelocationPayload(req)
	if err != nil {
		h.t.Fatal(err)
	}
	payload["tenant_id"], payload["owner_id"], payload["agent_id"] = moveTestTenant, moveTestOwner, source.AgentID
	payload["execution_targets"] = []controlplane.ExecutionTarget{{StackID: source.StackID, AgentID: source.AgentID}, {StackID: destination.StackID, AgentID: destination.AgentID}}
	job := &jobs.Job{ID: moveTestJobID, Type: jobs.JobTypeWorkloadRelocation, TargetType: targetTypeStack, TargetID: source.StackID, TargetName: source.StackName,
		Payload: payload, Result: map[string]any{"relocation_request_sha256": "sha256:test"}, MaxAttempts: 1}
	if _, err := h.jobs.CreateJob(h.t.Context(), controlplane.UpsertJobRequest{ID: job.ID, TenantID: moveTestTenant, StackID: source.StackID, Type: string(job.Type),
		State: persistentStatePending, Payload: job.Payload, Result: job.Result, ScheduledFor: time.Now().UTC()}); err != nil {
		h.t.Fatal(err)
	}
	if err := h.orch.enqueueWithSync(job, moveTestTenant); err != nil {
		h.t.Fatal(err)
	}
}

// row waits until the move row is terminal and returns it.
func (h *moveTestHarness) row(id string) *controlplane.Job {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		row, err := h.store.GetJob(context.Background(), moveTestTenant, id)
		if err == nil && (row.State == "failed" || row.State == "cancelled" || row.State == "canceled" || row.State == "completed") {
			// The terminal observer updates the stack after the row.
			time.Sleep(50 * time.Millisecond)
			return row
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("job %s did not end: %+v %v", id, row, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func moveOutcome(row *controlplane.Job) map[string]any {
	outcome, _ := row.Result[jobs.WorkloadRelocationResultField].(map[string]any)
	return outcome
}

func moveUnwind(row *controlplane.Job) map[string]any {
	unwind, _ := moveOutcome(row)["unwind"].(map[string]any)
	return unwind
}

func (h *moveTestHarness) waitHeld(held <-chan struct{}) {
	h.t.Helper()
	select {
	case <-held:
	case <-time.After(20 * time.Second):
		h.t.Fatalf("the move never reached the held step; sent %v", h.hub.steps())
	}
}

func (h *moveTestHarness) stackStatus(id string) string {
	h.t.Helper()
	stack, err := h.store.GetStack(context.Background(), moveTestTenant, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return stack.Status
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func (h *moveTestHarness) expectNoUnwindCommand() {
	h.t.Helper()
	for _, step := range h.hub.steps() {
		if strings.HasPrefix(step, stackkitcommand.TransferStepAbort+"@") || strings.HasPrefix(step, stackkitcommand.TransferStepResume+"@") {
			h.t.Fatalf("an interrupted move sent %s: %v", step, h.hub.steps())
		}
	}
}

func (h *moveTestHarness) expectEligible(row *controlplane.Job, eligible bool) {
	h.t.Helper()
	err := controlplane.RelocationUnwindEligible(*row, nil, time.Now().UTC())
	if (err == nil) != eligible {
		h.t.Fatalf("eligible = %v (%v), want %v; outcome %v", err == nil, err, eligible, moveOutcome(row))
	}
}

func newMemoryMoveHarness(t *testing.T) *moveTestHarness {
	store := controlplane.NewMemoryStore()
	return newMoveTestHarness(t, newMoveTestHub(t), store, store)
}

// Table A, in-run failure: a failed copy runs epoch 0 from the committed
// transferring checkpoint; the destination stops, the source resumes, the
// slot is released and the stack does not turn to error.
func TestNativeMoveUnwindsItselfAfterAFailedCommand(t *testing.T) {
	for _, tc := range []struct{ name, fail string }{
		{"download", stackkitcommand.TransferStepFetch + "@destination"},
		{"prepare", stackkitcommand.TransferStepPrepare + "@destination"},
		{"import refused", stackkitcommand.TransferStepImport + "@destination"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMemoryMoveHarness(t)
			h.hub.answer[tc.fail] = refuse("relay answered HTTP 403")
			h.start()
			row := h.row(moveTestJobID)
			outcome, unwind := moveOutcome(row), moveUnwind(row)
			if row.State != "failed" || outcome["state"] != "aborted" || unwind["state"] != "done" || unwind["job_id"] != moveTestJobID || fmt.Sprint(unwind["epoch"]) != "0" {
				t.Fatalf("row %s outcome %v unwind %v", row.State, outcome["state"], unwind)
			}
			if fmt.Sprint(outcome["unwind_protocol"]) != "1" || outcome["destination_fingerprint"] != moveTestDestFP || outcome["transport"] != "presigned" || outcome["transferring_at"] == nil || outcome["source_state"] != "running" {
				t.Fatalf("protocol fields %v", outcome)
			}
			if outcome["destination_outcome"] != string(moveTestOutcome("stopped")) {
				t.Fatalf("the signed stop is not recorded: %v", outcome["destination_outcome"])
			}
			var unwindSent []moveTestSent
			for _, sent := range h.hub.sentCommands() {
				if sent.fenceJob != moveTestJobID {
					t.Fatalf("command %s carried fence %q", sent.id, sent.fenceJob)
				}
				if strings.HasPrefix(sent.step, "abort@") || strings.HasPrefix(sent.step, "resume@") {
					unwindSent = append(unwindSent, sent)
				}
			}
			if len(unwindSent) != 2 || unwindSent[0].id != moveTestJobID+"-abort-1" || unwindSent[0].agent != "destination-agent" ||
				unwindSent[1].id != moveTestJobID+"-resume-1" || unwindSent[1].agent != "source-agent" {
				t.Fatalf("epoch 0 sent %+v", unwindSent)
			}
			if got := h.relay.releasedSlots(); len(got) != 1 || got[0] != moveTestSlotID {
				t.Fatalf("released %v, want the slot once", got)
			}
			if status := h.stackStatus("source-stack"); status == "error" {
				t.Fatalf("a move that unwound itself left the source stack %s", status)
			}
			if tc.fail == stackkitcommand.TransferStepImport+"@destination" && outcome["import_dispatched"] != true {
				t.Fatalf("the import dispatch was not recorded: %v", outcome)
			}
		})
	}
}

// Table B through epoch 0: an abort refused because the destination
// activated, and an open journal after the import, end support-required with
// nothing further sent and the slot released.
func TestNativeMoveEpochZeroEndsOnTheProbeRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, abortText, outcomeState, unwindState, reason string
	}{
		{"destination activated", "activated destination cannot be aborted: activation-1", "destination_activated_unconfirmed", "activated", "destination_activated"},
		{"journal open after the import", "snapshot cannot bypass active lifecycle operation", "destination_verification_required", "refused", "destination_journal_open"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMemoryMoveHarness(t)
			h.hub.answer[stackkitcommand.TransferStepImport+"@destination"] = func(*agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
				return nil, errors.New("the Guard connection closed")
			}
			h.hub.answer[stackkitcommand.TransferStepAbort+"@destination"] = refuse(tc.abortText)
			h.start()
			row := h.row(moveTestJobID)
			outcome, unwind := moveOutcome(row), moveUnwind(row)
			if outcome["state"] != tc.outcomeState || unwind["state"] != tc.unwindState || unwind["reason_code"] != tc.reason {
				t.Fatalf("outcome %v unwind %v", outcome["state"], unwind)
			}
			if steps := h.hub.steps(); contains(steps, "resume@source") {
				t.Fatalf("the source was resumed after a refused stop: %v", steps)
			}
			if got := h.relay.releasedSlots(); len(got) != 1 {
				t.Fatalf("released %v", got)
			}
			if status := h.stackStatus("source-stack"); status != "error" {
				t.Fatalf("a move that needs support leaves the stack %s", status)
			}
		})
	}
}

// Table A, graceful stop during the copy: nothing more is sent, the move
// stays transferring with its cause, the slot is kept and the owner may
// unwind it.
func TestNativeMoveGracefulStopDuringTheUpload(t *testing.T) {
	h := newMemoryMoveHarness(t)
	h.hub.hold = stackkitcommand.TransferStepPush + "@source"
	h.start()
	h.waitHeld(h.hub.held)
	h.stopOrchestrator()
	row := h.row(moveTestJobID)
	outcome := moveOutcome(row)
	interruption, _ := outcome["interruption"].(map[string]any)
	if outcome["state"] != "transferring" || interruption["cause"] != "shutdown" || interruption["step"] != "stackkit_transfer_copy" || outcome["unwind"] != nil {
		t.Fatalf("row %s outcome %v", row.State, outcome)
	}
	h.expectNoUnwindCommand()
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("the slot of an interrupted move was released: %v", got)
	}
	h.expectEligible(row, true)
	// The source application is stopped: its stack does not read running.
	if status := h.stackStatus("source-stack"); status != "error" {
		t.Fatalf("the source stack of a stopped move reads %s", status)
	}
}

// Table A, user cancellation during the copy: as a shutdown, with its own
// cause, while the queue keeps running.
func TestNativeMoveCancelledDuringTheDownload(t *testing.T) {
	h := newMemoryMoveHarness(t)
	h.hub.hold = stackkitcommand.TransferStepFetch + "@destination"
	h.start()
	h.waitHeld(h.hub.held)
	if err := h.orch.Queue().Cancel(moveTestJobID); err != nil {
		t.Fatal(err)
	}
	row := h.row(moveTestJobID)
	outcome := moveOutcome(row)
	interruption, _ := outcome["interruption"].(map[string]any)
	if outcome["state"] != "transferring" || interruption["cause"] != "cancelled" || outcome["unwind"] != nil {
		t.Fatalf("row %s outcome %v", row.State, outcome)
	}
	h.expectNoUnwindCommand()
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("the slot of a cancelled move was released: %v", got)
	}
	h.expectEligible(row, true)
	if status := h.stackStatus("source-stack"); status != "error" {
		t.Fatalf("the source stack of a cancelled move reads %s", status)
	}
}

// Table A, the transferring commit fails during a graceful stop: no unwind,
// nothing sent after the export, the cause recorded.
func TestNativeMoveGracefulStopAtTheTransferringCommit(t *testing.T) {
	memory := controlplane.NewMemoryStore()
	store := &moveTestJobStore{MemoryStore: memory, blockSync: "transferring", blocked: make(chan struct{})}
	h := newMoveTestHarness(t, newMoveTestHub(t), store, memory)
	h.start()
	h.waitHeld(store.blocked)
	h.stopOrchestrator()
	row := h.row(moveTestJobID)
	outcome := moveOutcome(row)
	interruption, _ := outcome["interruption"].(map[string]any)
	if interruption["cause"] != "checkpoint_failed" || (outcome["state"] != "transferring" && outcome["state"] != "exporting") || outcome["unwind"] != nil {
		t.Fatalf("row %s outcome %v", row.State, outcome)
	}
	steps := h.hub.steps()
	if steps[len(steps)-1] != stackkitcommand.TransferStepExport+"@source" {
		t.Fatalf("a command followed the failed transferring commit: %v", steps)
	}
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("the slot was released on a shutdown: %v", got)
	}
}

// Table A, graceful stop during the import: the dispatch is recorded, no
// abort is sent, and the probe is left to the owner's unwind.
func TestNativeMoveGracefulStopDuringTheImport(t *testing.T) {
	h := newMemoryMoveHarness(t)
	h.hub.hold = stackkitcommand.TransferStepImport + "@destination"
	h.start()
	h.waitHeld(h.hub.held)
	h.stopOrchestrator()
	row := h.row(moveTestJobID)
	outcome := moveOutcome(row)
	interruption, _ := outcome["interruption"].(map[string]any)
	if outcome["state"] != "transferring" || outcome["import_dispatched"] != true || interruption["cause"] != "shutdown" || interruption["step"] != "stackkit_transfer_import" || outcome["unwind"] != nil {
		t.Fatalf("row %s outcome %v", row.State, outcome)
	}
	h.expectNoUnwindCommand()
	h.expectEligible(row, true)
}

// Table A, graceful stop during epoch 0: the records stay, and the move is
// source_resume_required once the destination's stop is recorded.
func TestNativeMoveGracefulStopDuringEpochZero(t *testing.T) {
	for _, tc := range []struct{ name, hold, state, unwindState, recorded string }{
		{"before the destination stopped", stackkitcommand.TransferStepAbort + "@destination", "transferring", "stopping_destination", "abort"},
		{"after the destination stopped", stackkitcommand.TransferStepResume + "@source", "source_resume_required", "resuming_source", "resume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMemoryMoveHarness(t)
			h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = refuse("relay answered HTTP 403")
			h.hub.hold = tc.hold
			h.start()
			h.waitHeld(h.hub.held)
			h.stopOrchestrator()
			row := h.row(moveTestJobID)
			outcome, unwind := moveOutcome(row), moveUnwind(row)
			interruption, _ := outcome["interruption"].(map[string]any)
			commands, _ := unwind["commands"].(map[string]any)
			record, _ := commands[tc.recorded].(map[string]any)
			if outcome["state"] != tc.state || unwind["state"] != tc.unwindState || interruption["cause"] != "shutdown" || record["id"] != moveTestJobID+"-"+tc.recorded+"-1" {
				t.Fatalf("row %s outcome %v unwind %v", row.State, outcome["state"], unwind)
			}
			if tc.state == "source_resume_required" && outcome["destination_outcome"] != string(moveTestOutcome("stopped")) {
				t.Fatalf("the recorded stop was lost: %v", outcome)
			}
			if got := h.relay.releasedSlots(); len(got) != 0 {
				t.Fatalf("the slot was released on a shutdown: %v", got)
			}
		})
	}
}

// waitDetached waits until the move's local execution ended without
// persistence, and returns the row as it then stands.
func (h *moveTestHarness) waitDetached() *controlplane.Job {
	h.t.Helper()
	return h.waitJobDetached(moveTestJobID)
}

// waitJobDetached waits until a job's local execution ended without
// persistence, and returns its row as it then stands.
func (h *moveTestHarness) waitJobDetached(id string) *controlplane.Job {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if job, ok := h.orch.Queue().Get(id); ok {
			snapshot := job.Snapshot()
			if snapshot.PersistenceSuppressed && (snapshot.State == jobs.JobStateFailed || snapshot.State == jobs.JobStateCancelled) {
				break
			}
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("job %s never detached; sent %v", id, h.hub.steps())
		}
		time.Sleep(10 * time.Millisecond)
	}
	row, err := h.store.GetJob(context.Background(), moveTestTenant, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return row
}

// reclaim ends the move as the reclaimer does once its lease expired: one
// transaction that withdraws the move's queued commands and fails the row.
func (h *moveTestHarness) reclaim() *controlplane.Job {
	h.t.Helper()
	return h.reclaimJob(moveTestJobID, jobs.JobTypeWorkloadRelocation)
}

// reclaimJob reclaims one expired relocation or unwind job.
func (h *moveTestHarness) reclaimJob(id string, jobType jobs.JobType) *controlplane.Job {
	h.t.Helper()
	return h.reclaimJobOwnedBy(id, jobType, controlplane.ProcessExecutionOwnerID())
}

func (h *moveTestHarness) reclaimJobOwnedBy(id string, jobType jobs.JobType, owner string) *controlplane.Job {
	h.t.Helper()
	h.store.ExpireJobExecutionLease(id, time.Now().UTC().Add(-time.Second))
	row, err := h.store.ReclaimExpiredJobExecution(h.t.Context(), controlplane.ReclaimExpiredJobExecutionRequest{TenantID: moveTestTenant, JobID: id,
		StackID: "source-stack", ExpectedOwnerID: owner, LeaseExpiredBefore: time.Now().UTC(), Error: "execution lease expired",
		ReclaimedAt: time.Now().UTC(), ReasonCode: "job_execution_lease_expired", JobType: string(jobType)})
	if err != nil {
		h.t.Fatalf("reclaim: %v", err)
	}
	return row
}

// Table A, fence: a move that lost its execution writes nothing, not even
// its terminal state; the reclaim ends the row and withdraws the move's
// queued commands.
func TestNativeMoveThatLostItsExecutionWritesNothing(t *testing.T) {
	h := newMemoryMoveHarness(t)
	h.store.SetRelocationReclaimHook(h.hub.withdrawQueuedOf)
	h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = func(*agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
		// A sibling command of the move is still queued when the fence hits.
		h.hub.queue(moveTestJobID + "-serve-sibling")
		return nil, fmt.Errorf("%w: the lease expired", agentcontrol.ErrExecutionFenced)
	}
	h.start()
	before := h.waitDetached()
	// Several progress ticks later the row is exactly as the last live write
	// left it: running, transferring, no terminal state.
	time.Sleep(1500 * time.Millisecond)
	row, err := h.store.GetJob(t.Context(), moveTestTenant, moveTestJobID)
	if err != nil {
		t.Fatal(err)
	}
	outcome := moveOutcome(row)
	if row.State != "running" || row.UpdatedAt != before.UpdatedAt || outcome["state"] != "transferring" || outcome["interruption"] != nil || outcome["unwind"] != nil {
		t.Fatalf("the fenced move wrote: state %s outcome %v", row.State, outcome)
	}
	h.expectNoUnwindCommand()
	reclaimed := h.reclaim()
	if reclaimed.State != "failed" || moveOutcome(reclaimed)["state"] != "transferring" {
		t.Fatalf("reclaimed row %s %v", reclaimed.State, moveOutcome(reclaimed))
	}
	if h.hub.withdrawn == nil || h.hub.withdrawn[0] != moveTestJobID+"-serve-sibling" {
		t.Fatalf("the reclaim withdrew %v", h.hub.withdrawn)
	}
	h.expectEligible(reclaimed, true)
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("a fenced move released its slot: %v", got)
	}
}

// Table A, hard stop: the process stops writing while a command runs. The
// row keeps its last checkpoint until the lease expires; the reclaim fails it
// with that outcome and the move is unwindable. The process death is
// expressed by detaching the local execution, which ends every write of it.
func TestNativeMoveHardStopIsEndedByTheReclaim(t *testing.T) {
	for _, tc := range []struct{ name, hold string }{
		{"during the upload", stackkitcommand.TransferStepPush + "@source"},
		{"during the import", stackkitcommand.TransferStepImport + "@destination"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newMemoryMoveHarness(t)
			h.store.SetRelocationReclaimHook(h.hub.withdrawQueuedOf)
			h.hub.hold = tc.hold
			h.start()
			h.waitHeld(h.hub.held)
			h.orch.Queue().DetachFencedExecution(moveTestJobID, "the process stopped")
			running := h.waitDetached()
			if running.State != "running" || moveOutcome(running)["state"] != "transferring" {
				t.Fatalf("before the reclaim the row is %s %v", running.State, moveOutcome(running))
			}
			reclaimed := h.reclaim()
			outcome := moveOutcome(reclaimed)
			if reclaimed.State != "failed" || outcome["state"] != "transferring" || outcome["interruption"] != nil {
				t.Fatalf("reclaimed row %s %v", reclaimed.State, outcome)
			}
			if tc.hold == stackkitcommand.TransferStepImport+"@destination" && outcome["import_dispatched"] != true {
				t.Fatalf("the import dispatch did not survive the reclaim: %v", outcome)
			}
			h.expectNoUnwindCommand()
			h.expectEligible(reclaimed, true)
			if got := h.relay.releasedSlots(); len(got) != 0 {
				t.Fatalf("a hard-stopped move released its slot: %v", got)
			}
		})
	}
}

// Table A, epoch 0 interrupted by a failed commit in a live job: the records
// stay, the move stays unwindable and keeps its slot.
func TestNativeMoveEpochZeroCheckpointFailureKeepsTheSlot(t *testing.T) {
	memory := controlplane.NewMemoryStore()
	store := &moveTestJobStore{MemoryStore: memory, failSync: func(outcome map[string]any) bool {
		unwind, _ := outcome["unwind"].(map[string]any)
		return unwind["state"] == "stopping_destination"
	}}
	h := newMoveTestHarness(t, newMoveTestHub(t), store, memory)
	h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = refuse("relay answered HTTP 403")
	h.start()
	row := h.row(moveTestJobID)
	outcome, unwind := moveOutcome(row), moveUnwind(row)
	interruption, _ := outcome["interruption"].(map[string]any)
	if outcome["state"] != "transferring" || unwind["state"] != "stopping_destination" || interruption["cause"] != "checkpoint_failed" {
		t.Fatalf("row %s outcome %v unwind %v", row.State, outcome["state"], unwind)
	}
	h.expectNoUnwindCommand()
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("an unwindable move released its slot: %v", got)
	}
	h.expectEligible(row, true)
}

// Table A, epoch 0 whose ending does not commit: the move returns to the
// step in progress; the resumed source state and the ending go with it.
func TestNativeMoveEpochZeroEndingThatDidNotCommit(t *testing.T) {
	memory := controlplane.NewMemoryStore()
	store := &moveTestJobStore{MemoryStore: memory, failSync: func(outcome map[string]any) bool {
		unwind, _ := outcome["unwind"].(map[string]any)
		return unwind["state"] == "done"
	}}
	h := newMoveTestHarness(t, newMoveTestHub(t), store, memory)
	h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = refuse("relay answered HTTP 403")
	h.start()
	row := h.row(moveTestJobID)
	outcome, unwind := moveOutcome(row), moveUnwind(row)
	if outcome["state"] != "source_resume_required" || unwind["state"] != "resuming_source" || unwind["reason_code"] != nil || unwind["last_error"] != nil || outcome["source_state"] != "held" {
		t.Fatalf("outcome %v", outcome)
	}
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("released %v", got)
	}
	h.expectEligible(row, true)
}

// Table A, the transports and steps the presigned cases leave out: a failed
// apply, epoch 0 over the direct and the in-process copy, and a failed
// source retirement after the destination was verified.
func TestNativeMoveOtherTransportsAndSteps(t *testing.T) {
	t.Run("failed apply unwinds in the run", func(t *testing.T) {
		h := newMemoryMoveHarness(t)
		h.hub.answer["apply@destination"] = refuse("compose up failed")
		h.start()
		row := h.row(moveTestJobID)
		if outcome := moveOutcome(row); outcome["state"] != "aborted" || moveUnwind(row)["state"] != "done" {
			t.Fatalf("outcome %v", outcome)
		}
		if got := h.relay.releasedSlots(); len(got) != 1 {
			t.Fatalf("released %v", got)
		}
	})
	t.Run("direct copy: epoch 0 and no slot", func(t *testing.T) {
		h := newMemoryMoveHarness(t)
		h.sourceAddress, h.destinationAddress = "198.51.101.10", "203.0.114.20"
		h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = refuse("connection refused")
		h.start()
		row := h.row(moveTestJobID)
		outcome := moveOutcome(row)
		if outcome["state"] != "aborted" || outcome["transport"] != "direct" || !contains(h.hub.steps(), "serve@source") {
			t.Fatalf("outcome %v steps %v", outcome, h.hub.steps())
		}
		if got := h.relay.releasedSlots(); len(got) != 0 {
			t.Fatalf("a direct move released %v", got)
		}
	})
	t.Run("in-process copy: a failed download is not a cancellation", func(t *testing.T) {
		h := newMemoryMoveHarness(t)
		h.relay.inProcess = true
		h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = refuse("relay answered HTTP 410")
		h.start()
		row := h.row(moveTestJobID)
		outcome := moveOutcome(row)
		if row.State != "failed" || outcome["state"] != "aborted" || outcome["transport"] != "in_process" || outcome["interruption"] != nil {
			t.Fatalf("row %s outcome %v", row.State, outcome)
		}
		if got := h.relay.releasedSlots(); len(got) != 1 || got[0] != moveTestJobID {
			t.Fatalf("released %v, want the in-process slot once", got)
		}
	})
	t.Run("failed retirement keeps the move verified", func(t *testing.T) {
		h := newMemoryMoveHarness(t)
		h.hub.answer[stackkitcommand.TransferStepFinish+"@source"] = refuse("lifecycle lease held")
		h.start()
		row := h.row(moveTestJobID)
		outcome := moveOutcome(row)
		if outcome["state"] != "moved_source_retirement_pending" || outcome["destination_outcome"] != string(moveTestOutcome("activated")) || outcome["unwind"] != nil {
			t.Fatalf("outcome %v", outcome)
		}
		h.expectNoUnwindCommand()
	})
}

// plainSender is a command channel without the execution fence or durable
// command records, like the mTLS gRPC server.
type plainSender struct{ sent int }

func (s *plainSender) SendStackKitCommand(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	s.sent++
	return nil, errors.New("unexpected send")
}

// Section 5.3: a channel without the fence refuses a native move at the
// start route and in the handler's preflight, before anything is sent.
func TestNativeMoveIsRefusedOnACommandChannelWithoutTheFence(t *testing.T) {
	store := controlplane.NewMemoryStore()
	sender := &plainSender{}
	h := newMoveTestHarness(t, sender, store, store)
	_, err := h.orch.EnqueueWorkloadRelocation(t.Context(), moveTestTenant, moveTestOwner, "move-key-0001", WorkloadRelocationInput{Engine: jobs.RelocationEngineNative,
		UseCase: "photos", SourceStackID: "source-stack", SourceAgentID: "source-agent", DestinationStackID: "destination-stack", DestinationAgentID: "destination-agent"}, false)
	if !errors.Is(err, jobs.ErrNativeMoveCommandChannelUnfenced) {
		t.Fatalf("start = %v, want the command channel refusal", err)
	}
	if listed, listErr := store.ListJobsByTenant(t.Context(), moveTestTenant, 10); listErr != nil || len(listed) != 0 {
		t.Fatalf("a refused move created jobs: %v %v", listed, listErr)
	}

	// A move queued before (or around) the route meets the handler's preflight.
	h.start()
	row := h.row(moveTestJobID)
	outcome := moveOutcome(row)
	if row.State != "failed" || outcome["state"] != "preflight_failed" || outcome["reason_code"] != jobs.NativeMoveCommandChannelReasonCode || sender.sent != 0 {
		t.Fatalf("row %s outcome %v sent %d", row.State, outcome, sender.sent)
	}
	if status := h.stackStatus("source-stack"); status == "error" {
		t.Fatalf("a refused move left the source stack %s", status)
	}
}

// seedInterruptedMove stores a move that a hard stop left transferring, as
// this handler commits it, and claims its first unwind attempt.
func (h *moveTestHarness) seedInterruptedMove() string {
	h.t.Helper()
	h.seedInterruptedMoveRow()
	return h.claimUnwind()
}

// seedInterruptedMoveRow stores a native move a hard stop left transferring.
func (h *moveTestHarness) seedInterruptedMoveRow() {
	h.t.Helper()
	source, destination := moveTestNodes()
	req, err := jobs.NormalizeWorkloadRelocationRequest(jobs.WorkloadRelocationRequest{TenantID: moveTestTenant, OwnerID: moveTestOwner, Engine: jobs.RelocationEngineNative,
		UseCase: "photos", Source: source, Destination: destination, OwnerApproved: true})
	if err != nil {
		h.t.Fatal(err)
	}
	payload, err := jobs.WorkloadRelocationPayload(req)
	if err != nil {
		h.t.Fatal(err)
	}
	payload["tenant_id"], payload["owner_id"], payload["agent_id"] = moveTestTenant, moveTestOwner, source.AgentID
	payload["execution_targets"] = []controlplane.ExecutionTarget{{StackID: source.StackID, AgentID: source.AgentID}, {StackID: destination.StackID, AgentID: destination.AgentID}}
	outcome := map[string]any{"engine": jobs.RelocationEngineNative, "state": "transferring", "unwind_protocol": 1, "source_retained": true,
		"source_receipt": string(moveTestReceipt()), "transfer_id": moveTestTransferID, "archive_sha256": "sha256:" + moveTestArchiveHex,
		"destination_plan_hash": moveTestPlan, "destination_fingerprint": moveTestDestFP, "relay_slot_id": moveTestSlotID,
		"transferring_at": time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339), "transport": "presigned"}
	if _, err := h.store.CreateJob(h.t.Context(), controlplane.UpsertJobRequest{ID: moveTestJobID, TenantID: moveTestTenant, StackID: source.StackID,
		Type: string(jobs.JobTypeWorkloadRelocation), State: "failed", Payload: payload, Result: map[string]any{jobs.WorkloadRelocationResultField: outcome}}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *moveTestHarness) claimUnwind() string {
	h.t.Helper()
	claim, err := h.store.ClaimRelocationUnwind(h.t.Context(), controlplane.ClaimRelocationUnwindRequest{TenantID: moveTestTenant, SourceStackID: "source-stack",
		MoveID: moveTestJobID, OwnerID: moveTestOwner, Now: time.Now().UTC(), AttemptDeadline: jobs.RelocationUnwindAttemptDeadline})
	if err != nil {
		h.t.Fatalf("claim: %v", err)
	}
	return claim.UnwindJobID
}

// Table B, shutdown of the unwind job: a graceful stop during an owner's
// unwind attempt sends nothing more, keeps its records on the move and lets
// the next claim continue.
func TestUnwindAttemptGracefulStopKeepsItsRecords(t *testing.T) {
	store := controlplane.NewMemoryStore()
	hub := newMoveTestHub(t)
	h := newMoveTestHarness(t, hub, store, store)
	// The unwind job handler is wired with the route (part 7); the test
	// registers it on the same queue.
	h.orch.Queue().RegisterHandler(jobs.JobTypeWorkloadRelocationUnwind, jobs.WorkloadRelocationUnwindHandler(
		jobs.StackKitLifecycleConfig{Sender: hub, AdvancedIssuer: moveTestIssuer{}, TransferRelay: h.relay}, moveTestUnwindStore{store}))
	unwindJobID := h.seedInterruptedMove()
	hub.hold = stackkitcommand.TransferStepAbort + "@destination"
	row, err := store.GetJob(t.Context(), moveTestTenant, unwindJobID)
	if err != nil {
		t.Fatal(err)
	}
	job := &jobs.Job{ID: row.ID, Type: jobs.JobTypeWorkloadRelocationUnwind, TargetType: targetTypeStack, TargetID: "source-stack", Payload: row.Payload, MaxAttempts: 1}
	if err = h.orch.enqueueWithSync(job, moveTestTenant); err != nil {
		t.Fatal(err)
	}
	h.waitHeld(hub.held)
	h.stopOrchestrator()
	unwindRow := h.row(unwindJobID)
	move, err := store.GetJob(t.Context(), moveTestTenant, moveTestJobID)
	if err != nil {
		t.Fatal(err)
	}
	outcome, unwind := moveOutcome(move), moveUnwind(move)
	commands, _ := unwind["commands"].(map[string]any)
	record, _ := commands["abort"].(map[string]any)
	if outcome["state"] != "transferring" || unwind["state"] != "stopping_destination" || fmt.Sprint(unwind["epoch"]) != "1" || record["id"] != unwindJobID+"-abort-1" {
		t.Fatalf("move %v unwind %v", outcome["state"], unwind)
	}
	if unwindRow.State == "completed" {
		t.Fatalf("an interrupted attempt completed: %v", unwindRow.Result)
	}
	if steps := hub.steps(); len(steps) != 1 || steps[0] != "abort@destination" {
		t.Fatalf("the attempt sent %v", steps)
	}
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("an interrupted attempt released the slot: %v", got)
	}
	if next := h.claimUnwind(); next != moveTestJobID+"-unwind-2" {
		t.Fatalf("the next claim = %s", next)
	}
}

// The unwind job that lost its execution writes nothing either, its terminal
// state included; the reclaim fails it, and the next claim finds the move as
// the job's last live write left it.
func TestUnwindAttemptThatLostItsExecutionWritesNothing(t *testing.T) {
	store := controlplane.NewMemoryStore()
	hub := newMoveTestHub(t)
	h := newMoveTestHarness(t, hub, store, store)
	h.store.SetRelocationReclaimHook(hub.withdrawQueuedOf)
	h.orch.Queue().RegisterHandler(jobs.JobTypeWorkloadRelocationUnwind, jobs.WorkloadRelocationUnwindHandler(
		jobs.StackKitLifecycleConfig{Sender: hub, AdvancedIssuer: moveTestIssuer{}, TransferRelay: h.relay}, moveTestUnwindStore{store}))
	unwindJobID := h.seedInterruptedMove()
	hub.answer[stackkitcommand.TransferStepAbort+"@destination"] = func(*agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
		return nil, fmt.Errorf("%w: the lease expired", agentcontrol.ErrExecutionFenced)
	}
	row, err := store.GetJob(t.Context(), moveTestTenant, unwindJobID)
	if err != nil {
		t.Fatal(err)
	}
	job := &jobs.Job{ID: row.ID, Type: jobs.JobTypeWorkloadRelocationUnwind, TargetType: targetTypeStack, TargetID: "source-stack", Payload: row.Payload, MaxAttempts: 1}
	if err = h.orch.enqueueWithSync(job, moveTestTenant); err != nil {
		t.Fatal(err)
	}
	before := h.waitJobDetached(unwindJobID)
	time.Sleep(1500 * time.Millisecond)
	after, err := store.GetJob(t.Context(), moveTestTenant, unwindJobID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != "running" || after.UpdatedAt != before.UpdatedAt {
		t.Fatalf("the fenced unwind job wrote its row: %s", after.State)
	}
	if reclaimed := h.reclaimJob(unwindJobID, jobs.JobTypeWorkloadRelocationUnwind); reclaimed.State != "failed" {
		t.Fatalf("reclaimed unwind job %s", reclaimed.State)
	}
	move, err := store.GetJob(t.Context(), moveTestTenant, moveTestJobID)
	if err != nil {
		t.Fatal(err)
	}
	h.expectEligible(move, true)
	if next := h.claimUnwind(); next != moveTestJobID+"-unwind-2" {
		t.Fatalf("the next claim = %s", next)
	}
	move, err = store.GetJob(t.Context(), moveTestTenant, moveTestJobID)
	if err != nil {
		t.Fatal(err)
	}
	outcome, unwind := moveOutcome(move), moveUnwind(move)
	commands, _ := unwind["commands"].(map[string]any)
	record, _ := commands["abort"].(map[string]any)
	if outcome["state"] != "transferring" || unwind["state"] != "stopping_destination" || record["id"] != unwindJobID+"-abort-1" {
		t.Fatalf("the next attempt finds %v / %v", outcome["state"], unwind)
	}
	if got := h.relay.releasedSlots(); len(got) != 0 {
		t.Fatalf("a fenced unwind released the slot: %v", got)
	}
}

// Re-review R1: an unwind job whose move-row update is refused because it no
// longer holds its execution detaches at once: no terminal write, no lease
// renewal; the reclaim fails it and withdraws its queued command.
func TestUnwindAttemptRefusedRecordUpdateDetaches(t *testing.T) {
	store := controlplane.NewMemoryStore()
	hub := newMoveTestHub(t)
	h := newMoveTestHarness(t, hub, store, store)
	h.store.SetRelocationReclaimHook(hub.withdrawQueuedOf)
	h.orch.Queue().RegisterHandler(jobs.JobTypeWorkloadRelocationUnwind, jobs.WorkloadRelocationUnwindHandler(
		jobs.StackKitLifecycleConfig{Sender: hub, AdvancedIssuer: moveTestIssuer{}, TransferRelay: h.relay}, moveTestUnwindStore{store}))
	unwindJobID := h.seedInterruptedMove()
	hub.answer[stackkitcommand.TransferStepAbort+"@destination"] = func(command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
		// While the stop runs, another process takes the execution, and a
		// command of this job is still queued.
		hub.queue(unwindJobID + "-sibling")
		store.SetJobExecutionLeaseOwner(unwindJobID, "owner-elsewhere")
		return transferResult(command, true, moveTestOutcome("stopped"), ""), nil
	}
	row, err := store.GetJob(t.Context(), moveTestTenant, unwindJobID)
	if err != nil {
		t.Fatal(err)
	}
	job := &jobs.Job{ID: row.ID, Type: jobs.JobTypeWorkloadRelocationUnwind, TargetType: targetTypeStack, TargetID: "source-stack", Payload: row.Payload, MaxAttempts: 1}
	if err = h.orch.enqueueWithSync(job, moveTestTenant); err != nil {
		t.Fatal(err)
	}
	before := h.waitJobDetached(unwindJobID)
	time.Sleep(1500 * time.Millisecond)
	after, err := store.GetJob(t.Context(), moveTestTenant, unwindJobID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != "running" || after.UpdatedAt != before.UpdatedAt {
		t.Fatalf("the detached unwind job wrote its row: %s", after.State)
	}
	if reclaimed := h.reclaimJobOwnedBy(unwindJobID, jobs.JobTypeWorkloadRelocationUnwind, "owner-elsewhere"); reclaimed.State != "failed" {
		t.Fatalf("reclaimed unwind job %s", reclaimed.State)
	}
	if len(hub.withdrawn) != 1 || hub.withdrawn[0] != unwindJobID+"-sibling" {
		t.Fatalf("the reclaim withdrew %v", hub.withdrawn)
	}
	move, err := store.GetJob(t.Context(), moveTestTenant, moveTestJobID)
	if err != nil {
		t.Fatal(err)
	}
	if outcome, unwind := moveOutcome(move), moveUnwind(move); outcome["state"] != "transferring" || unwind["state"] != "stopping_destination" {
		t.Fatalf("the refused write changed the move: %v / %v", outcome["state"], unwind)
	}
	h.expectEligible(move, true)
}

// Re-review R2: in a direct copy, the side that learns the move lost its
// execution stops the other at once; the row is neither written nor renewed.
func TestNativeMoveDirectCopyFencedSideStopsTheOther(t *testing.T) {
	h := newMemoryMoveHarness(t)
	h.sourceAddress, h.destinationAddress = "198.51.101.10", "203.0.114.20"
	// The source serves until its context ends; the destination's fetch
	// learns the fence.
	h.hub.hold = stackkitcommand.TransferStepServe + "@source"
	h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = func(*agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
		return nil, fmt.Errorf("%w: the lease expired", agentcontrol.ErrExecutionFenced)
	}
	h.start()
	started := time.Now()
	before := h.waitDetached()
	if waited := time.Since(started); waited > 5*time.Second {
		t.Fatalf("the move waited %s for its serving side", waited)
	}
	time.Sleep(1500 * time.Millisecond)
	after, err := h.store.GetJob(t.Context(), moveTestTenant, moveTestJobID)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != "running" || after.UpdatedAt != before.UpdatedAt || moveOutcome(after)["interruption"] != nil {
		t.Fatalf("the fenced move wrote its row: %s %v", after.State, moveOutcome(after))
	}
	h.expectNoUnwindCommand()
}

// Re-review R4: the stack status of a cancelled native move. Only a move that
// holds the source sets error; one that ran to its end, never started, or
// unwound leaves the stack as it is; a Coolify move is not affected.
func TestCancelledMoveStackStatus(t *testing.T) {
	for _, tc := range []struct {
		engine, state, want string
	}{
		{jobs.RelocationEngineNative, "transferring", "error"},
		{jobs.RelocationEngineNative, "source_resume_required", "error"},
		{jobs.RelocationEngineNative, "moved_source_retirement_pending", "error"},
		{jobs.RelocationEngineNative, "moved", ""},
		{jobs.RelocationEngineNative, "aborted", ""},
		{jobs.RelocationEngineNative, "preflight_failed", ""},
		{jobs.RelocationEngineNative, "", ""},
		{jobs.RelocationEngineCoolify, "transferring", ""},
	} {
		job := jobs.JobSnapshot{Type: jobs.JobTypeWorkloadRelocation, State: jobs.JobStateCancelled,
			Result: map[string]any{jobs.WorkloadRelocationResultField: map[string]any{"engine": tc.engine, "state": tc.state}}}
		if got := stackStatusForJob(job); got != tc.want {
			t.Errorf("%s move cancelled in %q: status %q, want %q", tc.engine, tc.state, got, tc.want)
		}
	}
}

// Re-review R4: a shutdown slower than the sync wait persists a cancelled
// move through the terminal flush, which also projects its stack status.
func TestSlowShutdownFlushProjectsTheMoveStackStatus(t *testing.T) {
	memory := controlplane.NewMemoryStore()
	store := &moveTestJobStore{MemoryStore: memory, failTickedTerminal: true}
	h := newMoveTestHarness(t, newMoveTestHub(t), store, memory)
	h.hub.hold = stackkitcommand.TransferStepPush + "@source"
	h.start()
	h.waitHeld(h.hub.held)
	// The progress sync cannot land the cancelled state within the stop's
	// five-second wait; the shutdown flush writes it.
	h.stopOrchestrator()
	row := h.row(moveTestJobID)
	if moveOutcome(row)["state"] != "transferring" {
		t.Fatalf("row %s %v", row.State, moveOutcome(row))
	}
	if status := h.stackStatus("source-stack"); status != "error" {
		t.Fatalf("after the flush the source stack reads %s", status)
	}
}

// Section 11 and TO-6 (Homelab part) of the move-unwind design: the owner's
// notices from the terminal observer and from the reclaimer, and the owner's
// unwind through the orchestrator with the registered unwind job handler.

// moveTestOutbox records every notice the emitter enqueues.
type moveTestOutbox struct {
	mu     sync.Mutex
	events []notifications.ProductEvent
}

func (o *moveTestOutbox) Enqueue(_ context.Context, event notifications.ProductEvent) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, event)
	return nil
}

func (o *moveTestOutbox) recorded() []notifications.ProductEvent {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]notifications.ProductEvent(nil), o.events...)
}

// waitNotices waits until n events are recorded and a little longer, so a
// later duplicate or a wrong event is seen too.
func (o *moveTestOutbox) waitNotices(t *testing.T, n int) []notifications.ProductEvent {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for len(o.recorded()) < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	return o.recorded()
}

var moveTestNoticeTexts = map[string][3]string{
	"interrupted": {"homelab.application.move.interrupted", "Application move interrupted",
		"The move was interrupted. The application is paused on its original server and its data is still there. Open Services to continue."},
	"support_required": {"homelab.application.move.support_required", "Application move needs support",
		"The move could not be finished automatically. Open Services for details and contact support."},
}

// expectMoveNotice requires exactly the in-app and push events of one notice
// (each idempotency key once among the recorded events).
func expectMoveNotice(t *testing.T, events []notifications.ProductEvent, event string, epoch int, useCase string) {
	t.Helper()
	keys := map[string]bool{}
	for _, recorded := range events {
		keys[recorded.IdempotencyKey] = true
	}
	if len(keys) != 2 {
		t.Fatalf("recorded notices %+v, want one notice on two channels", events)
	}
	texts := moveTestNoticeTexts[event]
	for _, channel := range []string{"in_app", "push"} {
		key := fmt.Sprintf("homelab:application-move:%s:%s:%d:%s", moveTestJobID, event, epoch, channel)
		var found *notifications.ProductEvent
		for i := range events {
			if events[i].IdempotencyKey == key {
				found = &events[i]
			}
		}
		if found == nil {
			t.Fatalf("no notice %s in %+v", key, events)
		}
		if found.Topic != "application.move" || found.Channel != channel || found.EventKey != "application.move."+event || found.Auth0UserID != moveTestOwner ||
			found.TenantID != moveTestTenant || found.SubjectRef != "stack:source-stack" || found.DeepLink != "/services" || found.Priority != "high" ||
			found.GroupKey != "homelab:application-move:"+moveTestJobID || found.SourceApp != "homelab" {
			t.Fatalf("notice %+v", *found)
		}
		if found.Message["id"] != texts[0] || found.Message["fallback_locale"] != "en" || found.Message["fallback_subject"] != texts[1] || found.Message["fallback_body"] != texts[2] {
			t.Fatalf("notice message %v", found.Message)
		}
		if found.Payload["job_id"] != moveTestJobID || found.Payload["link_url"] != "/services" || (useCase != "" && found.Payload["use_case"] != useCase) {
			t.Fatalf("notice payload %v", found.Payload)
		}
	}
}

func newNoticeMoveHarness(t *testing.T) (*moveTestHarness, *moveTestOutbox) {
	t.Helper()
	store := controlplane.NewMemoryStore()
	h := newMoveTestHarness(t, newMoveTestHub(t), moveTestUnwindStore{store}, store)
	outbox := &moveTestOutbox{}
	h.orch.ConfigureApplicationMoveNotices(outbox)
	return h, outbox
}

// A graceful stop during the copy: the terminal flush tells the owner the
// move was interrupted (epoch 0), once.
func TestApplicationMoveNoticeAfterAGracefulStop(t *testing.T) {
	h, outbox := newNoticeMoveHarness(t)
	h.hub.hold = stackkitcommand.TransferStepPush + "@source"
	h.start()
	h.waitHeld(h.hub.held)
	h.stopOrchestrator()
	h.expectEligible(h.row(moveTestJobID), true)
	expectMoveNotice(t, outbox.waitNotices(t, 2), "interrupted", 0, "photos")
}

// A hard stop: only the reclaimer sees the end of the move; it reads the
// move with its payload and tells the owner.
func TestApplicationMoveNoticeAfterAHardStopReclaim(t *testing.T) {
	h, outbox := newNoticeMoveHarness(t)
	h.store.SetRelocationReclaimHook(h.hub.withdrawQueuedOf)
	h.hub.hold = stackkitcommand.TransferStepPush + "@source"
	h.start()
	h.waitHeld(h.hub.held)
	h.orch.Queue().DetachFencedExecution(moveTestJobID, "the process stopped")
	h.waitDetached()
	if got := outbox.recorded(); len(got) != 0 {
		t.Fatalf("a detached move sent %+v", got)
	}
	h.store.ExpireJobExecutionLease(moveTestJobID, time.Now().UTC().Add(-time.Second))
	reclaimer, err := NewJobExecutionReclaimer(JobExecutionReclaimConfig{Orchestrator: h.orch, Store: h.store})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := reclaimer.ReclaimOnce(t.Context())
	if err != nil || stats.Reclaimed != 1 {
		t.Fatalf("reclaim pass %+v %v", stats, err)
	}
	row := h.row(moveTestJobID)
	if row.State != "failed" || moveOutcome(row)["state"] != "transferring" {
		t.Fatalf("reclaimed row %s %v", row.State, moveOutcome(row))
	}
	expectMoveNotice(t, outbox.waitNotices(t, 2), "interrupted", 0, "photos")
}

// Epoch 0 ends on a refused probe: the owner is told the move needs support.
func TestApplicationMoveNoticeWhenEpochZeroNeedsSupport(t *testing.T) {
	h, outbox := newNoticeMoveHarness(t)
	h.hub.answer[stackkitcommand.TransferStepImport+"@destination"] = func(*agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
		return nil, errors.New("the Guard connection closed")
	}
	h.hub.answer[stackkitcommand.TransferStepAbort+"@destination"] = refuse("activated destination cannot be aborted: activation-1")
	h.start()
	if row := h.row(moveTestJobID); moveOutcome(row)["state"] != "destination_activated_unconfirmed" {
		t.Fatalf("outcome %v", moveOutcome(row))
	}
	expectMoveNotice(t, outbox.waitNotices(t, 2), "support_required", 0, "photos")
}

// A move that unwound itself in the run sends nothing.
func TestApplicationMoveNoticeNotSentForAMoveThatUnwoundItself(t *testing.T) {
	h, outbox := newNoticeMoveHarness(t)
	h.hub.answer[stackkitcommand.TransferStepFetch+"@destination"] = refuse("relay answered HTTP 403")
	h.start()
	if row := h.row(moveTestJobID); moveOutcome(row)["state"] != "aborted" {
		t.Fatalf("outcome %v", moveOutcome(row))
	}
	if got := outbox.waitNotices(t, 0); len(got) != 0 {
		t.Fatalf("an unwound move sent %+v", got)
	}
}

// The owner's unwind through the orchestrator: the claim enqueues the
// attempt on the handler ConfigureStackKitCommander registered with the move
// store. A finished attempt sends nothing and the source runs again; an
// attempt the destination refuses tells the owner it needs support, at the
// attempt's epoch; a refused second claim creates nothing.
func TestOwnerUnwindRunsOnTheRegisteredHandler(t *testing.T) {
	t.Run("done", func(t *testing.T) {
		h, outbox := newNoticeMoveHarness(t)
		h.seedInterruptedMoveRow()
		claim, err := h.orch.UnwindWorkloadRelocation(t.Context(), moveTestTenant, moveTestOwner, "source-stack", moveTestJobID)
		if err != nil || claim.UnwindJobID != moveTestJobID+"-unwind-1" || claim.Epoch != 1 {
			t.Fatalf("claim %+v %v", claim, err)
		}
		unwindRow := h.row(claim.UnwindJobID)
		move, err := h.store.GetJob(t.Context(), moveTestTenant, moveTestJobID)
		if err != nil {
			t.Fatal(err)
		}
		if unwindRow.State != "completed" || unwindRow.Result[jobs.WorkloadRelocationUnwindStateField] != "done" || moveOutcome(move)["state"] != "aborted" {
			t.Fatalf("unwind %s %v, move %v", unwindRow.State, unwindRow.Result, moveOutcome(move))
		}
		if status := h.stackStatus("source-stack"); status != "running" {
			t.Fatalf("source stack %s after a finished unwind", status)
		}
		if got := outbox.waitNotices(t, 0); len(got) != 0 {
			t.Fatalf("a finished unwind sent %+v", got)
		}
		if _, again := h.orch.UnwindWorkloadRelocation(t.Context(), moveTestTenant, moveTestOwner, "source-stack", moveTestJobID); !errors.Is(again, controlplane.ErrNotUnwindable) {
			t.Fatalf("a claim after the move aborted = %v", again)
		}
		statuses, err := h.store.ListWorkloadRelocationStatuses(t.Context(), moveTestTenant, moveTestOwner, time.Now().UTC())
		if err != nil || len(statuses) != 0 {
			t.Fatalf("an aborted move is still reported: %+v %v", statuses, err)
		}
	})
	t.Run("refused", func(t *testing.T) {
		h, outbox := newNoticeMoveHarness(t)
		h.hub.answer[stackkitcommand.TransferStepAbort+"@destination"] = refuse("activated destination cannot be aborted: activation-1")
		h.seedInterruptedMoveRow()
		statuses, err := h.store.ListWorkloadRelocationStatuses(t.Context(), moveTestTenant, moveTestOwner, time.Now().UTC())
		if err != nil || len(statuses) != 1 || !statuses[0].CanUnwind || statuses[0].UseCase != "photos" {
			t.Fatalf("before the claim: %+v %v", statuses, err)
		}
		claim, err := h.orch.UnwindWorkloadRelocation(t.Context(), moveTestTenant, moveTestOwner, "source-stack", moveTestJobID)
		if err != nil {
			t.Fatal(err)
		}
		unwindRow := h.row(claim.UnwindJobID)
		if unwindRow.State != "failed" || unwindRow.Result[jobs.WorkloadRelocationUnwindStateField] != "activated" {
			t.Fatalf("unwind %s %v", unwindRow.State, unwindRow.Result)
		}
		expectMoveNotice(t, outbox.waitNotices(t, 2), "support_required", 1, "")
		statuses, err = h.store.ListWorkloadRelocationStatuses(t.Context(), moveTestTenant, moveTestOwner, time.Now().UTC())
		if err != nil || len(statuses) != 1 || statuses[0].CanUnwind || statuses[0].OutcomeState != "destination_activated_unconfirmed" ||
			statuses[0].UnwindJobID != claim.UnwindJobID || statuses[0].UnwindJobState != "failed" {
			t.Fatalf("after the refusal: %+v %v", statuses, err)
		}
		before, _ := h.store.ListJobsByTenant(t.Context(), moveTestTenant, 100)
		if _, again := h.orch.UnwindWorkloadRelocation(t.Context(), moveTestTenant, moveTestOwner, "source-stack", moveTestJobID); !errors.Is(again, controlplane.ErrNotUnwindable) {
			t.Fatalf("a claim after the refusal = %v", again)
		}
		if after, _ := h.store.ListJobsByTenant(t.Context(), moveTestTenant, 100); len(after) != len(before) {
			t.Fatalf("a refused claim created %d jobs", len(after)-len(before))
		}
	})
	t.Run("reclaimed attempt", func(t *testing.T) {
		h, outbox := newNoticeMoveHarness(t)
		h.store.SetRelocationReclaimHook(h.hub.withdrawQueuedOf)
		h.hub.hold = stackkitcommand.TransferStepAbort + "@destination"
		h.seedInterruptedMoveRow()
		claim, err := h.orch.UnwindWorkloadRelocation(t.Context(), moveTestTenant, moveTestOwner, "source-stack", moveTestJobID)
		if err != nil {
			t.Fatal(err)
		}
		h.waitHeld(h.hub.held)
		h.orch.Queue().DetachFencedExecution(claim.UnwindJobID, "the process stopped")
		h.waitJobDetached(claim.UnwindJobID)
		h.store.ExpireJobExecutionLease(claim.UnwindJobID, time.Now().UTC().Add(-time.Second))
		reclaimer, err := NewJobExecutionReclaimer(JobExecutionReclaimConfig{Orchestrator: h.orch, Store: h.store})
		if err != nil {
			t.Fatal(err)
		}
		if stats, passErr := reclaimer.ReclaimOnce(t.Context()); passErr != nil || stats.Reclaimed != 1 {
			t.Fatalf("reclaim pass %+v %v", stats, passErr)
		}
		// The interrupted attempt is the owner's to retry: no notice, and
		// the next claim is admitted.
		if got := outbox.waitNotices(t, 0); len(got) != 0 {
			t.Fatalf("a reclaimed attempt sent %+v", got)
		}
		statuses, err := h.store.ListWorkloadRelocationStatuses(t.Context(), moveTestTenant, moveTestOwner, time.Now().UTC())
		if err != nil || len(statuses) != 1 || !statuses[0].CanUnwind || statuses[0].UnwindJobState != "failed" {
			t.Fatalf("after the reclaim: %+v %v", statuses, err)
		}
	})
}

type fakeAutomaticJobReader struct {
	mu   sync.Mutex
	rows map[string]*controlplane.Job
	err  error
}

func (f *fakeAutomaticJobReader) GetJobForRecovery(_ context.Context, tenant, id string) (*controlplane.Job, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	row, ok := f.rows[tenant+"/"+id]
	if !ok {
		return nil, controlplane.ErrNotFound
	}
	copied := *row
	return &copied, nil
}

func automaticTestPayload(tenant, stackID, serverID, serviceID, jobID string, executeBefore time.Time) map[string]any {
	return map[string]any{
		"operation":                             jobs.StackKitLifecycleApplicationUpdate,
		"tenant_id":                             tenant,
		"owner_id":                              "owner-auto-1",
		"stack_id":                              stackID,
		"managed_runtime_server_id":             serverID,
		"service_id":                            serviceID,
		"service_key":                           "vaultwarden",
		"workload_ref":                          "vaultwarden",
		"use_case":                              "vaultwarden",
		"agent_id":                              "agent-" + serverID,
		"node_id":                               "node-" + serverID,
		"node_ref":                              "node-" + serverID,
		"stackkit_instance_id":                  "inst-" + stackID,
		"application_version":                   "1.37.5",
		"application_digest":                    "sha256:" + strings.Repeat("a", 64),
		"expected_old_platform_manifest_digest": "sha256:" + strings.Repeat("b", 64),
		"owner_approved":                        false,
		"automatic_policy_authorized":           true,
		"durable_job_id":                        jobID,
		"automatic_policy_claim_id":             jobID,
		"automatic_execute_before":              executeBefore.UTC().Format(time.RFC3339),
	}
}

func TestAutomaticApplicationRecoveryBoundary(t *testing.T) {
	t.Run("suppressed_queue_entry_recovered_without_restart", func(t *testing.T) {
		subCtx, stopSub := context.WithCancel(t.Context())
		store := controlplane.NewMemoryStore()
		q := jobs.NewQueue(0, nil)
		q.RegisterHandler(jobs.JobTypeStackKitLifecycle, func(_ context.Context, _ *jobs.Job, _ *jobs.Queue) error { return nil })
		q.RegisterHandler(jobs.JobTypeBackup, func(_ context.Context, _ *jobs.Job, _ *jobs.Queue) error { return nil })
		orch := &Orchestrator{
			cfg:      *DefaultConfig(),
			queue:    q,
			jobStore: store,
			log:      logger.Default(),
			ctx:      subCtx,
		}
		t.Cleanup(func() {
			stopSub()
			q.Stop()
			orch.wg.Wait()
		})

		const tenant = "tenant-auto-recover"
		const stackID = "stack-auto-recover"
		const jobID = "app-update-suppressed-1"
		deadline := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
		payload := automaticTestPayload(tenant, stackID, "srv-1", "svc-1", jobID, deadline)
		created, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{
			ID: jobID, TenantID: tenant, StackID: stackID, Type: string(jobs.JobTypeStackKitLifecycle),
			State: persistentStatePending, Payload: payload, ScheduledFor: time.Now().UTC().Add(-time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		reader := &fakeAutomaticJobReader{rows: map[string]*controlplane.Job{tenant + "/" + jobID: created}}

		// Seed a PersistenceSuppressed entry in the local queue, mirroring a
		// transient SKIP LOCKED ErrExecutionClaimFenced conflict in StartJob.
		zombie := &jobs.Job{ID: jobID, Type: jobs.JobTypeStackKitLifecycle, TargetType: targetTypeStack, TargetID: stackID, Payload: payload, MaxAttempts: 1}
		if err := q.Enqueue(zombie); err != nil {
			t.Fatal(err)
		}
		q.DetachFencedExecution(jobID, "transient SKIP LOCKED fence")
		if got, ok := q.Get(jobID); !ok || !got.Snapshot().PersistenceSuppressed {
			t.Fatalf("expected suppressed queue entry before recovery")
		}

		// Recovery must replace the suppressed entry without restarting the Hub.
		woke, err := orch.wakeAutomaticApplication(t.Context(), reader, tenant, jobID)
		if err != nil || !woke {
			t.Fatalf("wakeAutomaticApplication on suppressed pending job = (%v, %v), want (true, nil)", woke, err)
		}
		if got, ok := q.Get(jobID); !ok || got.Snapshot().PersistenceSuppressed {
			t.Fatalf("expected active replacement queue entry after recovery")
		}

		// An active (non-suppressed) entry must not be re-enqueued.
		woke, err = orch.wakeAutomaticApplication(t.Context(), reader, tenant, jobID)
		if err != nil || woke {
			t.Fatalf("wakeAutomaticApplication on active queued job = (%v, %v), want (false, nil)", woke, err)
		}

		// When durable state is no longer pending, a suppressed entry must NOT be re-enqueued.
		q.DetachFencedExecution(jobID, "claimed by another replica")
		runningCopy := *created
		runningCopy.State = persistentStateRunning
		reader.rows[tenant+"/"+jobID] = &runningCopy
		woke, err = orch.wakeAutomaticApplication(t.Context(), reader, tenant, jobID)
		if err != nil || woke {
			t.Fatalf("wakeAutomaticApplication on suppressed running durable job = (%v, %v), want (false, nil)", woke, err)
		}

		// requeuePendingJobRows must also recover a PersistenceSuppressed pending row.
		const jobID2 = "app-update-suppressed-2"
		payload2 := automaticTestPayload(tenant, "stack-auto-recover-2", "srv-2", "svc-2", jobID2, deadline)
		created2, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{
			ID: jobID2, TenantID: tenant, StackID: "stack-auto-recover-2", Type: string(jobs.JobTypeStackKitLifecycle),
			State: persistentStatePending, Payload: payload2, ScheduledFor: time.Now().UTC().Add(-time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		zombie2 := &jobs.Job{ID: jobID2, Type: jobs.JobTypeStackKitLifecycle, TargetType: targetTypeStack, TargetID: "stack-auto-recover-2", Payload: payload2, MaxAttempts: 1}
		if err := q.Enqueue(zombie2); err != nil {
			t.Fatal(err)
		}
		q.DetachFencedExecution(jobID2, "transient fence")
		requeued, skipped := orch.requeuePendingJobRows(t.Context(), tenant, time.Now().UTC(), []controlplane.Job{*created2}, false)
		if requeued != 1 || skipped != 0 {
			t.Fatalf("requeuePendingJobRows on suppressed pending job = (%d, %d), want (1, 0)", requeued, skipped)
		}

		// Non-automatic (backup) pending row with a suppressed queue entry must also recover cleanly.
		const backupID = "backup-suppressed-1"
		backupPayload := map[string]any{"tenant_id": tenant, "stack_id": "stack-backup-1"}
		createdBackup, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{
			ID: backupID, TenantID: tenant, StackID: "stack-backup-1", Type: string(jobs.JobTypeBackup),
			State: persistentStatePending, Payload: backupPayload, ScheduledFor: time.Now().UTC().Add(-time.Second),
		})
		if err != nil {
			t.Fatal(err)
		}
		zombieBackup := &jobs.Job{ID: backupID, Type: jobs.JobTypeBackup, TargetType: targetTypeStack, TargetID: "stack-backup-1", Payload: backupPayload, MaxAttempts: 1}
		if err := q.Enqueue(zombieBackup); err != nil {
			t.Fatal(err)
		}
		q.DetachFencedExecution(backupID, "transient backup fence")
		requeued, skipped = orch.requeuePendingJobRows(t.Context(), tenant, time.Now().UTC(), []controlplane.Job{*createdBackup}, true)
		if requeued != 1 || skipped != 0 {
			t.Fatalf("requeuePendingJobRows on suppressed backup job = (%d, %d), want (1, 0)", requeued, skipped)
		}
		if got, ok := q.Get(backupID); !ok || got.Snapshot().PersistenceSuppressed {
			t.Fatalf("expected active replacement backup queue entry after recovery")
		}
	})

	t.Run("refuses_started_dispatched_manual_tampered_redacted_expired_superseded", func(t *testing.T) {
		subCtx, stopSub := context.WithCancel(t.Context())
		store := controlplane.NewMemoryStore()
		q := jobs.NewQueue(0, nil)
		q.RegisterHandler(jobs.JobTypeStackKitLifecycle, func(_ context.Context, _ *jobs.Job, _ *jobs.Queue) error { return nil })
		orch := &Orchestrator{cfg: *DefaultConfig(), queue: q, jobStore: store, log: logger.Default(), ctx: subCtx}
		t.Cleanup(func() {
			stopSub()
			q.Stop()
			orch.wg.Wait()
		})

		const tenant = "tenant-auto-refuse"
		now := time.Now().UTC()
		future := now.Add(10 * time.Minute).Truncate(time.Second)

		cases := []struct {
			name    string
			mutate  func(row *controlplane.Job)
			wantErr bool
		}{
			{
				name: "started_at_present",
				mutate: func(row *controlplane.Job) {
					ts := now.Add(-time.Second)
					row.StartedAt = &ts
				},
			},
			{
				name: "completed_at_present",
				mutate: func(row *controlplane.Job) {
					ts := now.Add(-time.Second)
					row.CompletedAt = &ts
				},
			},
			{
				name: "dispatched_payload_marker",
				mutate: func(row *controlplane.Job) {
					row.Payload["automatic_update_dispatch"] = map[string]any{"command_id": row.ID}
				},
				wantErr: true,
			},
			{
				name: "manual_owner_approved",
				mutate: func(row *controlplane.Job) {
					row.Payload["owner_approved"] = true
				},
				wantErr: true,
			},
			{
				name: "policy_not_authorized",
				mutate: func(row *controlplane.Job) {
					row.Payload["automatic_policy_authorized"] = false
				},
				wantErr: true,
			},
			{
				name: "mismatched_claim_id",
				mutate: func(row *controlplane.Job) {
					row.Payload["automatic_policy_claim_id"] = "app-update-other"
				},
				wantErr: true,
			},
			{
				name: "redacted_payload_secret",
				mutate: func(row *controlplane.Job) {
					row.Payload[jobRecoveryRedactionMarkerKey] = []string{"token"}
				},
				wantErr: true,
			},
			{
				name: "expired_deadline",
				mutate: func(row *controlplane.Job) {
					row.Payload["automatic_execute_before"] = now.Add(-time.Second).Format(time.RFC3339)
				},
			},
		}

		for idx, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stackID := fmt.Sprintf("stack-refuse-%d", idx)
				jobID := fmt.Sprintf("app-update-refuse-%d", idx)
				payload := automaticTestPayload(tenant, stackID, "srv-1", "svc-1", jobID, future)
				created, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{
					ID: jobID, TenantID: tenant, StackID: stackID, Type: string(jobs.JobTypeStackKitLifecycle),
					State: persistentStatePending, Payload: payload,
				})
				if err != nil {
					t.Fatal(err)
				}
				tc.mutate(created)
				reader := &fakeAutomaticJobReader{rows: map[string]*controlplane.Job{tenant + "/" + jobID: created}}
				woke, err := orch.wakeAutomaticApplication(t.Context(), reader, tenant, jobID)
				if woke {
					t.Fatalf("case %s woke ineligible job", tc.name)
				}
				if tc.wantErr && err == nil {
					t.Fatalf("case %s expected error, got nil", tc.name)
				}
				if !tc.wantErr && err != nil {
					t.Fatalf("case %s unexpected error: %v", tc.name, err)
				}
				if _, present := q.Get(jobID); present {
					t.Fatalf("case %s enqueued ineligible job", tc.name)
				}
			})
		}

		// Superseded pending job on the same stack must not be woken.
		const supersededStack = "stack-refuse-superseded"
		const oldID = "app-update-old-1"
		oldPayload := automaticTestPayload(tenant, supersededStack, "srv-1", "svc-1", oldID, future)
		oldRow, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{
			ID: oldID, TenantID: tenant, StackID: supersededStack, Type: string(jobs.JobTypeStackKitLifecycle),
			State: persistentStatePending, Payload: oldPayload,
		})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		if _, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{
			ID: "deploy-newer-1", TenantID: tenant, StackID: supersededStack, Type: string(jobs.JobTypeDeploy),
			State: persistentStatePending,
		}); err != nil {
			t.Fatal(err)
		}
		reader := &fakeAutomaticJobReader{rows: map[string]*controlplane.Job{tenant + "/" + oldID: oldRow}}
		if woke, err := orch.wakeAutomaticApplication(t.Context(), reader, tenant, oldID); err != nil || woke {
			t.Fatalf("superseded job = (%v, %v), want (false, nil)", woke, err)
		}
	})

	t.Run("cancellation_preserves_cursor_and_bounds_remaining", func(t *testing.T) {
		subCtx, stopSub := context.WithCancel(t.Context())
		store := controlplane.NewMemoryStore()
		q := jobs.NewQueue(0, nil)
		q.RegisterHandler(jobs.JobTypeStackKitLifecycle, func(_ context.Context, _ *jobs.Job, _ *jobs.Queue) error { return nil })
		orch := &Orchestrator{cfg: *DefaultConfig(), queue: q, jobStore: store, log: logger.Default(), ctx: subCtx}
		t.Cleanup(func() {
			stopSub()
			q.Stop()
			orch.wg.Wait()
		})

		const tenant = "tenant-auto-cancel"
		future := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
		rows := map[string]*controlplane.Job{}
		ids := []string{"app-update-01", "app-update-02", "app-update-03"}
		for i, id := range ids {
			stackID := fmt.Sprintf("stack-cancel-%d", i)
			p := automaticTestPayload(tenant, stackID, "srv-1", "svc-1", id, future)
			r, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{
				ID: id, TenantID: tenant, StackID: stackID, Type: string(jobs.JobTypeStackKitLifecycle),
				State: persistentStatePending, Payload: p,
			})
			if err != nil {
				t.Fatal(err)
			}
			rows[tenant+"/"+id] = r
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancelAfterFirst := &cancelingAutomaticReader{base: &fakeAutomaticJobReader{rows: rows}, cancel: cancel}
		var tick applicationTick
		next := orch.wakePendingApplications(ctx, cancelAfterFirst, tenant, "", controlplane.PendingUpdatePage{Jobs: ids, NextID: "app-update-03"}, &tick)
		if next != "app-update-02" {
			t.Fatalf("interrupted wake cursor = %q, want app-update-02", next)
		}
		if tick.recovered != 1 || tick.failed != 1 {
			t.Fatalf("recovered/failed before cancel = (%d, %d), want (1, 1)", tick.recovered, tick.failed)
		}

		// Verify applicationSweep.remaining stays bounded at automaticRecoveryCursorLimit.
		var sweep applicationSweep
		for i := 0; i < automaticRecoveryCursorLimit+25; i++ {
			sweep.remember(fmt.Sprintf("tenant-%04d", i), updateTenantCursor{pending: fmt.Sprintf("job-%04d", i)})
		}
		if len(sweep.remaining) != automaticRecoveryCursorLimit {
			t.Fatalf("sweep.remaining len = %d, want %d", len(sweep.remaining), automaticRecoveryCursorLimit)
		}
		lastTenant := fmt.Sprintf("tenant-%04d", automaticRecoveryCursorLimit+24)
		if _, ok := sweep.remaining[lastTenant]; !ok {
			t.Fatalf("most recently inserted tenant %s was evicted", lastTenant)
		}
		sweep.remember(lastTenant, updateTenantCursor{})
		if _, ok := sweep.remaining[lastTenant]; ok {
			t.Fatalf("empty cursor failed to delete %s", lastTenant)
		}
	})
}

type cancelingAutomaticReader struct {
	base   automaticJobReader
	cancel context.CancelFunc
	calls  int
}

func (c *cancelingAutomaticReader) GetJobForRecovery(ctx context.Context, tenant, id string) (*controlplane.Job, error) {
	row, err := c.base.GetJobForRecovery(ctx, tenant, id)
	c.calls++
	if c.calls == 2 {
		c.cancel()
	}
	return row, err
}

// TestAutomaticApplicationUpdatesPG17ForceRLS proves AP16.1 .27 against a
// throwaway PostgreSQL 17 database with FORCE ROW LEVEL SECURITY active and a
// non-owner NOSUPERUSER NOBYPASSRLS runtime login:
//   - replica-coordinated cancellable scheduling loop on techstack_list_stack_tenant_ids
//   - recovery under queue saturation without restarting the Hub
//   - recovery after transient SKIP LOCKED PersistenceSuppressed fencing without restarting the Hub
//   - safe release of expired never-started reservations (including deferred scheduled_for,
//     deadline crossed at StartJob, and 6 racing sweepers across 16/16/1 pagination)
//   - refusal to wake or replay started, dispatched, outcome_unknown, completed, or tampered jobs
//   - resilience to Go-vs-PG scheduled_for clock skew at StartJob without early sweeper wake
//   - unchanged manual application_update StartJob admission and strict cross-tenant FORCE RLS.
func TestAutomaticApplicationUpdatesPG17ForceRLS(t *testing.T) {
	adminDSN := strings.TrimSpace(os.Getenv("HOMELAB_TEST_POSTGRES_URL"))
	if adminDSN == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set; skipping PG17 FORCE-RLS automatic update test")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()

	adminDB, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: adminDSN, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatalf("open admin postgres: %v", err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })

	var superuser bool
	if err := adminDB.QueryRowContext(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&superuser); err != nil || !superuser {
		t.Skip("PG17 FORCE-RLS isolated database setup requires a superuser admin DSN")
	}

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	dbName := "homelab_ap161_27_" + suffix
	ownerRole := "homelab_ap161_owner_" + suffix
	runtimeRole := "homelab_ap161_rt_" + suffix
	rolePassword := "pw_" + strings.ReplaceAll(uuid.NewString(), "-", "")

	createdClusterRoles := []string{}
	for _, role := range []string{
		"techstack_application",
		"techstack_runtime_system",
		"techstack_backup_worker",
		"techstack_household_worker",
		"techstack_platform_projection_system",
	} {
		var exists bool
		if err := adminDB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil {
			t.Fatalf("check role %s: %v", role, err)
		}
		if !exists {
			if _, err := adminDB.ExecContext(ctx, fmt.Sprintf("CREATE ROLE %s NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION", role)); err != nil {
				t.Fatalf("create cluster role %s: %v", role, err)
			}
			createdClusterRoles = append(createdClusterRoles, role)
		}
	}
	for _, stmt := range []string{
		fmt.Sprintf("CREATE ROLE %s LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE PASSWORD '%s'", ownerRole, rolePassword),
		fmt.Sprintf("CREATE ROLE %s LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE INHERIT NOREPLICATION PASSWORD '%s'", runtimeRole, rolePassword),
		fmt.Sprintf("CREATE DATABASE %s OWNER %s", dbName, ownerRole),
	} {
		if _, err := adminDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("prepare throwaway db (%s): %v", stmt, err)
		}
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		_, _ = adminDB.ExecContext(cleanCtx, "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
		_, _ = adminDB.ExecContext(cleanCtx, "DROP ROLE IF EXISTS "+runtimeRole)
		_, _ = adminDB.ExecContext(cleanCtx, "DROP ROLE IF EXISTS "+ownerRole)
		for _, role := range createdClusterRoles {
			_, _ = adminDB.ExecContext(cleanCtx, "DROP ROLE IF EXISTS "+role)
		}
	})

	rewriteDSN := func(user, password, database string) string {
		parsed, err := url.Parse(adminDSN)
		if err != nil {
			t.Fatalf("parse admin DSN: %v", err)
		}
		parsed.User = url.UserPassword(user, password)
		parsed.Path = "/" + database
		return parsed.String()
	}

	// Ensure schema public is owned by the migration owner before running migrations.
	superTargetDB, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: rewriteDSN(func() string {
		p, _ := url.Parse(adminDSN)
		return p.User.Username()
	}(), func() string {
		p, _ := url.Parse(adminDSN)
		pw, _ := p.User.Password()
		return pw
	}(), dbName), DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatalf("open super target db: %v", err)
	}
	t.Cleanup(func() { _ = superTargetDB.Close() })
	if _, err := superTargetDB.ExecContext(ctx, "ALTER SCHEMA public OWNER TO "+ownerRole); err != nil {
		t.Fatalf("assign public schema owner: %v", err)
	}
	if _, err := superTargetDB.ExecContext(ctx, "GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO "+ownerRole+" WITH GRANT OPTION"); err != nil {
		t.Fatalf("grant pg_control_system in throwaway db: %v", err)
	}

	ownerDB, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: rewriteDSN(ownerRole, rolePassword, dbName), DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatalf("open migration owner db: %v", err)
	}
	t.Cleanup(func() { _ = ownerDB.Close() })
	if err := ownerDB.Migrate(ctx); err != nil {
		t.Fatalf("migrate throwaway PG17 db: %v", err)
	}

	// Grant the non-owner runtime login the exact production application policy
	// (no superuser, no bypassrls, owns nothing) while remaining outside the
	// Edge-only hosted application role name so system-context RLS evaluates
	// exactly like techstack_runtime_system.
	policy, err := pgkdb.LoadApplicationPolicy(ctx, ownerDB.DB, true)
	if err != nil {
		t.Fatalf("load application privilege policy: %v", err)
	}
	if _, err := ownerDB.ExecContext(ctx, "GRANT USAGE ON SCHEMA public TO "+runtimeRole); err != nil {
		t.Fatalf("grant public schema usage: %v", err)
	}
	for oid, privs := range policy.Tables {
		tbl := policy.TableNames[oid]
		var list []string
		for priv, allowed := range privs {
			if allowed {
				list = append(list, priv)
			}
		}
		if len(list) == 0 {
			continue
		}
		if strings.Contains(tbl, ".") {
			continue
		}
		if _, err := ownerDB.ExecContext(ctx, fmt.Sprintf("GRANT %s ON TABLE public.%q TO %s", strings.Join(list, ", "), tbl, runtimeRole)); err != nil {
			t.Fatalf("grant %s on %s: %v", strings.Join(list, ","), tbl, err)
		}
	}
	for _, sig := range policy.Functions {
		if strings.Contains(sig, ".") {
			continue
		}
		if _, err := ownerDB.ExecContext(ctx, fmt.Sprintf("GRANT EXECUTE ON FUNCTION public.%s TO %s", sig, runtimeRole)); err != nil {
			t.Fatalf("grant execute on %s: %v", sig, err)
		}
	}

	rtDB, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: rewriteDSN(runtimeRole, rolePassword, dbName), DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatalf("open non-owner runtime db: %v", err)
	}
	t.Cleanup(func() { _ = rtDB.Close() })
	rtDB.DB.SetMaxOpenConns(16)

	// Prove PG17 version, non-owner/NOBYPASSRLS posture, and FORCE RLS active.
	var pgMajor int
	if err := rtDB.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int / 10000`).Scan(&pgMajor); err != nil {
		t.Fatalf("read pg version: %v", err)
	}
	if pgMajor < 17 {
		t.Fatalf("expected PostgreSQL >= 17, got %d", pgMajor)
	}
	var rtSuper, rtBypass, rlsActive bool
	if err := rtDB.QueryRowContext(ctx, `SELECT rolsuper, rolbypassrls, row_security_active('jobs'::regclass) FROM pg_roles WHERE rolname = current_user`).Scan(&rtSuper, &rtBypass, &rlsActive); err != nil {
		t.Fatalf("verify runtime role posture: %v", err)
	}
	if rtSuper || rtBypass || !rlsActive {
		t.Fatalf("runtime role posture invalid: super=%v bypassrls=%v rls_active=%v", rtSuper, rtBypass, rlsActive)
	}
	var ownedTables int
	if err := rtDB.QueryRowContext(ctx, `SELECT count(*) FROM pg_tables WHERE schemaname='public' AND tableowner=current_user`).Scan(&ownedTables); err != nil || ownedTables != 0 {
		t.Fatalf("runtime role owns %d tables (err=%v), want 0", ownedTables, err)
	}
	for _, tbl := range []string{"jobs", "stacks", "servers", "workers", "services"} {
		var forced bool
		if err := rtDB.QueryRowContext(ctx, `SELECT c.relrowsecurity AND c.relforcerowsecurity FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relname=$1`, tbl).Scan(&forced); err != nil || !forced {
			t.Fatalf("table %s missing FORCE ROW LEVEL SECURITY (forced=%v err=%v)", tbl, forced, err)
		}
	}

	cpStore := controlplane.NewPostgresStore(rtDB.DB)
	feed := appreleases.NewReader()
	authority := appupdateauthority.NewPostgresStore(rtDB.DB, cpStore, feed)
	if authority == nil {
		t.Fatal("appupdateauthority.NewPostgresStore returned nil")
	}

	// Helper to seed a tenant + stack (populating techstack_list_stack_tenant_ids).
	seedTenantStack := func(tenantID, stackID string) {
		t.Helper()
		if err := ownerDB.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO techstack_tenants (id, display_name) VALUES ($1, $1) ON CONFLICT DO NOTHING`, tenantID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO stacks (id, tenant_id, owner_subject_id, name, mode, status) VALUES ($1, $2, 'owner-auto-1', $1, 'advanced', 'running') ON CONFLICT DO NOTHING`, stackID, tenantID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO app_update_tenant_breakers (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, tenantID)
			return err
		}); err != nil {
			t.Fatalf("seed tenant/stack %s/%s: %v", tenantID, stackID, err)
		}
	}

	seedAutomaticJob := func(tenantID, stackID, serverID, serviceID, workloadRef, jobID, claimStatus, jobState string, executeBefore, scheduledFor time.Time, startedAt *time.Time, mutatePayload func(map[string]any)) {
		t.Helper()
		payload := automaticTestPayload(tenantID, stackID, serverID, serviceID, jobID, executeBefore)
		payload["workload_ref"] = workloadRef
		if mutatePayload != nil {
			mutatePayload(payload)
		}
		rawPayload, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		if err := ownerDB.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO app_update_policy_claims (
					id, tenant_id, server_id, workload_ref, status,
					expected_old_platform_manifest_digest, target_index_digest,
					target_platform_manifest_digest, qualification_receipt_sha256,
					execute_before, application_module, target_version
				) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,'vaultwarden','1.37.5')`,
				jobID, tenantID, serverID, workloadRef, claimStatus,
				"sha256:"+strings.Repeat("b", 64), "sha256:"+strings.Repeat("a", 64),
				"sha256:"+strings.Repeat("c", 64), "sha256:"+strings.Repeat("d", 64),
				executeBefore.UTC(),
			); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, result_json, scheduled_for, started_at)
				VALUES ($1, $2, $3, 'stackkit_lifecycle', $4, $5::jsonb, $6::jsonb, $7, $8)`,
				jobID, tenantID, stackID, jobState, string(rawPayload),
				fmt.Sprintf(`{"service_action_receipt":{"service_id":%q,"kit_deployment_id":%q,"action":"application_update"}}`, serviceID, stackID),
				scheduledFor.UTC(), startedAt,
			)
			return err
		}); err != nil {
			t.Fatalf("seed automatic job %s: %v", jobID, err)
		}
	}

	// 1. Governed stack tenant directory pagination across 10 tenants (8 + 2 + wrap).
	for i := 1; i <= 10; i++ {
		seedTenantStack(fmt.Sprintf("t-ap161-%02d", i), fmt.Sprintf("stack-ap161-%02d", i))
	}
	page1, err := authority.StackTenants(ctx, "", updateTenantPage)
	if err != nil || len(page1) != updateTenantPage {
		t.Fatalf("StackTenants page 1 = (%v, %v), want %d tenants", page1, err, updateTenantPage)
	}
	page2, err := authority.StackTenants(ctx, page1[len(page1)-1], updateTenantPage)
	if err != nil || len(page2) != 2 {
		t.Fatalf("StackTenants page 2 = (%v, %v), want 2 tenants", page2, err)
	}

	// 2. Strict FORCE RLS verification on non-owner runtime role.
	var unscopedCount int
	if err := rtDB.QueryRowContext(ctx, `SELECT count(*) FROM jobs`).Scan(&unscopedCount); err != nil {
		t.Fatalf("unscoped jobs query: %v", err)
	}
	if unscopedCount != 0 {
		t.Fatalf("FORCE RLS failed: unscoped runtime role saw %d jobs", unscopedCount)
	}

	// 3. Replica coordination & cancellation with two backgroundlock.Lockers on PG17.
	lockerA := backgroundlock.New(rtDB.DB)
	lockerB := backgroundlock.New(rtDB.DB)
	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	lockerADone := make(chan error, 1)
	go func() {
		ran, lockErr := lockerA.Run(ctx, applicationUpdateLock, func(_ context.Context) {
			close(lockHeld)
			<-releaseLock
		})
		if lockErr != nil || !ran {
			lockerADone <- fmt.Errorf("lockerA ran=%v err=%v", ran, lockErr)
			return
		}
		lockerADone <- nil
	}()
	select {
	case <-lockHeld:
	case err := <-lockerADone:
		t.Fatalf("lockerA exited before acquiring lock: %v", err)
	}
	ranB, errB := lockerB.Run(ctx, applicationUpdateLock, func(_ context.Context) {
		t.Error("replica B ran concurrently while replica A held advisory lock")
	})
	if errB != nil || ranB {
		t.Fatalf("replica B while A holds lock = (ran=%v, err=%v), want (false, nil)", ranB, errB)
	}
	close(releaseLock)
	if err := <-lockerADone; err != nil {
		t.Fatal(err)
	}

	// 4. Expired never-started reservations: 33 expired (16/16/1) + 1 deferred expired
	//    (scheduled_for > now, execute_before <= now), closed cleanly by 6 racing sweepers!
	const expTenant = "t-ap161-01"
	const expStack = "stack-ap161-01"
	past := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	futureSched := time.Now().UTC().Add(10 * time.Minute).Truncate(time.Second)
	for i := 1; i <= 33; i++ {
		seedAutomaticJob(expTenant, expStack, fmt.Sprintf("srv-exp-%02d", i), fmt.Sprintf("svc-exp-%02d", i),
			fmt.Sprintf("wl-exp-%02d", i), fmt.Sprintf("app-update-exp-%02d", i),
			"claimed", persistentStatePending, past, past, nil, nil)
	}
	// Deferred past execute_before: must still expire and release immediately!
	seedAutomaticJob(expTenant, expStack, "srv-exp-def", "svc-exp-def", "wl-exp-def", "app-update-exp-deferred",
		"claimed", persistentStatePending, past, futureSched, nil, nil)

	var totalExpired atomic.Int64
	var wg sync.WaitGroup
	sweepErrs := make(chan error, 6)
	for worker := 0; worker < 6; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			after := ""
			for rounds := 0; rounds < 10; rounds++ {
				p, perr := authority.Pending(ctx, expTenant, after)
				if perr != nil {
					sweepErrs <- perr
					return
				}
				totalExpired.Add(int64(p.Expired))
				if p.NextID == "" {
					if p.Expired == 0 && len(p.Jobs) == 0 {
						return
					}
					after = ""
					continue
				}
				after = p.NextID
			}
		}()
	}
	wg.Wait()
	close(sweepErrs)
	for serr := range sweepErrs {
		t.Fatalf("concurrent Pending sweeper error: %v", serr)
	}
	if got := totalExpired.Load(); got != 34 {
		t.Fatalf("total expired never-started reservations closed = %d, want 34", got)
	}
	// Verify active fence and service reservation are released for the deferred expired job.
	if busyID, err := cpStore.FindUnresolvedServiceJob(ctx, expTenant, expStack, "svc-exp-def", ""); err != nil || busyID != "" {
		t.Fatalf("expired deferred job still holds service reservation: id=%q err=%v", busyID, err)
	}
	var closedState, closedErr, claimStatus, claimReason string
	if err := rtDB.WithTenant(ctx, expTenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT j.state, COALESCE(j.error,''), c.status, c.reason
			FROM jobs j JOIN app_update_policy_claims c ON c.tenant_id=j.tenant_id AND c.id=j.id
			WHERE j.tenant_id=$1 AND j.id='app-update-exp-deferred'`, expTenant).Scan(&closedState, &closedErr, &claimStatus, &claimReason)
	}); err != nil {
		t.Fatal(err)
	}
	if closedState != "failed" || closedErr != "automatic_update_expired_before_start" || claimStatus != "refused" || claimReason != "expired_before_start" {
		t.Fatalf("deferred expired pair = (%s, %s, %s, %s)", closedState, closedErr, claimStatus, claimReason)
	}

	// 5. Deadline crossed right before StartJob lease admission: StartJob atomically closes pair.
	const startExpTenant = "t-ap161-02"
	const startExpStack = "stack-ap161-02"
	seedAutomaticJob(startExpTenant, startExpStack, "srv-se", "svc-se", "wl-se", "app-update-start-expired",
		"claimed", persistentStatePending, past, futureSched, nil, nil)
	if _, err := cpStore.StartJob(ctx, startExpTenant, "app-update-start-expired", time.Now().UTC()); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("StartJob on expired automatic job = %v, want ErrConflict", err)
	}
	if err := rtDB.WithTenant(ctx, startExpTenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT j.state, c.status FROM jobs j JOIN app_update_policy_claims c ON c.tenant_id=j.tenant_id AND c.id=j.id WHERE j.tenant_id=$1 AND j.id='app-update-start-expired'`, startExpTenant).Scan(&closedState, &claimStatus)
	}); err != nil || closedState != "failed" || claimStatus != "refused" {
		t.Fatalf("StartJob expiry closure = (%s, %s, err=%v), want (failed, refused)", closedState, claimStatus, err)
	}

	// 6. Refusal to wake, expire, or start dispatched / outcome_unknown / started / tampered jobs,
	//    plus cross-tenant isolation check.
	const guardTenant = "t-ap161-03"
	const guardStack = "stack-ap161-03"
	future := time.Now().UTC().Add(15 * time.Minute).Truncate(time.Second)
	startedTS := time.Now().UTC().Add(-time.Minute)
	seedAutomaticJob(guardTenant, guardStack, "srv-g1", "svc-g1", "wl-g1", "app-update-dispatched", "dispatched", persistentStatePending, past, past, nil, nil)
	seedAutomaticJob(guardTenant, guardStack, "srv-g2", "svc-g2", "wl-g2", "app-update-unknown", "outcome_unknown", "failed", past, past, &startedTS, nil)
	seedAutomaticJob(guardTenant, guardStack, "srv-g3", "svc-g3", "wl-g3", "app-update-started", "claimed", persistentStatePending, future, past, &startedTS, nil)
	seedAutomaticJob(guardTenant, guardStack, "srv-g4", "svc-g4", "wl-g4", "app-update-tampered", "claimed", persistentStatePending, future, past, nil, func(p map[string]any) {
		p["owner_approved"] = true
	})
	guardPage, err := authority.Pending(ctx, guardTenant, "")
	if err != nil || len(guardPage.Jobs) != 0 || guardPage.Expired != 0 {
		t.Fatalf("ineligible jobs leaked into Pending: %+v err=%v", guardPage, err)
	}
	for _, badID := range []string{"app-update-dispatched", "app-update-started", "app-update-tampered"} {
		if _, err := cpStore.StartJob(ctx, guardTenant, badID, time.Now().UTC()); !errors.Is(err, controlplane.ErrConflict) {
			t.Fatalf("StartJob admitted ineligible job %s: %v", badID, err)
		}
	}

	// 7. Go-vs-PG scheduled_for clock skew: future scheduled_for + unexpired execute_before
	//    is NOT woken early by Pending(), yet IS admitted by StartJob().
	const skewTenant = "t-ap161-04"
	const skewStack = "stack-ap161-04"
	seedAutomaticJob(skewTenant, skewStack, "srv-skew", "svc-skew", "wl-skew", "app-update-skew",
		"claimed", persistentStatePending, future, time.Now().UTC().Add(5*time.Second), nil, nil)
	skewPage, err := authority.Pending(ctx, skewTenant, "")
	if err != nil || len(skewPage.Jobs) != 0 || skewPage.Expired != 0 {
		t.Fatalf("future-scheduled unexpired job woke early: %+v err=%v", skewPage, err)
	}
	startedSkew, err := cpStore.StartJob(ctx, skewTenant, "app-update-skew", time.Now().UTC())
	if err != nil || startedSkew == nil || startedSkew.State != persistentStateRunning {
		t.Fatalf("StartJob falsely fenced slight scheduled_for skew: job=%+v err=%v", startedSkew, err)
	}

	// 8. Unchanged manual application_update StartJob admission.
	const manualTenant = "t-ap161-05"
	const manualStack = "stack-ap161-05"
	if _, err := cpStore.CreateJob(ctx, controlplane.UpsertJobRequest{
		ID: "manual-app-update-1", TenantID: manualTenant, StackID: manualStack,
		Type: string(jobs.JobTypeStackKitLifecycle), State: persistentStatePending,
		Payload: map[string]any{
			"operation":      jobs.StackKitLifecycleApplicationUpdate,
			"tenant_id":      manualTenant,
			"owner_approved": true,
			"service_id":     "svc-manual",
		},
	}); err != nil {
		t.Fatalf("create manual job: %v", err)
	}
	if startedManual, err := cpStore.StartJob(ctx, manualTenant, "manual-app-update-1", time.Now().UTC()); err != nil || startedManual.State != persistentStateRunning {
		t.Fatalf("manual StartJob regressed: %+v err=%v", startedManual, err)
	}

	// 9. Recovery under queue pressure AND recovery after transient SKIP LOCKED
	//    PersistenceSuppressed fencing WITHOUT restarting the Hub!
	const recTenant = "t-ap161-06"
	const recStack = "stack-ap161-06"
	const recJobQueue = "app-update-queue-pressure-1"
	seedAutomaticJob(recTenant, recStack, "srv-qp", "svc-qp", "wl-qp", recJobQueue,
		"claimed", persistentStatePending, future, time.Now().UTC().Add(-time.Second), nil, nil)

	// Cross-tenant isolation: another tenant cannot start, read, or expire recTenant's pending job/claim.
	const otherTenant = "t-ap161-08"
	if _, err := cpStore.StartJob(ctx, otherTenant, recJobQueue, time.Now().UTC()); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("cross-tenant StartJob = %v, want ErrNotFound", err)
	}
	if otherPage, err := authority.Pending(ctx, otherTenant, ""); err != nil || len(otherPage.Jobs) != 0 || otherPage.Expired != 0 {
		t.Fatalf("cross-tenant Pending leaked foreign work: %+v err=%v", otherPage, err)
	}
	var foreignJobs int
	if err := rtDB.WithTenant(ctx, otherTenant, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT count(*) FROM jobs WHERE id=$1`, recJobQueue).Scan(&foreignJobs)
	}); err != nil || foreignJobs != 0 {
		t.Fatalf("FORCE RLS cross-tenant read returned %d rows (err=%v)", foreignJobs, err)
	}

	const recTenantFence = "t-ap161-07"
	const recStackFence = "stack-ap161-07"
	const recJobFence = "app-update-skip-locked-1"
	seedAutomaticJob(recTenantFence, recStackFence, "srv-sl", "svc-sl", "wl-sl", recJobFence,
		"claimed", persistentStatePending, future, time.Now().UTC().Add(-time.Second), nil, nil)

	q := jobs.NewQueueContext(ctx, 1, nil)
	fillerGate := make(chan struct{})
	fillerRunning := make(chan struct{})
	var fillerGateOnce sync.Once
	ranAuto := make(chan string, 4)

	q.RegisterHandler(jobs.JobTypeDriftCheck, func(_ context.Context, _ *jobs.Job, _ *jobs.Queue) error {
		fillerGateOnce.Do(func() {
			close(fillerRunning)
			<-fillerGate
		})
		return nil
	})
	q.RegisterHandler(jobs.JobTypeStackKitLifecycle, func(_ context.Context, j *jobs.Job, _ *jobs.Queue) error {
		ranAuto <- j.ID
		return nil
	})

	orchCfg := *DefaultConfig()
	orchCfg.BaseContext = ctx
	orchCfg.AutomaticUpdates = authority
	orch := &Orchestrator{
		cfg:      orchCfg,
		queue:    q,
		jobStore: cpStore,
		log:      logger.Default(),
		ctx:      ctx,
	}
	q.SetExecutionClaimer(func(claimCtx context.Context, claim jobs.ExecutionClaim) error {
		if claim.JobType == jobs.JobTypeDriftCheck {
			return nil
		}
		return orch.claimDurableJobExecution(claimCtx, claim)
	})
	q.Start(ctx)
	t.Cleanup(func() {
		q.Stop()
		orch.wg.Wait()
	})

	// 9a. Saturate the real queue: 1 blocked worker + 1000 buffered fillers.
	if err := q.Enqueue(&jobs.Job{ID: "filler-blocker", Type: jobs.JobTypeDriftCheck, TargetType: targetTypeStack, TargetID: "filler-stack", Payload: map[string]any{"tenant_id": recTenant}, MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	<-fillerRunning
	for i := 0; i < 1000; i++ {
		if err := q.Enqueue(&jobs.Job{ID: fmt.Sprintf("filler-%04d", i), Type: jobs.JobTypeDriftCheck, TargetType: targetTypeStack, TargetID: fmt.Sprintf("filler-stack-%04d", i), Payload: map[string]any{"tenant_id": recTenant}, MaxAttempts: 1}); err != nil {
			t.Fatalf("saturate queue at %d: %v", i, err)
		}
	}
	// Pass under full queue: wake must fail without mutating the durable pending row.
	var saturatedTick applicationTick
	pSat, err := authority.Pending(ctx, recTenant, "")
	if err != nil || len(pSat.Jobs) != 1 || pSat.Jobs[0] != recJobQueue {
		t.Fatalf("Pending before saturation = (%+v, %v)", pSat, err)
	}
	orch.wakePendingApplications(ctx, cpStore, recTenant, "", pSat, &saturatedTick)
	if saturatedTick.failed != 1 || saturatedTick.recovered != 0 {
		t.Fatalf("saturated wake tick = %+v, want failed=1 recovered=0", saturatedTick)
	}
	if rowAfterSat, err := cpStore.GetJobForRecovery(ctx, recTenant, recJobQueue); err != nil || rowAfterSat.State != persistentStatePending || rowAfterSat.StartedAt != nil {
		t.Fatalf("saturated wake mutated durable pending row: row=%+v err=%v", rowAfterSat, err)
	}

	// Drain the queue and recover on the SAME Orchestrator without restarting the Hub.
	close(fillerGate)
	deadlineDrain := time.Now().Add(15 * time.Second)
	for {
		pRec, err := authority.Pending(ctx, recTenant, "")
		if err != nil {
			t.Fatal(err)
		}
		var tick applicationTick
		orch.wakePendingApplications(ctx, cpStore, recTenant, "", pRec, &tick)
		if tick.recovered == 1 {
			break
		}
		if time.Now().After(deadlineDrain) {
			t.Fatalf("failed to recover %s after queue drained (last tick=%+v)", recJobQueue, tick)
		}
		time.Sleep(25 * time.Millisecond)
	}
	select {
	case got := <-ranAuto:
		if got != recJobQueue {
			t.Fatalf("recovered job ID = %q, want %q", got, recJobQueue)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for recovered job %s to execute", recJobQueue)
	}
	// Verify StartJob issued an execution lease (started_at populated).
	if row, err := cpStore.GetJobForRecovery(ctx, recTenant, recJobQueue); err != nil || row.StartedAt == nil {
		t.Fatalf("recovered job missing started_at lease evidence: row=%+v err=%v", row, err)
	}

	// 9b. Transient SKIP LOCKED PersistenceSuppressed recovery WITHOUT restarting the Hub!
	holdTx, err := rtDB.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var lockedClaim bool
	if err := holdTx.QueryRowContext(ctx, `SELECT true FROM app_update_policy_claims WHERE tenant_id=$1 AND id=$2 FOR UPDATE`, recTenantFence, recJobFence).Scan(&lockedClaim); err != nil || !lockedClaim {
		_ = holdTx.Rollback()
		t.Fatalf("hold claim lock: %v", err)
	}
	// Wake while claim row is locked: StartJob hits SKIP LOCKED -> ErrConflict -> PersistenceSuppressed!
	pFence, err := authority.Pending(ctx, recTenantFence, "")
	if err != nil || len(pFence.Jobs) != 0 {
		// Pending uses SKIP LOCKED too, so it cleanly skips the locked claim.
		_ = holdTx.Rollback()
		t.Fatalf("Pending should skip locked claim, got %+v err=%v", pFence, err)
	}
	// Enqueue directly (as ScheduleAutomaticApplicationUpdate does right after Reserve) while holdTx holds the claim lock.
	if woke, err := orch.wakeAutomaticApplication(ctx, cpStore, recTenantFence, recJobFence); err != nil || !woke {
		_ = holdTx.Rollback()
		t.Fatalf("initial wake under claim lock = (%v, %v)", woke, err)
	}
	// Wait until worker hits StartJob SKIP LOCKED and marks PersistenceSuppressed = true.
	waitSuppressed := time.Now().Add(10 * time.Second)
	for {
		if j, ok := q.Get(recJobFence); ok && j.Snapshot().PersistenceSuppressed {
			break
		}
		if time.Now().After(waitSuppressed) {
			_ = holdTx.Rollback()
			t.Fatalf("timed out waiting for SKIP LOCKED to mark %s PersistenceSuppressed", recJobFence)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Release the competing lock; durable row is still pending & claimed.
	_ = holdTx.Rollback()

	// Run RunAutomaticApplicationUpdates (real replica-coordinated loop!) and cancel once recovered.
	runnerCtx, stopRunner := context.WithCancel(ctx)
	runnerDone := make(chan error, 1)
	orch.cfg.AdvancedIssuer = moveTestIssuer{}
	go func() {
		runnerDone <- orch.RunAutomaticApplicationUpdates(runnerCtx, lockerB)
	}()
	select {
	case got := <-ranAuto:
		if got != recJobFence {
			stopRunner()
			t.Fatalf("SKIP LOCKED recovery ran %q, want %q", got, recJobFence)
		}
	case <-time.After(15 * time.Second):
		stopRunner()
		t.Fatalf("RunAutomaticApplicationUpdates failed to recover PersistenceSuppressed job %s without restart", recJobFence)
	}
	stopRunner()
	if err := <-runnerDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("RunAutomaticApplicationUpdates exit err = %v, want context.Canceled", err)
	}
	// Confirm advisory lock was cleanly released on cancellation.
	ranAfterCancel, errAfterCancel := lockerA.Run(ctx, applicationUpdateLock, func(_ context.Context) {})
	if errAfterCancel != nil || !ranAfterCancel {
		t.Fatalf("advisory lock not released after cancellation: ran=%v err=%v", ranAfterCancel, errAfterCancel)
	}
}
