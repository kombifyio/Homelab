package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func TestMemoryWorkerCredentialCASSurvivesStaleHeartbeatAndGuardSatellite(t *testing.T) {
	t.Parallel()

	store := NewMemoryStore()
	now := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)
	store.SetNow(func() time.Time { return now })
	initial := WorkerCredentialState{
		TokenSHA256:       digestCharacter("a"),
		IdempotencySHA256: digestCharacter("b"),
		RequestSHA256:     digestCharacter("c"),
		Generation:        1,
	}
	resources := workerCredentialResources(initial)
	resources["observation"] = "initial"
	if _, err := store.UpsertWorkerHeartbeat(t.Context(), Worker{
		ID: "runtime-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
		Resources: resources,
	}); err != nil {
		t.Fatal(err)
	}
	next := WorkerCredentialState{
		TokenSHA256:       digestCharacter("d"),
		IdempotencySHA256: digestCharacter("e"),
		RequestSHA256:     digestCharacter("f"),
		Generation:        2,
	}
	if _, err := store.CompareAndSwapWorkerCredential(t.Context(), WorkerCredentialCAS{
		TenantID: "tenant-1", WorkerID: "runtime-1", Expected: initial, Next: next,
	}); err != nil {
		t.Fatal(err)
	}

	staleResources := workerCredentialResources(initial)
	staleResources["observation"] = "heartbeat"
	if _, err := store.UpsertWorkerHeartbeat(t.Context(), Worker{
		ID: "runtime-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
		Resources: staleResources,
	}); err != nil {
		t.Fatal(err)
	}
	assertMemoryWorkerCredentialState(t, store, next, "heartbeat")

	store.mu.Lock()
	store.servers["server-1"] = ServerRuntime{
		ID: "server-1", TenantID: "tenant-1", Generation: 1,
		SourceAuthority: ServerEventAuthorityGuard, SourceID: "runtime-1",
		SourceEpoch: "epoch-1", SourceSequence: 1, SourceObservedAt: &now,
		InventoryRevision: 1, LifecycleState: "active",
	}
	store.mu.Unlock()
	staleResources["observation"] = "guard"
	result, err := store.ApplyGuardInventorySatellites(t.Context(), GuardInventorySatelliteProjection{
		TenantID: "tenant-1", ServerID: "server-1", Generation: 1,
		SourceID: "runtime-1", SourceEpoch: "epoch-1", SourceSequence: 1,
		SourceObservedAt: now, InventoryRevision: 1,
		Worker: Worker{
			ID: "runtime-1", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Resources: staleResources,
		},
		RILServer: RILServer{
			ID: "server-1", TenantID: "tenant-1", Status: "healthy", LastSeenAt: &now,
		},
	})
	if err != nil || result == nil || !result.Applied {
		t.Fatalf("apply Guard satellites: result=%+v err=%v", result, err)
	}
	assertMemoryWorkerCredentialState(t, store, next, "guard")
}

func TestPostgresWorkerCredentialCASUsesOneTenantWorkerUpdate(t *testing.T) {
	t.Parallel()

	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewPostgresStore(db)
	now := time.Date(2026, 7, 23, 12, 0, 0, 0, time.UTC)
	expected := WorkerCredentialState{
		TokenSHA256:       digestCharacter("a"),
		IdempotencySHA256: digestCharacter("b"),
		RequestSHA256:     digestCharacter("c"),
		Generation:        1,
	}
	next := WorkerCredentialState{
		TokenSHA256:       digestCharacter("d"),
		IdempotencySHA256: digestCharacter("e"),
		RequestSHA256:     digestCharacter("f"),
		Generation:        2,
	}

	mock.ExpectBegin()
	expectTenantGUC(mock, "tenant-1")
	mock.ExpectQuery(
		"(?s)"+regexp.QuoteMeta("UPDATE workers")+".*"+
			regexp.QuoteMeta("WHERE tenant_id = $1 AND id = $2")+".*"+
			regexp.QuoteMeta("resources_json->>'credential_generation'")+".*"+
			regexp.QuoteMeta("resources_json->>'agent_token_sha256'")+".*"+
			regexp.QuoteMeta("resources_json->>'enrollment_idempotency_sha256'")+".*"+
			regexp.QuoteMeta("resources_json->>'enrollment_request_sha256'"),
	).WithArgs(
		"tenant-1", "runtime-1", "1", expected.TokenSHA256,
		expected.IdempotencySHA256, expected.RequestSHA256, sqlmock.AnyArg(),
	).WillReturnRows(workerRows().AddRow(
		"runtime-1", "tenant-1", nil, "stack-1", "node-1", nil,
		"ubuntu", "amd64", nil, "connected", true, now, now,
		4, 8192, 100, nil, false, false, "27", "runtime", "local",
		`{}`, "owner-1", `{"server_id":"server-1"}`,
		`{"agent_token_sha256":"`+next.TokenSHA256+`","enrollment_idempotency_sha256":"`+next.IdempotencySHA256+`","enrollment_request_sha256":"`+next.RequestSHA256+`","credential_generation":2}`,
		now, now,
	))
	mock.ExpectCommit()

	worker, err := store.CompareAndSwapWorkerCredential(context.Background(), WorkerCredentialCAS{
		TenantID: "tenant-1", WorkerID: "runtime-1", Expected: expected, Next: next,
	})
	if err != nil {
		t.Fatalf("CompareAndSwapWorkerCredential: %v", err)
	}
	state, err := WorkerCredentialStateFromWorker(*worker)
	if err != nil || !workerCredentialStateEqual(state, next) {
		t.Fatalf("returned state = %+v err=%v", state, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func assertMemoryWorkerCredentialState(
	t *testing.T,
	store *MemoryStore,
	want WorkerCredentialState,
	wantObservation string,
) {
	t.Helper()
	worker, err := store.GetWorker(t.Context(), "tenant-1", "runtime-1")
	if err != nil {
		t.Fatal(err)
	}
	got, err := WorkerCredentialStateFromWorker(*worker)
	if err != nil || !workerCredentialStateEqual(got, want) {
		t.Fatalf("credential state = %+v want=%+v err=%v", got, want, err)
	}
	if worker.Resources["observation"] != wantObservation {
		t.Fatalf("ordinary resources were not updated: %#v", worker.Resources)
	}
}

func digestCharacter(character string) string {
	out := ""
	for len(out) < 64 {
		out += character
	}
	return out
}

// Generation 0 carries command authority only for a key-bound Guard that last
// proved its bound host key; unreadable state never does (kombify-StackKits-4czp).
func TestCommandAuthorityGenerationAdmitsGenerationZeroOnlyWithBoundHostKey(t *testing.T) {
	worker := func(binding string, generation any) Worker {
		resources := map[string]any{}
		if generation != nil {
			resources[WorkerCredentialGenerationResourceKey] = generation
		}
		return Worker{ID: "w", TenantID: "t", Capabilities: map[string]any{"identity_binding": binding}, Resources: resources}
	}
	identity := func(state string) func() (*WorkerIdentity, error) {
		return func() (*WorkerIdentity, error) {
			return &WorkerIdentity{TenantID: "t", WorkerID: "w", State: state}, nil
		}
	}
	foreign := func() (*WorkerIdentity, error) {
		return &WorkerIdentity{TenantID: "other", WorkerID: "w", State: WorkerIdentityBound}, nil
	}
	for _, tc := range []struct {
		name     string
		worker   Worker
		identity func() (*WorkerIdentity, error)
		want     int64
		admitted bool
	}{
		{"key-bound, never rotated", worker(IdentityBindingHostKey, nil), identity(WorkerIdentityBound), 0, true},
		{"key-bound, explicit zero", worker(IdentityBindingHostKey, "0"), identity(WorkerIdentityBound), 0, true},
		{"legacy bearer at zero", worker(IdentityBindingLegacyBearer, nil), identity(WorkerIdentityBound), 0, false},
		{"revoked identity", worker(IdentityBindingHostKey, nil), identity(WorkerIdentityRevoked), 0, false},
		{"upgrade pending", worker(IdentityBindingHostKey, nil), identity(WorkerIdentityUpgradePending), 0, false},
		{"unconfirmed key", worker(IdentityBindingHostKey, nil), identity(WorkerIdentityIssuedUnconfirmed), 0, false},
		{"identity of another tenant", worker(IdentityBindingHostKey, nil), foreign, 0, false},
		{"no identity reader", worker(IdentityBindingHostKey, nil), nil, 0, false},
		{"opaque credential", worker(IdentityBindingLegacyBearer, 3), nil, 3, true},
		{"unreadable state", worker(IdentityBindingHostKey, -1), identity(WorkerIdentityBound), -1, false},
	} {
		generation, admitted := CommandAuthorityGeneration(tc.worker, tc.identity)
		if generation != tc.want || admitted != tc.admitted {
			t.Errorf("%s: got (%d, %v), want (%d, %v)", tc.name, generation, admitted, tc.want, tc.admitted)
		}
	}
}

func TestAutomaticUpdateCredentialGenerationDistinguishesFirstGenFromCorruptedRotation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		resources map[string]any
		wantGen   int64
		wantOK    bool
	}{
		{"first-gen pairing host (absent generation + agent_token_sha256)", map[string]any{WorkerCredentialTokenSHA256ResourceKey: digestCharacter("a")}, 0, true},
		{"first-gen empty resources", map[string]any{}, 0, true},
		{"first-gen explicit zero", map[string]any{WorkerCredentialGenerationResourceKey: 0, WorkerCredentialTokenSHA256ResourceKey: digestCharacter("a")}, 0, true},
		{"rotated generation 1 with full CAS metadata", map[string]any{
			WorkerCredentialGenerationResourceKey:        1,
			WorkerCredentialTokenSHA256ResourceKey:       digestCharacter("a"),
			WorkerCredentialRequestSHA256ResourceKey:     digestCharacter("b"),
			WorkerCredentialIdempotencySHA256ResourceKey: digestCharacter("c"),
		}, 1, true},
		{"corrupted rotation: request digest without generation", map[string]any{WorkerCredentialRequestSHA256ResourceKey: digestCharacter("b")}, -1, false},
		{"corrupted rotation: empty request digest key without generation", map[string]any{WorkerCredentialRequestSHA256ResourceKey: ""}, -1, false},
		{"corrupted rotation: idempotency digest without generation", map[string]any{WorkerCredentialIdempotencySHA256ResourceKey: digestCharacter("c")}, -1, false},
		{"corrupted rotation: explicit zero with request digest", map[string]any{WorkerCredentialGenerationResourceKey: 0, WorkerCredentialRequestSHA256ResourceKey: digestCharacter("b")}, -1, false},
		{"malformed generation string", map[string]any{WorkerCredentialGenerationResourceKey: "bad"}, -1, false},
		{"negative generation", map[string]any{WorkerCredentialGenerationResourceKey: -1}, -1, false},
	} {
		gen, ok := AutomaticUpdateCredentialGeneration(Worker{ID: "w", TenantID: "t", Resources: tc.resources})
		if gen != tc.wantGen || ok != tc.wantOK {
			t.Errorf("%s: got (%d, %v), want (%d, %v)", tc.name, gen, ok, tc.wantGen, tc.wantOK)
		}
	}
}

func TestCurrentUpdateSupportRequalificationAndRejection(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 19, 3, 0, 0, 0, time.UTC)
	applied := &agentpb.StackKitReleasePin{
		Version:            "v0.64.15",
		PlatformOs:         "linux",
		PlatformArch:       "amd64",
		ArchiveSha256:      digestCharacter("1"),
		ReleaseIndexSha256: digestCharacter("2"),
	}
	makeRaw := func(gen *int64, server, host string, observedAt time.Time, proof stackkitcommand.InstalledUpdateSupport) []byte {
		payload := map[string]any{
			"schema":      "homelab.guard-update-support/v1",
			"server":      server,
			"host":        host,
			"observed_at": observedAt,
			"proof":       proof,
		}
		if gen != nil {
			payload["generation"] = *gen
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	gen0 := int64(0)
	gen1 := int64(1)
	upgradedProof := stackkitcommand.InstalledUpdateSupport{
		GuardVersion:       "v0.60.2",
		Version:            "v0.64.16",
		PlatformOS:         "linux",
		PlatformArch:       "amd64",
		ArchiveSHA256:      digestCharacter("3"),
		ReleaseIndexSHA256: digestCharacter("4"),
		MeasuredAt:         now.Add(-15 * time.Second),
	}

	// Valid signed runtime upgrade on first-generation host (generation 0).
	rt, err := currentUpdateSupport(makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), upgradedProof), "srv-1", "thumb-1", "0", now.Add(-5*time.Second), now, applied)
	if err != nil {
		t.Fatalf("valid upgrade on gen 0 rejected: %v", err)
	}
	if rt.generation != 0 || rt.guard != "v0.60.2" || rt.pin.Version != "v0.64.16" || rt.pin.ArchiveSha256 != digestCharacter("3") {
		t.Fatalf("unexpected runtime: %+v", rt)
	}

	// Valid same release (exact match to original Apply).
	sameProof := stackkitcommand.InstalledUpdateSupport{
		GuardVersion: "v0.60.1", Version: applied.Version, PlatformOS: applied.PlatformOs, PlatformArch: applied.PlatformArch,
		ArchiveSHA256: applied.ArchiveSha256, ReleaseIndexSHA256: applied.ReleaseIndexSha256, MeasuredAt: now.Add(-15 * time.Second),
	}
	if _, err := currentUpdateSupport(makeRaw(&gen1, "srv-1", "thumb-1", now.Add(-10*time.Second), sameProof), "srv-1", "thumb-1", "1", now.Add(-5*time.Second), now, applied); err != nil {
		t.Fatalf("exact applied release on gen 1 rejected: %v", err)
	}

	// Refusal matrix: stale, downgrade, repack, arch/OS drift, identity/generation mismatch, whitespace bypass.
	cases := []struct {
		name      string
		raw       []byte
		genText   string
		heartbeat time.Time
	}{
		{"missing generation field in proof", makeRaw(nil, "srv-1", "thumb-1", now.Add(-10*time.Second), upgradedProof), "0", now.Add(-5 * time.Second)},
		{"mismatched generation (rotated host vs gen 0 proof)", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), upgradedProof), "1", now.Add(-5 * time.Second)},
		{"non-canonical generation text 00", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), upgradedProof), "00", now.Add(-5 * time.Second)},
		{"malformed generation text", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), upgradedProof), "abc", now.Add(-5 * time.Second)},
		{"rotated host key thumbprint mismatch", makeRaw(&gen0, "srv-1", "thumb-old", now.Add(-10*time.Second), upgradedProof), "0", now.Add(-5 * time.Second)},
		{"stale measurement past freshness window", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), func() stackkitcommand.InstalledUpdateSupport {
			p := upgradedProof
			p.MeasuredAt = now.Add(-runtimehealth.FreshHeartbeatWindow)
			return p
		}()), "0", now.Add(-5 * time.Second)},
		{"stale server heartbeat past freshness window", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), upgradedProof), "0", now.Add(-runtimehealth.FreshHeartbeatWindow)},
		{"downgrade to older release", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), func() stackkitcommand.InstalledUpdateSupport {
			p := upgradedProof
			p.Version = "v0.64.14"
			return p
		}()), "0", now.Add(-5 * time.Second)},
		{"same-version repack with new digests", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), func() stackkitcommand.InstalledUpdateSupport {
			p := upgradedProof
			p.Version = applied.Version
			return p
		}()), "0", now.Add(-5 * time.Second)},
		{"newer version reusing old archive digest", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), func() stackkitcommand.InstalledUpdateSupport {
			p := upgradedProof
			p.ArchiveSHA256 = applied.ArchiveSha256
			return p
		}()), "0", now.Add(-5 * time.Second)},
		{"newer version reusing old release index digest", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), func() stackkitcommand.InstalledUpdateSupport {
			p := upgradedProof
			p.ReleaseIndexSHA256 = applied.ReleaseIndexSha256
			return p
		}()), "0", now.Add(-5 * time.Second)},
		{"architecture mismatch", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), func() stackkitcommand.InstalledUpdateSupport {
			p := upgradedProof
			p.PlatformArch = "arm64"
			return p
		}()), "0", now.Add(-5 * time.Second)},
		{"whitespace-padded archive digest bypass attempt", makeRaw(&gen0, "srv-1", "thumb-1", now.Add(-10*time.Second), func() stackkitcommand.InstalledUpdateSupport {
			p := upgradedProof
			p.ArchiveSHA256 = applied.ArchiveSha256 + " "
			return p
		}()), "0", now.Add(-5 * time.Second)},
	}
	for _, tc := range cases {
		if _, err := currentUpdateSupport(tc.raw, "srv-1", "thumb-1", tc.genText, tc.heartbeat, now, applied); !errors.Is(err, ErrInspectionMismatch) {
			t.Errorf("%s: err = %v, want ErrInspectionMismatch", tc.name, err)
		}
	}
}
