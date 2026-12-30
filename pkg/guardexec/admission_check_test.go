package guardexec

import (
	"bytes"
	"context"
	"encoding/base64"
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
