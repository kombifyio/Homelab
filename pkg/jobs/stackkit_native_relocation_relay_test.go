package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	wire "github.com/kombifyio/stackkits/contracts/advancedcapability"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Boundary tests of the relay leg of a native application move: the command
// budgets every Guard admits, the order of a presigned copy, the abort and
// resume after a failed side, and the direct and in-process copies left as on
// origin/main. A wrong row leaves a user's source application stopped.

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

type relayTestStep struct {
	name    string
	node    string
	request stackkitcommand.ApplicationTransferRequest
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

type relayHarness struct {
	m         *nativeRelocation
	forward   *[]relayTestStep
	relay     *recordingTransferRelay
	persisted []map[string]any
	mu        sync.Mutex
}

func (h *relayHarness) steps() []relayTestStep {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]relayTestStep(nil), (*h.forward)...)
}

// relayTestMove builds a move whose typed dispatch is scripted by answer and
// whose checkpoints are recorded as the job row would hold them.
func relayTestMove(t *testing.T, answer func(ctx context.Context, step relayTestStep) (json.RawMessage, error)) *relayHarness {
	t.Helper()
	source, destination := relayTestNodes()
	h := &relayHarness{relay: &recordingTransferRelay{}}
	steps := []relayTestStep{}
	h.forward = &steps
	m := &nativeRelocation{
		cfg: StackKitLifecycleConfig{TransferRelay: h.relay}, job: &Job{ID: relayTestJobID, Type: JobTypeWorkloadRelocation}, q: NewQueue(1, nil),
		req:     WorkloadRelocationRequest{TenantID: "tenant-1", OwnerID: "owner-1", Engine: RelocationEngineNative, UseCase: "photos", Source: source, Destination: destination, TransferID: relayTestJobID},
		outcome: map[string]interface{}{"engine": RelocationEngineNative},
	}
	m.summary = map[string]interface{}{WorkloadRelocationResultField: m.outcome}
	m.q.SetExecutionSnapshotSyncer(func(ctx context.Context, snapshot JobSnapshot) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		outcome, _ := snapshot.Result[WorkloadRelocationResultField].(map[string]any)
		raw, _ := json.Marshal(outcome)
		var copied map[string]any
		_ = json.Unmarshal(raw, &copied)
		h.persisted = append(h.persisted, copied)
		return nil
	})
	m.send = func(ctx context.Context, name string, node WorkloadRelocationNode, request stackkitcommand.ApplicationTransferRequest, _ []byte) (json.RawMessage, error) {
		step := relayTestStep{name: name, node: node.NodeRef, request: request}
		h.mu.Lock()
		steps = append(steps, step)
		h.mu.Unlock()
		return answer(ctx, step)
	}
	h.m = m
	return h
}

// answerInRun answers every step of a run: copy steps succeed, the
// destination stops, the source resumes.
func answerInRun(fail string) func(context.Context, relayTestStep) (json.RawMessage, error) {
	return func(_ context.Context, step relayTestStep) (json.RawMessage, error) {
		switch step.request.Step {
		case fail:
			return nil, errors.New("relay answered HTTP 403")
		case stackkitcommand.TransferStepAbort:
			return relayTestStoppedOutcome(), nil
		case stackkitcommand.TransferStepResume:
			return json.RawMessage(`{"sourceState":"running"}`), nil
		}
		return json.RawMessage(`{"ok":true}`), nil
	}
}

func stepNames(steps []relayTestStep) []string {
	out := make([]string, 0, len(steps))
	for _, step := range steps {
		out = append(out, step.request.Step+"@"+step.node)
	}
	return out
}

func relayTestDocs(t *testing.T) transferDocuments {
	docs := transferDocuments{operation: relayTestJobID, receipt: relayTestReceipt(t), plan: relayTestPlan, destFP: relayTestDestFP}
	if err := json.Unmarshal([]byte(`{"immich":{"alternativeRef":"immich","moduleRef":"","settings":{},"profiles":{}}}`), &docs.portableConfiguration); err != nil {
		t.Fatal(err)
	}
	if err := docs.readReceipt(relayTestSourceOwner); err != nil {
		t.Fatalf("test receipt is not admitted: %v", err)
	}
	return docs
}

func TestRelayCopyCommandsFitEveryGuardTimeout(t *testing.T) {
	release := releaseWithAdvancedCatalog(t)
	source, destination := relayTestNodes()
	req := WorkloadRelocationRequest{TenantID: "tenant-1", OwnerID: "owner-1", Engine: RelocationEngineNative, UseCase: "photos", Source: source, Destination: destination}
	archive := "sha256:" + relayTestArchiveHex
	bearer := strings.Repeat("t", 43)
	cases := []struct {
		name    string
		node    WorkloadRelocationNode
		request stackkitcommand.ApplicationTransferRequest
		budget  time.Duration
	}{
		{"presigned push", source, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepPush, OperationID: relayTestJobID, RelayURL: relayTestPresignedURL("1"), PresignedRelay: true}, 2 * time.Hour},
		{"presigned fetch", destination, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFetch, RelayURL: relayTestPresignedURL("2"), ArchiveSHA256: archive, PresignedRelay: true}, 95 * time.Minute},
		{"in-process push", source, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepPush, OperationID: relayTestJobID, RelayURL: "http://127.0.0.1:5260/api/v1/internal/transfer-relay/x/y", RelayToken: bearer, AllowInsecureLoopback: true}, stackKitRelocationTransferTimeout},
		{"in-process fetch", destination, stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFetch, RelayURL: "http://127.0.0.1:5260/api/v1/internal/transfer-relay/x/y", RelayToken: bearer, AllowInsecureLoopback: true, ArchiveSHA256: archive}, stackKitRelocationTransferTimeout},
	}
	for _, tc := range cases {
		tc.request.APIVersion = stackkitcommand.ApplicationTransferRequestVersion
		step, err := req.transferStep(tc.node, tc.request, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		command, err := stackKitLifecycleCommand(relayTestJobID+"-"+tc.request.Step, step, release)
		if err != nil {
			t.Fatalf("%s: build command: %v", tc.name, err)
		}
		if err := bindManagedStackKitCommandBudget(context.Background(), command, step.Operation); err != nil {
			t.Fatalf("%s: bind budget: %v", tc.name, err)
		}
		if got := time.Duration(command.TimeoutSeconds) * time.Second; got != tc.budget {
			t.Fatalf("%s: budget %s, want %s", tc.name, got, tc.budget)
		}
		if err := stackkitcommand.ValidateCommand(command); err != nil {
			t.Fatalf("%s: every transport and Guard refuses the command: %v", tc.name, err)
		}
		// The cap itself stays: one second more is refused.
		command.TimeoutSeconds = int32(stackkitcommand.MaxCommandTimeout/time.Second) + 1
		if err := stackkitcommand.ValidateCommand(command); err == nil || !strings.Contains(err.Error(), "7200") {
			t.Fatalf("%s: the 7200 s cap must stay: %v", tc.name, err)
		}
	}
	if presignedPushBudget > stackkitcommand.MaxCommandTimeout || presignedFetchBudget > stackkitcommand.MaxCommandTimeout {
		t.Fatal("a presigned copy budget exceeds the command timeout every Guard admits")
	}
	if RelaySlotTTL < stackKitRelocationTransferTimeout+presignedPushBudget+presignedFetchBudget || RelaySlotTTL > 4*time.Hour || RelaySlotTTL != 237*time.Minute {
		t.Fatalf("relay slot lifetime %s does not cover export, upload and download inside the relay's 4 h maximum", RelaySlotTTL)
	}
}

// relayTestUnwindable gives the relay harness's move what epoch 0 needs: the
// committed evidence of the transferring checkpoint, a durable command Hub
// that stops the destination and resumes the source, a release listing the
// transfer operations and a fenced context.
func relayTestUnwindable(t *testing.T, h *relayHarness) (context.Context, *unwindFakeHub) {
	t.Helper()
	clock := &unwindFakeClock{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	hub := &unwindFakeHub{clock: clock, rows: map[string]agentcontrol.CommandInspection{}, unresolved: map[string][]agentcontrol.UnresolvedOutcome{}, steps: map[string]int{}}
	hub.answer = func(step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		if step == unwindStepResume {
			return unwindAnswer{row: unwindCompleted(t, command, true, json.RawMessage(`{"sourceState":"running"}`), "", clock.Now())}
		}
		return unwindAnswer{row: unwindCompleted(t, command, true, relayTestStoppedOutcome(), "", clock.Now())}
	}
	h.m.cfg.Sender, h.m.clock, h.m.release = hub, clock, unwindTestRelease(t, true)
	for key, value := range unwindTestOutcome(t, "transferring", clock.Now(), nil) {
		h.m.outcome[key] = value
	}
	return agentcontrol.WithExecutionFence(context.Background(), agentcontrol.ExecutionFence{TenantID: "tenant-1", JobID: relayTestJobID, OwnerID: "owner-process"}), hub
}

func TestPresignedCopyUploadsFirstAndAbortsAfterEitherSideFails(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fail      string
		wantSteps []string
	}{
		{"both sides succeed", "", []string{"push@source", "fetch@destination"}},
		{"upload fails: no download starts, the destination stops, the source resumes", stackkitcommand.TransferStepPush, []string{"push@source", "abort@destination", "resume@source"}},
		{"download fails after the upload: the destination stops, the source resumes", stackkitcommand.TransferStepFetch, []string{"push@source", "fetch@destination", "abort@destination", "resume@source"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := relayTestMove(t, answerInRun(tc.fail))
			ctx, hub := relayTestUnwindable(t, h)
			docs := relayTestDocs(t)
			// As the move handler does: a failed copy runs epoch 0 of the unwind.
			err := h.m.copyPhase(ctx, docs, false, relayTestPresignedSlot())
			if len(h.persisted) != 0 {
				t.Fatalf("the copy writes no checkpoint of its own: %d", len(h.persisted))
			}
			if err != nil {
				err = h.m.unwindInRun(ctx, err)
			}
			got := stepNames(h.steps())
			for i, id := range hub.sentIDs() {
				got = append(got, unwindCommandStep(id)+"@"+strings.TrimSuffix(hub.agents[i], "-agent"))
			}
			if strings.Join(got, ",") != strings.Join(tc.wantSteps, ",") {
				t.Fatalf("steps %v, want %v", got, tc.wantSteps)
			}
			for _, step := range h.steps() {
				if step.request.Step == stackkitcommand.TransferStepPush || step.request.Step == stackkitcommand.TransferStepFetch {
					if step.request.RelayToken != "" || !step.request.PresignedRelay || step.request.AllowInsecureLoopback {
						t.Fatalf("a presigned copy step carries no bearer token: %+v", step.request)
					}
				}
			}
			if tc.fail == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || h.m.outcome["state"] != "aborted" || h.m.outcome["source_state"] != "running" || h.m.keepSlot {
				t.Fatalf("the source must run again and the slot be released: %v %+v", err, h.m.outcome)
			}
		})
	}
}

// Section 5.3: epoch 0 runs under the move's id with a 30-minute deadline;
// when every command provably never ran it ends retryable and the move keeps
// its slot for the owner's next attempt.
func TestEpochZeroThatEndsRetryableKeepsTheSlot(t *testing.T) {
	h := relayTestMove(t, answerInRun(stackkitcommand.TransferStepPush))
	ctx, hub := relayTestUnwindable(t, h)
	start := hub.clock.Now()
	hub.answer = func(_ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		return unwindAnswer{row: unwindFailed(command, "cancelled_before_dispatch: withdrawn behind a copy", hub.clock.Now())}
	}
	err := h.m.unwindInRun(ctx, errors.New("the upload to the transfer relay did not complete"))
	unwind, _ := h.m.outcome["unwind"].(map[string]any)
	if err == nil || h.m.outcome["state"] != "destination_verification_required" || unwind["state"] != unwindStateRetryable || unwind["reason_code"] != unwindReasonWaitingBehindCopy {
		t.Fatalf("err %v outcome %v unwind %v", err, h.m.outcome["state"], unwind)
	}
	if unwind["job_id"] != relayTestJobID || fmt.Sprint(unwind["epoch"]) != "0" || unwind["attempt_deadline"] != start.Add(30*time.Minute).Format(time.RFC3339) {
		t.Fatalf("epoch 0 record %v", unwind)
	}
	for _, id := range hub.sentIDs() {
		if !strings.HasPrefix(id, relayTestJobID+"-abort-") {
			t.Fatalf("epoch 0 sent %s", id)
		}
	}
	if !h.m.keepSlot || len(h.persisted) == 0 {
		t.Fatalf("keepSlot %v, checkpoints %d", h.m.keepSlot, len(h.persisted))
	}
}

func TestSizeEstimateGatesOnlyPresignedSlots(t *testing.T) {
	h := relayTestMove(t, answerInRun(""))
	docs := relayTestDocs(t)
	docs.entryBytes = []int64{6 << 30}
	err := h.m.copyPhase(context.Background(), docs, false, relayTestPresignedSlot())
	if err == nil || !strings.Contains(err.Error(), "uncompressed") || !strings.Contains(err.Error(), "estimate") {
		t.Fatalf("the refusal must name an uncompressed estimate: %v", err)
	}
	if len(h.steps()) != 0 || h.m.outcome["reason_code"] != "transfer_archive_too_large" {
		t.Fatalf("no copy step may start: %v %+v", stepNames(h.steps()), h.m.outcome)
	}

	// The in-process relay enforces its limit on the real ciphertext, as on main.
	inProcess := relayTestMove(t, answerInRun(""))
	docs = relayTestDocs(t)
	docs.entryBytes = []int64{11 << 30}
	if err := inProcess.m.copyPhase(context.Background(), docs, false, relayTestInProcessSlot()); err != nil {
		t.Fatalf("an in-process copy is never refused by the estimate: %v", err)
	}
	if len(inProcess.steps()) != 2 {
		t.Fatalf("in-process copy steps %v", stepNames(inProcess.steps()))
	}
}

func relayTestInProcessSlot() TransferRelaySlot {
	url := "http://127.0.0.1:5260/api/v1/internal/transfer-relay/" + relayTestJobID + "/" + relayTestArchiveHex
	return TransferRelaySlot{TransferID: relayTestJobID, ArchiveSHA256: "sha256:" + relayTestArchiveHex, UploadURL: url, DownloadURL: url,
		UploadToken: strings.Repeat("u", 43), DownloadToken: strings.Repeat("d", 43), MaxBytes: 10 << 30}
}

// TestCopyPhaseKeepsTheMainPathsForDirectAndInProcessCopies pins the direct
// and in-process copies to their behavior on origin/main: both sides at once,
// the same requests, no checkpoint, and a failed side cancels the other.
func TestCopyPhaseKeepsTheMainPathsForDirectAndInProcessCopies(t *testing.T) {
	sorted := func(steps []relayTestStep) string {
		names := stepNames(steps)
		sort.Strings(names)
		return strings.Join(names, ",")
	}
	t.Run("in-process relay succeeds", func(t *testing.T) {
		h := relayTestMove(t, answerInRun(""))
		slot := relayTestInProcessSlot()
		if err := h.m.copyPhase(context.Background(), relayTestDocs(t), false, slot); err != nil {
			t.Fatal(err)
		}
		if got := sorted(h.steps()); got != "fetch@destination,push@source" {
			t.Fatalf("steps %s", got)
		}
		for _, step := range h.steps() {
			want := stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepPush, OperationID: relayTestJobID, RelayURL: slot.UploadURL,
				RelayToken: slot.UploadToken, AllowInsecureLoopback: true, APIVersion: stackkitcommand.ApplicationTransferRequestVersion}
			if step.request.Step == stackkitcommand.TransferStepFetch {
				want = stackkitcommand.ApplicationTransferRequest{Step: stackkitcommand.TransferStepFetch, RelayURL: slot.DownloadURL, RelayToken: slot.DownloadToken,
					AllowInsecureLoopback: true, ArchiveSHA256: "sha256:" + relayTestArchiveHex, APIVersion: stackkitcommand.ApplicationTransferRequestVersion}
			}
			if !reflect.DeepEqual(step.request, want) {
				t.Fatalf("request %+v, want %+v", step.request, want)
			}
		}
		if len(h.persisted) != 0 || h.m.outcome["transfer_transport"] != nil {
			t.Fatalf("copyPhase writes no checkpoint and leaves the transport label to the handler: %d %+v", len(h.persisted), h.m.outcome)
		}
	})
	t.Run("in-process upload fails: the download is cancelled and the copy fails", func(t *testing.T) {
		h := relayTestMove(t, func(ctx context.Context, step relayTestStep) (json.RawMessage, error) {
			if step.request.Step == stackkitcommand.TransferStepPush {
				return nil, errors.New("relay upload answered HTTP 403")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		err := h.m.copyPhase(context.Background(), relayTestDocs(t), false, relayTestInProcessSlot())
		if err == nil || !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "HTTP 403") {
			t.Fatalf("error = %v", err)
		}
		if len(h.persisted) != 0 {
			t.Fatal("no checkpoint")
		}
	})
	t.Run("direct copy", func(t *testing.T) {
		h := relayTestMove(t, answerInRun(""))
		h.m.req.SourceAddress, h.m.req.DestinationAddress = "203.0.114.10", "198.51.101.20"
		if err := h.m.copyPhase(context.Background(), relayTestDocs(t), true, TransferRelaySlot{}); err != nil {
			t.Fatal(err)
		}
		if got := sorted(h.steps()); got != "fetch@destination,serve@source" || h.m.outcome["transfer_transport"] != "direct" || len(h.persisted) != 0 {
			t.Fatalf("steps %s outcome %+v", got, h.m.outcome)
		}
	})
}

// Brief S10 cases 5 to 8 and 13: a direct transfer and the Modern Homelab
// inter-site link need an address another node can dial. Mapped IPv4 is
// judged as the IPv4 it carries, and the special-purpose ranges are refused.
func TestDirectlyRoutablePublicIPRefusesNonGlobalAddresses(t *testing.T) {
	for raw, want := range map[string]bool{
		"203.0.114.10": true, "198.51.101.20": true, "::ffff:203.0.114.10": true, "2a01:4f8::1": true,
		"10.0.0.1": false, "172.16.0.1": false, "192.168.1.1": false, "100.64.0.1": false, "127.0.0.1": false,
		"169.254.1.1": false, "224.0.0.1": false, "0.0.0.0": false, "::": false, "::1": false, "fe80::1": false, "fc00::1": false, "ff02::1": false,
		"0.1.2.3": false, "192.0.0.8": false, "192.0.2.1": false, "192.88.99.1": false, "198.18.0.1": false, "198.19.255.254": false,
		"198.51.100.20": false, "203.0.113.10": false, "240.0.0.1": false, "255.255.255.255": false, "2001:db8::1": false,
		"::ffff:100.64.0.1": false, "::ffff:192.0.2.1": false, "::ffff:10.0.0.1": false, "::ffff:127.0.0.1": false,
		"": false, "not-an-address": false, " 203.0.114.10 ": true,
		// Review f2: zoned addresses and the IPv6 special-purpose ranges.
		"2001:db8::1%eth0": false, "2a01:4f8::1%eth0": false, "fe80::1%eth0": false,
		"3fff::1": false, "::10.0.0.1": false, "::8.8.8.8": false, "::ffff:0:a00:1": false,
		"64:ff9b::10.0.0.1": false, "64:ff9b:1::1": false, "100::1": false, "2001::1": false,
		"2001:2::1": false, "2001:10::1": false, "2001:20::1": false, "2002:a00:1::1": false, "fec0::1": false,
		"2a00:1450:4001:80b::200e": true, "2606:4700:4700::1111": true,
		// Review r3: the zone is checked before a mapped address is unmapped.
		"::ffff:203.0.114.10%eth0": false,
	} {
		if got := IsDirectlyRoutablePublicIP(raw); got != want {
			t.Errorf("IsDirectlyRoutablePublicIP(%q) = %v, want %v", raw, got, want)
		}
	}
}

// Brief S10 cases 2 to 4, 9 and 10 (with review d10): the one reader of a
// server's public IPv4 takes the lease addresses one by one, then the
// Guard-observed host address and list, and fails closed.
func TestServerPublicIPv4ReadsTheRuntimeRecordInOrder(t *testing.T) {
	cases := []struct {
		name     string
		metadata map[string]any
		want     string
	}{
		{"lease runtime_public_ip", map[string]any{"runtime_public_ip": "203.0.114.10", "host": map[string]any{"public_ip": "198.51.101.20"}}, "203.0.114.10"},
		{"lease runtime_public_ip IPv6, node_public_ip IPv4", map[string]any{"runtime_public_ip": "2a01:4f8::1", "node_public_ip": "203.0.114.11"}, "203.0.114.11"},
		{"lease reserved, top-level public_ip IPv4", map[string]any{"runtime_public_ip": "192.0.2.1", "node_public_ip": "10.0.0.2", "public_ip": "203.0.114.12"}, "203.0.114.12"},
		{"host public_ip", map[string]any{"host": map[string]any{"public_ip": "198.51.101.20"}}, "198.51.101.20"},
		{"host IPv6, public_ips IPv4", map[string]any{"host": map[string]any{"public_ip": "2a01:4f8::1", "public_ips": []any{"2a01:4f8::2", "203.0.114.13"}}}, "203.0.114.13"},
		{"host public_ips as strings", map[string]any{"host": map[string]any{"public_ips": []string{"100.64.0.1", "203.0.114.14"}}}, "203.0.114.14"},
		{"mapped public IPv4", map[string]any{"host": map[string]any{"public_ip": "::ffff:203.0.114.10"}}, "203.0.114.10"},
		{"zoned mapped address is skipped", map[string]any{"host": map[string]any{"public_ip": "::ffff:203.0.114.10%eth0", "public_ips": []any{"203.0.114.16"}}}, "203.0.114.16"},
		{"malformed entries are skipped", map[string]any{"host": map[string]any{"public_ip": "999.1.1.1", "public_ips": []any{"", 42, "nope", "203.0.114.15"}}}, "203.0.114.15"},
		{"only IPv6", map[string]any{"runtime_public_ip": "2a01:4f8::1", "host": map[string]any{"public_ip": "2a01:4f8::2", "public_ips": []any{"2a01:4f8::3"}}}, ""},
		{"only non-global", map[string]any{"public_ip": "192.168.1.10", "host": map[string]any{"public_ip": "::ffff:100.64.0.1", "public_ips": []any{"::ffff:192.0.2.1", "198.18.0.1"}}}, ""},
		{"no host map yet", map[string]any{"provider": "byo"}, ""},
		{"no metadata", nil, ""},
	}
	for _, tc := range cases {
		got, ok := ServerPublicIPv4(tc.metadata)
		if tc.want == "" {
			if ok {
				t.Errorf("%s: got %s, want no address", tc.name, got)
			}
			continue
		}
		if !ok || got != netip.MustParseAddr(tc.want) {
			t.Errorf("%s: got %s %v, want %s", tc.name, got, ok, tc.want)
		}
	}
}

// Boundary tests of the move unwind (homelab/docs/APPLICATION-MOVE-UNWIND.md,
// sections 7, 8 and 15): every row of the case matrix's table B against a
// fake durable command store and an injected clock, on the memory store's
// claim and conditional update, and the eligibility predicate of table C. A
// wrong row sends a second abort or resume, or leaves an application stopped.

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

func unwindFailed(command *agentpb.StackKitCommand, text string, now time.Time) *agentcontrol.CommandInspection {
	row := unwindRow(command, agentcontrol.CommandStateFailed, now)
	row.Error = text
	return row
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

func unwindAwaitingCapability() json.RawMessage {
	raw, _ := json.Marshal(map[string]any{"status": "awaiting-capability", "reasonCode": "capability_required",
		"transferRetirement": wire.TransferRetirement{TransferID: relayTestTransferID, Role: "destination",
			OperationID: "transfer-abort." + strings.TrimPrefix(relayTestTransferID, "sha256:")}})
	return raw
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

// reclaimUnwindJob reclaims the running unwind job as the reclaimer does
// after its lease expired: the job is failed, its process keeps running.
func (h *unwindHarness) reclaimUnwindJob() {
	h.t.Helper()
	source, _ := relayTestNodes()
	h.store.ExpireJobExecutionLease(h.jobID, h.clock.Now().Add(-time.Second))
	if _, err := h.store.ReclaimExpiredJobExecution(h.t.Context(), controlplane.ReclaimExpiredJobExecutionRequest{TenantID: "tenant-1", JobID: h.jobID,
		StackID: source.StackID, ExpectedOwnerID: controlplane.ProcessExecutionOwnerID(), LeaseExpiredBefore: h.clock.Now(), Error: "execution lease expired",
		ReclaimedAt: h.clock.Now(), ReasonCode: "job_execution_lease_expired", JobType: string(JobTypeWorkloadRelocationUnwind)}); err != nil {
		h.t.Fatalf("reclaim: %v", err)
	}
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

func TestUnwindAttemptGrantsTheRetirementFromThePersistedScope(t *testing.T) {
	answer := func(h *unwindHarness, step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		if step == unwindStepAbort {
			return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
		}
		if step == unwindStepAbortGranted && len(command.AdvancedCapability) == 0 {
			h.t.Errorf("abort-granted without the retire capability")
		}
		return answerStopThenResume(h, step, 0, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "destination_verification_required", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("unwind: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort-granted", 1), unwindID(1, "resume", 1))
	granted, _ := h.unwindRecord()["commands"].(map[string]any)[unwindStepAbortGranted].(map[string]any)
	scope, _ := granted["scope"].(map[string]any)
	if scope["transferId"] != relayTestTransferID || scope["role"] != "destination" {
		t.Fatalf("abort-granted record = %v", granted)
	}
}

func TestUnwindAttemptAfterAnInterruptedGrantReusesTheScopeInEpochTwo(t *testing.T) {
	fenced := true
	answer := func(h *unwindHarness, step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		switch {
		case step == unwindStepAbort:
			return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
		case step == unwindStepAbortGranted && fenced:
			return unwindAnswer{err: fmt.Errorf("%w: reclaimed", agentcontrol.ErrExecutionFenced)}
		}
		return answerStopThenResume(h, step, 0, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err == nil || !errors.Is(err, agentcontrol.ErrExecutionFenced) {
		t.Fatalf("fenced unwind = %v", err)
	}
	h.expect("transferring", unwindStateStopping, "")
	h.expectReleased(false)
	// The send was fenced because the job was reclaimed; while it still runs
	// the next claim waits, after the reclaim it proceeds.
	source, _ := relayTestNodes()
	if _, err := h.store.ClaimRelocationUnwind(t.Context(), controlplane.ClaimRelocationUnwindRequest{TenantID: "tenant-1", SourceStackID: source.StackID,
		MoveID: relayTestJobID, OwnerID: "owner-1", Now: h.clock.Now(), AttemptDeadline: RelocationUnwindAttemptDeadline}); !errors.Is(err, controlplane.ErrUnwindRunning) {
		t.Fatalf("claim while the job runs = %v", err)
	}
	h.reclaimUnwindJob()
	if claim := h.claim(); claim.Epoch != 2 {
		t.Fatalf("epoch = %d", claim.Epoch)
	}
	fenced = false
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("epoch 2: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	// abort-1 is read back; the unsent abort-granted-1 never ran.
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort-granted", 1), unwindID(2, "abort-granted", 2), unwindID(2, "resume", 1))
}

// unwindExecutorDenial is the completed row the Guard executor
// leaves for a command it refused at admission because its authority ended
// before it started: the real guardexec FailureResult, no CLI run.
func unwindExecutorDenial(command *agentpb.StackKitCommand, now time.Time) *agentcontrol.CommandInspection {
	row := unwindRow(command, agentcontrol.CommandStateCompleted, now)
	row.Result = (&guardexec.Remote{}).FailureResult(command, &guardexec.Error{Code: guardexec.CodeAuthorityExpired, Message: "the authority to run this command expired"})
	return row
}

// A grant the Guard received but started only after its authority ended
// (the Guard was stopped meanwhile) completes refused by the executor:
// nothing ran, so the attempt issues a new grant from the persisted scope.
func TestUnwindAttemptReissuesAGrantWhoseAuthorityExpiredBeforeItRan(t *testing.T) {
	answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
		switch {
		case step == unwindStepAbort:
			return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
		case step == unwindStepAbortGranted && n == 1:
			return unwindAnswer{row: unwindExecutorDenial(command, h.clock.Now())}
		}
		return answerStopThenResume(h, step, 0, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("unwind: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort-granted", 1), unwindID(1, "abort-granted", 2), unwindID(1, "resume", 1))
}

// Invariant A: a command the CLI ran (its envelope names the step) is never
// read as the executor's denial, whatever its stderr begins with.
func TestUnwindAttemptReadsAnAuthorityExpiredTextOfACLIRunAsTheCLIOutcome(t *testing.T) {
	const text = "authority_expired: the authority to run this command expired"
	start := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t.Run("resume refused", func(t *testing.T) {
		answer := func(h *unwindHarness, step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
			if step == unwindStepResume {
				return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, text, h.clock.Now())}
			}
			return answerStopThenResume(h, step, 0, command)
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, nil), answer)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("a refused resume completed the unwind")
		}
		h.expect("source_resume_required", unwindStateRefused, unwindReasonResumeRefused)
		h.expectSent(unwindID(1, "abort", 1), unwindID(1, "resume", 1))
	})
	t.Run("grant refused", func(t *testing.T) {
		answer := func(h *unwindHarness, step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
			if step == unwindStepAbort {
				return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
			}
			return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, text, h.clock.Now())}
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, nil), answer)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("a refused grant completed the unwind")
		}
		h.expect("destination_verification_required", unwindStateRefused, unwindReasonAbortRefused)
		h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort-granted", 1))
	})
	t.Run("activated destination", func(t *testing.T) {
		answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
			return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, text+"\n"+unwindTextActivated, h.clock.Now())}
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, nil), answer)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("an activated destination completed the unwind")
		}
		h.expect("destination_activated_unconfirmed", unwindStateActivated, unwindReasonDestinationActivated)
		h.expectSent(unwindID(1, "abort", 1))
	})
}

// A Guard that denies every fresh grant for expired authority (a skewed
// clock) ends the unwind refused after three denials counted across epochs:
// epoch 1 sees two and is interrupted, epoch 2 refuses on its first.
func TestUnwindAttemptRefusesAfterThreeAuthorityExpiredDenialsAcrossEpochs(t *testing.T) {
	fenced := true
	answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
		switch {
		case step == unwindStepAbort:
			return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
		case step == unwindStepAbortGranted && n == 3 && fenced:
			return unwindAnswer{err: fmt.Errorf("%w: reclaimed", agentcontrol.ErrExecutionFenced)}
		}
		return unwindAnswer{row: unwindExecutorDenial(command, h.clock.Now())}
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err == nil || !errors.Is(err, agentcontrol.ErrExecutionFenced) {
		t.Fatalf("fenced unwind = %v", err)
	}
	h.expect("transferring", unwindStateStopping, "")
	if denied, _ := h.unwindRecord()[unwindAuthorityExpiredField].(map[string]any)[unwindSideDestination].([]any); len(denied) != 2 {
		t.Fatalf("denials after epoch 1 = %v", h.unwindRecord()[unwindAuthorityExpiredField])
	}
	h.reclaimUnwindJob()
	if claim := h.claim(); claim.Epoch != 2 {
		t.Fatalf("epoch = %d", claim.Epoch)
	}
	fenced = false
	if _, err := h.run(t.Context()); err == nil {
		t.Fatal("repeated denials completed the unwind")
	}
	h.expect("destination_verification_required", unwindStateRefused, unwindReasonAbortRefused)
	// The fenced grant 1-3 never ran (no row); 2-4 is the third denial.
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort-granted", 1), unwindID(1, "abort-granted", 2), unwindID(1, "abort-granted", 3), unwindID(2, "abort-granted", 4))
	if last, _ := h.unwindRecord()["last_error"].(string); !strings.Contains(last, "destination Guard refused 3 commands of this unwind for expired authority") {
		t.Fatalf("last_error = %q", last)
	}
	h.expectReleased(true)
}

// Each side has its own budget: two destination denials before a verified
// stop leave the source's whole budget, so one denied resume is reissued.
func TestUnwindAttemptKeepsTheSourceAuthorityExpiredBudgetApartFromTheDestination(t *testing.T) {
	answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
		switch {
		case step == unwindStepAbort && n == 1:
			return unwindAnswer{row: unwindExecutorDenial(command, h.clock.Now())}
		case step == unwindStepAbort:
			return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
		case step == unwindStepAbortGranted && n == 1:
			return unwindAnswer{row: unwindExecutorDenial(command, h.clock.Now())}
		case step == unwindStepResume && n == 1:
			return unwindAnswer{row: unwindExecutorDenial(command, h.clock.Now())}
		}
		return answerStopThenResume(h, step, n, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("unwind: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort", 2), unwindID(1, "abort-granted", 1), unwindID(1, "abort-granted", 2),
		unwindID(1, "resume", 1), unwindID(1, "resume", 2))
	sides, _ := h.unwindRecord()[unwindAuthorityExpiredField].(map[string]any)
	if destination, _ := sides[unwindSideDestination].([]any); len(destination) != 2 {
		t.Fatalf("denials = %v", sides)
	}
	if source, _ := sides[unwindSideSource].([]any); len(source) != 1 {
		t.Fatalf("denials = %v", sides)
	}
}

func TestUnwindAttemptEndsOnEachRefusalOfTheStop(t *testing.T) {
	for _, tc := range []struct {
		name           string
		cliError       string
		extra          map[string]any
		outcome, state string
		reason         string
	}{
		{"activated", "activated destination cannot be aborted: activation act-1", nil, "destination_activated_unconfirmed", unwindStateActivated, unwindReasonDestinationActivated},
		{"committed", "committed destination activation cannot be aborted", nil, "destination_activated_unconfirmed", unwindStateActivated, unwindReasonDestinationActivated},
		{"journal open after the import", "snapshot cannot bypass active lifecycle operation restore-activation", map[string]any{"import_dispatched": true}, "destination_verification_required", unwindStateRefused, unwindReasonDestinationJournalOpen},
		{"other refusal", "transfer is unknown", nil, "destination_verification_required", unwindStateRefused, unwindReasonAbortRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
				return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, tc.cliError, h.clock.Now())}
			}
			h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), tc.extra), answer)
			if result, err := h.run(t.Context()); err == nil || result[WorkloadRelocationUnwindStateField] != tc.state {
				t.Fatalf("unwind = %v, result %v", err, result)
			}
			h.expect(tc.outcome, tc.state, tc.reason)
			h.expectSent(unwindID(1, "abort", 1))
			h.expectReleased(true)
		})
	}
}

func TestUnwindAttemptLoopsWhileTheDestinationJournalIsOpenWithoutAnImport(t *testing.T) {
	answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, "snapshot cannot bypass active lifecycle operation", h.clock.Now())}
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err == nil {
		t.Fatal("a busy destination completed the unwind")
	}
	h.expect("destination_verification_required", unwindStateRetryable, unwindReasonDestinationBusy)
	if sent := h.hub.sentIDs(); len(sent) != unwindMaxCommandsPerStep || sent[29] != unwindID(1, "abort", 30) {
		t.Fatalf("sent %d commands: %v", len(sent), sent)
	}
	h.expectReleased(false)
}

func TestUnwindAttemptIssuesTheNextCommandOnlyAfterTheLastNeverRan(t *testing.T) {
	answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
		now := h.clock.Now()
		if step == unwindStepAbort {
			switch n {
			case 1: // withdrawn after waiting behind a copy
				return unwindAnswer{row: unwindFailed(command, "cancelled_before_dispatch: context deadline exceeded", now.Add(unwindQueuedWait)), wait: unwindQueuedWait}
			case 2:
				return unwindAnswer{row: unwindFailed(command, "authority_expired_before_start: nothing ran", now)}
			case 3:
				return unwindAnswer{row: unwindFailed(command, "guard_rejected: busy", now)}
			case 4:
				return unwindAnswer{row: unwindFailed(command, "outcome_resolved_not_applied: operator", now)}
			case 5:
				return unwindAnswer{} // never enqueued: no row
			case 6: // left queued past its authority: the loop withdraws it
				return unwindAnswer{row: unwindRow(command, agentcontrol.CommandStateQueued, now)}
			case 7:
				return unwindAnswer{row: unwindFailed(command, "outcome_resolved_observed_converged: observed", now)}
			}
		}
		return answerStopThenResume(h, step, n, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("unwind: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	want := []string{}
	for seq := 1; seq <= 8; seq++ {
		want = append(want, unwindID(1, "abort", seq))
	}
	h.expectSent(append(want, unwindID(1, "resume", 1))...)
	if len(h.hub.withdrawn) != 1 || h.hub.withdrawn[0] != unwindID(1, "abort", 6) {
		t.Fatalf("withdrawn %v", h.hub.withdrawn)
	}
	// Backoff after each never-ran command: 15 s, 30 s, then 60 s.
	gaps := []time.Duration{}
	for i := 1; i < 5; i++ {
		gaps = append(gaps, h.hub.sentAt[i].Sub(h.hub.sentAt[i-1]))
	}
	if !reflect.DeepEqual(gaps, []time.Duration{unwindQueuedWait + 15*time.Second, 30 * time.Second, 60 * time.Second, 60 * time.Second}) {
		t.Fatalf("gaps %v", gaps)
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

func TestUnwindAttemptEndsRetryableAtItsDeadline(t *testing.T) {
	// A direct move: the attempt has its 30-minute minimum. The Guard never
	// takes a command; each one waits its full queued window.
	answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		return unwindAnswer{row: unwindFailed(command, "cancelled_before_dispatch: context deadline exceeded", h.clock.Now()), wait: unwindQueuedWait}
	}
	start := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, map[string]any{"transport": "direct", "transferring_at": start.Add(-3 * time.Hour).Format(time.RFC3339)}), answer)
	if deadline := h.unwindRecord()["attempt_deadline"]; deadline != start.Add(30*time.Minute).Format(time.RFC3339) {
		t.Fatalf("attempt deadline %v", deadline)
	}
	if result, err := h.run(t.Context()); err == nil || result[WorkloadRelocationUnwindStateField] != unwindStateRetryable {
		t.Fatalf("unwind = %v, %v", err, result)
	}
	h.expect("destination_verification_required", unwindStateRetryable, unwindReasonWaitingBehindCopy)
	if sent := h.hub.sentIDs(); len(sent) != 3 {
		t.Fatalf("sent %v", sent)
	}
	h.expectReleased(false)
}

func TestUnwindAttemptRefusesAfterThreeGuardRejections(t *testing.T) {
	answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		return unwindAnswer{row: unwindFailed(command, "guard_rejected: capability scope", h.clock.Now())}
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err == nil {
		t.Fatal("rejections completed the unwind")
	}
	h.expect("destination_verification_required", unwindStateRefused, unwindReasonAbortRefused)
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort", 2), unwindID(1, "abort", 3))
	h.expectReleased(true)
}

func TestUnwindAttemptResumeEndings(t *testing.T) {
	start := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t.Run("refusal", func(t *testing.T) {
		answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
			if step == unwindStepResume {
				return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, "authenticated selected transfer hold is unavailable", h.clock.Now())}
			}
			return answerStopThenResume(h, step, n, command)
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, nil), answer)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("a refused resume completed the unwind")
		}
		h.expect("source_resume_required", unwindStateRefused, unwindReasonResumeRefused)
		h.expectSent(unwindID(1, "abort", 1), unwindID(1, "resume", 1))
		h.expectReleased(true)
	})
	t.Run("record gone after 23 hours", func(t *testing.T) {
		stopped := string(relayTestStoppedOutcome())
		h := newUnwindHarness(t, unwindTestOutcome(t, "source_resume_required", start, map[string]any{
			"destination_outcome": stopped,
			"unwind": map[string]any{"state": unwindStateRetryable, "commands": map[string]any{
				unwindStepResume: map[string]any{"id": relayTestJobID + "-resume-1", "seq": 1, "issued_at": start.Add(-24 * time.Hour).Format(time.RFC3339Nano)}}},
		}), answerStopThenResume)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("an expired resume record was reissued")
		}
		h.expect("source_resume_required", unwindStateUnconfirmed, unwindReasonResumeRecordExpired)
		h.expectSent() // no abort (the stop verifies) and no resume
		h.expectReleased(true)
	})
}

func TestUnwindAttemptStopsWithoutAnEndingOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		cancel() // the queue stops while the command is dispatched
		return unwindAnswer{row: unwindRow(command, agentcontrol.CommandStateDispatched, h.clock.Now())}
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(ctx); err == nil {
		t.Fatal("a stopped unwind reported an ending")
	}
	h.expect("transferring", unwindStateStopping, "")
	if record, _ := h.unwindRecord()["commands"].(map[string]any)[unwindStepAbort].(map[string]any); record["id"] != unwindID(1, "abort", 1) {
		t.Fatalf("abort record = %v", record)
	}
}

func TestUnwindAttemptNeedsTheReleaseOperations(t *testing.T) {
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
	h.release = unwindTestRelease(t, false)
	if _, err := h.run(t.Context()); err == nil {
		t.Fatal("an old release completed the unwind")
	}
	h.expect("transferring", unwindStateRetryable, unwindReasonReleaseTooOld)
	h.expectSent()
	h.expectReleased(false)
}

func TestUnwindJobOfAnOlderEpochSendsNothing(t *testing.T) {
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
	stale := h.jobID
	// The first job never started; a later claim supersedes it.
	h.clock.advance(61 * time.Second)
	h.claim()
	before := h.moveOutcome()
	h.jobID = stale
	result, err := h.run(t.Context())
	if err != nil || result[WorkloadRelocationUnwindStateField] != unwindStateSuperseded {
		t.Fatalf("stale job = %v, %v", err, result)
	}
	h.expectSent()
	if !reflect.DeepEqual(before, h.moveOutcome()) {
		t.Fatal("a superseded job wrote the move")
	}
	// A stale epoch's write updates no row.
	if err := h.store.UpdateRelocationUnwind(t.Context(), "tenant-1", relayTestJobID, 1, controlplane.RelocationUnwindExecution{JobID: stale, OwnerID: controlplane.ProcessExecutionOwnerID()},
		map[string]any{"unwind": map[string]any{"epoch": 1, "state": "done"}}); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("stale update = %v", err)
	}
}

func TestRelocationUnwindEligibility(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	move := func(jobState, outcomeState string, unwind map[string]any, protocol any) controlplane.Job {
		outcome := map[string]any{"state": outcomeState, "unwind_protocol": protocol}
		if unwind != nil {
			outcome["unwind"] = unwind
		}
		return controlplane.Job{ID: "m", Type: "workload_relocation", State: jobState, Result: map[string]any{"workload_relocation": outcome}}
	}
	pending := func(age time.Duration) *controlplane.Job {
		return &controlplane.Job{ID: "m-unwind-1", State: "pending", CreatedAt: now.Add(-age)}
	}
	for _, tc := range []struct {
		name     string
		move     controlplane.Job
		previous *controlplane.Job
		want     error
	}{
		{"failed transferring", move("failed", "transferring", nil, float64(1)), nil, nil},
		{"cancelled", move("canceled", "destination_verification_required", nil, 1), nil, nil},
		{"source resume required", move("failed", "source_resume_required", map[string]any{"state": "retryable"}, 1), nil, nil},
		{"pending move", move("pending", "", nil, 1), nil, controlplane.ErrMoveRunning},
		{"running move", move("running", "transferring", nil, 1), nil, controlplane.ErrMoveRunning},
		{"completed move", move("completed", "moved", nil, 1), nil, controlplane.ErrNotUnwindable},
		{"pre-design move", move("failed", "transferring", nil, nil), nil, controlplane.ErrNotUnwindable},
		{"exporting", move("failed", "exporting", nil, 1), nil, controlplane.ErrNotUnwindable},
		{"activated", move("failed", "destination_activated_unconfirmed", map[string]any{"state": "activated"}, 1), nil, controlplane.ErrNotUnwindable},
		{"unconfirmed", move("failed", "destination_verification_required", map[string]any{"state": "unconfirmed"}, 1), nil, controlplane.ErrNotUnwindable},
		{"refused", move("failed", "source_resume_required", map[string]any{"state": "refused"}, 1), nil, controlplane.ErrNotUnwindable},
		{"done", move("failed", "aborted", map[string]any{"state": "done"}, 1), nil, controlplane.ErrNotUnwindable},
		{"attempt running", move("failed", "transferring", map[string]any{"state": "stopping_destination"}, 1), &controlplane.Job{State: "running"}, controlplane.ErrUnwindRunning},
		{"claimed 30 s ago", move("failed", "transferring", nil, 1), pending(30 * time.Second), controlplane.ErrUnwindRunning},
		{"orphaned pending", move("failed", "transferring", nil, 1), pending(61 * time.Second), nil},
		{"previous failed", move("failed", "destination_verification_required", map[string]any{"state": "retryable"}, 1), &controlplane.Job{State: "failed"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := controlplane.RelocationUnwindEligible(tc.move, tc.previous, now)
			if (tc.want == nil) != (err == nil) || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Fatalf("eligible = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRelocationUnwindClaimRefusesAnotherStackOrOwner(t *testing.T) {
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
	source, destination := relayTestNodes()
	for _, req := range []controlplane.ClaimRelocationUnwindRequest{
		{TenantID: "tenant-1", SourceStackID: destination.StackID, MoveID: relayTestJobID, OwnerID: "owner-1"},
		{TenantID: "tenant-1", SourceStackID: source.StackID, MoveID: relayTestJobID, OwnerID: "owner-2"},
		{TenantID: "tenant-2", SourceStackID: source.StackID, MoveID: relayTestJobID, OwnerID: "owner-1"},
	} {
		req.Now, req.AttemptDeadline = h.clock.Now().Add(time.Hour), RelocationUnwindAttemptDeadline
		if _, err := h.store.ClaimRelocationUnwind(t.Context(), req); !errors.Is(err, controlplane.ErrNotFound) {
			t.Fatalf("claim %+v = %v", req, err)
		}
	}
}

func TestRelocationUnwindAttemptDeadline(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		outcome map[string]any
		want    time.Time
	}{
		{"presigned copy just started", map[string]any{"transport": "presigned", "transferring_at": now.Format(time.RFC3339)}, now.Add(4 * time.Hour)},
		{"presigned copy two hours in", map[string]any{"transport": "presigned", "transferring_at": now.Add(-2 * time.Hour).Format(time.RFC3339)}, now.Add(presignedPushBudget + presignedFetchBudget + 30*time.Minute - 2*time.Hour)},
		{"direct copy long over", map[string]any{"transport": "direct", "transferring_at": now.Add(-time.Hour).Format(time.RFC3339)}, now.Add(30 * time.Minute)},
		{"in-process copy started", map[string]any{"transport": "in_process", "transferring_at": now.Format(time.RFC3339)}, now.Add(54 * time.Minute)},
		{"no transferring_at", map[string]any{}, now.Add(4 * time.Hour)},
	} {
		if got := RelocationUnwindAttemptDeadline(tc.outcome, now); !got.Equal(tc.want) {
			t.Errorf("%s: deadline %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Review fixes of part 5 (F1 to F9).

// F1, case A: an unwind job reclaimed while its resume completed changes no
// move row; the next attempt reads the same resume back and finishes
// without sending another.
func TestReclaimedUnwindJobChangesNoMoveRowAfterItsResume(t *testing.T) {
	answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
		if step == unwindStepResume && strings.HasSuffix(h.jobID, "-unwind-1") {
			h.reclaimUnwindJob()
		}
		return answerStopThenResume(h, step, n, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err == nil || !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("zombie attempt = %v, want the store's refusal", err)
	}
	h.expect("source_resume_required", unwindStateResuming, "")
	h.expectReleased(false)
	if claim := h.claim(); claim.Epoch != 2 {
		t.Fatalf("epoch = %d", claim.Epoch)
	}
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("epoch 2: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "resume", 1))
	h.expectReleased(true)
}

// F1, case B: a reclaimed job whose abort was refused as activated writes no
// support state; the next attempt reads the refusal back and ends there
// itself, as its own (observed) ending.
func TestReclaimedUnwindJobChangesNoMoveRowAfterARefusedStop(t *testing.T) {
	answer := func(h *unwindHarness, step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		if strings.HasPrefix(command.GetCommandId(), relayTestJobID+"-unwind-1-") {
			h.reclaimUnwindJob()
		}
		return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, "activated destination cannot be aborted: activation act-1", h.clock.Now())}
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err == nil || !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("zombie attempt = %v", err)
	}
	h.expect("transferring", unwindStateStopping, "")
	h.expectReleased(false)
	h.claim()
	if _, err := h.run(t.Context()); err == nil {
		t.Fatal("an activated destination completed the unwind")
	}
	h.expect("destination_activated_unconfirmed", unwindStateActivated, unwindReasonDestinationActivated)
	h.expectSent(unwindID(1, "abort", 1))
	h.expectReleased(true)
}

// F1: the suppressed check comes before the move-row write.
func TestFencedUnwindJobWritesNoMoveRow(t *testing.T) {
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
	h.startUnwindJob()
	before := h.moveOutcome()
	row, _ := h.store.GetJob(t.Context(), "tenant-1", h.jobID)
	job := &Job{ID: row.ID, Type: JobTypeWorkloadRelocationUnwind, State: JobStateRunning, Payload: row.Payload, suppressPersistence: true}
	q := NewQueue(1, nil)
	q.SetExecutionSnapshotSyncer(func(context.Context, JobSnapshot) error { return nil })
	release := h.release
	cfg := StackKitLifecycleConfig{Sender: h.hub, TransferRelay: h.relay, AdvancedIssuer: staticAdvancedIssuer{},
		releaseResolver: func() (*stackkitrelease.Release, error) { return &release, nil }}
	if err := runWorkloadRelocationUnwind(t.Context(), cfg, unwindMoveStore{h.store}, h.clock, job, q); !errors.Is(err, ErrExecutionSnapshotFenced) {
		t.Fatalf("fenced job = %v", err)
	}
	if !reflect.DeepEqual(before, h.moveOutcome()) {
		t.Fatalf("a fenced job wrote the move: %v", h.moveOutcome())
	}
	h.expectSent()
}

// F2 (table B): when the remaining time cannot carry a send, no record is
// committed and no id consumed; the attempt ends retryable with the last
// real reason.
func TestUnwindAttemptRecordsNoCommandItCannotSend(t *testing.T) {
	answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		deadline, _ := time.Parse(time.RFC3339, fmt.Sprint(h.unwindRecord()["attempt_deadline"]))
		// After the 15 s backoff, 5 s remain: less than the result grace.
		return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, "snapshot cannot bypass active lifecycle operation backup", h.clock.Now()),
			wait: deadline.Sub(h.clock.Now()) - unwindBackoff[0] - 5*time.Second}
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); err == nil {
		t.Fatal("the attempt completed")
	}
	h.expect("destination_verification_required", unwindStateRetryable, unwindReasonDestinationBusy)
	h.expectSent(unwindID(1, "abort", 1))
	commands, _ := h.unwindRecord()["commands"].(map[string]any)
	if abort, _ := commands["abort"].(map[string]any); abort["id"] != unwindID(1, "abort", 1) {
		t.Fatalf("records %v", commands)
	}
}

// F3: an epoch that finds a recorded grant continues as the grant step,
// even when the plain abort's row is gone; no new ungranted abort is sent.
func TestUnwindAttemptContinuesFromARecordedGrant(t *testing.T) {
	fenced := true
	answer := func(h *unwindHarness, step string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
		switch {
		case step == unwindStepAbort:
			return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
		case step == unwindStepAbortGranted && fenced:
			return unwindAnswer{err: fmt.Errorf("%w: reclaimed", agentcontrol.ErrExecutionFenced)}
		}
		return answerStopThenResume(h, step, 0, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	if _, err := h.run(t.Context()); !errors.Is(err, agentcontrol.ErrExecutionFenced) {
		t.Fatalf("fenced unwind = %v", err)
	}
	h.reclaimUnwindJob()
	// The plain abort's row has left retention.
	h.hub.mu.Lock()
	delete(h.hub.rows, unwindID(1, "abort", 1))
	h.hub.mu.Unlock()
	h.claim()
	fenced = false
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("epoch 2: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort-granted", 1), unwindID(2, "abort-granted", 2), unwindID(2, "resume", 1))
}

// F4: the grant step starts its own streak: two rejections of the abort and
// one of the grant do not refuse.
func TestUnwindGrantStepStartsItsOwnRejectionStreak(t *testing.T) {
	answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
		switch {
		case step == unwindStepAbort && n <= 2:
			return unwindAnswer{row: unwindFailed(command, "guard_rejected: capability scope", h.clock.Now())}
		case step == unwindStepAbort:
			return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
		case step == unwindStepAbortGranted && n == 1:
			return unwindAnswer{row: unwindFailed(command, "guard_rejected: capability scope", h.clock.Now())}
		}
		return answerStopThenResume(h, step, n, command)
	}
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
	start := h.clock.Now()
	if _, err := h.run(t.Context()); err != nil {
		t.Fatalf("unwind: %v", err)
	}
	h.expect("aborted", unwindStateDone, "")
	h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort", 2), unwindID(1, "abort", 3), unwindID(1, "abort-granted", 1), unwindID(1, "abort-granted", 2), unwindID(1, "resume", 1))
	// Backoff: 15 s and 30 s on the abort, 15 s again on the grant.
	if waited := h.hub.sentAt[4].Sub(start); waited != 60*time.Second {
		t.Fatalf("the grant's retry came after %s", waited)
	}
}

// F6: the memory claim dates the new job with the claim's clock.
func TestMemoryClaimDatesTheUnwindJobWithTheClaimClock(t *testing.T) {
	h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
	h.store.SetNow(func() time.Time { return h.clock.Now().Add(-2 * time.Hour) })
	h.clock.advance(61 * time.Second)
	first := h.claim()
	row, err := h.store.GetJob(t.Context(), "tenant-1", first.UnwindJobID)
	if err != nil || !row.CreatedAt.Equal(h.clock.Now()) {
		t.Fatalf("created at %v (%v), want %v", row.CreatedAt, err, h.clock.Now())
	}
	source, _ := relayTestNodes()
	if _, err := h.store.ClaimRelocationUnwind(t.Context(), controlplane.ClaimRelocationUnwindRequest{TenantID: "tenant-1", SourceStackID: source.StackID,
		MoveID: relayTestJobID, OwnerID: "owner-1", Now: h.clock.Now(), AttemptDeadline: RelocationUnwindAttemptDeadline}); !errors.Is(err, controlplane.ErrUnwindRunning) {
		t.Fatalf("a claim right after a claim = %v", err)
	}
}

// F7: an attempt this process can never carry ends retryable at once.
func TestUnwindAttemptThisProcessCannotCarryEndsAtOnce(t *testing.T) {
	t.Run("memory Hub", func(t *testing.T) {
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answerStopThenResume)
		h.sender = agentcontrol.NewHub()
		start := h.clock.Now()
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("a memory Hub completed the unwind")
		}
		h.expect("transferring", unwindStateRetryable, unwindReasonReleaseTooOld)
		if commands := h.unwindRecord()["commands"]; commands != nil || !h.clock.Now().Equal(start) {
			t.Fatalf("records %v after %s", commands, h.clock.Now().Sub(start))
		}
		h.expectReleased(false)
	})
	t.Run("no Advanced issuer for the grant", func(t *testing.T) {
		answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
			if step == unwindStepAbort {
				return unwindAnswer{row: unwindCompleted(h.t, command, false, unwindAwaitingCapability(), "", h.clock.Now())}
			}
			return answerStopThenResume(h, step, n, command)
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC), nil), answer)
		h.noIssuer = true
		start := h.clock.Now()
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("the unwind completed without an issuer")
		}
		h.expect("destination_verification_required", unwindStateRetryable, unwindReasonReleaseTooOld)
		h.expectSent(unwindID(1, "abort", 1))
		commands, _ := h.unwindRecord()["commands"].(map[string]any)
		if commands["abort-granted"] != nil || h.clock.Now().Sub(start) > time.Minute {
			t.Fatalf("records %v after %s", commands, h.clock.Now().Sub(start))
		}
		h.expectReleased(false)
	})
}

// F9: endings and classifications the part 5 tests left out.
func TestUnwindAttemptEndingsWithoutAPriorTest(t *testing.T) {
	start := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	t.Run("a stop document of another transfer refuses", func(t *testing.T) {
		answer := func(h *unwindHarness, _ string, _ int, command *agentpb.StackKitCommand) unwindAnswer {
			other := json.RawMessage(strings.Replace(string(relayTestStoppedOutcome()), relayTestPlan, strings.Replace(relayTestPlan, "2", "9", 1), 1))
			return unwindAnswer{row: unwindCompleted(h.t, command, true, other, "", h.clock.Now())}
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, nil), answer)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("completed")
		}
		h.expect("destination_verification_required", unwindStateRefused, unwindReasonAbortRefused)
		h.expectSent(unwindID(1, "abort", 1))
		h.expectReleased(true)
	})
	t.Run("a move without its evidence refuses before any command", func(t *testing.T) {
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, map[string]any{"destination_fingerprint": ""}), answerStopThenResume)
		if _, err := h.run(t.Context()); err == nil {
			t.Fatal("completed")
		}
		h.expect("transferring", unwindStateRefused, unwindReasonAbortRefused)
		h.expectSent()
		h.expectReleased(true)
	})
	t.Run("convergence pending is never-ran on both sides", func(t *testing.T) {
		answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
			if n == 1 {
				return unwindAnswer{row: unwindCompleted(h.t, command, false, nil, "runtime convergence is pending", h.clock.Now())}
			}
			return answerStopThenResume(h, step, n, command)
		}
		// An earlier attempt (epoch 0) left its error.
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, map[string]any{"unwind": map[string]any{"epoch": 0, "job_id": relayTestJobID,
			"state": unwindStateRetryable, "reason_code": unwindReasonWaitingBehindCopy, "last_error": "cancelled_before_dispatch: withdrawn"}}), answer)
		if _, err := h.run(t.Context()); err != nil {
			t.Fatalf("unwind: %v", err)
		}
		h.expect("aborted", unwindStateDone, "")
		h.expectSent(unwindID(1, "abort", 1), unwindID(1, "abort", 2), unwindID(1, "resume", 1), unwindID(1, "resume", 2))
		if last := h.unwindRecord()["last_error"]; last != nil {
			t.Fatalf("a finished unwind kept last_error %v", last)
		}
	})
	t.Run("a resume resolved as converged is done", func(t *testing.T) {
		answer := func(h *unwindHarness, step string, n int, command *agentpb.StackKitCommand) unwindAnswer {
			if step == unwindStepResume {
				return unwindAnswer{row: unwindFailed(command, "outcome_resolved_observed_converged: the source runs", h.clock.Now())}
			}
			return answerStopThenResume(h, step, n, command)
		}
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, nil), answer)
		if _, err := h.run(t.Context()); err != nil {
			t.Fatalf("unwind: %v", err)
		}
		h.expect("aborted", unwindStateDone, "")
		h.expectSent(unwindID(1, "abort", 1), unwindID(1, "resume", 1))
	})
	t.Run("a superseded job reports its own epoch", func(t *testing.T) {
		h := newUnwindHarness(t, unwindTestOutcome(t, "transferring", start, nil), answerStopThenResume)
		stale := h.jobID
		h.clock.advance(61 * time.Second)
		h.claim()
		h.jobID = stale
		result, err := h.run(t.Context())
		if err != nil || result[WorkloadRelocationUnwindStateField] != unwindStateSuperseded || result["epoch"] != 1 {
			t.Fatalf("superseded result %v, %v", result, err)
		}
	})
}

// Section 11 of the move-unwind design: which notice a terminal move or
// unwind job sends, evaluated in the order of the display rows of section 10.
func TestApplicationMoveNoticeForEachEnding(t *testing.T) {
	now := time.Now().UTC()
	move := func(state JobState, engine string, outcome map[string]any) JobSnapshot {
		return JobSnapshot{ID: "move-1", Type: JobTypeWorkloadRelocation, TargetID: "source-stack", State: state,
			Payload: map[string]any{"tenant_id": "tenant-1", "owner_id": "owner-1",
				workloadRelocationPayloadField: map[string]any{"engine": engine, "use_case": "photos", "workloads": []any{"immich"}}},
			Result: map[string]any{WorkloadRelocationResultField: outcome}}
	}
	protocol := func(state string, unwind map[string]any) map[string]any {
		outcome := map[string]any{"state": state, "unwind_protocol": float64(1)}
		if unwind != nil {
			outcome["unwind"] = unwind
		}
		return outcome
	}
	unwindJob := func(state JobState, result map[string]any) JobSnapshot {
		return JobSnapshot{ID: "move-1-unwind-2", Type: JobTypeWorkloadRelocationUnwind, TargetID: "source-stack", State: state,
			Payload: map[string]any{"tenant_id": "tenant-1", "owner_id": "owner-1", "relocation_job_id": "move-1"}, Result: result}
	}
	copies := func(outcomeState, unwindState, reason string) map[string]any {
		return map[string]any{unwindResultRelocationJobID: "move-1", unwindResultEpoch: float64(2), unwindResultOutcomeState: outcomeState,
			WorkloadRelocationUnwindStateField: unwindState, unwindResultReasonCode: reason}
	}
	for _, tc := range []struct {
		name  string
		job   JobSnapshot
		event string
		epoch int
	}{
		{"move running", move(JobStateRunning, "native", protocol("transferring", nil)), "", 0},
		{"preflight failed", move(JobStateFailed, "native", protocol("preflight_failed", nil)), "", 0},
		{"no outcome yet", move(JobStateFailed, "native", map[string]any{}), "", 0},
		{"aborted (row 3)", move(JobStateFailed, "native", protocol("aborted", map[string]any{"state": "done"})), "", 0},
		{"moved (row 3)", move(JobStateCompleted, "native", protocol("moved", nil)), "", 0},
		{"retirement pending (row 3)", move(JobStateFailed, "native", protocol("moved_source_retirement_pending", nil)), "", 0},
		{"activated (row 4)", move(JobStateFailed, "native", protocol("destination_activated_unconfirmed", map[string]any{"state": "activated"})), "support_required", 0},
		{"release too old (row 5)", move(JobStateFailed, "native", protocol("transferring", map[string]any{"state": "retryable", "reason_code": "stackkits_release_too_old"})), "interrupted", 0},
		{"interrupted (row 6)", move(JobStateFailed, "native", protocol("transferring", nil)), "interrupted", 0},
		{"stopped while interrupted (row 6)", move(JobStateCancelled, "native", protocol("source_resume_required", map[string]any{"state": "resuming_source", "epoch": float64(0)})), "interrupted", 0},
		{"epoch 0 retryable (row 6)", move(JobStateFailed, "native", protocol("destination_verification_required", map[string]any{"state": "retryable", "reason_code": "destination_busy"})), "interrupted", 0},
		{"refused probe (row 7)", move(JobStateFailed, "native", protocol("destination_verification_required", map[string]any{"state": "refused"})), "support_required", 0},
		{"exporting (row 7)", move(JobStateFailed, "native", protocol("exporting", nil)), "support_required", 0},
		{"export unverified (row 7)", move(JobStateFailed, "native", protocol("source_verification_required", nil)), "support_required", 0},
		{"receipt incomplete (row 7)", move(JobStateFailed, "native", protocol("transfer_receipt_incomplete", nil)), "support_required", 0},
		{"before the protocol (row 7)", move(JobStateFailed, "native", map[string]any{"state": "transferring"}), "support_required", 0},
		{"Coolify move", move(JobStateFailed, "coolify", protocol("transferring", nil)), "", 0},
		{"unwind done", unwindJob(JobStateCompleted, copies("aborted", "done", "")), "", 0},
		{"unwind superseded", unwindJob(JobStateCompleted, map[string]any{unwindResultRelocationJobID: "move-1", WorkloadRelocationUnwindStateField: "superseded"}), "", 0},
		{"unwind retryable", unwindJob(JobStateFailed, copies("source_resume_required", "retryable", "destination_unreachable")), "", 0},
		{"unwind release too old", unwindJob(JobStateFailed, copies("transferring", "retryable", "stackkits_release_too_old")), "", 0},
		{"unwind interrupted", unwindJob(JobStateFailed, copies("transferring", "stopping_destination", "")), "", 0},
		{"orphaned unwind cancelled", unwindJob(JobStateCancelled, nil), "", 0},
		{"unwind activated (row 4)", unwindJob(JobStateFailed, copies("destination_activated_unconfirmed", "activated", "destination_activated")), "support_required", 2},
		{"unwind refused (row 7)", unwindJob(JobStateFailed, copies("source_resume_required", "refused", "resume_refused")), "support_required", 2},
		{"unwind unconfirmed (row 7)", unwindJob(JobStateFailed, copies("transferring", "unconfirmed", "command_outcome_unknown")), "support_required", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts, ok := ApplicationMoveNoticeFor(tc.job, now)
			if ok != (tc.event != "") || facts.Event != tc.event {
				t.Fatalf("notice %+v %v, want %q", facts, ok, tc.event)
			}
			if ok && (facts.MoveID != "move-1" || facts.Epoch != tc.epoch || facts.TenantID != "tenant-1" || facts.OwnerID != "owner-1" || facts.SourceStackID != "source-stack") {
				t.Fatalf("notice facts %+v", facts)
			}
			if ok && tc.job.Type == JobTypeWorkloadRelocation && (facts.UseCase != "photos" || len(facts.Workloads) != 1) {
				t.Fatalf("notice scope %+v", facts)
			}
		})
	}
	// Without its owner a job sends nothing.
	orphan := move(JobStateFailed, "native", protocol("transferring", nil))
	orphan.Payload["owner_id"] = ""
	if facts, ok := ApplicationMoveNoticeFor(orphan, now); ok {
		t.Fatalf("a move without an owner sends %+v", facts)
	}
}
