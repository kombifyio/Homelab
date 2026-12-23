package executionchannel

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardexec"
	"github.com/kombifyio/homelab/pkg/guardlayout"
	"github.com/kombifyio/homelab/pkg/guardrelease"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// Behavior of the managed Guard re-enrollment (platform-2jlnx7.14): one run
// per node, already_current from the node itself, and enrolled only on the
// control plane's own proof of the new identity's heartbeat.

const (
	reenrollTenant  = "tenant-reenroll"
	reenrollLease   = "lease-reenroll"
	reenrollWorker  = "worker-reenroll"
	reenrollTarget  = "0.50.1"
	reenrollArchive = guardReenrollArchiveRoot + "/20261122T090000Z"

	probeOldGuard     = "guard_binary=none guard_version=none enrollment=absent service=inactive"
	probeCurrentGuard = "guard_binary=/usr/local/bin/homelab guard_version=0.50.1 enrollment=present service=active"
	probeStoppedGuard = "guard_binary=/usr/local/bin/homelab guard_version=0.50.1 enrollment=present service=inactive"
	installedCurrent  = "state=installed guard_binary=/usr/local/bin/homelab guard_version=0.50.1 enrollment=present service=active archive=" + reenrollArchive
)

// identityOverlayStore is the canonical memory store with a worker identity
// the test controls, standing in for the redemption and token exchange.
type identityOverlayStore struct {
	*controlplane.MemoryStore
	mu       sync.Mutex
	identity *controlplane.WorkerIdentity
}

func (s *identityOverlayStore) GetWorkerIdentity(_ context.Context, tenantID, workerID string) (*controlplane.WorkerIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.identity == nil || s.identity.TenantID != tenantID || s.identity.WorkerID != workerID {
		return nil, controlplane.ErrNotFound
	}
	identity := *s.identity
	return &identity, nil
}

type pinnedTarget struct{ hostKey string }

func (p pinnedTarget) ResolveManagedRuntimeTarget(context.Context, jobs.ManagedRuntimeTargetRequest) (*jobs.ManagedRuntimeTarget, error) {
	return &jobs.ManagedRuntimeTarget{Host: "203.0.113.10", SSHUser: "kombify", SSHPrivateKey: "test-channel-credential", SSHHostKey: p.hostKey}, nil
}

type reenrollFixture struct {
	t       *testing.T
	store   *identityOverlayStore
	channel *Channel

	clockMu sync.Mutex
	clock   time.Time

	probe    atomic.Value // string
	install  func(stdin string) (string, error)
	probes   atomic.Int32
	installs atomic.Int32
	issued   atomic.Int32
}

func newReenrollFixture(t *testing.T) *reenrollFixture {
	t.Helper()
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPublic, err := ssh.NewPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	f := &reenrollFixture{
		t:     t,
		store: &identityOverlayStore{MemoryStore: controlplane.NewMemoryStore()},
		clock: time.Now().UTC().Truncate(time.Second),
	}
	f.probe.Store(probeOldGuard)
	f.channel = &Channel{
		Servers: f.store,
		Targets: pinnedTarget{hostKey: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPublic)))},
		Now:     f.now,
		run: func(_ context.Context, _ *jobs.ManagedRuntimeTarget, _ string, command, stdin string) (string, error) {
			if strings.Contains(command, "KOMBI_TOKEN") {
				f.installs.Add(1)
				if f.install == nil {
					return "state=failed reason=installer_failed", errors.New("exit 66")
				}
				return f.install(stdin)
			}
			f.probes.Add(1)
			return f.probe.Load().(string), nil
		},
		wait: func(ctx context.Context, d time.Duration) error {
			f.advance(d)
			return ctx.Err()
		},
	}
	if _, err := f.store.UpsertServerRuntime(context.Background(), controlplane.ServerRuntime{
		ID: runtimeidentity.LeaseServerID(reenrollLease), TenantID: reenrollTenant, LeaseID: reenrollLease,
		StackID: "stack-reenroll", OwnerSubjectID: "owner-reenroll", WorkerID: reenrollWorker, Name: "node",
		LifecycleState: string(serverregistry.LifecycleActive), ConnectionState: string(serverregistry.ConnectionOffline),
	}); err != nil {
		t.Fatal(err)
	}
	// The 0.49.19 pairing: bound identity at epoch 1.
	confirmed := f.now().Add(-24 * time.Hour)
	f.setIdentity(1, confirmed)
	return f
}

func (f *reenrollFixture) now() time.Time {
	f.clockMu.Lock()
	defer f.clockMu.Unlock()
	return f.clock
}

func (f *reenrollFixture) advance(d time.Duration) {
	f.clockMu.Lock()
	defer f.clockMu.Unlock()
	f.clock = f.clock.Add(d)
}

func (f *reenrollFixture) setIdentity(epoch int64, confirmedAt time.Time) {
	f.store.mu.Lock()
	defer f.store.mu.Unlock()
	f.store.identity = &controlplane.WorkerIdentity{
		TenantID: reenrollTenant, WorkerID: reenrollWorker, State: controlplane.WorkerIdentityBound,
		CredentialEpoch: epoch, ConfirmedAt: &confirmedAt,
	}
}

// heartbeat records what an accepted Guard heartbeat and inventory leave on
// the server: connected, the receipt time and the reported Guard version.
func (f *reenrollFixture) heartbeat(at time.Time, version string) {
	f.t.Helper()
	ctx := context.Background()
	server, err := f.store.GetServerRuntime(ctx, reenrollTenant, runtimeidentity.LeaseServerID(reenrollLease))
	if err != nil {
		f.t.Fatal(err)
	}
	server.ConnectionState = string(serverregistry.ConnectionConnected)
	server.LastHeartbeatAt = &at
	if server.Metadata == nil {
		server.Metadata = map[string]any{}
	}
	server.Metadata["agent_version"] = version
	if _, err := f.store.UpsertServerRuntime(ctx, *server); err != nil {
		f.t.Fatal(err)
	}
}

func (f *reenrollFixture) request() GuardReenrollRequest {
	return GuardReenrollRequest{
		TenantID: reenrollTenant, LeaseID: reenrollLease, Actor: "service:homelab-operations",
		TargetVersion: reenrollTarget, ControlPlaneURL: "https://homelab.example.test",
		Capability: func(_ context.Context, _ controlplane.ServerRuntime, attemptID string) (string, error) {
			f.issued.Add(1)
			return "capability-" + attemptID, nil
		},
	}
}

func (f *reenrollFixture) stored() GuardReenrollment {
	f.t.Helper()
	server, err := f.store.GetServerRuntime(context.Background(), reenrollTenant, runtimeidentity.LeaseServerID(reenrollLease))
	if err != nil {
		f.t.Fatal(err)
	}
	return GuardReenrollmentFromMetadata(server.Metadata)
}

// installWithRedemption stands in for install.sh: the redemption issues the
// new identity at the next epoch, its first token exchange confirms it, and
// its first heartbeat and inventory report version.
func (f *reenrollFixture) installWithRedemption(version string) func(string) (string, error) {
	return func(string) (string, error) {
		at := f.now().Add(time.Second)
		f.setIdentity(2, at)
		f.heartbeat(at, version)
		return installedCurrent, nil
	}
}

func TestGuardReenrollRecoversInstalledStackKitPin(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("managed Guard re-enrollment runs on Linux")
	}
	for _, test := range []struct {
		name     string
		edit     func(*stackkitrelease.Pin)
		alter    func(string) error
		refusal  string
		activate bool
	}{
		{name: "valid old public runtime"},
		{name: "checked bundle activation before describe", activate: true},
		{
			name: "wrong binary digest", refusal: "binary differs from the immutable artifact pin",
			edit: func(pin *stackkitrelease.Pin) { pin.BinarySHA256 = strings.Repeat("0", 64) },
		},
		{
			name: "binary outside runtime", refusal: "pin points outside the runtime root",
			edit: func(pin *stackkitrelease.Pin) { pin.BinaryPath = filepath.Join(filepath.Dir(pin.BinaryPath), "other") },
		},
		{
			name: "old candidate is not public", refusal: "unsupported StackKits release pin schema",
			edit: func(pin *stackkitrelease.Pin) { pin.SchemaVersion = "techstack.stackkit-preview-candidate-pin/v1" },
		},
		{
			name: "symlinked pin", refusal: "symlink",
			alter: func(pinPath string) error {
				if err := os.Rename(pinPath, pinPath+".original"); err != nil {
					return err
				}
				return os.Symlink(pinPath+".original", pinPath)
			},
		},
		{
			name: "hard-linked pin", refusal: "protected regular file",
			alter: func(pinPath string) error { return os.Link(pinPath, pinPath+".original") },
		},
		{
			name: "group-writable pin", refusal: "protected regular file",
			alter: func(pinPath string) error { return os.Chmod(pinPath, 0o664) },
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			hostRoot := t.TempDir()
			if err := os.Chmod(hostRoot, 0o700); err != nil {
				t.Fatal(err)
			}
			runtimeRoot := filepath.Join(hostRoot, "app", ".stackkit")
			binaryPath := filepath.Join(runtimeRoot, "bin", "stackkit")
			pinPath := filepath.Join(runtimeRoot, "stackkits-release-pin.json")
			marker := filepath.Join(runtimeRoot, ".techstack-bundle-sha256")
			binary := []byte("pre-rename StackKits CLI fixture")
			pin := stackkitrelease.Pin{
				SchemaVersion: "techstack.stackkit-release-pin/v2", Kit: "basement-kit", Version: "v0.49.19",
				Platform:      stackkitrelease.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
				ArchiveSHA256: strings.Repeat("a", 64), IndexSHA256: strings.Repeat("b", 64),
				BinarySHA256: fmt.Sprintf("%x", sha256.Sum256(binary)), BinaryPath: binaryPath,
			}
			if test.edit != nil {
				test.edit(&pin)
			}
			original, err := json.MarshalIndent(pin, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			original = append(original, '\n')
			if err := os.MkdirAll(filepath.Dir(binaryPath), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, file := range []struct {
				path string
				data []byte
				mode os.FileMode
			}{
				{pinPath, original, 0o644},
				{binaryPath, binary, 0o755},
				{marker, []byte(strings.Repeat("c", 64) + "\n"), 0o600},
			} {
				if err := os.WriteFile(file.path, file.data, file.mode); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := stackkitrelease.LoadPin(pinPath); err == nil {
				t.Fatal("strict release admission accepted an unmigrated pin")
			}
			if test.alter != nil {
				if err := test.alter(pinPath); err != nil {
					t.Fatal(err)
				}
			}
			fixture := newReenrollFixture(t)
			fixture.install = fixture.installWithRedemption(reenrollTarget)
			record, err := fixture.channel.ReenrollGuard(context.Background(), fixture.request())
			if err != nil || record.State != GuardReenrollStateEnrolled {
				t.Fatalf("re-enrollment = %+v, %v", record, err)
			}
			executor := agent.NewStackKitExecutorFromConfig(pinPath, filepath.Join(hostRoot, "release-cache"))
			host, err := guardexec.NewHost(guardexec.HostConfig{
				StackKit: executor, Updater: &guardexec.Updater{},
				StateDir: filepath.Join(hostRoot, "state"), HandoffDir: filepath.Join(hostRoot, "handoff"),
			})
			if err != nil {
				t.Fatal(err)
			}
			var bundleDigest string
			if test.activate {
				current := pin
				current.SchemaVersion = stackkitrelease.PinSchemaVersion
				bundlePath, digest := writeReenrollRuntimeBundle(t, hostRoot, current, binary)
				bundleDigest = digest
				if _, err := executor.InstallRuntimeBundleChecked(bundlePath, digest, func(stage string) error {
					staged, err := stackkitrelease.LoadPin(filepath.Join(stage, filepath.Base(pinPath)))
					if err != nil {
						return err
					}
					if staged != current {
						return fmt.Errorf("staged pin differs from the checked release")
					}
					return nil
				}); err != nil {
					t.Fatalf("activate checked runtime over pre-rename pin: %v", err)
				}
			}
			description, err := host.RuntimeDescribe(context.Background())
			if err != nil || !description.Available || description.Valid != (test.refusal == "") {
				t.Fatalf("runtime description = %+v, %v", description, err)
			}
			if test.refusal != "" {
				evidence, err := executor.ConfirmInstalledRuntime()
				if err == nil || !strings.Contains(err.Error(), test.refusal) {
					t.Fatalf("untrusted installed pin = %+v, %v; want %s", evidence, err, test.refusal)
				}
				if data, err := os.ReadFile(pinPath); err != nil || !bytes.Equal(data, original) {
					t.Fatalf("refused pin was modified: %v", err)
				}
				return
			}
			if description.Version != pin.Version || description.ArchiveSHA256 != pin.ArchiveSHA256 || description.IndexSHA256 != pin.IndexSHA256 || description.PlatformOS != pin.Platform.OS || description.PlatformArch != pin.Platform.Arch || description.InstalledDigest != bundleDigest {
				t.Fatalf("post-re-enrollment runtime = %+v", description)
			}
			pin.SchemaVersion = stackkitrelease.PinSchemaVersion
			if stored, err := stackkitrelease.LoadPin(pinPath); err != nil || stored != pin {
				t.Fatalf("migrated pin = %+v, %v; want %+v", stored, err, pin)
			}
			if data, err := os.ReadFile(binaryPath); err != nil || !bytes.Equal(data, binary) {
				t.Fatalf("installed executable was modified: %v", err)
			}
			if !test.activate {
				if _, err := os.Stat(marker); err != nil {
					t.Fatalf("old bundle marker removed by migration: %v", err)
				}
			}
			before, err := os.Stat(pinPath)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := executor.ConfirmInstalledRuntime(); err != nil {
				t.Fatal(err)
			}
			if after, err := os.Stat(pinPath); err != nil || !os.SameFile(before, after) {
				t.Fatalf("current pin was rewritten: %v", err)
			}
		})
	}
}

func writeReenrollRuntimeBundle(t *testing.T, dir string, pin stackkitrelease.Pin, binary []byte) (string, string) {
	t.Helper()
	pinData, err := json.Marshal(pin)
	if err != nil {
		t.Fatal(err)
	}
	var bundle bytes.Buffer
	compressed := gzip.NewWriter(&bundle)
	archive := tar.NewWriter(compressed)
	for _, entry := range []struct {
		name string
		data []byte
		mode int64
	}{
		{".stackkit/stackkits-release-pin.json", pinData, 0o644},
		{".stackkit/bin/stackkit", binary, 0o755},
	} {
		if err := archive.WriteHeader(&tar.Header{Name: entry.name, Mode: entry.mode, Size: int64(len(entry.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write(entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runtime.tar.gz")
	if err := os.WriteFile(path, bundle.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, fmt.Sprintf("%x", sha256.Sum256(bundle.Bytes()))
}

func TestAlreadyReenrolledNodeSelfHealsOnReleaseAndPlanPaths(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("managed Guard runtime paths run on Linux")
	}
	setupPreRenameHost := func(t *testing.T, script []byte, buildPin func(pinPath string) []byte) (*agent.StackKitExecutor, string, string) {
		t.Helper()
		hostRoot := t.TempDir()
		if err := os.Chmod(hostRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		runtimeRoot := filepath.Join(hostRoot, "app", ".stackkit")
		binaryPath := filepath.Join(runtimeRoot, "bin", "stackkit")
		pinPath := filepath.Join(runtimeRoot, "stackkits-release-pin.json")
		if err := os.MkdirAll(filepath.Dir(binaryPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binaryPath, script, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pinPath, buildPin(pinPath), 0o644); err != nil {
			t.Fatal(err)
		}
		executor := agent.NewStackKitExecutorFromConfig(pinPath, filepath.Join(hostRoot, "release-cache"))
		return executor, pinPath, hostRoot
	}
	marshalLegacyPin := func(t *testing.T, pin stackkitrelease.Pin) []byte {
		t.Helper()
		raw, err := json.MarshalIndent(pin, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return append(raw, '\n')
	}

	binary := []byte("#!/bin/sh\necho '{\"status\":\"ok\"}'\n")
	basePin := func(pinPath string) stackkitrelease.Pin {
		return stackkitrelease.Pin{
			SchemaVersion: "techstack.stackkit-release-pin/v2",
			Kit:           "basement-kit",
			Version:       "v0.49.19",
			Platform:      stackkitrelease.Platform{OS: runtime.GOOS, Arch: runtime.GOARCH},
			ArchiveSHA256: strings.Repeat("a", 64),
			IndexSHA256:   strings.Repeat("b", 64),
			BinarySHA256:  fmt.Sprintf("%x", sha256.Sum256(binary)),
			BinaryPath:    filepath.Join(filepath.Dir(pinPath), "bin", "stackkit"),
		}
	}

	for _, entry := range []struct {
		name string
		run  func(t *testing.T, executor *agent.StackKitExecutor, pin stackkitrelease.Pin, hostRoot string)
	}{
		{
			name: "ReleasePin",
			run: func(t *testing.T, executor *agent.StackKitExecutor, pin stackkitrelease.Pin, _ string) {
				got, err := executor.ReleasePin()
				if err != nil || got.GetVersion() != pin.Version || got.GetArchiveSha256() != pin.ArchiveSHA256 {
					t.Fatalf("ReleasePin() = %+v, %v; want version %s", got, err, pin.Version)
				}
			},
		},
		{
			name: "Validate",
			run: func(t *testing.T, executor *agent.StackKitExecutor, _ stackkitrelease.Pin, _ string) {
				if err := executor.Validate(); err != nil {
					t.Fatalf("Validate() = %v", err)
				}
			},
		},
		{
			name: "HostMaintenanceCapabilities",
			run: func(t *testing.T, executor *agent.StackKitExecutor, _ stackkitrelease.Pin, _ string) {
				caps := executor.HostMaintenanceCapabilities()
				if len(caps) == 0 {
					t.Fatal("HostMaintenanceCapabilities() returned no capabilities")
				}
			},
		},
		{
			name: "ApplicationCapabilities",
			run: func(t *testing.T, executor *agent.StackKitExecutor, _ stackkitrelease.Pin, _ string) {
				catalog := `{"schemaVersion":"stackkit.advanced-operations/v1","program":"stackkit","operations":[{"operation":"application.inspect","status":"available","command":"inspect","argv":["app","inspect"]},{"operation":"application.adopt","status":"available","command":"adopt","argv":["app","adopt"]},{"operation":"application.verify","status":"available","command":"verify","argv":["app","verify"]},{"operation":"application.release","status":"available","command":"release","argv":["app","release"]},{"operation":"application.control","status":"available","command":"control","argv":["app","control"]}]}`
				if err := os.WriteFile(filepath.Join(executor.RuntimeRoot(), stackkitrelease.AdvancedOperationsFileName), []byte(catalog), 0o644); err != nil {
					t.Fatal(err)
				}
				caps := executor.ApplicationCapabilities()
				if len(caps) == 0 {
					t.Fatal("ApplicationCapabilities() returned no capabilities")
				}
			},
		},
		{
			name: "RunReadOnly",
			run: func(t *testing.T, executor *agent.StackKitExecutor, pin stackkitrelease.Pin, _ string) {
				res, err := executor.RunReadOnly(context.Background(), agent.ReadOnlyRun{Args: []string{"host", "--help"}})
				if err != nil || res.ExitCode != 0 || res.ReleaseVersion != pin.Version {
					t.Fatalf("RunReadOnly() = %+v, %v; want exit 0 and version %s", res, err, pin.Version)
				}
			},
		},
		{
			name: "ExecutePlanPrepare",
			run: func(t *testing.T, executor *agent.StackKitExecutor, pin stackkitrelease.Pin, hostRoot string) {
				res := executor.Execute(context.Background(), &agentpb.StackKitCommand{
					CommandId:        "cmd-plan-self-heal",
					Operation:        agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN,
					WorkingDirectory: filepath.Join(hostRoot, "missing-workspace"),
					Release: &agentpb.StackKitReleasePin{
						Version: pin.Version, PlatformOs: pin.Platform.OS, PlatformArch: pin.Platform.Arch,
						ArchiveSha256: pin.ArchiveSHA256, ReleaseIndexSha256: pin.IndexSHA256,
					},
				})
				if strings.Contains(res.GetStderr(), "unsupported StackKits release pin schema") {
					t.Fatalf("Execute() failed on unmigrated pin schema: %s", res.GetStderr())
				}
			},
		},
		{
			name: "MigrateInstalledPublicPin",
			run: func(t *testing.T, executor *agent.StackKitExecutor, _ stackkitrelease.Pin, _ string) {
				if err := executor.MigrateInstalledPublicPin(context.Background()); err != nil {
					t.Fatalf("MigrateInstalledPublicPin() = %v", err)
				}
			},
		},
	} {
		t.Run(entry.name, func(t *testing.T) {
			var pin stackkitrelease.Pin
			executor, pinPath, _ := setupPreRenameHost(t, binary, func(pinPath string) []byte {
				pin = basePin(pinPath)
				return marshalLegacyPin(t, pin)
			})
			entry.run(t, executor, pin, executor.RuntimeRoot())
			pin.SchemaVersion = stackkitrelease.PinSchemaVersion
			stored, err := stackkitrelease.LoadPin(pinPath)
			if err != nil || stored != pin {
				t.Fatalf("migrated pin = %+v, %v; want %+v", stored, err, pin)
			}
		})
	}

	// Missing pin file on a fresh host is a no-op for MigrateInstalledPublicPin.
	freshPin := filepath.Join(t.TempDir(), "app", ".stackkit", "stackkits-release-pin.json")
	freshExec := agent.NewStackKitExecutorFromConfig(freshPin, filepath.Join(t.TempDir(), "cache"))
	if err := freshExec.MigrateInstalledPublicPin(context.Background()); err != nil {
		t.Fatalf("missing pin MigrateInstalledPublicPin() = %v", err)
	}

	// Malformed, corrupt, unknown, and candidate-carrying pins fail closed without modification.
	for _, bad := range []struct {
		name string
		raw  []byte
	}{
		{name: "malformed json", raw: []byte(`{"schemaVersion":"techstack.stackkit-release-pin/v2"`)},
		{name: "trailing json", raw: append(marshalLegacyPin(t, basePin("/app/.stackkit/stackkits-release-pin.json")), []byte("{}")...)},
		{name: "unknown schema", raw: []byte(`{"schemaVersion":"unknown.stackkit-release-pin/v2","kit":"basement-kit","version":"v0.49.19","platform":{"os":"linux","arch":"amd64"},"archiveSha256":"` + strings.Repeat("a", 64) + `","indexSha256":"` + strings.Repeat("b", 64) + `","binarySha256":"` + fmt.Sprintf("%x", sha256.Sum256(binary)) + `","binaryPath":"/app/.stackkit/bin/stackkit"}`)},
		{name: "legacy pin with candidate provenance", raw: marshalLegacyPin(t, func() stackkitrelease.Pin {
			p := basePin("/app/.stackkit/stackkits-release-pin.json")
			p.Candidate = &guardrelease.PreviewCandidateProvenance{SchemaVersion: "stackkits.preview-candidate-provenance/v1", IndexSHA256: p.IndexSHA256}
			return p
		}())},
	} {
		t.Run("fail_closed_"+bad.name, func(t *testing.T) {
			executor, pinPath, hostRoot := setupPreRenameHost(t, binary, func(string) []byte { return bad.raw })
			if err := executor.MigrateInstalledPublicPin(context.Background()); err == nil {
				t.Fatal("MigrateInstalledPublicPin() admitted invalid pin")
			}
			if _, err := executor.ReleasePin(); err == nil {
				t.Fatal("ReleasePin() admitted invalid pin")
			}
			if err := executor.Validate(); err == nil {
				t.Fatal("Validate() admitted invalid pin")
			}
			bundlePin := basePin(pinPath)
			bundlePin.SchemaVersion = stackkitrelease.PinSchemaVersion
			bundlePath, digest := writeReenrollRuntimeBundle(t, hostRoot, bundlePin, binary)
			if _, err := executor.InstallRuntimeBundle(bundlePath, digest); err == nil {
				t.Fatal("InstallRuntimeBundle() succeeded over invalid pin")
			}
			if after, err := os.ReadFile(pinPath); err != nil || !bytes.Equal(after, bad.raw) {
				t.Fatalf("refused pin was modified: %v", err)
			}
		})
	}

	script := guardReenrollScript("https://homelab.example.test")
	if !strings.Contains(script, "/app/.stackkit/stackkits-release-pin.json") || !strings.Contains(script, guardBinaryPath+" guard-executor migrate-stackkit-pin") {
		t.Fatalf("guardReenrollScript does not migrate pre-rename host pins:\n%s", script)
	}
}

func TestGuardReenrollOverlappingRunsClaimTheNodeOnce(t *testing.T) {
	f := newReenrollFixture(t)
	installing, release := make(chan struct{}), make(chan struct{})
	redeem := f.installWithRedemption(reenrollTarget)
	f.install = func(stdin string) (string, error) {
		close(installing)
		<-release
		return redeem(stdin)
	}
	type outcome struct {
		record GuardReenrollment
		err    error
	}
	const callers = 8
	results := make(chan outcome, callers)
	start := make(chan struct{})
	for range callers {
		go func() {
			<-start
			record, err := f.channel.ReenrollGuard(context.Background(), f.request())
			results <- outcome{record, err}
		}()
	}
	close(start)
	// Every caller but the one holding the node returns while it installs,
	// without running anything on the host.
	for range callers - 1 {
		got := <-results
		if !errors.Is(got.err, ErrGuardReenrollInProgress) || got.record.State != GuardReenrollStateRunning {
			t.Fatalf("overlapping call = %+v, %v; want running, ErrGuardReenrollInProgress", got.record, got.err)
		}
	}
	<-installing
	if f.probes.Load() != 1 || f.installs.Load() != 1 || f.issued.Load() != 1 {
		t.Fatalf("host work while claimed: probes=%d installs=%d capabilities=%d, want 1 each", f.probes.Load(), f.installs.Load(), f.issued.Load())
	}
	close(release)
	winner := <-results
	if winner.err != nil || winner.record.State != GuardReenrollStateEnrolled || winner.record.Attempt != 1 {
		t.Fatalf("holding run = %+v, %v; want enrolled attempt 1", winner.record, winner.err)
	}
	// The result released the claim: the next call runs (and finds the node current).
	f.probe.Store(probeCurrentGuard)
	next, err := f.channel.ReenrollGuard(context.Background(), f.request())
	if err != nil || next.State != GuardReenrollStateAlreadyCurrent || next.Attempt != 2 {
		t.Fatalf("call after the run = %+v, %v; want already_current attempt 2", next, err)
	}
}

func TestGuardReenrollReclaimsOnlyAClaimWhoseRunDied(t *testing.T) {
	f := newReenrollFixture(t)
	f.install = f.installWithRedemption(reenrollTarget)
	held := GuardReenrollment{
		State: GuardReenrollStateRunning, Attempt: 4, TargetVersion: reenrollTarget, Actor: "service:homelab-operations",
		StartedAt: f.now().Format(time.RFC3339), ClaimExpiresAt: f.now().Add(guardReenrollClaimTTL).Format(time.RFC3339),
	}
	server, _ := f.store.GetServerRuntime(context.Background(), reenrollTenant, runtimeidentity.LeaseServerID(reenrollLease))
	if err := f.channel.recordServerMetadata(context.Background(), *server, guardReenrollmentSource, GuardReenrollmentMetadataKey, held.metadataValue()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.channel.ReenrollGuard(context.Background(), f.request()); !errors.Is(err, ErrGuardReenrollInProgress) || f.probes.Load() != 0 {
		t.Fatalf("live claim: err=%v probes=%d; want ErrGuardReenrollInProgress and no host work", err, f.probes.Load())
	}
	f.advance(guardReenrollClaimTTL)
	record, err := f.channel.ReenrollGuard(context.Background(), f.request())
	if err != nil || record.State != GuardReenrollStateEnrolled || record.Attempt != 5 {
		t.Fatalf("expired claim = %+v, %v; want enrolled attempt 5", record, err)
	}
}

func TestGuardReenrollAlreadyCurrentComesFromTheNode(t *testing.T) {
	t.Run("current node with a fresh heartbeat of its bound identity", func(t *testing.T) {
		f := newReenrollFixture(t)
		f.probe.Store(probeCurrentGuard)
		f.heartbeat(f.now().Add(-30*time.Second), reenrollTarget)
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if err != nil || record.State != GuardReenrollStateAlreadyCurrent || record.AfterVersion != reenrollTarget {
			t.Fatalf("got %+v, %v; want already_current", record, err)
		}
		if f.installs.Load() != 0 || f.issued.Load() != 0 {
			t.Fatalf("already_current touched the node: installs=%d capabilities=%d", f.installs.Load(), f.issued.Load())
		}
		if stored := f.stored(); stored.State != GuardReenrollStateAlreadyCurrent || stored.claimHeld(f.now()) {
			t.Fatalf("stored record = %+v; want already_current, claim released", stored)
		}
	})
	t.Run("connected server row over a stopped Guard is not current", func(t *testing.T) {
		f := newReenrollFixture(t)
		f.probe.Store(probeStoppedGuard)
		f.heartbeat(f.now().Add(-30*time.Second), reenrollTarget)
		f.install = f.installWithRedemption(reenrollTarget)
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if err != nil || record.State != GuardReenrollStateEnrolled || f.installs.Load() != 1 {
			t.Fatalf("got %+v, %v, installs=%d; want a re-enrollment, enrolled", record, err, f.installs.Load())
		}
	})
	t.Run("current binary without a fresh heartbeat is not current", func(t *testing.T) {
		f := newReenrollFixture(t)
		f.probe.Store(probeCurrentGuard)
		f.heartbeat(f.now().Add(-guardReenrollFreshHeartbeat-time.Minute), reenrollTarget)
		f.install = f.installWithRedemption(reenrollTarget)
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if err != nil || record.State != GuardReenrollStateEnrolled || f.installs.Load() != 1 {
			t.Fatalf("got %+v, %v, installs=%d; want a re-enrollment, enrolled", record, err, f.installs.Load())
		}
	})
}

type inactiveLeaseTarget struct{}

func (inactiveLeaseTarget) ResolveManagedRuntimeTarget(context.Context, jobs.ManagedRuntimeTargetRequest) (*jobs.ManagedRuntimeTarget, error) {
	return nil, fmt.Errorf("resolve lease: %w", monthlyruntime.ErrExecutionAuthorityInactive)
}

// A lease past its provider-control validity is refused as lease_not_active,
// not reported as missing channel custody, and nothing reaches the node.
func TestGuardReenrollRefusesALeaseOutsideProviderControl(t *testing.T) {
	f := newReenrollFixture(t)
	f.channel.Targets = inactiveLeaseTarget{}
	record, err := f.channel.ReenrollGuard(context.Background(), f.request())
	if !errors.Is(err, ErrGuardReenrollRefused) || errors.Is(err, monthlyruntime.ErrNodeChannelUnavailable) {
		t.Fatalf("err = %v; want ErrGuardReenrollRefused only", err)
	}
	if record.State != GuardReenrollStateFailed || record.Reason != "lease_not_active" {
		t.Fatalf("record = %+v; want failed, lease_not_active", record)
	}
	if f.probes.Load() != 0 || f.installs.Load() != 0 || f.issued.Load() != 0 {
		t.Fatalf("refused run touched the node: probes=%d installs=%d capabilities=%d", f.probes.Load(), f.installs.Load(), f.issued.Load())
	}
	if stored := f.stored(); stored.State != GuardReenrollStateFailed || stored.claimHeld(f.now()) {
		t.Fatalf("stored record = %+v; want failed, claim released", stored)
	}
}

func TestGuardReenrollEnrolledNeedsTheNewIdentitysHeartbeat(t *testing.T) {
	t.Run("first key-bound heartbeat at the target version", func(t *testing.T) {
		f := newReenrollFixture(t)
		f.install = f.installWithRedemption(reenrollTarget)
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if err != nil || record.State != GuardReenrollStateEnrolled || record.IdentityEpoch != 2 || record.HeartbeatAt == "" {
			t.Fatalf("got %+v, %v; want enrolled at identity epoch 2 with the heartbeat time", record, err)
		}
		if stored := f.stored(); stored.State != GuardReenrollStateEnrolled || stored.AfterVersion != reenrollTarget {
			t.Fatalf("stored record = %+v; want enrolled at the target", stored)
		}
	})
	t.Run("installer succeeds but no heartbeat arrives", func(t *testing.T) {
		f := newReenrollFixture(t)
		// The old Guard's last heartbeat before the run proves nothing.
		f.heartbeat(f.now().Add(-10*time.Second), "0.49.19")
		f.install = func(string) (string, error) { return installedCurrent, nil }
		started := f.now()
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if !errors.Is(err, ErrGuardReenrollUnconfirmed) || record.State != GuardReenrollStateUnconfirmed || record.Reason != "heartbeat_not_observed" {
			t.Fatalf("got %+v, %v; want installed_unconfirmed heartbeat_not_observed", record, err)
		}
		waited := f.now().Sub(started)
		if waited < guardReenrollProofWindow || waited > guardReenrollProofWindow+guardReenrollProofPoll {
			t.Fatalf("waited %s; want the stated bound %s", waited, guardReenrollProofWindow)
		}
		if stored := f.stored(); stored.State != GuardReenrollStateUnconfirmed || stored.claimHeld(f.now()) {
			t.Fatalf("stored record = %+v; want installed_unconfirmed, claim released", stored)
		}
	})
	t.Run("heartbeat of the new identity at another version", func(t *testing.T) {
		f := newReenrollFixture(t)
		f.install = f.installWithRedemption("0.50.0")
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if !errors.Is(err, ErrGuardReenrollUnconfirmed) || record.State != GuardReenrollStateUnconfirmed {
			t.Fatalf("got %+v, %v; want installed_unconfirmed", record, err)
		}
	})
	t.Run("installed binary at another version", func(t *testing.T) {
		f := newReenrollFixture(t)
		f.install = func(string) (string, error) {
			return strings.Replace(installedCurrent, "guard_version=0.50.1", "guard_version=0.50.0", 1), nil
		}
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if !errors.Is(err, ErrGuardReenrollUnconfirmed) || record.Reason != "installed_version_differs" {
			t.Fatalf("got %+v, %v; want installed_unconfirmed installed_version_differs", record, err)
		}
	})
	t.Run("installer failure is failed, not enrolled", func(t *testing.T) {
		f := newReenrollFixture(t)
		record, err := f.channel.ReenrollGuard(context.Background(), f.request())
		if err == nil || record.State != GuardReenrollStateFailed || record.Reason != "installer_failed" {
			t.Fatalf("got %+v, %v; want failed installer_failed", record, err)
		}
	})
}

// I02: a re-enrollment stops the terminal executor's socket and every running
// terminal session's instance along with the privileged executor, so no
// session of the old identity survives the new pairing.
func TestGuardReenrollStopsTerminalSessions(t *testing.T) {
	script := guardReenrollScript("https://homelab.example.test")
	for _, want := range []string{
		"systemctl stop " + guardlayout.TerminalSocketUnit + " 2>/dev/null || true\n",
		"systemctl stop " + guardlayout.ExecutorSocketUnit + " " + guardlayout.RILKeysTimer + " ",
		"systemctl disable " + guardlayout.TerminalSocketUnit,
		"'" + guardlayout.TerminalInstancePrefix + "*.service'",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("the re-enrollment script lacks %q", want)
		}
	}
}
