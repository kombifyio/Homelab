package providercontrol

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

type ionosTestIdentity struct{}

func ionosTenant(tenant string) context.Context {
	return context.WithValue(context.Background(), ionosTestIdentity{}, tenant)
}

type ionosTestAuth struct{ denied bool }

func (a *ionosTestAuth) AuthorizeIONOSSharedPool(ctx context.Context, c IONOSSharedPoolCommand) error {
	if a.denied || ctx.Value(ionosTestIdentity{}) != c.Spec.Workload.TenantID {
		return errors.New("denied")
	}
	return nil
}

type ionosTestCustody struct {
	mu      sync.Mutex
	records map[string]IONOSSharedPoolRecord
	failPut bool
}

func (s *ionosTestCustody) WithNode(ctx context.Context, _ string, fn func(IONOSSharedPoolLockedCustody) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return fn(s)
}
func (s *ionosTestCustody) Records(context.Context) ([]IONOSSharedPoolRecord, error) {
	var out []IONOSSharedPoolRecord
	for _, v := range s.records {
		out = append(out, v)
	}
	return out, nil
}
func (s *ionosTestCustody) Put(_ context.Context, r IONOSSharedPoolRecord) error {
	if s.failPut {
		return errors.New("durability failed")
	}
	s.records[r.Spec.Workload.Handle] = r
	return nil
}

type ionosTestR2 struct {
	manifests map[string]IONOSSharedPoolBackupManifest
	deny      bool
}

func (b *ionosTestR2) VerifyIONOSSharedPoolBackup(_ context.Context, m IONOSSharedPoolBackupManifest) error {
	if b.deny || b.manifests[m.Key] != m {
		return errors.New("R2 object or authenticated manifest mismatch")
	}
	return nil
}

type ionosTestRuntime struct {
	objects                                                                           map[string]IONOSSharedPoolObservation
	r2                                                                                *ionosTestR2
	calls                                                                             []IONOSSharedPoolCommand
	foreignBackupKey                                                                  string
	failProvision, keepAfterDelete, leaveVolume, wrongOwner, wrongSpec, emptyEvidence bool
}

func (r *ionosTestRuntime) Execute(_ context.Context, c IONOSSharedPoolCommand) (IONOSSharedPoolObservation, error) {
	r.calls = append(r.calls, c)
	h := c.Spec.Workload.Handle
	o, ok := r.objects[h]
	if ok && o.Spec != c.Spec {
		return IONOSSharedPoolObservation{}, errors.New("agent ownership conflict")
	}
	if !ok {
		o = IONOSSharedPoolObservation{Spec: c.Spec, State: "absent", EvidenceRef: "agent/exact-readback", IsolationRemoved: true}
	}
	switch c.Action {
	case IONOSPoolProvision:
		if !ok {
			o.State = "stopped"
			o.IsolationRemoved = false
			r.objects[h] = o
		}
		if r.failProvision {
			return IONOSSharedPoolObservation{}, errors.New("response lost after create")
		}
	case IONOSPoolStart:
		o.State = "running"
		r.objects[h] = o
	case IONOSPoolStop, IONOSPoolRestore:
		o.State = "stopped"
		r.objects[h] = o
	case IONOSPoolBackup:
		key := c.Spec.VolumePrefix + "backups/snapshot"
		if r.foreignBackupKey != "" {
			key = r.foreignBackupKey
		}
		m := IONOSSharedPoolBackupManifest{Store: "r2", Bucket: "tenant-backups", Key: key, Version: "r2-version-1", SHA256: strings.Repeat("a", 64), SizeBytes: 128, Spec: c.Spec}
		r.r2.manifests[m.Key] = m
		o.Backup = &m
	case IONOSPoolDecommission:
		if !r.keepAfterDelete {
			o.State = "absent"
			o.IsolationRemoved = !r.leaveVolume
			r.objects[h] = o
		}
	}
	if r.wrongOwner {
		o.Spec.Workload.TenantID = "other-tenant"
	}
	if r.wrongSpec {
		o.Spec.NetworkNamespace = "host"
	}
	if r.emptyEvidence {
		o.EvidenceRef = ""
	}
	return o, nil
}
func ionosNode() IONOSSharedPoolNode {
	return IONOSSharedPoolNode{ID: "fra-worker-1", Location: "de/fra/2", MemoryMB: 32768, ReservedMemoryMB: 2048, Slots: 30}
}
func ionosWork(tenant, handle string) IONOSSharedPoolWorkload {
	return IONOSSharedPoolWorkload{TenantID: tenant, Handle: handle, Location: "de/fra/2", Image: "curated/vaultwarden@sha256:approved", MemoryMB: 512, Runtime: "gvisor"}
}
func ionosFixture(t *testing.T, n IONOSSharedPoolNode) (*IONOSSharedPoolAdapter, *ionosTestRuntime, *ionosTestCustody, *ionosTestAuth) {
	t.Helper()
	b := &ionosTestR2{manifests: map[string]IONOSSharedPoolBackupManifest{}}
	r := &ionosTestRuntime{objects: map[string]IONOSSharedPoolObservation{}, r2: b}
	s := &ionosTestCustody{records: map[string]IONOSSharedPoolRecord{}}
	auth := &ionosTestAuth{}
	a, err := NewIONOSSharedPoolAdapter(n, r, s, auth, b)
	if err != nil {
		t.Fatal(err)
	}
	return a, r, s, auth
}
func ionosRefused(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *IONOSSharedPoolRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("want %s refusal, got %v", code, err)
	}
}
func ionosProvision(t *testing.T, a *IONOSSharedPoolAdapter, w IONOSSharedPoolWorkload) IONOSSharedPoolObservation {
	t.Helper()
	o, err := a.Provision(ionosTenant(w.TenantID), w)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestIONOSSharedPoolTenantIsolationLifecycleAndR2(t *testing.T) {
	a, r, _, auth := ionosFixture(t, ionosNode())
	alice := ionosProvision(t, a, ionosWork("tenant-a", "alice"))
	bob := ionosProvision(t, a, ionosWork("tenant-b", "bob"))
	if alice.Spec.Schema == bob.Spec.Schema || alice.Spec.VolumePrefix == bob.Spec.VolumePrefix || alice.Spec.NetworkNamespace == bob.Spec.NetworkNamespace || alice.Spec.TenantLabel == bob.Spec.TenantLabel {
		t.Fatal("shared tenant isolation")
	}
	// Same tenant, separate app: deleting one must not remove another's schema.
	alice2 := ionosProvision(t, a, ionosWork("tenant-a", "alice-two"))
	if alice.Spec.Schema == alice2.Spec.Schema {
		t.Fatal("shared workload schema")
	}
	ops := []struct {
		name string
		fn   func(context.Context, string, string) (IONOSSharedPoolObservation, error)
	}{{"start", a.Start}, {"stop", a.Stop}, {"observe", a.Observe}, {"backup", a.Backup}, {"decommission", a.Decommission}}
	for _, op := range ops {
		t.Run("cross-tenant-"+op.name, func(t *testing.T) {
			before := len(r.calls)
			_, err := op.fn(ionosTenant("tenant-a"), "tenant-a", "bob")
			ionosRefused(t, err, "ownership_refused")
			_, err = op.fn(ionosTenant("tenant-a"), "tenant-b", "bob")
			ionosRefused(t, err, "authorization_refused")
			if len(r.calls) != before {
				t.Fatal("cross-tenant agent access")
			}
		})
	}
	_, err := a.Provision(ionosTenant("tenant-a"), ionosWork("tenant-a", "bob"))
	ionosRefused(t, err, "ownership_refused")
	started, err := a.Start(ionosTenant("tenant-a"), "tenant-a", "alice")
	if err != nil || started.State != "running" {
		t.Fatal(started, err)
	}
	// Idempotent provision preserves a running generation and does not duplicate capacity.
	replay := ionosProvision(t, a, ionosWork("tenant-a", "alice"))
	if replay.State != "running" {
		t.Fatal(replay)
	}
	stopped, err := a.Stop(ionosTenant("tenant-a"), "tenant-a", "alice")
	if err != nil || stopped.State != "stopped" {
		t.Fatal(stopped, err)
	}
	backup, err := a.Backup(ionosTenant("tenant-a"), "tenant-a", "alice")
	if err != nil || backup.Backup == nil {
		t.Fatal(backup, err)
	}
	before := len(r.calls)
	_, err = a.Restore(ionosTenant("tenant-b"), "tenant-b", "bob", *backup.Backup)
	ionosRefused(t, err, "backup_refused")
	_, err = a.Restore(ionosTenant("tenant-a"), "tenant-a", "alice-two", *backup.Backup)
	ionosRefused(t, err, "backup_refused")
	_, err = a.Restore(ionosTenant("tenant-a"), "tenant-a", "bob", *backup.Backup)
	ionosRefused(t, err, "ownership_refused")
	if len(r.calls) != before {
		t.Fatal("cross-handle restore reached agent")
	}
	restored, err := a.Restore(ionosTenant("tenant-a"), "tenant-a", "alice", *backup.Backup)
	if err != nil || restored.State != "stopped" {
		t.Fatal(restored, err)
	}
	mutations := []struct {
		name           string
		registerInFake bool
		mutate         func(*IONOSSharedPoolBackupManifest)
	}{
		{"foreign-store", false, func(m *IONOSSharedPoolBackupManifest) { m.Store = "s3" }},
		{"empty-bucket", true, func(m *IONOSSharedPoolBackupManifest) { m.Bucket = "" }},
		{"invalid-sha256", false, func(m *IONOSSharedPoolBackupManifest) { m.SHA256 = "invalid" }},
		{"other-version", false, func(m *IONOSSharedPoolBackupManifest) { m.Version = "other" }},
		{"foreign-prefix-key", true, func(m *IONOSSharedPoolBackupManifest) { m.Key = bob.Spec.VolumePrefix + "backups/snapshot" }},
		{"dotdot-key", true, func(m *IONOSSharedPoolBackupManifest) { m.Key += "/../other" }},
		{"backslash-key", true, func(m *IONOSSharedPoolBackupManifest) { m.Key += `\other` }},
		{"nul-key", true, func(m *IONOSSharedPoolBackupManifest) { m.Key += "\x00other" }},
		{"zero-size", false, func(m *IONOSSharedPoolBackupManifest) { m.SizeBytes = 0 }},
	}
	for _, tc := range mutations {
		t.Run("restore-rejects-"+tc.name, func(t *testing.T) {
			m := *backup.Backup
			tc.mutate(&m)
			if tc.registerInFake {
				r.r2.manifests[m.Key] = m
			}
			callsBefore := len(r.calls)
			_, err = a.Restore(ionosTenant("tenant-a"), "tenant-a", "alice", m)
			ionosRefused(t, err, "backup_refused")
			if len(r.calls) != callsBefore {
				t.Fatalf("%s reached agent unexpectedly", tc.name)
			}
		})
	}
	r.foreignBackupKey = bob.Spec.VolumePrefix + "backups/forged"
	_, err = a.Backup(ionosTenant("tenant-a"), "tenant-a", "alice")
	ionosRefused(t, err, "backup_refused")
	r.foreignBackupKey = ""
	r.r2.deny = true
	_, err = a.Backup(ionosTenant("tenant-a"), "tenant-a", "alice")
	ionosRefused(t, err, "backup_refused")
	auth.denied = true
	before = len(r.calls)
	_, err = a.Start(ionosTenant("tenant-a"), "tenant-a", "alice")
	ionosRefused(t, err, "authorization_refused")
	if len(r.calls) != before {
		t.Fatal("revoked authority dispatched")
	}
}
