package orchestrator

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// No job store is configured: neither missing history nor a degraded/failed
// deployment may change the committed desired spec's admission.
func TestManagedWikiCommittedAdmissionIgnoresEmptyHistoryAndDegradedDeploy(t *testing.T) {
	spec := map[string]any{"nodes": []any{map[string]any{"id": "home"}}, "workloads": map[string]any{"wiki": map[string]any{"enabled": true, "placement": map[string]any{"nodeRefs": []any{"home"}}, "secretRefs": map[string]any{"registry-auth": "secret://stackkits/wiki/registry-auth"}}}}
	for _, state := range []string{"pending", "degraded", "failed", "running"} {
		t.Run(state, func(t *testing.T) {
			orchestrator := &Orchestrator{}
			stack := &orchestratorStack{id: "stack", tenantID: "tenant", ownerID: "owner", status: state, config: map[string]any{"stack_spec_v2": spec}}
			admission, err := orchestrator.prepareManagedWikiRollout(t.Context(), stack, spec)
			if err != nil || admission == "" {
				t.Fatalf("committed Wiki lost admission: %v", err)
			}
			raw, _ := registrySpecJSON(spec)
			if err := jobs.ValidateManagedWikiInstallCheckpoint(raw, jobs.StackKitLifecycleRequest{TenantID: "tenant", OwnerID: "owner", StackID: "stack", Operation: jobs.StackKitLifecycleApply, WikiInstallAdmission: admission}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagedWikiDurableRollbackResolvesOnlyItsRecordedDigest(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	spec := json.RawMessage(`{"workloads":{}}`)
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
		ID: "stack", TenantID: "tenant", OwnerSubjectID: "owner", StackKitInstanceID: "kit",
		Config: map[string]any{"stack_spec_v2": spec},
	}); err != nil {
		t.Fatal(err)
	}
	req := jobs.StackKitLifecycleRequest{TenantID: "tenant", OwnerID: "owner", StackID: "stack", StackKitInstanceID: "kit", AgentID: "agent", NodeRef: "home", Operation: jobs.StackKitLifecycleRollback, RollbackTargetRef: "target"}
	target := committedRollbackTarget(req, req.RollbackTargetRef)
	var err error
	target.SpecSHA256, err = controlplane.CommittedStackSpecDigest(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BindCommittedStackSpecTarget(ctx, target); err != nil {
		t.Fatal(err)
	}
	if err := jobs.BindManagedWikiLifecycle(ctx, &req, spec); err != nil {
		t.Fatal(err)
	}
	o := &Orchestrator{stackStore: store}
	if _, err := o.customerRegistrySpec(ctx, req); err != nil {
		t.Fatalf("recorded same-stack target refused: %v", err)
	}
	var admission controlplane.ManagedWikiCommitAdmission
	if err := json.Unmarshal([]byte(req.WikiInstallAdmission), &admission); err != nil {
		t.Fatal(err)
	}
	admission.SpecSHA256 = "different-digest"
	raw, err := json.Marshal(admission)
	if err != nil {
		t.Fatal(err)
	}
	req.WikiInstallAdmission = string(raw)
	if _, err := o.customerRegistrySpec(ctx, req); !errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted) {
		t.Fatalf("rollback resolved a target outside its recorded digest: %v", err)
	}
}

func TestManagedWikiMissingObservationLeavesTargetsOpaque(t *testing.T) {
	o := &Orchestrator{}
	req := jobs.StackKitLifecycleRequest{TenantID: "tenant", OwnerID: "owner", StackID: "stack", CandidateSpecJSON: []byte(`{"workloads":{}}`)}
	if err := o.commitSpecCanonical(t.Context(), req, nil); err != nil {
		t.Fatalf("old Guard blocked deploy: %v", err)
	}
	if err := o.commitRollbackTarget(t.Context(), req, "target", nil); err != nil {
		t.Fatalf("old Guard blocked change set: %v", err)
	}
	// No canonical store/source means no attribution, even with an observation.
	if err := o.commitSpecCanonical(t.Context(), req, []byte(`{"workloads":{}}`)); err != nil {
		t.Fatalf("uncommitted legacy source blocked deploy: %v", err)
	}
	if err := o.commitRollbackTarget(t.Context(), req, "target", []byte(`{"workloads":{}}`)); err != nil {
		t.Fatalf("uncommitted legacy baseline blocked deploy: %v", err)
	}
}

func TestIdentityControllerConnectionUsesExactWorkerAuthority(t *testing.T) {
	for _, tc := range []struct {
		state, workerOwner, workerID string
		offline                      bool
	}{
		{"offline", "owner", "controller", true},
		{"disconnected", "owner", "controller", true},
		{"connected", "owner", "controller", false},
		{"degraded", "owner", "controller", false},
		{"offline", "other-owner", "controller", false},
		{"offline", "owner", "satellite", false},
	} {
		t.Run(tc.state+"/"+tc.workerOwner+"/"+tc.workerID, func(t *testing.T) {
			store := controlplane.NewMemoryStore()
			now := time.Now().UTC()
			_, err := store.UpsertServerRuntime(t.Context(), controlplane.ServerRuntime{
				ID: "server", TenantID: "tenant", StackID: "stack", OwnerSubjectID: tc.workerOwner,
				WorkerID: tc.workerID, ConnectionState: tc.state, LastHeartbeatAt: &now,
			})
			if err != nil {
				t.Fatal(err)
			}
			o := &Orchestrator{workerStore: store}
			err = o.identityControllerConnection(t.Context(), &orchestratorStack{id: "stack", tenantID: "tenant", ownerID: "owner"}, stackKitLifecycleAgentBinding{WorkerID: "controller"})
			if errors.Is(err, ErrIdentityServerOffline) != tc.offline {
				t.Fatalf("error=%v, want offline=%v", err, tc.offline)
			}
		})
	}
}

func TestPrepareRolloutRetryPreservesSourceJobAndLegacyRunningSettlement(t *testing.T) {
	ctx := t.Context()
	committed := map[string]any{
		"apiVersion": "kombify.io/v2",
		"kit":        map[string]any{"slug": "cloud-kit"},
		"network":    map[string]any{"domain": map[string]any{"base": "home.example.test"}},
		"access": map[string]any{
			"cloud-public-admin": map[string]any{
				"exposure":       "public",
				"privilege":      "admin",
				"authentication": "human",
			},
		},
		"routes": map[string]any{
			"cloud-hub-public": map[string]any{
				"accessPolicyRef": "cloud-public-admin",
				"host":            "hub.home.example.test",
			},
		},
	}
	decision := specv2.PreparePrivilegedRouteDecision(committed)
	if decision == nil || len(decision.Options) == 0 {
		t.Fatalf("expected privileged route decision, got %+v", decision)
	}
	settled := decision.Options[0].CandidateSpec

	t.Run("never_applied_source_job_repeat_and_retry_after_failure_keep_bound_spec", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		leaseID := "lease-1"
		serverID := runtimeidentity.LeaseServerID(leaseID)
		agentID := runtimeidentity.LeaseRuntimeAgentID("tenant-1", leaseID)
		stack, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
			ID: "stack-failed", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Status: "error", Config: map[string]any{"stack_spec_v2": cloneProvisionSpec(committed)},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertJob(ctx, controlplane.UpsertJobRequest{
			ID: "failed-1", TenantID: "tenant-1", StackID: "stack-failed",
			Type: string(jobs.JobTypeDeploy), State: string(jobs.JobStateFailed),
			Result: map[string]any{
				enrollmentResumeGenericLeaseField:  leaseID,
				enrollmentResumeGenericServerField: serverID,
				"typed_stackkit_rollout": map[string]any{
					"operation":  jobs.StackKitLifecycleApply,
					"status":     "failed",
					"command_id": "failed-1-" + jobs.StackKitLifecycleApply,
					"release":    "v0.70.10",
				},
				"e2e_proof": map[string]any{
					"lease_id":         leaseID,
					"server_id":        serverID,
					"runtime_agent_id": agentID,
					"stackkit_ref":     "cloud-kit@0.70.10",
					"stack_spec_path":  "stack-spec.bound.yaml",
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		o := &Orchestrator{stackStore: store, jobStore: store}
		req := RolloutRetryRequest{
			StackID: "stack-failed", TenantID: "tenant-1", OwnerID: "owner-1",
			SourceJobID: "failed-1", LeaseID: leaseID,
			CandidateSpec: cloneProvisionSpec(settled), OwnerApproved: true,
		}
		st1, opts1, _, err := o.prepareRolloutRetry(ctx, &req)
		if err != nil {
			t.Fatalf("first prepareRolloutRetry: %v", err)
		}
		if got := stringFromAny(opts1.rolloutRetryIntent["spec_path"]); got != "stack-spec.bound.yaml" {
			t.Fatalf("first spec_path = %q, want stack-spec.bound.yaml", got)
		}
		// Submit records PendingSettlement for this never-applied stack.
		if err := o.submitPrivilegedRouteSettlement(ctx, st1, stack, opts1); err != nil {
			t.Fatalf("submitPrivilegedRouteSettlement: %v", err)
		}
		updated, err := store.GetStack(ctx, "tenant-1", "stack-failed")
		if err != nil {
			t.Fatal(err)
		}
		pending, err := controlplane.PendingSettlementOf(updated.Config)
		if err != nil || pending == nil {
			t.Fatalf("pending = %+v, err = %v", pending, err)
		}
		if pending.LegacyRunningHome {
			t.Fatal("never-applied stack settlement must not set LegacyRunningHome")
		}
		if CanSettlePrivilegedRoutes("error", updated.Config) {
			t.Fatal("never-applied stack with PendingSettlement must not become settleable without source job")
		}

		// Identical repeat while the first retry is in flight must produce the
		// exact same job ID and keep stack-spec.bound.yaml.
		reqRepeat := RolloutRetryRequest{
			StackID: "stack-failed", TenantID: "tenant-1", OwnerID: "owner-1",
			SourceJobID: "failed-1", LeaseID: leaseID,
			CandidateSpec: cloneProvisionSpec(settled), OwnerApproved: true,
		}
		_, opts2, _, err := o.prepareRolloutRetry(ctx, &reqRepeat)
		if err != nil {
			t.Fatalf("repeat prepareRolloutRetry: %v", err)
		}
		if opts2.rolloutRetryNewID != opts1.rolloutRetryNewID {
			t.Fatalf("repeat job ID = %q, want %q", opts2.rolloutRetryNewID, opts1.rolloutRetryNewID)
		}
		if got := stringFromAny(opts2.rolloutRetryIntent["spec_path"]); got != "stack-spec.bound.yaml" {
			t.Fatalf("repeat spec_path = %q, want stack-spec.bound.yaml", got)
		}

		// After the first retry job fails without reaching the node, retrying
		// from that failed replacement must inherit stack-spec.bound.yaml.
		failedRetry, err := store.UpsertJob(ctx, controlplane.UpsertJobRequest{
			ID: opts1.rolloutRetryNewID, TenantID: "tenant-1", StackID: "stack-failed",
			Type: string(jobs.JobTypeDeploy), State: string(jobs.JobStateFailed),
			Result: rolloutRetryDispatchResult(opts1),
		})
		if err != nil {
			t.Fatal(err)
		}
		reqAfterFail := RolloutRetryRequest{
			StackID: "stack-failed", TenantID: "tenant-1", OwnerID: "owner-1",
			SourceJobID: failedRetry.ID, LeaseID: leaseID,
			CandidateSpec: cloneProvisionSpec(settled), OwnerApproved: true,
		}
		_, opts3, _, err := o.prepareRolloutRetry(ctx, &reqAfterFail)
		if err != nil {
			t.Fatalf("retry-after-failure prepareRolloutRetry: %v", err)
		}
		if got := stringFromAny(opts3.rolloutRetryIntent["spec_path"]); got != "stack-spec.bound.yaml" {
			t.Fatalf("retry-after-failure spec_path = %q, want stack-spec.bound.yaml", got)
		}
	})

	t.Run("legacy_running_home_marks_pending_and_survives_provisioning_and_error", func(t *testing.T) {
		store := controlplane.NewMemoryStore()
		leaseID := "lease-legacy"
		stack, err := store.CreateStack(ctx, controlplane.CreateStackRequest{
			ID: "stack-legacy", TenantID: "tenant-1", OwnerSubjectID: "owner-1",
			Status: "running", Config: map[string]any{"stack_spec_v2": cloneProvisionSpec(committed)},
		})
		if err != nil {
			t.Fatal(err)
		}
		o := &Orchestrator{stackStore: store, jobStore: store}
		req := RolloutRetryRequest{
			StackID: "stack-legacy", TenantID: "tenant-1", OwnerID: "owner-1",
			LeaseID: leaseID, CandidateSpec: cloneProvisionSpec(settled), OwnerApproved: true,
		}
		st1, opts1, _, err := o.prepareRolloutRetry(ctx, &req)
		if err != nil {
			t.Fatalf("legacy prepareRolloutRetry: %v", err)
		}
		if got := stringFromAny(opts1.rolloutRetryIntent["spec_path"]); got != "stack-spec.yaml" {
			t.Fatalf("legacy spec_path = %q, want stack-spec.yaml", got)
		}
		if err := o.submitPrivilegedRouteSettlement(ctx, st1, stack, opts1); err != nil {
			t.Fatalf("legacy submitPrivilegedRouteSettlement: %v", err)
		}
		updated, err := store.GetStack(ctx, "tenant-1", "stack-legacy")
		if err != nil {
			t.Fatal(err)
		}
		pending, err := controlplane.PendingSettlementOf(updated.Config)
		if err != nil || pending == nil || !pending.LegacyRunningHome {
			t.Fatalf("legacy pending = %+v, err = %v, want LegacyRunningHome=true", pending, err)
		}
		// Simulate transition to error after the first settlement job fails.
		if _, err := store.UpsertJob(ctx, controlplane.UpsertJobRequest{
			ID: opts1.rolloutRetryNewID, TenantID: "tenant-1", StackID: "stack-legacy",
			Type: string(jobs.JobTypeDeploy), State: string(jobs.JobStateFailed),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpdateStackRuntime(ctx, "tenant-1", "stack-legacy", controlplane.RuntimeUpdate{Status: "error"}); err != nil {
			t.Fatal(err)
		}
		reqRetry := RolloutRetryRequest{
			StackID: "stack-legacy", TenantID: "tenant-1", OwnerID: "owner-1",
			LeaseID: leaseID, CandidateSpec: cloneProvisionSpec(settled), OwnerApproved: true,
		}
		_, optsRetry, _, err := o.prepareRolloutRetry(ctx, &reqRetry)
		if err != nil {
			t.Fatalf("legacy retry after error prepareRolloutRetry: %v", err)
		}
		if got := stringFromAny(optsRetry.rolloutRetryIntent["spec_path"]); got != "stack-spec.yaml" {
			t.Fatalf("legacy retry spec_path = %q, want stack-spec.yaml", got)
		}
	})
}
