package guardexec

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardrelease"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// An operator can ask a host whether it would admit a signed manifest without
// staging anything: an older release and an older issuance are refused with the
// codes the updater itself reports, a current one is admitted, and none of the
// questions changes the host's recorded state.
func TestAdmissionCheckRefusesOlderManifestsAndChangesNothing(t *testing.T) {
	h := newHost(t, false, func(cfg *UpdaterConfig) { cfg.Verifier = trustingVerifier{} })
	now := time.Now().UTC()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(h.handoff, "sig"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sig"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := func(name, version string, issuedAgo time.Duration) string {
		raw, err := json.Marshal(guardrelease.Manifest{
			SchemaVersion: guardrelease.ManifestSchema, Version: version, MinimumAdmittedVersion: "0.40.0",
			Artifacts: []guardrelease.Artifact{{OS: "linux", Arch: "amd64", SHA256: digestHex("guard-" + version), Size: 12}},
			IssuedAt:  now.Add(-issuedAgo), ExpiresAt: now.Add(72 * time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{h.handoff, dir} {
			if err := os.WriteFile(filepath.Join(target, name), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return filepath.Join(dir, name)
	}
	sig := filepath.Join(dir, "sig")

	// The host has accepted the newest manifest (0.51.0, issued an hour ago).
	if _, err := h.updater.AuthenticateManifest(filepath.Base(manifest("newest", "0.51.0", time.Hour)), "sig"); err != nil {
		t.Fatal(err)
	}
	before := stateSnapshot(t, h.state)

	check := func(path string) ManifestAdmission {
		t.Helper()
		decision, err := h.updater.CheckManifest(path, sig)
		if err != nil {
			t.Fatal(err)
		}
		return decision
	}
	if got := check(manifest("older-release", "0.49.0", time.Minute)); got.Admitted || got.Code != guardrelease.CodeDowngrade || got.InstalledVersion != "0.50.0" || got.ManifestVersion != "0.49.0" {
		t.Fatalf("older release decision = %+v", got)
	}
	if got := check(manifest("older-issue", "0.51.0", 3*time.Hour)); got.Admitted || got.Code != guardrelease.CodeManifestSuperseded {
		t.Fatalf("older issuance decision = %+v", got)
	}
	if got := check(manifest("current", "0.51.0", 30*time.Minute)); !got.Admitted || got.Code != "" {
		t.Fatalf("current manifest decision = %+v", got)
	}

	if after := stateSnapshot(t, h.state); after != before {
		t.Fatalf("the admission check changed the executor state:\nbefore %s\nafter  %s", before, after)
	}
	if got := h.installed(t); got != "guard-0.50.0" {
		t.Fatalf("installed executable changed to %q", got)
	}
}

// stateSnapshot is every file below dir with its content digest.
func stateSnapshot(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		out = append(out, path+"="+digestHex(string(raw)))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

// An executor with an empty pin file refuses a mutating command before it
// reaches the host, and still runs an observation.
func TestEmptyBindingPinsDenyMutationsAndAdmitObservations(t *testing.T) {
	backend := &pinBoundaryBackend{}
	server := &Server{
		Backend: backend,
		Pins: func() ([]guardbinding.PinnedKey, error) {
			return nil, nil
		},
	}
	release := &agentpb.StackKitReleasePin{
		Version: "v0.48.9", PlatformOs: "linux", PlatformArch: "amd64",
		ArchiveSha256: strings.Repeat("ab", 32), ReleaseIndexSha256: strings.Repeat("cd", 32),
	}
	mutation := &agentpb.StackKitCommand{
		CommandId: "pin-deny-reboot", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOST_REBOOT,
		OwnerApproved: true, Release: release,
	}
	denial := server.execute(context.Background(), executeRaw(t, mutation), &frameWriter{w: &bytes.Buffer{}})
	if denial == nil || denial.Code != CodeBindingMismatch || backend.executed != 0 {
		t.Fatalf("mutation denial = %+v, executed = %d", denial, backend.executed)
	}

	observation := &agentpb.StackKitCommand{
		CommandId: "pin-observe-plan", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN,
		WorkingDirectory: "/opt/stackkit", Release: release,
	}
	if denial := server.execute(context.Background(), executeRaw(t, observation), &frameWriter{w: &bytes.Buffer{}}); denial != nil || backend.executed != 1 {
		t.Fatalf("observation denial = %+v, executed = %d", denial, backend.executed)
	}
}

func TestConnectorBindsSignedGuardAndLocalEnrollment(t *testing.T) {
	if !stackkitcommand.IsMutatingOperation(agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY) {
		t.Fatal("a scheduled refresh can renew a key and must take the Guard mutation fence")
	}
	signer, err := guardbinding.NewSignerFromSeed(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	backend := &pinBoundaryBackend{}
	id := guardbinding.GuardIdentity{ServerID: "srv", WorkerID: "worker"}
	pins := signer.PublicKeys()
	server := &Server{
		Backend: backend, Replay: &FileReplay{Dir: t.TempDir()},
		Pins:          func() ([]guardbinding.PinnedKey, error) { return pins, nil },
		GuardIdentity: func() (guardbinding.GuardIdentity, error) { return id, nil },
	}
	if !server.hasConnectorPins() {
		t.Fatal("the signed pairing is not available")
	}
	raw := func(verify bool, serverID, worker, expected string, signed bool) json.RawMessage {
		t.Helper()
		var request stackkitcommand.ConnectorRequest
		request.SchemaVersion = stackkitcommand.ApplicationConnectorRequestSchema
		request.Connector.Action = "ensure"
		request.Connector.EnableAssistIfMissing = true
		request.Connector.ExpectedGuard = expected
		request.Connector.Binding = stackkitcommand.ConnectorSource{
			ResourceID: "managed-1", ContainerID: strings.Repeat("a", 64), ImageDigest: "sha256:" + strings.Repeat("b", 64), ServiceRevision: 4,
			Node: stackkitcommand.ConnectorNode{SiteRef: "site", NodeRef: "node", ExecutionChannelRef: "channel"},
		}
		encoded, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		cmd := &agentpb.StackKitCommand{
			Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR, CommandId: "connector-1", OwnerApproved: true,
			Release:          &agentpb.StackKitReleasePin{Version: "v0.64.18", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("ab", 32), ReleaseIndexSha256: strings.Repeat("cd", 32)},
			WorkingDirectory: "/opt/stackkit", StackkitInstanceId: "sk-home", ServiceKey: "smart-home", ApplicationOperationId: "home-1",
			LocalSiteRef: "site", LocalNodeRef: "node", LocalExecutionChannelRef: "channel", ApplicationConnectorRequestJson: encoded,
		}
		if verify {
			cmd.Operation = agentpb.StackKitOperation_STACKKIT_OPERATION_APPLICATION_CONNECTOR_VERIFY
			cmd.CommandId = "connector-1-read"
			cmd.OwnerApproved = false
			if !stackkitcommand.IsMutatingCommand(cmd) {
				t.Fatal("a scheduled renewal skipped the mutation fence")
			}
			cmd.DryRun = true
			if stackkitcommand.IsMutatingCommand(cmd) {
				t.Fatal("a receipt read cannot recover through the mutation fence")
			}
		}
		if err := stackkitcommand.ValidateCommand(cmd); err != nil {
			t.Fatal(err)
		}
		var params ExecuteParams
		if err := json.Unmarshal(executeRaw(t, cmd), &params); err != nil {
			t.Fatal(err)
		}
		params.Binding.TenantID = "tenant"
		params.Binding.ServerID = serverID
		params.Binding.WorkerID = worker
		if signed {
			if err := signer.Sign(&params.Binding); err != nil {
				t.Fatal(err)
			}
		}
		message, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	execute := func(raw json.RawMessage) *Denial {
		return server.execute(context.Background(), raw, &frameWriter{w: &bytes.Buffer{}})
	}
	const expected = "guard:srv/worker"
	for _, verify := range []bool{false, true} {
		start := backend.executed
		original := id
		valid := raw(verify, "srv", "worker", expected, true)
		var stale ExecuteParams
		if err := json.Unmarshal(valid, &stale); err != nil {
			t.Fatal(err)
		}
		stale.Binding.CurrentGeneration++
		if err := signer.Sign(&stale.Binding); err != nil {
			t.Fatal(err)
		}
		staleCommand, err := json.Marshal(stale)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []json.RawMessage{
			staleCommand,
			raw(verify, "srv", "worker", expected, false),
			raw(verify, "different", "worker", expected, true),
			raw(verify, "srv", "other", expected, true),
			raw(verify, "srv", "worker", "guard:other/worker", true),
		} {
			if execute(bad) == nil {
				t.Fatal("a command inconsistent with the local enrollment reached the executor")
			}
		}
		id = guardbinding.GuardIdentity{}
		if server.hasConnectorPins() || execute(valid) == nil {
			t.Fatal("unpaired executor indicated readiness or accepted a command")
		}
		id = original
		pins = nil
		if server.hasConnectorPins() || execute(valid) == nil {
			t.Fatal("a public identity alone admitted a command")
		}
		pins = signer.PublicKeys()
		if backend.executed != start {
			t.Fatal("a refused command reached the host")
		}
		if d := execute(valid); d != nil || backend.executed != start+1 {
			t.Fatalf("signed connector denied: %v", d)
		}
		if d := execute(valid); d == nil || d.Code != CodeReplayed || backend.executed != start+1 {
			t.Fatal("replayed connector command reached the host")
		}
	}
}

func executeRaw(t *testing.T, command *agentpb.StackKitCommand) json.RawMessage {
	t.Helper()
	raw, err := protojson.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := guardbinding.CanonicalDigest(raw)
	if err != nil {
		t.Fatal(err)
	}
	params, err := json.Marshal(ExecuteParams{Command: raw, Binding: guardbinding.Binding{
		CommandID: command.GetCommandId(), Operation: command.Operation.String(),
		PayloadDigest: digest, WorkerGeneration: 1, CurrentGeneration: 1,
		AuthorityExpiresAt: time.Now().Add(time.Hour), ContractVersion: guardbinding.ContractVersion,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return params
}

// pinBoundaryBackend records whether a command reached the host.
type pinBoundaryBackend struct {
	executed int
}

func (b *pinBoundaryBackend) Execute(_ context.Context, command *agentpb.StackKitCommand, _ func(ProcessRef), _ func(*agentpb.LogEntry)) *agentpb.StackKitResult {
	b.executed++
	return &agentpb.StackKitResult{CommandId: command.GetCommandId(), Success: true}
}

func (b *pinBoundaryBackend) Capabilities(context.Context) []string { return nil }
func (b *pinBoundaryBackend) RuntimeDescribe(context.Context) (RuntimeDescription, error) {
	return RuntimeDescription{}, nil
}
func (b *pinBoundaryBackend) RuntimeInstall(context.Context, RuntimeInstallParams) (RuntimeEvidence, error) {
	return RuntimeEvidence{}, nil
}
func (b *pinBoundaryBackend) ProbeDocker(context.Context, string) ([]byte, error) { return nil, nil }
func (b *pinBoundaryBackend) ProbeFile(context.Context, string) ([]byte, error)   { return nil, nil }
func (b *pinBoundaryBackend) UpdatePreflight(context.Context, UpdatePreflightParams) error {
	return nil
}
func (b *pinBoundaryBackend) UpdateStage(context.Context, StageParams) (StageResult, error) {
	return StageResult{}, nil
}
func (b *pinBoundaryBackend) UpdateCommit(context.Context, CommitParams) (CommitResult, error) {
	return CommitResult{}, nil
}
func (b *pinBoundaryBackend) HostSecurityVerify(context.Context) (Observation, error) {
	return Observation{}, nil
}
func (b *pinBoundaryBackend) HouseholdList(context.Context) (Observation, error) {
	return Observation{}, nil
}

func (b *pinBoundaryBackend) BackupStatus(context.Context) (Observation, error) {
	return Observation{}, nil
}
func (b *pinBoundaryBackend) Status(context.Context, bool) Status { return Status{} }
func (b *pinBoundaryBackend) DenyMutations() bool                 { return false }
