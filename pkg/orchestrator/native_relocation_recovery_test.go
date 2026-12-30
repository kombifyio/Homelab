package orchestrator

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/advancedissuer"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"
)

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
func configureMoveTestRelease(t *testing.T, declared ...string) {
	t.Helper()
	content := []byte("stand-in" + strings.Join(declared, ""))
	root := t.TempDir()
	binary := filepath.Join(root, "stackkit")
	if err := os.WriteFile(binary, content, 0o600); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(content)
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
	return h.ended(moveTestTenant, id)
}

func (h *moveTestHarness) ended(tenant, id string) *controlplane.Job {
	h.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		row, err := h.store.GetJob(context.Background(), tenant, id)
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

func (h *moveTestHarness) stackStatus(id string) string {
	h.t.Helper()
	stack, err := h.store.GetStack(context.Background(), moveTestTenant, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return stack.Status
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
