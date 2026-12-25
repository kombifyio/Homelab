package orchestrator

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/portinventory"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet/walletfake"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// With the kombify Wallet as the source, a completed rollout saves its StackKit
// outputs there; the legacy wallet store, which is still wired, is not written.
func TestCompletedRolloutSavesStackKitOutputsInTheKombifyWalletNotTheLegacyStore(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: "stack-wallet", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "Wallet", Status: "provisioning",
	}); err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	fake := walletfake.New(t)
	fake.AllowCreate("owner-1")
	orch := New(&Config{
		Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: store,
		WalletStore: store, KombifyWallet: fake.Client(),
	}, nil)
	defer orch.Stop()

	job := &jobs.Job{
		ID: "job-wallet", Type: jobs.JobTypeDeploy, TargetID: "stack-wallet", State: jobs.JobStateCompleted,
		Payload: map[string]interface{}{stackTenantIDField: "tenant-1", stackOwnerIDField: "owner-1"},
		Result: map[string]interface{}{
			"stackkit_outputs": map[string]interface{}{
				"identity": map[string]interface{}{
					"login_gateway": map[string]interface{}{"url": "https://login.example.com"},
				},
			},
		},
	}
	orch.updateStackStatusSnapshot(job.Snapshot())

	items := fake.Items("owner-1")
	if len(items) != 1 || items[0].Scope != "project:stack-wallet" {
		t.Fatalf("Wallet items = %+v, want the login gateway output in the stack's project", items)
	}
	if rows, err := store.ListWalletItems(ctx, "tenant-1", ""); err != nil || len(rows) != 0 {
		t.Fatalf("the legacy wallet store was written: %d rows, err=%v", len(rows), err)
	}
}

func TestPendingHomeAddressCommitSwitchAndEmailRecord(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	pendingSpec := func() map[string]any {
		return map[string]any{
			"apiVersion": "kombify.io/v2alpha1",
			"kind":       "StackSpec",
			"kit":        map[string]any{"slug": "basement-kit"},
			"metadata":   map[string]any{"name": "Proxmox Home"},
			"placement":  map[string]any{"mode": "remote"},
			"network":    map[string]any{"domain": map[string]any{"base": specv2.InstallZonePreview}},
			"routes": map[string]any{
				"hub": map[string]any{"host": specv2.InstallZonePreview, "exposure": "remote"},
			},
		}
	}
	for _, id := range []string{"stack-commit", "stack-homeonly"} {
		if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
			ID: id, TenantID: "t1", OwnerSubjectID: "owner-1", Name: id, Status: "provisioning",
			Config: map[string]any{
				"stack_spec_v2":                  pendingSpec(),
				jobs.PendingHomeAddressConfigKey: true,
				"owner":                          map[string]any{"email": "initial@example.com"},
				"user_config":                    map[string]any{"domain": specv2.InstallZonePreview},
				"user_config_raw":                "domain: sh.kombify.me\n",
			},
		}); err != nil {
			t.Fatalf("CreateStack(%s): %v", id, err)
		}
	}

	orch := New(&Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: store}, nil)
	defer orch.Stop()

	// RecordPendingHomeAddressEmail updates expected owner email while pending.
	if err := orch.RecordPendingHomeAddressEmail(ctx, "t1", "owner-1", "stack-commit", "updated@example.com"); err != nil {
		t.Fatalf("RecordPendingHomeAddressEmail: %v", err)
	}
	state, err := orch.InspectPendingHomeAddress(ctx, "t1", "owner-1", "stack-commit", "")
	if err != nil || !state.Pending || state.OwnerEmail != "updated@example.com" {
		t.Fatalf("InspectPendingHomeAddress = %+v, %v", state, err)
	}

	// CommitPendingHomeAddress binds real domain, clears pending flags & stale raw config.
	updated, err := orch.CommitPendingHomeAddress(ctx, "t1", "owner-1", "stack-commit", "myhome.kombify.me", "updated@example.com")
	if err != nil {
		t.Fatalf("CommitPendingHomeAddress: %v", err)
	}
	if got := jobs.StackDomainBase(map[string]any{"stack_spec_v2": updated}); got != "myhome.kombify.me" {
		t.Fatalf("committed domain = %q, want myhome.kombify.me", got)
	}
	committedStack, err := store.GetStack(ctx, "t1", "stack-commit")
	if err != nil {
		t.Fatalf("GetStack(stack-commit): %v", err)
	}
	if _, hasPending := committedStack.Config[jobs.PendingHomeAddressConfigKey]; hasPending {
		t.Fatal("pending_home_address flag remained after commit")
	}
	if _, hasRaw := committedStack.Config["user_config_raw"]; hasRaw {
		t.Fatal("stale sh.kombify.me user_config_raw remained after commit")
	}
	// Switching a committed stack to home-only must fail with ErrConflict.
	if err := orch.SwitchPendingHomeAddressToHomeOnly(ctx, "t1", "owner-1", "stack-commit"); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("SwitchPendingHomeAddressToHomeOnly on committed stack = %v, want ErrConflict", err)
	}

	// SwitchPendingHomeAddressToHomeOnly converts to lab.home and records marker for idempotent wizard retry.
	if err := orch.SwitchPendingHomeAddressToHomeOnly(ctx, "t1", "owner-1", "stack-homeonly"); err != nil {
		t.Fatalf("SwitchPendingHomeAddressToHomeOnly: %v", err)
	}
	homeOnlyStack, err := store.GetStack(ctx, "t1", "stack-homeonly")
	if err != nil {
		t.Fatalf("GetStack(stack-homeonly): %v", err)
	}
	if got := jobs.StackDomainBase(homeOnlyStack.Config); got != "lab.home" {
		t.Fatalf("home-only domain = %q, want lab.home", got)
	}
	if homeOnlyStack.Config[jobs.PendingHomeAddressHomeOnlyConfigKey] != true {
		t.Fatal("pending_home_address_home_only marker missing after switch")
	}
	if err := orch.SwitchPendingHomeAddressToHomeOnly(ctx, "t1", "owner-1", "stack-homeonly"); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("second SwitchPendingHomeAddressToHomeOnly = %v, want ErrConflict", err)
	}
}

func TestWaitingHomeAddressRestartRecoveryAndAbandon(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	pastResume := now.Add(-10 * time.Minute).Format(time.RFC3339Nano)

	waitingJob := controlplane.Job{
		ID:       "job-wait-home",
		TenantID: "t1",
		StackID:  "stack-1",
		Type:     persistentJobTypeProvision,
		State:    persistentStatePending,
		Result: map[string]any{
			"lease_id":      "lease-1",
			"operation_id":  "op-1",
			"runtime_phase": jobs.RuntimePhaseAwaitingHomeAddress,
			"job_wait": map[string]any{
				"state":          string(jobs.JobStateWaiting),
				"reason":         jobs.WaitReasonHomeAddressConfirmation,
				"next_resume_at": pastResume,
			},
		},
	}
	if !isHostedManagedProviderProvisionRecovery(waitingJob) {
		t.Fatal("isHostedManagedProviderProvisionRecovery rejected waiting_home_address")
	}
	if !isProviderProvisionWaitCandidate(waitingJob, "t1", "op-1") {
		t.Fatal("isProviderProvisionWaitCandidate rejected waiting_home_address")
	}
	if !isOrphanedCanonicalGuardWait(waitingJob, "t1", now) {
		t.Fatal("isOrphanedCanonicalGuardWait rejected overdue waiting_home_address")
	}
	if kind, err := managedRolloutResumeKind(waitingJob); err != nil || kind != jobs.WaitReasonHomeAddressConfirmation {
		t.Fatalf("managedRolloutResumeKind = (%q, %v), want (%q, nil)", kind, err, jobs.WaitReasonHomeAddressConfirmation)
	}
	if !staleJobHasSafeRecoveryBoundary(waitingJob) {
		t.Fatal("staleJobHasSafeRecoveryBoundary rejected parked waiting_home_address")
	}

	// Replaying waiting_home_address job (job_wait stripped, checkpoint retained) must be abandonable.
	store := controlplane.NewMemoryStore()
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: "stack-abandon", TenantID: "t1", OwnerSubjectID: "owner-1", Name: "Abandon Home", Status: "provisioning",
	}); err != nil {
		t.Fatalf("CreateStack: %v", err)
	}
	replayingResult := map[string]any{
		"tenant_id":     "t1",
		"owner_id":      "owner-1",
		"lease_id":      "lease-ab",
		"operation_id":  "op-ab",
		"runtime_phase": jobs.RuntimePhaseAwaitingHomeAddress,
		jobs.ManagedProvisionWaitCheckpointResultKey: map[string]any{
			"reason":       jobs.WaitReasonHomeAddressConfirmation,
			"lease_id":     "lease-ab",
			"operation_id": "op-ab",
		},
	}
	if _, err := store.CreateJob(ctx, controlplane.UpsertJobRequest{
		ID: "job-abandon-home", TenantID: "t1", StackID: "stack-abandon",
		Type: persistentJobTypeProvision, State: persistentStatePending,
		Step: "prepare_rollout", Result: replayingResult,
	}); err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := store.StartJob(ctx, "t1", "job-abandon-home", now); err != nil {
		t.Fatalf("StartJob: %v", err)
	}
	orch := New(&Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: store}, nil)
	defer orch.Stop()
	res, err := orch.AbandonStaleJob(AbandonStaleJobRequest{
		RequestContext: ctx, TenantID: "t1", StackID: "stack-abandon", JobID: "job-abandon-home",
	})
	if err != nil {
		t.Fatalf("AbandonStaleJob(waiting_home_address) failed: %v", err)
	}
	if res.JobID != "job-abandon-home" {
		t.Fatalf("AbandonStaleJob result = %+v", res)
	}
}

type offlineServers struct {
	controlplane.AbsentOwnerServerRetirer
	server controlplane.ServerRuntime
}

func (s offlineServers) GetServerRuntime(context.Context, string, string) (*controlplane.ServerRuntime, error) {
	server := s.server
	return &server, nil
}

type twoServers struct {
	controlplane.AbsentOwnerServerRetirer
	servers map[string]controlplane.ServerRuntime
}

func (s twoServers) GetServerRuntime(_ context.Context, _, id string) (*controlplane.ServerRuntime, error) {
	server := s.servers[id]
	return &server, nil
}

// The home server of a Modern Homelab was detached and its cloud server is only
// silent: the refusal names the cloud server alone, and still says that the
// home keeps its address. The other way round nothing is kept.
func TestADetachedHomeServerKeepsTheAddressWhicheverServerIsNamed(t *testing.T) {
	now := time.Now().UTC()
	silent := now.Add(-24 * time.Hour)
	detached := controlplane.ServerRuntime{LifecycleState: "decommissioned", DesiredState: "absent", DecommissionedAt: &now, ConnectionState: "revoked", LifecycleReasonCode: "owner_detach_completed"}
	offline := controlplane.ServerRuntime{LifecycleState: "active", DesiredState: "present", ConnectionState: "offline"}
	for name, tc := range map[string]struct {
		home, cloud  controlplane.ServerRuntime
		named, agent string
		keeps        bool
	}{
		"home detached, cloud silent": {home: detached, cloud: offline, named: "cloud", agent: "cloud", keeps: true},
		"cloud detached, home silent": {home: offline, cloud: detached, named: "home", agent: "home"},
	} {
		t.Run(name, func(t *testing.T) {
			servers := map[string]controlplane.ServerRuntime{"home": tc.home, "cloud": tc.cloud}
			for id, server := range servers {
				server.ID, server.TenantID, server.OwnerSubjectID, server.WorkerID, server.LastHeartbeatAt = id, "tenant", "owner", "agent-"+id, &silent
				servers[id] = server
			}
			o := &Orchestrator{
				offlineServers: twoServers{servers: servers}, now: func() time.Time { return now },
				addressEnrollment: meenrollment.New([]byte("test-secret"), "stackkit"),
				workerStore: stackWorkers{workers: []controlplane.Worker{{
					ID: "agent-" + tc.agent, StackID: "stack", OwnerSubjectID: "owner", Approved: true, Capabilities: map[string]any{"server_id": tc.agent},
				}}},
			}
			stack := &orchestratorStack{id: "stack", tenantID: "tenant", ownerID: "owner", config: map[string]any{"user_config": map[string]any{
				meenrollment.ConfigKey: meenrollment.Enrollment{ID: "22222222-2222-4222-8222-222222222222", Ref: strings.Repeat("A", 22), Email: "owner@example.com"}.Map(),
			}}}
			snapshot := portinventory.TeardownSnapshot{Generations: []portinventory.TeardownGeneration{{
				GenerationRef: portinventory.GenerationRef{ServerRef: portinventory.ServerRef{ServerID: "home"}},
			}}}
			node := func(id string) jobs.ModernTeardownNode {
				return jobs.ModernTeardownNode{NodeRef: id, ServerID: id, AgentID: "agent-" + id}
			}
			modern := &modernTeardown{authority: jobs.ModernTeardownAuthority{Home: node("home"), Cloud: node("cloud")}}
			_, err := o.offlineRemovalEvidence(t.Context(), stack, snapshot, nil, nil, modern)
			var refusal *OfflineRemovalError
			if !errors.As(err, &refusal) || len(refusal.Servers) != 1 || refusal.Servers[0].ID != tc.named || refusal.KeepsAddress != tc.keeps || refusal.CanReleaseAddress != tc.keeps {
				t.Fatalf("refusal = %+v (%v), want %s named and keeps=%v", refusal, err, tc.named, tc.keeps)
			}
		})
	}
}

type stackWorkers struct {
	controlplane.WorkerStore
	workers []controlplane.Worker
}

func (s stackWorkers) ListWorkersByTenant(context.Context, string) ([]controlplane.Worker, error) {
	return s.workers, nil
}

// Only the owner's own detach makes a server count as detached. A silent one, a
// server confirmed gone and one whose access was revoked may all look alike
// from here, and none of them keeps the address.
func TestOnlyTheOwnersDetachMarksAServerAsDetached(t *testing.T) {
	now := time.Now().UTC()
	silent := now.Add(-24 * time.Hour)
	enrolled := map[string]any{"user_config": map[string]any{"me_enrollment": map[string]any{
		"id": "22222222-2222-4222-8222-222222222222", "ref": "AAAAAAAAAAAAAAAAAAAAAA", "email": "owner@example.com", "name": "home",
	}}}
	atHomeOnly := map[string]any{"user_config": enrolled["user_config"], "stack_spec_v2": map[string]any{"network": map[string]any{"domain": map[string]any{"base": "lab.home"}}}}
	takenOver := map[string]any{"home_takeover": map[string]any{"state": "joined"}, "stack_spec_v2": map[string]any{"network": map[string]any{"domain": map[string]any{"base": "sh-home-0123456789ab.kombify.me"}}}}
	snapshot := portinventory.TeardownSnapshot{Generations: []portinventory.TeardownGeneration{{
		GenerationRef: portinventory.GenerationRef{ServerRef: portinventory.ServerRef{ServerID: "server"}},
	}}}
	ended := func(reason string) controlplane.ServerRuntime {
		return controlplane.ServerRuntime{
			LifecycleState: "decommissioned", DesiredState: "absent", DecommissionedAt: &now,
			ConnectionState: "revoked", LifecycleReasonCode: reason,
		}
	}
	for name, tc := range map[string]struct {
		server   controlplane.ServerRuntime
		config   map[string]any
		detached bool
		keeps    bool
		gives    bool // this installation can give the address up
	}{
		"detached by its owner":             {server: ended("owner_detach_completed"), config: enrolled, detached: true, keeps: true, gives: true},
		"detached, only at home":            {server: ended("owner_detach_completed"), config: atHomeOnly, detached: true, keeps: true, gives: true},
		"detached after a takeover":         {server: ended("owner_detach_completed"), config: takenOver, detached: true, keeps: true},
		"detached without an own address":   {server: ended("owner_detach_completed"), detached: true},
		"confirmed gone before":             {server: ended("owner_confirmed_server_absent_completed"), config: enrolled},
		"only silent":                       {server: controlplane.ServerRuntime{LifecycleState: "active", DesiredState: "present", ConnectionState: "offline"}, config: enrolled},
		"silent with a reason of the owner": {server: controlplane.ServerRuntime{LifecycleState: "active", DesiredState: "present", ConnectionState: "offline", LifecycleReasonCode: "owner_detach_completed"}, config: enrolled},
	} {
		t.Run(name, func(t *testing.T) {
			tc.server.ID, tc.server.TenantID, tc.server.OwnerSubjectID = "server", "tenant", "owner"
			tc.server.WorkerID, tc.server.LastHeartbeatAt = "agent", &silent
			o := &Orchestrator{offlineServers: offlineServers{server: tc.server}, addressEnrollment: meenrollment.New([]byte("test-secret"), "stackkit"), now: func() time.Time { return now }}
			stack := &orchestratorStack{id: "stack", tenantID: "tenant", ownerID: "owner", config: tc.config}
			// A server whose custody ended has no approved agent left.
			if tc.server.ConnectionState == "offline" {
				o.workerStore = stackWorkers{workers: []controlplane.Worker{{
					ID: "agent", StackID: "stack", OwnerSubjectID: "owner", Approved: true,
					Capabilities: map[string]any{"server_id": "server"},
				}}}
			} else {
				o.workerStore = stackWorkers{}
			}
			_, err := o.offlineRemovalEvidence(t.Context(), stack, snapshot, nil, nil, nil)
			var refusal *OfflineRemovalError
			if !errors.As(err, &refusal) || refusal.Code != ReasonServerAbsenceConfirmationRequired || len(refusal.Servers) != 1 {
				t.Fatalf("first request = %v, want the server to confirm", err)
			}
			if refusal.Servers[0].Disconnected != tc.detached || refusal.KeepsAddress != tc.keeps || refusal.CanReleaseAddress != tc.gives {
				t.Fatalf("refusal = %+v, want detached=%v keeps=%v gives=%v", refusal, tc.detached, tc.keeps, tc.gives)
			}
			// What cannot be given up here is refused, never silently kept.
			_, err = o.offlineRemovalEvidence(t.Context(), stack, snapshot, &OfflineRemovalRequest{ConfirmServerIDs: []string{"server"}, ReleaseAddress: true}, nil, nil)
			if refused := errors.As(err, &refusal) && refusal.Code == ReasonOfflineRemovalInvalid; refused != (tc.keeps && !tc.gives) || err != nil && !refused {
				t.Fatalf("give up = %v, want refused=%v", err, tc.keeps && !tc.gives)
			}
			evidence, err := o.offlineRemovalEvidence(t.Context(), stack, snapshot, &OfflineRemovalRequest{ConfirmServerIDs: []string{"server"}}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if evidence.Servers[0].OwnerDisconnected != tc.detached || evidence.HomeDisconnected(snapshot) != tc.detached {
				t.Fatalf("evidence = %+v, want detached=%v", evidence.Servers[0], tc.detached)
			}
		})
	}
}

// The entry of a detached home is wiped, but the erasure of the person's data
// still has to find the address the home kept and give it up. Any other removed
// homelab gave its address up with the removal and is not asked again.
func TestErasureGivesUpTheAddressADetachedHomeKept(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	enrollment := meenrollment.Enrollment{ID: "22222222-2222-4222-8222-222222222222", Ref: strings.Repeat("A", 22), Email: "owner@example.com", Name: "home"}
	for _, id := range []string{"detached", "other"} {
		if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
			ID: id, TenantID: "tenant", OwnerSubjectID: "owner", Name: id, Status: "running",
			Config: map[string]any{"user_config": map[string]any{meenrollment.ConfigKey: enrollment.Map()}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	calls, cli := filepath.Join(dir, "calls"), filepath.Join(dir, "stackkit")
	if err := os.WriteFile(cli, []byte("#!/bin/sh\necho \"$*\" >> '"+calls+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	o := &Orchestrator{stackStore: store, addressEnrollment: meenrollment.New([]byte("test-secret"), cli)}
	for range 2 { // A retried removal records it once.
		if kept, err := o.keepAddress(ctx, "tenant", "owner", "detached"); err != nil || !kept {
			t.Fatalf("keepAddress = %v, %v", kept, err)
		}
	}
	for _, id := range []string{"detached", "other"} {
		if err := store.SoftDeleteStack(ctx, "tenant", id); err != nil {
			t.Fatal(err)
		}
		if err := o.ReleaseAddress(ctx, "tenant", "stranger", id); err != nil {
			t.Fatal(err)
		}
	}
	archived, err := store.GetStackIncludingDeleted(ctx, "tenant", "detached")
	if err != nil {
		t.Fatal(err)
	}
	if record, _ := archived.Config[meenrollment.KeptConfigKey].(map[string]any); len(record) != 2 || record["id"] != enrollment.ID || record["ref"] != enrollment.Ref {
		t.Fatalf("the removed record keeps %v, want only id and ref", record)
	}
	if raw, err := os.ReadFile(calls); err == nil {
		t.Fatalf("the address was given up for somebody else: %s", raw)
	}
	for _, id := range []string{"detached", "other"} {
		if err := o.ReleaseAddress(ctx, "tenant", "owner", id); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(calls)
	if err != nil || strings.Count(string(raw), "\n") != 1 || !strings.Contains(string(raw), "reach registration remove --enrollment-id "+enrollment.ID) {
		t.Fatalf("calls = %q, %v; want exactly the kept address given up", raw, err)
	}
}
