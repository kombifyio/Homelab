package jobs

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
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"
)

const (
	relayTestSourceOwner = "owner/local/00112233445566778899aabbccddeeff"
	relayTestJobID       = "reloc-relay-test-0001"
	relayTestDestFP      = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	relayTestPlan        = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	relayTestArchiveHex  = "3333333333333333333333333333333333333333333333333333333333333333"
	relayTestTransferID  = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
)

func relayTestNodes() (WorkloadRelocationNode, WorkloadRelocationNode) {
	node := func(name string) WorkloadRelocationNode {
		return WorkloadRelocationNode{OwnerRef: relayTestSourceOwner, StackID: name + "-stack", StackKitInstanceID: name + "-instance", AgentID: name + "-agent",
			NodeID: name + "-node", NodeRef: name, StackKit: "basement-kit", StackName: name, WorkingDirectory: "/opt/stackkit", SpecPath: "stack-spec.yaml"}
	}
	return node("source"), node("destination")
}

func relayTestPresignedURL(signature string) string {
	return "https://7720d069e0b29922cb33312282858497.eu.r2.cloudflarestorage.com/kombify-transfer-relay-eu/slots/" + strings.Repeat("a", 64) + ".age" +
		"?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=0123456789abcdef0123456789abcdef%2F20261216%2Fauto%2Fs3%2Faws4_request" +
		"&X-Amz-Date=20261216T230000Z&X-Amz-Expires=10800&X-Amz-SignedHeaders=host&X-Amz-Signature=" + strings.Repeat(signature, 64)
}

func relayTestPresignedSlot() TransferRelaySlot {
	return TransferRelaySlot{SlotID: strings.Repeat("a", 64), UploadURL: relayTestPresignedURL("1"), DownloadURL: relayTestPresignedURL("2"),
		Presigned: true, MaxBytes: 5*(1<<30) - 5*(1<<20), ExpiresAt: time.Now().Add(RelaySlotTTL)}
}

// relayTestReceipt is a source export receipt in the shape readReceipt admits.
func relayTestReceipt(t *testing.T) json.RawMessage {
	t.Helper()
	receipt, err := json.Marshal(map[string]any{
		"apiVersion": "stackkit.application-transfer-export-receipt/v1",
		"export": map[string]any{
			"archiveSHA256": relayTestArchiveHex,
			"manifest": map[string]any{
				"entries": []map[string]any{{"path": "sources/0000/photo.jpg", "bytes": 4096}},
				"applicationTransfer": map[string]any{
					"id": relayTestTransferID, "mode": "migrate",
					"portableConfiguration": map[string]any{"immich": map[string]any{"alternativeRef": "immich", "moduleRef": "", "settings": map[string]any{}, "profiles": map[string]any{}}},
					"runtimes":              []map[string]any{{"workloadRef": "immich"}},
				},
			},
		},
		"sourceOperationId": relayTestJobID,
		"state":             "held",
		"signature":         map[string]any{"ownerRef": relayTestSourceOwner, "publicKey": base64.RawStdEncoding.EncodeToString(make([]byte, 32))},
	})
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func relayTestStoppedOutcome() json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"apiVersion": "stackkit.application-transfer-outcome/v1", "transferId": relayTestTransferID, "state": "stopped",
		"destination": map[string]any{"signingFingerprint": relayTestDestFP, "planHash": relayTestPlan},
	})
	return raw
}

type recordingTransferRelay struct{ released []TransferRelaySlot }

func (r *recordingTransferRelay) BaseURL() string {
	return "https://api.kombify.io/v1/internal/transfer-relay"
}
func (r *recordingTransferRelay) Presigned() bool { return true }
func (r *recordingTransferRelay) AllocateSlot(string, string, time.Duration, int64) (TransferRelaySlot, error) {
	return relayTestPresignedSlot(), nil
}
func (r *recordingTransferRelay) ReleaseSlot(slot TransferRelaySlot) {
	r.released = append(r.released, slot)
}

const unwindTestSlotID = "6666666666666666666666666666666666666666666666666666666666666666"

type unwindFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *unwindFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *unwindFakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (c *unwindFakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.advance(d)
	return nil
}

// unwindAnswer is the fake Hub's handling of one sent command: the row it
// leaves (nil leaves none) and the time the send waited.
type unwindAnswer struct {
	row  *agentcontrol.CommandInspection
	wait time.Duration
	err  error
}

type unwindFakeHub struct {
	mu         sync.Mutex
	clock      *unwindFakeClock
	rows       map[string]agentcontrol.CommandInspection
	sent       []*agentpb.StackKitCommand
	sentAt     []time.Time
	agents     []string
	unresolved map[string][]agentcontrol.UnresolvedOutcome
	withdrawn  []string
	// answer handles the n-th command (from 1) of a step.
	answer func(step string, n int, command *agentpb.StackKitCommand) unwindAnswer
	// beforeSend observes each command as it reaches the Hub.
	beforeSend func(command *agentpb.StackKitCommand)
	steps      map[string]int
}

func (h *unwindFakeHub) SendStackKitCommand(context.Context, string, *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	return nil, errors.New("the unwind sends through the tenant Hub")
}

func (h *unwindFakeHub) EnforcesExecutionFence() bool { return true }

func (h *unwindFakeHub) SendStackKitCommandForTenant(ctx context.Context, tenantID, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if _, fenced := agentcontrol.ExecutionFenceFromContext(ctx); !fenced || tenantID != "tenant-1" {
		return nil, errors.New("unfenced or foreign unwind send")
	}
	if h.beforeSend != nil {
		h.beforeSend(command)
	}
	step := unwindCommandStep(command.GetCommandId())
	h.mu.Lock()
	h.steps[step]++
	n := h.steps[step]
	h.sent = append(h.sent, command)
	h.sentAt = append(h.sentAt, h.clock.Now())
	h.agents = append(h.agents, agentID)
	h.mu.Unlock()
	answer := h.answer(step, n, command)
	if answer.err != nil {
		return nil, answer.err
	}
	h.clock.advance(answer.wait)
	if answer.row != nil {
		h.mu.Lock()
		h.rows[command.GetCommandId()] = *answer.row
		h.mu.Unlock()
	}
	return nil, nil
}

func (h *unwindFakeHub) InspectStackKitCommandForTenant(_ context.Context, _, commandID string) (agentcontrol.CommandInspection, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.rows[commandID], nil
}

func (h *unwindFakeHub) WithdrawQueuedStackKitCommandForTenant(_ context.Context, _, commandID string) (agentcontrol.CommandWithdrawal, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	row, ok := h.rows[commandID]
	if !ok || row.State != agentcontrol.CommandStateQueued {
		return agentcontrol.CommandWithdrawal{InFlight: ok && row.State == agentcontrol.CommandStateDispatched}, nil
	}
	row.State, row.Error = agentcontrol.CommandStateFailed, "cancelled_before_dispatch: withdrawn by its caller"
	h.rows[commandID] = row
	h.withdrawn = append(h.withdrawn, commandID)
	return agentcontrol.CommandWithdrawal{Withdrawn: true}, nil
}

func (h *unwindFakeHub) ListUnresolvedOutcomes(_ context.Context, _, agentID string) ([]agentcontrol.UnresolvedOutcome, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.unresolved[agentID], nil
}

func (h *unwindFakeHub) sentIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := []string{}
	for _, command := range h.sent {
		out = append(out, command.GetCommandId())
	}
	return out
}

// unwindCommandStep is the step name inside <host>-<step>-<seq>.
func unwindCommandStep(id string) string {
	for _, step := range []string{unwindStepAbortGranted, unwindStepAbort, unwindStepResume} {
		if strings.Contains(id, "-"+step+"-") {
			return step
		}
	}
	return ""
}

func unwindRow(command *agentpb.StackKitCommand, state string, now time.Time) *agentcontrol.CommandInspection {
	return &agentcontrol.CommandInspection{Found: true, State: state, Command: command, CreatedAt: now, ExpiresAt: now.Add(15 * time.Minute)}
}

// unwindCompleted is a completed row in the Guard envelope the CLI writes.
func unwindCompleted(t *testing.T, command *agentpb.StackKitCommand, success bool, document json.RawMessage, cliError string, now time.Time) *agentcontrol.CommandInspection {
	t.Helper()
	request, err := stackkitcommand.DecodeApplicationTransferRequest(command.ApplicationTransferJson)
	if err != nil {
		t.Fatal(err)
	}
	envelope, _ := json.Marshal(map[string]any{"command": stackkitcommand.ResultCommandName(command.Operation),
		"data": stackkitcommand.ApplicationTransferEvidence{Step: request.Step, Document: document, Error: cliError}})
	row := unwindRow(command, agentcontrol.CommandStateCompleted, now)
	row.Result = &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: success, CommandResultJson: envelope, Stderr: cliError}
	return row
}

// unwindTestRelease is a pinned release whose catalog lists the receive
// operation exactly when transferOps is set.
func unwindTestRelease(t *testing.T, transferOps bool) stackkitrelease.Release {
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
	if transferOps {
		operations, _ := catalog["operations"].([]any)
		// As in every published release: the receive entry only; retire is a
		// capability operation of the transfer command, never a catalog entry.
		operations = append(operations, map[string]any{"operation": wire.OperationApplicationTransferReceive, "status": "available",
			"command": "stackkit backup", "argv": []string{"backup", "transfer-import"}, "mutates": true})
		catalog["operations"] = operations
	}
	raw, _ = json.Marshal(catalog)
	if writeErr := os.WriteFile(filepath.Join(root, stackkitrelease.AdvancedOperationsFileName), raw, 0o600); writeErr != nil { // #nosec G703 -- test temp directory.
		t.Fatal(writeErr)
	}
	release, err := (stackkitrelease.Cache{Root: root}).ResolvePin(pinPath)
	if err != nil {
		t.Fatal(err)
	}
	return release
}

type unwindHarness struct {
	t       *testing.T
	clock   *unwindFakeClock
	hub     *unwindFakeHub
	store   *controlplane.MemoryStore
	relay   *recordingTransferRelay
	release stackkitrelease.Release
	jobID   string
	synced  []map[string]any
	mu      sync.Mutex
	// sender replaces the fake Hub; noIssuer runs without an Advanced issuer.
	sender   StackKitCommandSender
	noIssuer bool
}

// unwindTestOutcome is a move interrupted after its receipt, as the move
// handler of this design leaves it.
func unwindTestOutcome(t *testing.T, state string, now time.Time, extra map[string]any) map[string]any {
	outcome := map[string]any{
		"engine": RelocationEngineNative, "state": state, "unwind_protocol": 1, "source_retained": true,
		"source_receipt": string(relayTestReceipt(t)), "transfer_id": relayTestTransferID, "archive_sha256": "sha256:" + relayTestArchiveHex,
		"destination_plan_hash": relayTestPlan, "destination_fingerprint": relayTestDestFP, "relay_slot_id": unwindTestSlotID,
		"transferring_at": now.Add(-10 * time.Minute).Format(time.RFC3339), "transport": "presigned",
	}
	for key, value := range extra {
		outcome[key] = value
	}
	return outcome
}

// newUnwindHarness seeds a failed move with outcome on the memory store and
// claims its first unwind attempt.
func newUnwindHarness(t *testing.T, outcome map[string]any, answer func(*unwindHarness, string, int, *agentpb.StackKitCommand) unwindAnswer) *unwindHarness {
	t.Helper()
	clock := &unwindFakeClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	h := &unwindHarness{t: t, clock: clock, store: controlplane.NewMemoryStore(), relay: &recordingTransferRelay{}, release: unwindTestRelease(t, true)}
	h.store.SetNow(clock.Now)
	h.hub = &unwindFakeHub{clock: clock, rows: map[string]agentcontrol.CommandInspection{}, unresolved: map[string][]agentcontrol.UnresolvedOutcome{}, steps: map[string]int{}}
	h.hub.answer = func(step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
		return answer(h, step, n, command)
	}
	// Invariant A: a command reaches the Hub only after its id is on the move row.
	h.hub.beforeSend = func(command *agentpb.StackKitCommand) {
		commands, _ := h.unwindRecord()["commands"].(map[string]any)
		for _, record := range commands {
			if fields, _ := record.(map[string]any); fields["id"] == command.GetCommandId() {
				return
			}
		}
		t.Errorf("command %s was sent before its record was committed", command.GetCommandId())
	}
	source, destination := relayTestNodes()
	req := WorkloadRelocationRequest{TenantID: "tenant-1", OwnerID: "owner-1", Engine: RelocationEngineNative, UseCase: "photos", Source: source, Destination: destination, TransferID: relayTestJobID}
	payload, err := WorkloadRelocationPayload(req)
	if err != nil {
		t.Fatal(err)
	}
	payload["tenant_id"], payload["owner_id"], payload["agent_id"] = "tenant-1", "owner-1", source.AgentID
	payload["execution_targets"] = []any{map[string]any{"stack_id": source.StackID, "agent_id": source.AgentID}, map[string]any{"stack_id": destination.StackID, "agent_id": destination.AgentID}}
	if _, err := h.store.CreateJob(t.Context(), controlplane.UpsertJobRequest{ID: relayTestJobID, TenantID: "tenant-1", StackID: source.StackID,
		Type: string(JobTypeWorkloadRelocation), State: "failed", Payload: payload, Result: map[string]any{WorkloadRelocationResultField: outcome}}); err != nil {
		t.Fatal(err)
	}
	h.claim()
	return h
}

func (h *unwindHarness) claim() *controlplane.RelocationUnwindClaim {
	h.t.Helper()
	source, _ := relayTestNodes()
	claim, err := h.store.ClaimRelocationUnwind(h.t.Context(), controlplane.ClaimRelocationUnwindRequest{TenantID: "tenant-1", SourceStackID: source.StackID,
		MoveID: relayTestJobID, OwnerID: "owner-1", Now: h.clock.Now(), AttemptDeadline: RelocationUnwindAttemptDeadline})
	if err != nil {
		h.t.Fatalf("claim: %v", err)
	}
	h.jobID = claim.UnwindJobID
	return claim
}

func (h *unwindHarness) moveOutcome() map[string]any {
	row, err := h.store.GetJob(h.t.Context(), "tenant-1", relayTestJobID)
	if err != nil {
		h.t.Fatal(err)
	}
	outcome, _ := row.Result[WorkloadRelocationResultField].(map[string]any)
	return outcome
}

func (h *unwindHarness) unwindRecord() map[string]any {
	unwind, _ := h.moveOutcome()["unwind"].(map[string]any)
	return unwind
}

// unwindMoveStore gives the unwind job the memory store's rows, which keep
// their payload, under the recovery read the handler uses.
type unwindMoveStore struct{ *controlplane.MemoryStore }

func (s unwindMoveStore) GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error) {
	return s.GetJob(ctx, tenantID, jobID)
}

// startUnwindJob starts the claimed job on the memory store. The harness runs
// no progress heartbeat, so the lease is set to outlast the attempt.
func (h *unwindHarness) startUnwindJob() {
	h.t.Helper()
	if _, err := h.store.StartJob(h.t.Context(), "tenant-1", h.jobID, h.clock.Now()); err != nil {
		h.t.Fatalf("start the unwind job: %v", err)
	}
	h.store.ExpireJobExecutionLease(h.jobID, h.clock.Now().Add(6*time.Hour))
}

// run runs the claimed unwind job once and returns its error and own result.
func (h *unwindHarness) run(ctx context.Context) (map[string]any, error) {
	h.t.Helper()
	row, err := h.store.GetJob(h.t.Context(), "tenant-1", h.jobID)
	if err != nil {
		h.t.Fatal(err)
	}
	if row.State == "pending" {
		h.startUnwindJob()
	}
	job := &Job{ID: row.ID, Type: JobTypeWorkloadRelocationUnwind, State: JobStateRunning, Payload: row.Payload}
	q := NewQueue(1, nil)
	q.SetExecutionSnapshotSyncer(func(_ context.Context, snapshot JobSnapshot) error {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.synced = append(h.synced, snapshot.Result)
		return nil
	})
	release := h.release
	cfg := StackKitLifecycleConfig{Sender: h.hub, TransferRelay: h.relay, AdvancedIssuer: staticAdvancedIssuer{},
		releaseResolver: func() (*stackkitrelease.Release, error) { return &release, nil }}
	if h.sender != nil {
		cfg.Sender = h.sender
	}
	if h.noIssuer {
		cfg.AdvancedIssuer = nil
	}
	runErr := runWorkloadRelocationUnwind(ctx, cfg, unwindMoveStore{h.store}, h.clock, job, q)
	return job.Snapshot().Result, runErr
}

func (h *unwindHarness) expect(outcomeState, unwindState, reason string) {
	h.t.Helper()
	outcome, unwind := h.moveOutcome(), h.unwindRecord()
	if outcome["state"] != outcomeState || unwind["state"] != unwindState || fmt.Sprint(unwind["reason_code"]) != fmt.Sprint(reasonOrNil(reason)) {
		h.t.Fatalf("move = %v / unwind %v (%v), want %s / %s (%s); last_error %v", outcome["state"], unwind["state"], unwind["reason_code"], outcomeState, unwindState, reason, unwind["last_error"])
	}
}

func reasonOrNil(reason string) any {
	if reason == "" {
		return nil
	}
	return reason
}

func (h *unwindHarness) expectSent(ids ...string) {
	h.t.Helper()
	if got := h.hub.sentIDs(); len(got)+len(ids) != 0 && !reflect.DeepEqual(got, ids) {
		h.t.Fatalf("sent %v, want %v", got, ids)
	}
}

func (h *unwindHarness) expectReleased(released bool) {
	h.t.Helper()
	if released != (len(h.relay.released) == 1 && h.relay.released[0].SlotID == unwindTestSlotID) || len(h.relay.released) > 1 {
		h.t.Fatalf("released %v, want released=%v", h.relay.released, released)
	}
}

func unwindID(epoch int, step string, seq int) string {
	return fmt.Sprintf("%s-unwind-%d-%s-%d", relayTestJobID, epoch, step, seq)
}

// answerStopThenResume stops the destination and resumes the source.
func answerStopThenResume(h *unwindHarness, step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
	switch step {
	case unwindStepResume:
		return unwindAnswer{row: unwindCompleted(h.t, command, true, json.RawMessage(`{"sourceState":"running"}`), "", h.clock.Now())}
	default:
		return unwindAnswer{row: unwindCompleted(h.t, command, true, relayTestStoppedOutcome(), "", h.clock.Now())}
	}
}

func TestUnwindAttemptStopsTheDestinationAndResumesTheSource(t *testing.T) {
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
	result, err := h.run(t.Context())
	if err != nil {
		t.Fatalf("unwind: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "resume", 1))
	h.expectReleased(true)
	outcome := h.moveOutcome()
	if outcome["destination_outcome"] != string(relayTestStoppedOutcome()) || outcome["source_state"] != "running" {
		t.Fatalf("outcome = %v", outcome)
	}
	if result[WorkloadRelocationUnwindStateField] != unwindStateDone || result["outcome_state"] != "aborted" || result["relocation_job_id"] != relayTestJobID || result["epoch"] != 1 {
		t.Fatalf("unwind job result = %v", result)
	}
	if len(h.synced) == 0 {
		t.Fatal("the unwind job never copied its records into its own result")
	}
	// The abort carries the receiving admission, the resume the signed stop.
	abort, _ := stackkitcommand.DecodeApplicationTransferRequest(h.hub.sent[0].ApplicationTransferJson)
	resume, _ := stackkitcommand.DecodeApplicationTransferRequest(h.hub.sent[1].ApplicationTransferJson)
	if abort.Step != stackkitcommand.TransferStepAbort || abort.TransferID != relayTestTransferID || abort.ExpectedPlanHash != relayTestPlan ||
		resume.Step != stackkitcommand.TransferStepResume || string(resume.TargetOutcome) != string(relayTestStoppedOutcome()) || resume.DestinationFingerprint != relayTestDestFP {
		t.Fatalf("abort %+v resume %+v", abort, resume)
	}
	if !reflect.DeepEqual(h.hub.agents, []string{"destination-agent", "source-agent"}) {
		t.Fatalf("abort and resume went to %v", h.hub.agents)
	}
}

func TestUnwindAttemptStopsAtAnUnknownOutcome(t *testing.T) {
	t.Run("own command", func(t *testing.T) {
		answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
			return unwindAnswer{row: unwindRow(command, agentcontrol.CommandStateOutcomeUnknown, h.clock.Now())}
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("an unknown outcome completed the unwind")
		}
		h.expect("destination_verification_required", unwindStateUnconfirmed, unwindReasonCommandOutcomeUnknown)
		h.expectSent(unwindID(1, "abort", 1))
		h.expectReleased(true)
	})
	for _, tc := range []struct {
		name, command, state, reason string
	}{
		{"the move's import", relayTestJobID + "-import", unwindStateUnconfirmed, unwindReasonCommandOutcomeUnknown},
		{"another job", "other-job-apply", unwindStateRefused, unwindReasonNodeCommandUnresolved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
			h.hub.unresolved["destination-agent"] = []agentcontrol.UnresolvedOutcome{{CommandID: tc.command, State: agentcontrol.OutcomeReconciling}}
			if _, err := h.run(t.Context()); err == nil {
				t.Fatal("a blocked node completed the unwind")
			}
			h.expect("destination_verification_required", tc.state, tc.reason)
			h.expectSent()
		})
	}
}
