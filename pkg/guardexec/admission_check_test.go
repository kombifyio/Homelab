package guardexec

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/guardlayout"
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
	if denial := server.execute(context.Background(), executeRaw(t, observation), &frameWriter{w: &bytes.Buffer{}}); denial != nil || backend.executed != 1 || backend.fromControlPlane != 0 {
		t.Fatalf("observation denial = %+v, executed = %d, as control plane = %d", denial, backend.executed, backend.fromControlPlane)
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
		if d := execute(valid); d != nil || backend.executed != start+1 || backend.fromControlPlane != backend.executed {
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
	// fromControlPlane counts the commands that carried a verified signature.
	fromControlPlane int
}

func (b *pinBoundaryBackend) Execute(ctx context.Context, command *agentpb.StackKitCommand, _ func(ProcessRef), _ func(*agentpb.LogEntry)) *agentpb.StackKitResult {
	b.executed++
	if ctx.Value(controlPlaneCommand{}) != nil {
		b.fromControlPlane++
	}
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

func (b *pinBoundaryBackend) BackupStatus(context.Context, BackupStatusParams) (Observation, error) {
	return Observation{}, nil
}
func (b *pinBoundaryBackend) Status(context.Context, bool) Status { return Status{} }
func (b *pinBoundaryBackend) DenyMutations() bool                 { return false }

func TestReplayClaimExclusiveAcrossCallersAndRestart(t *testing.T) {
	dir := t.TempDir()
	const callers = 16
	start := make(chan struct{})
	type result struct {
		claimed bool
		err     error
	}
	results := make(chan result, callers)
	for range callers {
		go func() {
			<-start
			claimed, err := (&FileReplay{Dir: dir}).Claim("one")
			results <- result{claimed, err}
		}()
	}
	close(start)
	winners := 0
	for range callers {
		r := <-results
		if r.err != nil {
			t.Errorf("claim failed: %v", r.err)
		}
		if r.claimed {
			winners++
		}
	}
	if winners != 1 {
		t.Fatalf("got %d successful claims, want one", winners)
	}
	restarted := &FileReplay{Dir: dir}
	if ok, err := restarted.Claim("one"); ok || err != nil {
		t.Fatalf("duplicate after restart: claimed=%v, err=%v", ok, err)
	}
	if ok, err := restarted.Claim("two"); !ok || err != nil {
		t.Fatalf("distinct command: claimed=%v, err=%v", ok, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 2 {
		t.Fatalf("want two markers and no temporary files, got %v, err=%v", entries, err)
	}
}

func TestGuardFilePublicationReplacesAndReportsFailure(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	dst := filepath.Join(dir, "binary")
	for _, data := range []string{"original", "updated"} {
		if err := writeFileAtomic(state, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := copyExecutable(state, dst); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != data {
			t.Fatalf("published %q, want %q, err=%v", got, data, err)
		}
	}
	if ok, err := (&FileReplay{Dir: state}).Claim("blocked"); ok || err == nil {
		t.Fatalf("invalid replay directory: claimed=%v, err=%v", ok, err)
	}
	blocked := filepath.Join(dir, "blocked")
	if err := os.Mkdir(blocked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(blocked, []byte("invalid"), 0o600); err == nil {
		t.Fatal("state publication over a directory succeeded")
	}
	if err := copyExecutable(state, blocked); err == nil {
		t.Fatal("executable publication over a directory succeeded")
	}
	if info, err := os.Stat(blocked); err != nil || !info.IsDir() {
		t.Fatalf("failed publication changed the target: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 3 {
		t.Fatalf("unexpected files after failed publication: %v, err=%v", entries, err)
	}
}

// The parent-directory sync behind a publication succeeds on every platform:
// on Unix it flushes the directory, on Windows a directory handle cannot be
// flushed and the write-through move carries the durability instead.
func TestGuardSyncDirSucceeds(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "state"), []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syncDir(dir); err != nil {
		t.Fatalf("syncDir after publication: %v", err)
	}
}

// terminalFixture builds a signed terminal open for one host.
type terminalFixture struct {
	signer   *guardbinding.Signer
	identity guardbinding.GuardIdentity
	now      time.Time
	replay   *FileReplay
}

func newTerminalFixture(t *testing.T) *terminalFixture {
	t.Helper()
	signer, err := guardbinding.NewSignerFromSeed(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return &terminalFixture{
		signer:   signer,
		identity: guardbinding.GuardIdentity{ServerID: "srv-1", WorkerID: "wrk-1"},
		now:      time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC),
		replay:   &FileReplay{Dir: t.TempDir()},
	}
}

func (f *terminalFixture) intent() guardbinding.TerminalIntent {
	return guardbinding.TerminalIntent{
		Schema: guardbinding.TerminalIntentSchema, SessionID: "0b7c4f0e-1d2a-4c3b-9e8f-112233445566",
		ServerID: f.identity.ServerID, WorkerID: f.identity.WorkerID, Container: "stackkit-media-main-jellyfin-1",
		Cols: 120, Rows: 40, IssuedAt: f.now, NotAfter: f.now.Add(60 * time.Minute), AuditRef: "evt-1",
	}
}

// open signs intent with binding mutations applied before signing.
func (f *terminalFixture) open(t *testing.T, intent guardbinding.TerminalIntent, mutate func(*guardbinding.Binding)) TerminalSessionParams {
	t.Helper()
	raw, err := json.Marshal(intent)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := guardbinding.CanonicalDigest(raw)
	if err != nil {
		t.Fatal(err)
	}
	binding := guardbinding.Binding{
		CommandID: guardbinding.TerminalCommandID(intent.SessionID), TenantID: "usr:owner", WorkerID: f.identity.WorkerID,
		ServerID: f.identity.ServerID, Operation: guardbinding.TerminalSessionOperation, PayloadDigest: digest,
		WorkerGeneration: 3, CurrentGeneration: 3, AuthorityExpiresAt: intent.IssuedAt.Add(guardbinding.TerminalIssueWindow),
		ContractVersion: guardbinding.ContractVersion,
	}
	if mutate != nil {
		mutate(&binding)
	}
	if err := f.signer.Sign(&binding); err != nil {
		t.Fatal(err)
	}
	return TerminalSessionParams{Intent: raw, Binding: binding}
}

func (f *terminalFixture) admission(mutate func(*TerminalAdmission)) TerminalAdmission {
	a := TerminalAdmission{
		Pins:          func() ([]guardbinding.PinnedKey, error) { return f.signer.PublicKeys(), nil },
		GuardIdentity: func() (guardbinding.GuardIdentity, error) { return f.identity, nil },
		Replay:        f.replay,
		DenyMutations: func() bool { return false },
		SwitchOn:      func() bool { return true },
		Now:           func() time.Time { return f.now },
	}
	if mutate != nil {
		mutate(&a)
	}
	return a
}

// A terminal session opens only on an authority root can verify on this host:
// signed by a pinned key for exactly this intent, this server and worker, the
// current generation, inside a short window, once. Every other open is refused
// before any container is touched, with the code the case matrix names.
func TestTerminalAdmissionMatrix(t *testing.T) {
	f := newTerminalFixture(t)
	other, err := guardbinding.NewSignerFromSeed(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string // matrix row
		params func() TerminalSessionParams
		adm    func(*TerminalAdmission)
		code   string
	}{
		{"A09 binding for another server", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.ServerID = "srv-2" })
		}, nil, CodeBindingMismatch},
		{"A09 intent for another worker", func() TerminalSessionParams {
			i := f.intent()
			i.WorkerID = "wrk-2"
			return f.open(t, i, func(b *guardbinding.Binding) { b.WorkerID = "wrk-2" })
		}, nil, CodeBindingMismatch},
		{"A10 unsigned binding", func() TerminalSessionParams {
			p := f.open(t, f.intent(), nil)
			p.Binding.Signature, p.Binding.KeyID = "", ""
			return p
		}, nil, CodeBindingMismatch},
		{"A10 signed by an unpinned key", func() TerminalSessionParams {
			p := f.open(t, f.intent(), nil)
			if err := other.Sign(&p.Binding); err != nil {
				t.Fatal(err)
			}
			return p
		}, nil, CodeBindingMismatch},
		{"A10 signature bytes altered, pinned key", func() TerminalSessionParams {
			p := f.open(t, f.intent(), nil)
			sig, err := base64.RawURLEncoding.DecodeString(p.Binding.Signature)
			if err != nil || len(sig) == 0 {
				t.Fatalf("signature: %v", err)
			}
			sig[0] ^= 0x01
			p.Binding.Signature = base64.RawURLEncoding.EncodeToString(sig)
			return p
		}, nil, CodeBindingMismatch},
		{"A11 no pinned key", func() TerminalSessionParams { return f.open(t, f.intent(), nil) },
			func(a *TerminalAdmission) {
				a.Pins = func() ([]guardbinding.PinnedKey, error) { return nil, nil }
			}, CodeBindingMismatch},
		{"A12 identity record missing", func() TerminalSessionParams { return f.open(t, f.intent(), nil) },
			func(a *TerminalAdmission) {
				a.GuardIdentity = func() (guardbinding.GuardIdentity, error) { return guardbinding.GuardIdentity{}, os.ErrNotExist }
			}, CodeBindingMismatch},
		{"A13 generation behind the credential", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.WorkerGeneration = 2 })
		}, nil, CodeBindingMismatch},
		{"A13 negative generation", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.WorkerGeneration, b.CurrentGeneration = -1, -1 })
		}, nil, CodeBindingMismatch},
		{"A14 authority expired", func() TerminalSessionParams { return f.open(t, f.intent(), nil) },
			func(a *TerminalAdmission) {
				a.Now = func() time.Time { return f.now.Add(3 * time.Minute) }
			}, CodeAuthorityExpired},
		{"A15 window over five minutes", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.AuthorityExpiresAt = f.now.Add(6 * time.Minute) })
		}, nil, CodeBindingMismatch},
		{"A15 expiry not after issue", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.AuthorityExpiresAt = f.now })
		}, nil, CodeBindingMismatch},
		{"A17 issued more than 60 s in the host's future", func() TerminalSessionParams {
			i := f.intent()
			i.IssuedAt, i.NotAfter = f.now.Add(61*time.Second), f.now.Add(61*time.Minute)
			return f.open(t, i, nil)
		}, nil, CodeBindingMismatch},
		{"A19 intent changed after signing", func() TerminalSessionParams {
			p := f.open(t, f.intent(), nil)
			i := f.intent()
			i.Container = "stackkit-files-main-nextcloud-1"
			p.Intent, _ = json.Marshal(i)
			return p
		}, nil, CodeBindingMismatch},
		{"A20 not-after beyond 60 minutes", func() TerminalSessionParams {
			i := f.intent()
			i.NotAfter = f.now.Add(61 * time.Minute)
			return f.open(t, i, nil)
		}, nil, CodeBindingMismatch},
		{"A20 not-after not after the issue", func() TerminalSessionParams {
			i := f.intent()
			i.IssuedAt, i.NotAfter = f.now.Add(30*time.Second), f.now.Add(20*time.Second)
			return f.open(t, i, nil)
		}, nil, CodeBindingMismatch},
		{"A20 not-after in the past", func() TerminalSessionParams {
			i := f.intent()
			i.NotAfter = f.now.Add(-time.Second)
			return f.open(t, i, nil)
		}, nil, CodeBindingMismatch},
		{"A21 recovery needed", func() TerminalSessionParams { return f.open(t, f.intent(), nil) },
			func(a *TerminalAdmission) { a.DenyMutations = func() bool { return true } }, CodeRecoveryNeeded},
		{"A22 host switch off", func() TerminalSessionParams { return f.open(t, f.intent(), nil) },
			func(a *TerminalAdmission) { a.SwitchOn = func() bool { return false } }, CodeTerminalOff},
		{"A29 empty container", func() TerminalSessionParams {
			i := f.intent()
			i.Container = ""
			return f.open(t, i, nil)
		}, nil, CodeInvalidRequest},
		{"A29 container read as a flag", func() TerminalSessionParams {
			i := f.intent()
			i.Container = "-privileged"
			return f.open(t, i, nil)
		}, nil, CodeInvalidRequest},
		{"wrong operation", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.Operation = "stackkit.execute" })
		}, nil, CodeBindingMismatch},
		{"contract version not current", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.ContractVersion = guardbinding.LegacyContractVersion })
		}, nil, CodeBindingMismatch},
		{"command ID of another session", func() TerminalSessionParams {
			return f.open(t, f.intent(), func(b *guardbinding.Binding) { b.CommandID = "terminal-other" })
		}, nil, CodeBindingMismatch},
		{"unknown intent field", func() TerminalSessionParams {
			p := f.open(t, f.intent(), nil)
			p.Intent = append(bytes.TrimSuffix(p.Intent, []byte("}")), []byte(`,"user":"root"}`)...)
			return p
		}, nil, CodeInvalidRequest},
	}
	for _, tc := range cases {
		_, denial := f.admission(tc.adm).Admit(tc.params())
		if denial == nil || denial.Code != tc.code {
			t.Errorf("%s: denial %v, want %s", tc.name, denial, tc.code)
		}
	}
}

// A16 and A18: a home server whose clock is behind still opens inside the
// skew, and an admitted session ID is claimed once; the second claim, as after
// a captured and replayed authority, is refused.
func TestTerminalAdmissionSkewAndReplay(t *testing.T) {
	f := newTerminalFixture(t)
	params := f.open(t, f.intent(), nil)
	behind := f.admission(func(a *TerminalAdmission) { a.Now = func() time.Time { return f.now.Add(-50 * time.Second) } })
	intent, denial := behind.Admit(params)
	if denial != nil {
		t.Fatalf("A16 clock 50 s behind: %v", denial)
	}
	if denial := behind.Claim(intent); denial != nil {
		t.Fatalf("first claim: %v", denial)
	}
	if _, denial := behind.Admit(params); denial != nil {
		t.Fatalf("admission itself is stateless: %v", denial)
	}
	if denial := behind.Claim(intent); denial == nil || denial.Code != CodeReplayed {
		t.Fatalf("A18 replay: %v", denial)
	}
	if got := SessionDeadline(intent, f.now.Add(10*time.Minute)); !got.Equal(intent.NotAfter) {
		t.Fatalf("deadline %v, want the intent's not-after %v", got, intent.NotAfter)
	}
	if got := SessionDeadline(intent, f.now.Add(-10*time.Minute)); !got.Equal(f.now.Add(50 * time.Minute)) {
		t.Fatalf("deadline %v, want open + 60 min", got)
	}
}

// convergeRunner is systemd as unit convergence sees it: the terminal socket
// is enabled and active only after an enable.
type convergeRunner struct {
	calls   []string
	enabled bool
}

func (r *convergeRunner) Run(_ context.Context, name string, args ...string) error {
	call := name + " " + strings.Join(args, " ")
	r.calls = append(r.calls, call)
	switch {
	case strings.HasPrefix(call, "systemctl is-enabled"), strings.HasPrefix(call, "systemctl is-active"):
		if !r.enabled {
			return errors.New("inactive")
		}
	case strings.HasPrefix(call, "systemctl enable --now"):
		r.enabled = true
	}
	return nil
}

// H03 to H06 through the executor: guard.terminal-units.converge takes no
// parameters, is unknown to a backend without convergence, maps the gate's
// refusals to recovery_needed and not_allowed with nothing written, and on a
// split host writes the units for the configured Guard user and enables the
// socket. Without a layout override the host derives the paths from its own
// executable and Guard user.
func TestTerminalUnitsConvergeOperation(t *testing.T) {
	ctx := context.Background()
	newConverger := func(t *testing.T, split bool) (*Server, *host, *convergeRunner, string) {
		t.Helper()
		h := newHost(t, false, nil)
		root, runner := t.TempDir(), &convergeRunner{}
		unitDir := filepath.Join(root, "etc/systemd/system")
		if err := os.MkdirAll(unitDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if split {
			agent := guardlayout.AgentUnitText(guardlayout.UnitParams{BinaryPath: "/usr/local/bin/homelab", GuardUser: "kombify-guard"})
			if err := os.WriteFile(filepath.Join(unitDir, guardlayout.AgentUnit), []byte(agent), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		backend := &Host{cfg: HostConfig{Updater: h.updater, StateDir: h.state, HandoffDir: h.handoff, GuardUser: "kombify-guard",
			Layout: &guardlayout.Options{Root: root, Runner: runner, BinaryPath: "/usr/local/bin/homelab", GuardUser: "kombify-guard"}}}
		return &Server{Backend: backend}, h, runner, unitDir
	}
	call := func(s *Server, params json.RawMessage) (*Denial, string) {
		var buf bytes.Buffer
		denial := s.dispatch(ctx, Request{Version: ProtocolVersion, Op: OpTerminalUnitsConverge, Params: params}, &frameWriter{w: &buf})
		return denial, buf.String()
	}

	s, _, _, _ := newConverger(t, true)
	if denial, _ := call(s, json.RawMessage(`{"binary":"/tmp/x"}`)); denial == nil || denial.Code != CodeInvalidRequest {
		t.Errorf("parameters: %v", denial)
	}
	if denial, _ := call(&Server{Backend: &pinBoundaryBackend{}}, nil); denial == nil || denial.Code != CodeUnknownOperation {
		t.Errorf("backend without convergence: %v", denial)
	}
	for name, tc := range map[string]struct {
		split   bool
		prepare func(*host)
		code    string
	}{
		"H05 update trial open": {true, func(h *host) {
			_ = os.WriteFile(filepath.Join(h.state, "trial.json"), []byte(`{"id":"trial-1"}`), 0o600)
		}, CodeNotAllowed},
		"H06 recovery needed": {true, func(h *host) {
			_ = os.WriteFile(filepath.Join(h.state, "deny-mutations"), nil, 0o600)
		}, CodeRecoveryNeeded},
		"legacy root layout": {false, func(*host) {}, CodeNotAllowed},
	} {
		refused, h, runner, unitDir := newConverger(t, tc.split)
		if err := os.MkdirAll(h.state, 0o700); err != nil {
			t.Fatal(err)
		}
		tc.prepare(h)
		denial, _ := call(refused, nil)
		if denial == nil || denial.Code != tc.code {
			t.Errorf("%s: %v, want %s", name, denial, tc.code)
		}
		if _, err := os.Stat(filepath.Join(unitDir, guardlayout.TerminalUnit)); !errors.Is(err, os.ErrNotExist) || len(runner.calls) != 0 {
			t.Errorf("%s: a refused convergence wrote or ran something (%v)", name, runner.calls)
		}
	}

	s, _, runner, unitDir := newConverger(t, true)
	denial, frames := call(s, nil)
	if denial != nil || !strings.Contains(frames, `"state":"`+guardlayout.TerminalUnitsCurrent+`"`) {
		t.Fatalf("converge: %v %s", denial, frames)
	}
	socket, err := os.ReadFile(filepath.Join(unitDir, guardlayout.TerminalSocketUnit)) // #nosec G304 -- a test temp tree.
	if err != nil || !strings.Contains(string(socket), "SocketGroup=kombify-guard") {
		t.Fatalf("socket unit %q, %v", socket, err)
	}
	if !slices.Contains(runner.calls, "systemctl enable --now "+guardlayout.TerminalSocketUnit) {
		t.Fatalf("the socket was not enabled: %v", runner.calls)
	}

	h := newHost(t, false, nil)
	derived := (&Host{cfg: HostConfig{Updater: h.updater, GuardUser: "kombify-guard"}}).terminalLayout()
	if derived.BinaryPath != filepath.Join(h.bin, "homelab") || derived.GuardUser != "kombify-guard" {
		t.Fatalf("derived layout %+v", derived)
	}
}

// failingRunner fails `systemctl enable --now` until it is allowed.
type failingRunner struct {
	convergeRunner
	failEnable bool
}

func (r *failingRunner) Run(ctx context.Context, name string, args ...string) error {
	if r.failEnable && name == "systemctl" && len(args) > 1 && args[0] == "enable" {
		r.calls = append(r.calls, name+" "+strings.Join(args, " "))
		return errors.New("unit start refused")
	}
	return r.convergeRunner.Run(ctx, name, args...)
}

// H04 and the report of design 8.2 on the executor: a failed convergence is
// kept as `failed` until a convergence succeeds; the capability answer
// carries the observation and the marker only when every part holds.
func TestTerminalUnitsObservation(t *testing.T) {
	ctx := context.Background()
	h := newHost(t, false, nil)
	if err := os.MkdirAll(h.state, 0o700); err != nil {
		t.Fatal(err)
	}
	root, runner := t.TempDir(), &failingRunner{failEnable: true}
	unitDir := filepath.Join(root, "etc/systemd/system")
	if err := os.MkdirAll(unitDir, 0o750); err != nil {
		t.Fatal(err)
	}
	agent := guardlayout.AgentUnitText(guardlayout.UnitParams{BinaryPath: "/usr/local/bin/homelab", GuardUser: "kombify-guard"})
	if err := os.WriteFile(filepath.Join(unitDir, guardlayout.AgentUnit), []byte(agent), 0o600); err != nil {
		t.Fatal(err)
	}
	engine := true
	backend := &Host{cfg: HostConfig{Updater: h.updater, StateDir: h.state, HandoffDir: h.handoff, GuardUser: "kombify-guard",
		Layout:         &guardlayout.Options{Root: root, Runner: runner, BinaryPath: "/usr/local/bin/homelab", GuardUser: "kombify-guard"},
		TerminalEngine: func(context.Context) bool { return engine }}}
	observe := func() TerminalObservation { return backend.TerminalObservation(ctx) }

	if o := observe(); o.Units != guardlayout.TerminalUnitsStale || !o.Split || o.Switch != TerminalSwitchStateOn || o.Available() {
		t.Fatalf("before convergence: %+v", o)
	}
	if _, err := backend.ConvergeTerminalUnits(ctx); !IsCodeDenial(err, CodeFailed) {
		t.Fatalf("H04 converge with a refused unit start: %v", err)
	}
	if o := observe(); o.Units != guardlayout.TerminalUnitsFailed || terminalPosture(&o) != guardbinding.PostureTerminalUnitsStale {
		t.Fatalf("H04 after a failed convergence: %+v", o)
	}
	// An operator restores the units (guard layout apply writes the same
	// constants and leaves the failure record): they report current at once.
	runner.failEnable = false
	if _, err := guardlayout.ConvergeTerminalUnits(ctx, *backend.cfg.Layout); err != nil {
		t.Fatal(err)
	}
	if o := observe(); o.Units != guardlayout.TerminalUnitsCurrent || !o.Available() {
		t.Fatalf("units restored by hand still read %+v", o)
	}
	if result, err := backend.ConvergeTerminalUnits(ctx); err != nil || result.State != guardlayout.TerminalUnitsCurrent {
		t.Fatalf("retry: %+v %v", result, err)
	}
	if o := observe(); !o.Available() || terminalPosture(&o) != guardbinding.PostureTerminalAvailable {
		t.Fatalf("after a successful retry: %+v", o)
	}

	envFile := filepath.Join(root, guardlayout.ExecutorEnvFile)
	if err := os.MkdirAll(filepath.Dir(envFile), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := SetTerminalSwitch(envFile, false); err != nil {
		t.Fatal(err)
	}
	if o := observe(); o.Available() || terminalPosture(&o) != guardbinding.PostureTerminalHostOff {
		t.Errorf("A22 host switch off: %+v", o)
	}
	if err := SetTerminalSwitch(envFile, true); err != nil {
		t.Fatal(err)
	}
	engine = false
	if o := observe(); o.Available() || terminalPosture(&o) != guardbinding.PostureTerminalEngineUnsupported {
		t.Errorf("A27 rootless or absent engine: %+v", o)
	}
	engine = true
	// Recovery and an open update trial refuse every session: no marker and
	// no available posture while either holds.
	if err := os.WriteFile(filepath.Join(h.state, "deny-mutations"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if o := observe(); !o.Recovery || o.Available() || terminalPosture(&o) != guardbinding.PostureTerminalUnsupported {
		t.Errorf("recovery: %+v", o)
	}
	_ = os.Remove(filepath.Join(h.state, "deny-mutations"))
	if err := os.WriteFile(filepath.Join(h.state, "trial.json"), []byte(`{"id":"trial-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if o := observe(); !o.TrialOpen || o.Available() || terminalPosture(&o) != guardbinding.PostureTerminalUnsupported {
		t.Errorf("update trial open: %+v", o)
	}
	_ = os.Remove(filepath.Join(h.state, "trial.json"))
	if o := observe(); !o.Available() {
		t.Errorf("after recovery and trial: %+v", o)
	}
	if terminalPosture(nil) != guardbinding.PostureTerminalUnsupported || terminalPosture(&TerminalObservation{Units: guardlayout.TerminalUnitsCurrent, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported}) != guardbinding.PostureTerminalUnsupported {
		t.Error("an executor without the observation, or a host without the split unit, is unsupported")
	}

	answer := func(s *Server) CapabilitiesAnswer {
		var buf bytes.Buffer
		if denial := s.dispatch(ctx, Request{Version: ProtocolVersion, Op: OpStackKitCapabilities}, &frameWriter{w: &buf}); denial != nil {
			t.Fatal(denial)
		}
		var frame Frame
		var got CapabilitiesAnswer
		if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &frame); err != nil || json.Unmarshal(frame.Payload, &got) != nil {
			t.Fatalf("capability answer %q", buf.String())
		}
		return got
	}
	for name, tc := range map[string]struct {
		observation TerminalObservation
		marker      bool
	}{
		"available":   {TerminalObservation{Units: guardlayout.TerminalUnitsCurrent, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true}, true},
		"units stale": {TerminalObservation{Units: guardlayout.TerminalUnitsStale, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true}, false},
		"switch off":  {TerminalObservation{Units: guardlayout.TerminalUnitsCurrent, Switch: TerminalSwitchStateOff, Engine: TerminalEngineSupported, Split: true}, false},
		"legacy unit": {TerminalObservation{Units: guardlayout.TerminalUnitsCurrent, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported}, false},
		"recovery":    {TerminalObservation{Units: guardlayout.TerminalUnitsCurrent, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true, Recovery: true}, false},
		"trial open":  {TerminalObservation{Units: guardlayout.TerminalUnitsCurrent, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true, TrialOpen: true}, false},
		"substrate":   {TerminalObservation{Units: guardlayout.TerminalUnitsCurrent, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true, GuardOnly: true}, false},
	} {
		got := answer(&Server{Backend: &observingBackend{observation: tc.observation}})
		if got.Terminal == nil || *got.Terminal != tc.observation || slices.Contains(got.Capabilities, TerminalContainerCapability) != tc.marker {
			t.Errorf("%s: answer %+v", name, got)
		}
	}
	if got := answer(&Server{Backend: &pinBoundaryBackend{}}); got.Terminal != nil || slices.Contains(got.Capabilities, TerminalContainerCapability) {
		t.Errorf("a backend without the observation reports none: %+v", got)
	}
}

// IsCodeDenial reports an executor-side denial with the code.
func IsCodeDenial(err error, code string) bool {
	var denial *Denial
	return errors.As(err, &denial) && denial.Code == code
}

type observingBackend struct {
	pinBoundaryBackend
	observation TerminalObservation
}

func (b *observingBackend) TerminalObservation(context.Context) TerminalObservation {
	return b.observation
}

// fakeExecutor answers the daemon's capability and convergence requests.
type fakeExecutor struct {
	mu           sync.Mutex
	observation  *TerminalObservation
	capabilities []string
	converges    int
	answers      int
	refuse       string
	done         chan struct{}
}

func (f *fakeExecutor) dial(context.Context) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer func() { _ = server.Close() }()
		reader := bufio.NewReader(server)
		line, err := readLine(reader, MaxRequestBytes)
		if err != nil {
			return
		}
		var request Request
		if json.Unmarshal(line, &request) != nil {
			return
		}
		out := &frameWriter{w: server}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch request.Op {
		case OpStackKitCapabilities:
			f.answers++
			_ = out.result(CapabilitiesAnswer{Capabilities: f.capabilities, Terminal: f.observation})
		case OpTerminalUnitsConverge:
			f.converges++
			if f.refuse != "" {
				_ = out.deny(deny(f.refuse, "terminal units do not converge now"))
			} else {
				_ = out.result(TerminalUnitsResult{State: guardlayout.TerminalUnitsCurrent})
			}
			select {
			case f.done <- struct{}{}:
			default:
			}
		}
	}()
	return client, nil
}

// H07, H08 and the back-off of H04 on the daemon: a stale answer starts
// convergence at once on any host, signed or not; a failed answer waits 1
// minute, then doubles up to 30 minutes; a current answer resets it. The
// executor's marker never leaves the daemon as a host capability.
func TestTerminalUnitsDaemonTrigger(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	exec := &fakeExecutor{capabilities: []string{stackkitcommand.HostMaintenanceCapability, TerminalContainerCapability}, done: make(chan struct{}, 1)}
	remote := &Remote{Client: &Client{Dial: exec.dial}, Now: func() time.Time { return now }}
	set := func(units string) {
		exec.mu.Lock()
		exec.observation = &TerminalObservation{Units: units, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true}
		exec.mu.Unlock()
	}
	refresh := func() {
		remote.mu.Lock()
		remote.capsAt = time.Time{}
		remote.mu.Unlock()
		_ = remote.HostMaintenanceCapabilities()
	}
	converged := func() bool {
		select {
		case <-exec.done:
			for i := 0; i < 100; i++ {
				remote.mu.Lock()
				busy := remote.terminalConverging
				remote.mu.Unlock()
				if !busy {
					return true
				}
				time.Sleep(time.Millisecond)
			}
			t.Fatal("convergence did not finish")
		case <-time.After(50 * time.Millisecond):
		}
		return false
	}

	set(guardlayout.TerminalUnitsStale)
	if caps := remote.HostMaintenanceCapabilities(); slices.Contains(caps, TerminalContainerCapability) || !slices.Contains(caps, stackkitcommand.HostMaintenanceCapability) {
		t.Errorf("host capabilities %v", caps)
	}
	if !converged() {
		t.Fatal("H07/H08: a stale answer must start convergence")
	}
	remote.mu.Lock()
	invalidated := remote.capsAt.IsZero()
	remote.mu.Unlock()
	if !invalidated {
		t.Error("convergence must drop the cached answer")
	}

	set(guardlayout.TerminalUnitsFailed)
	refresh()
	if converged() {
		t.Fatal("H04: the first failed answer waits a minute")
	}
	for _, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		now = now.Add(wait - time.Second)
		refresh()
		if converged() {
			t.Fatalf("H04: retried before its back-off of %s", wait)
		}
		now = now.Add(time.Second)
		refresh()
		if !converged() {
			t.Fatalf("H04: no retry after %s", wait)
		}
		set(guardlayout.TerminalUnitsFailed)
	}

	set(guardlayout.TerminalUnitsCurrent)
	refresh()
	if converged() || remote.TerminalPosture() != guardbinding.PostureTerminalAvailable {
		t.Fatal("a current answer converges nothing and is available")
	}
	remote.mu.Lock()
	reset := remote.terminalBackoff == 0
	remote.mu.Unlock()
	if !reset {
		t.Error("a current answer resets the back-off")
	}
	exec.mu.Lock()
	exec.observation = nil
	exec.mu.Unlock()
	refresh()
	if converged() || remote.TerminalPosture() != guardbinding.PostureTerminalUnsupported {
		t.Error("an executor without the observation converges nothing and is unsupported")
	}
}

// A refused convergence (update trial, recovery, a gate the observation does
// not show) keeps the cached answer and backs off like a failure: no executor
// call and no journal line on every capability read. While the observation
// shows recovery, an open trial, a Guard-only substrate or no split unit, the
// daemon does not ask at all.
func TestTerminalUnitsRefusalBacksOff(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	exec := &fakeExecutor{refuse: CodeNotAllowed, done: make(chan struct{}, 1),
		observation: &TerminalObservation{Units: guardlayout.TerminalUnitsStale, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true}}
	remote := &Remote{Client: &Client{Dial: exec.dial}, Now: func() time.Time { return now }}
	counts := func() (int, int) {
		exec.mu.Lock()
		defer exec.mu.Unlock()
		return exec.converges, exec.answers
	}
	settle := func() {
		for i := 0; i < 200; i++ {
			remote.mu.Lock()
			busy := remote.terminalConverging
			remote.mu.Unlock()
			if !busy {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("convergence did not finish")
	}
	expire := func() {
		remote.mu.Lock()
		remote.capsAt = time.Time{}
		remote.mu.Unlock()
	}
	_ = remote.HostMaintenanceCapabilities()
	<-exec.done
	settle()
	for range 20 {
		_ = remote.HostMaintenanceCapabilities()
		_ = remote.TerminalPosture()
	}
	if converges, answers := counts(); converges != 1 || answers != 1 {
		t.Fatalf("a refusal dropped the cache: %d convergences, %d capability answers", converges, answers)
	}
	for _, wait := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute} {
		before, _ := counts()
		now = now.Add(wait - time.Second)
		expire()
		_ = remote.HostMaintenanceCapabilities()
		if converges, _ := counts(); converges != before {
			t.Fatalf("asked again before the back-off of %s", wait)
		}
		now = now.Add(time.Second)
		expire()
		_ = remote.HostMaintenanceCapabilities()
		<-exec.done
		settle()
		if converges, _ := counts(); converges != before+1 {
			t.Fatalf("not asked after the back-off of %s", wait)
		}
	}

	for name, mutate := range map[string]func(*TerminalObservation){
		"recovery":    func(o *TerminalObservation) { o.Recovery = true },
		"trial open":  func(o *TerminalObservation) { o.TrialOpen = true },
		"substrate":   func(o *TerminalObservation) { o.GuardOnly = true },
		"legacy unit": func(o *TerminalObservation) { o.Split = false },
	} {
		exec.mu.Lock()
		observation := TerminalObservation{Units: guardlayout.TerminalUnitsStale, Switch: TerminalSwitchStateOn, Engine: TerminalEngineSupported, Split: true}
		mutate(&observation)
		exec.observation = &observation
		exec.mu.Unlock()
		before, _ := counts()
		now = now.Add(time.Hour)
		expire()
		_ = remote.HostMaintenanceCapabilities()
		time.Sleep(20 * time.Millisecond)
		if converges, _ := counts(); converges != before {
			t.Errorf("%s: the daemon asked for convergence", name)
		}
		if posture := remote.TerminalPosture(); posture != guardbinding.PostureTerminalUnsupported {
			t.Errorf("%s: posture %s", name, posture)
		}
	}
}
