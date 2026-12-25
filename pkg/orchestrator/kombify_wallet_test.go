package orchestrator

import (
	"errors"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet/walletfake"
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
