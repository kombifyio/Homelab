package orchestrator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// rollbackTestSender answers an Advanced rollback with the given status, after
// whatever else happens to the homelab while the server works.
type rollbackTestSender struct {
	status string
	during func()
	sent   []*agentpb.StackKitCommand
}

func (s *rollbackTestSender) SendStackKitCommand(_ context.Context, _ string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	s.sent = append(s.sent, command)
	if s.during != nil {
		s.during()
	}
	receipt, err := json.Marshal(map[string]any{"schemaVersion": "stackkit.command-result/v1", "command": "stackkit advanced rollback run", "status": "success",
		"data": map[string]any{"schemaVersion": "stackkit.rollback-result/v1", "status": s.status}})
	return &agentpb.StackKitResult{Success: true, CommandResultJson: receipt, Release: command.Release}, err
}

func rollbackTestSpec(base, folder string, workloads ...string) map[string]any {
	selected := map[string]any{}
	for _, name := range workloads {
		selected[name] = map[string]any{"enabled": true}
	}
	if selected["wiki"] != nil {
		selected["wiki"] = map[string]any{"enabled": true, "alternative": "dokuwiki"}
	}
	return map[string]any{
		"metadata": map[string]any{"name": "home", "stackId": "kit"}, "nodes": []any{map[string]any{"id": "home"}},
		"network": map[string]any{"domain": map[string]any{"base": base}}, "storage": map[string]any{"mediaRoot": folder}, "workloads": selected,
	}
}

func writeRollbackTestReach(t *testing.T, store *controlplane.MemoryStore, change *controlplane.HomeReachChange) *controlplane.Stack {
	t.Helper()
	stack, err := store.GetStack(t.Context(), "tenant", "stack")
	if err != nil {
		t.Fatal(err)
	}
	write := &controlplane.HomeReachWrite{Change: change}
	if change == nil {
		write.Replaces = "try"
	}
	stack, err = store.CompareAndSwapStackConfig(t.Context(), controlplane.StackConfigCAS{TenantID: "tenant", StackID: "stack", ExpectedUpdatedAt: stack.UpdatedAt, Config: stack.Config, HomeReach: write})
	if err != nil {
		t.Fatal(err)
	}
	return stack
}

func saveRollbackTestSpec(t *testing.T, store *controlplane.MemoryStore, spec map[string]any) {
	t.Helper()
	stack, err := store.GetStack(t.Context(), "tenant", "stack")
	if err != nil {
		t.Fatal(err)
	}
	from, _ := registrySpecJSON(stack.Config["stack_spec_v2"])
	to, _ := registrySpecJSON(spec)
	admission, err := jobs.PrepareManagedWikiChange(jobs.WithManagedWikiInstallAdmission(t.Context(), "tenant", "owner"), "tenant", "owner", "stack", from, to, true)
	if err != nil {
		t.Fatal(err)
	}
	config := cloneProvisionSpec(stack.Config)
	config["stack_spec_v2"] = spec
	if _, err := store.CompareAndSwapStackConfig(t.Context(), controlplane.StackConfigCAS{TenantID: "tenant", StackID: "stack", ExpectedUpdatedAt: stack.UpdatedAt, Config: config,
		ManagedWikiCommit: controlplane.ManagedWikiCommitProof{Admission: admission, ExplicitRemoval: true}}); err != nil {
		t.Fatal(err)
	}
}

// lastChangeTestStore adds what only the durable store has: the applied state
// and a job read with its payload.
type lastChangeTestStore struct {
	*controlplane.MemoryStore
	applied []controlplane.StackAppliedState
	change  *controlplane.Job
}

func (s *lastChangeTestStore) ListStackAppliedStates(context.Context, string, string) ([]controlplane.StackAppliedState, error) {
	return s.applied, nil
}

func (s *lastChangeTestStore) StackChangeSince(context.Context, string, string, string, time.Time, []string) (string, string, error) {
	return "", "", nil
}

func (s *lastChangeTestStore) GetJobForRecovery(ctx context.Context, tenantID, jobID string) (*controlplane.Job, error) {
	if s.change != nil && s.change.ID == jobID && tenantID == "tenant" {
		row := *s.change
		return &row, nil
	}
	return s.GetJob(ctx, tenantID, jobID)
}

// lastChangeTestSender is the server and its queue.
type lastChangeTestSender struct {
	rollbackTestSender
	since    agentcontrol.HostObservation
	activity agentcontrol.HostActivity
	readErr  error
	sendErr  error
}

func (s *lastChangeTestSender) HostActivitySinceForTenant(_ context.Context, tenantID, agentID string, observation agentcontrol.HostObservation) (agentcontrol.HostActivity, error) {
	if tenantID != "tenant" || agentID != "worker" {
		return agentcontrol.HostActivity{}, errors.New("asked about another server")
	}
	s.since = observation
	return s.activity, s.readErr
}

func (s *lastChangeTestSender) SendStackKitCommand(ctx context.Context, agentID string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	if s.sendErr != nil {
		return nil, s.sendErr
	}
	return s.rollbackTestSender.SendStackKitCommand(ctx, agentID, command)
}

// lastChangeTest is a home whose last change added the photos use case.
type lastChangeTest struct {
	store  *lastChangeTestStore
	sender *lastChangeTestSender
	orch   *Orchestrator
	change LastChange
}

func lastChangeTestSpec(change func(map[string]any), workloads ...string) map[string]any {
	spec := rollbackTestSpec("one.example", "/srv/media", workloads...)
	modules, routes := map[string]any{}, map[string]any{}
	for _, name := range workloads {
		spec["workloads"].(map[string]any)[name] = map[string]any{"enabled": true, "alternative": name + "-app"}
		modules[name+"-module"] = map[string]any{"computeProfile": "standard"}
		routes[name+"-https"] = map[string]any{"moduleRef": name + "-module", "host": name + ".one.example", "accessPolicyRef": name + "-access"}
	}
	spec["modules"], spec["routes"] = modules, routes
	if change != nil {
		change(spec)
	}
	return spec
}

func newLastChangeTest(t *testing.T, before, after map[string]any) *lastChangeTest {
	t.Helper()
	const target = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	configureMoveTestRelease(t)
	ctx, store := t.Context(), &lastChangeTestStore{MemoryStore: controlplane.NewMemoryStore()}
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: "stack", TenantID: "tenant", OwnerSubjectID: "owner", Name: "home", StackKitInstanceID: "kit", Status: "running",
		Config: map[string]any{"stack_spec_v2": before, "stackkit": "basement-kit"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpsertWorkerHeartbeat(ctx, controlplane.Worker{ID: "worker", TenantID: "tenant", StackID: "stack", OwnerSubjectID: "owner", Hostname: "home", Status: "connected", Approved: true,
		Capabilities: map[string]any{"server_id": "server"}}); err != nil {
		t.Fatal(err)
	}
	fx := &lastChangeTest{store: store, sender: &lastChangeTestSender{rollbackTestSender: rollbackTestSender{status: "converged"}},
		change: LastChange{TenantID: "tenant", OwnerID: "owner", StackID: "stack", ServerID: "server", ChangeID: "job-change"}}
	fx.orch = New(&Config{Workers: 1, WorkDir: t.TempDir(), StackStore: store, JobStore: store, WorkerStore: store, AdvancedIssuer: moveTestIssuer{}}, nil)
	fx.orch.ConfigureStackKitCommander(fx.sender)
	fx.orch.Start()
	t.Cleanup(fx.orch.Stop)
	baseline, _ := registrySpecJSON(before)
	if err := fx.orch.commitRollbackTarget(ctx, jobs.StackKitLifecycleRequest{TenantID: "tenant", OwnerID: "owner", StackID: "stack", StackKitInstanceID: "kit", AgentID: "worker", NodeRef: "home"}, target, baseline); err != nil {
		t.Fatal(err)
	}
	saveRollbackTestSpec(t, store.MemoryStore, after)
	candidate, _ := registrySpecJSON(after)
	workloads := []controlplane.AppliedWorkload{}
	for name := range after["workloads"].(map[string]any) {
		workloads = append(workloads, controlplane.AppliedWorkload{WorkloadRef: name, ModuleRefs: []string{name + "-module"}})
	}
	store.applied = []controlplane.StackAppliedState{{ServerID: "server", NodeRef: "home", Status: controlplane.AppliedStateStatusVerified, Workloads: workloads,
		SourceJobID: "job-change", SourceOperation: jobs.StackKitLifecycleAdvancedChangeSet, Release: controlplane.AppliedRelease{Version: "v0.65.4"}}}
	store.change = &controlplane.Job{ID: "job-change", TenantID: "tenant", StackID: "stack", Type: string(jobs.JobTypeStackKitLifecycle), State: "completed",
		Payload: map[string]any{"operation": jobs.StackKitLifecycleAdvancedChangeSet, "agent_id": "worker", "node_ref": "home", "candidate_spec_json": string(candidate)},
		Result: map[string]any{"success": true, "change_set_id": target, "command_result": map[string]any{"data": map[string]any{"transaction": map[string]any{
			"apiVersion": "stackkit.upgrade-transaction/v1", "target": map[string]any{"releaseVersion": "0.65.4"}, "rollback": map[string]any{"priorReleaseVersion": "0.65.4"},
		}}}}}
	return fx
}

func (fx *lastChangeTest) blocker(t *testing.T) string {
	t.Helper()
	reason, err := fx.orch.ChangeUndoBlocker(t.Context(), fx.change)
	if err != nil {
		t.Fatal(err)
	}
	return reason
}

// Only what the records prove to be safe can be undone without the owner.
func TestLastChangeIsUndoneOnlyWhenTheRecordsProveItSafe(t *testing.T) {
	workload := func(spec map[string]any, name string) map[string]any {
		return spec["workloads"].(map[string]any)[name].(map[string]any)
	}
	route := func(spec map[string]any, name string) map[string]any {
		return spec["routes"].(map[string]any)[name].(map[string]any)
	}
	for _, tc := range []struct {
		name          string
		before, after map[string]any
		with          func(*testing.T, *lastChangeTest)
		want          string
	}{
		{name: "an app was added"},
		{name: "a newer record of the same server", want: jobs.ChangeUndoNotLast, with: func(_ *testing.T, fx *lastChangeTest) {
			fx.store.applied = append(fx.store.applied, controlplane.StackAppliedState{ServerID: "server", NodeRef: "z-host", Status: controlplane.AppliedStateStatusVerified,
				SourceJobID: "job-verify", SourceOperation: jobs.StackKitLifecycleVerify, ObservedAt: fx.store.applied[0].ObservedAt.Add(time.Minute)})
		}},
		{name: "an app was removed", before: lastChangeTestSpec(nil, "files", "photos"), after: lastChangeTestSpec(nil, "files")},
		{name: "an app left its access rule behind", before: lastChangeTestSpec(nil, "files", "photos"),
			after: lastChangeTestSpec(func(spec map[string]any) { spec["access"] = map[string]any{"photos-access": map[string]any{}} }, "files")},
		{name: "another generation target", after: lastChangeTestSpec(func(spec map[string]any) { spec["generation"] = map[string]any{"target": "terramate"} }, "files", "photos")},
		{name: "an app changed its product", want: jobs.ChangeUndoAppVersion,
			after: lastChangeTestSpec(func(spec map[string]any) { workload(spec, "files")["alternative"] = "other" }, "files")},
		{name: "an app changed its version", want: jobs.ChangeUndoAppVersion,
			after: lastChangeTestSpec(func(spec map[string]any) {
				workload(spec, "files")["settings"] = map[string]any{"release": "v2"}
			}, "files", "photos")},
		{name: "an app changed its settings", want: jobs.ChangeUndoAppSettings,
			after: lastChangeTestSpec(func(spec map[string]any) {
				workload(spec, "files")["settings"] = map[string]any{"size": "large"}
			}, "files")},
		{name: "an app that stays became reachable for others", want: jobs.ChangeUndoAccess,
			after: lastChangeTestSpec(func(spec map[string]any) { route(spec, "files-https")["accessPolicyRef"] = "public" }, "files")},
		{name: "an address of an app that stays was closed", want: jobs.ChangeUndoAccess, before: lastChangeTestSpec(nil, "files", "photos"),
			after: lastChangeTestSpec(func(spec map[string]any) { delete(spec["routes"].(map[string]any), "files-https") }, "files")},
		{name: "a module changed", want: jobs.ChangeUndoSettings,
			after: lastChangeTestSpec(func(spec map[string]any) {
				spec["modules"].(map[string]any)["files-module"] = map[string]any{"computeProfile": "high"}
			}, "files", "photos")},
		{name: "a server setting changed", want: jobs.ChangeUndoSettings,
			after: lastChangeTestSpec(func(spec map[string]any) { spec["storage"] = map[string]any{"mediaRoot": "/srv/other"} }, "files", "photos")},
		{name: "a part nobody knows changed", want: jobs.ChangeUndoSettings,
			after: lastChangeTestSpec(func(spec map[string]any) { spec["future"] = true }, "files", "photos")},
		{name: "another address", want: jobs.SavedSetupAddressChanged,
			after: lastChangeTestSpec(func(spec map[string]any) {
				spec["network"] = map[string]any{"domain": map[string]any{"base": "two.example"}}
			}, "files")},
		{name: "several servers", want: jobs.SavedSetupSeveralServers,
			after: lastChangeTestSpec(func(spec map[string]any) {
				spec["nodes"] = append(spec["nodes"].([]any), map[string]any{"id": "cloud"})
			}, "files")},
		{name: "the setup was changed since", want: jobs.SavedSetupChangedMeanwhile, with: func(t *testing.T, fx *lastChangeTest) {
			saveRollbackTestSpec(t, fx.store.MemoryStore, lastChangeTestSpec(nil, "files", "photos", "notes"))
		}},
		{name: "another change is open", want: jobs.SavedSetupChangeOpen, with: func(t *testing.T, fx *lastChangeTest) {
			writeRollbackTestReach(t, fx.store.MemoryStore, &controlplane.HomeReachChange{ID: "try", Target: "home", Open: true})
		}},
		{name: "an earlier rollback is undecided", want: jobs.ChangeUndoSetupUndecided, with: func(t *testing.T, fx *lastChangeTest) {
			stack, err := fx.store.GetStack(t.Context(), "tenant", "stack")
			if err == nil {
				err = fx.orch.recordRolledBackSetup(t.Context(), fx.store, stack, jobs.StackKitLifecycleRequest{TenantID: "tenant", StackID: "stack"}, jobs.SavedSetupSeveralServers)
			}
			if err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the baseline was not recorded", want: jobs.ChangeUndoSetupUnknown, with: func(_ *testing.T, fx *lastChangeTest) {
			fx.store.change.Result["change_set_id"] = "sha256:" + strings.Repeat("b", 64)
		}},
		{name: "StackKits was updated with it", want: jobs.ChangeUndoStackKitsChanged, with: func(_ *testing.T, fx *lastChangeTest) {
			data := fx.store.change.Result["command_result"].(map[string]any)["data"].(map[string]any)["transaction"].(map[string]any)
			data["rollback"] = map[string]any{"priorReleaseVersion": "0.65.3"}
		}},
		{name: "the earlier StackKits version is unknown", want: jobs.ChangeUndoStackKitsUnknown, with: func(_ *testing.T, fx *lastChangeTest) {
			delete(fx.store.change.Result, "command_result")
		}},
		{name: "a stale id", want: jobs.ChangeUndoNotLast, with: func(_ *testing.T, fx *lastChangeTest) { fx.change.ChangeID = "job-earlier" }},
		{name: "another server", want: jobs.ChangeUndoNone, with: func(_ *testing.T, fx *lastChangeTest) { fx.change.ServerID = "server-2" }},
		{name: "not verified any more", want: jobs.ChangeUndoNone, with: func(_ *testing.T, fx *lastChangeTest) { fx.store.applied[0].Status = "unverified" }},
		{name: "a trial run", want: jobs.ChangeUndoNone, with: func(_ *testing.T, fx *lastChangeTest) { fx.store.change.Payload["dry_run"] = true }},
		{name: "a service is locked", want: jobs.ChangeUndoServiceLocked, with: func(t *testing.T, fx *lastChangeTest) {
			if _, err := fx.store.UpsertServiceRuntime(t.Context(), controlplane.ServiceRuntime{ID: "service", TenantID: "tenant", StackID: "stack", ServerID: "server", Name: "files", MutationLock: controlplane.ServiceMutationLock{State: "locked"}}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the agent was replaced", want: jobs.ChangeUndoServerChanged, with: func(_ *testing.T, fx *lastChangeTest) { fx.store.change.Payload["agent_id"] = "worker-old" }},
		{name: "something ran since", want: jobs.ChangeUndoServerChanged, with: func(_ *testing.T, fx *lastChangeTest) { fx.sender.activity.Changing = true }},
		{name: "older than the queue", want: jobs.ChangeUndoTooOld, with: func(_ *testing.T, fx *lastChangeTest) { fx.sender.readErr = agentcontrol.ErrObservationUnavailable }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before, after := tc.before, tc.after
			if before == nil {
				before = lastChangeTestSpec(nil, "files")
			}
			if after == nil {
				after = lastChangeTestSpec(nil, "files", "photos")
			}
			fx := newLastChangeTest(t, before, after)
			if tc.with != nil {
				tc.with(t, fx)
			}
			if got := fx.blocker(t); got != tc.want {
				t.Fatalf("blocker = %q, want %q", got, tc.want)
			}
			if tc.want == "" {
				return
			}
			var refused *jobs.ChangeUndoRefusedError
			if undo, err := fx.orch.UndoLastChange(t.Context(), fx.change, "job-undo", "agent_instance:agent-7"); !errors.As(err, &refused) || refused.Reason != tc.want || undo != nil {
				t.Fatalf("undo = %+v %v, want %s", undo, err, tc.want)
			}
			if _, err := fx.store.GetJob(t.Context(), "tenant", "job-undo"); !errors.Is(err, controlplane.ErrNotFound) || len(fx.sender.sent) != 0 {
				t.Fatalf("a refused undo left a job or sent something: %v", err)
			}
		})
	}
}

// restoreTestServer is a server that answers a restore as StackKits does.
type restoreTestServer struct {
	lastChangeTestSender
	backup   string // the newest backup
	takenAt  time.Time
	safety   int // how many safety snapshots were made
	outcome  string
	stageErr error
	// stageFails and abandonFails refuse the copy and closing it.
	stageFails, abandonFails bool
	// activates runs when the activation arrives.
	activates   func()
	refusal     string
	activateErr error
	// neverBegan is what the home answers about an activation without a journal,
	// and inFlight an activation the queue still holds then.
	neverBegan, inFlight bool
	// boundTo is what each activation was bound to when it left.
	boundTo string
}

func (s *restoreTestServer) HostActivitySinceForTenant(ctx context.Context, tenantID, agentID string, observation agentcontrol.HostObservation) (agentcontrol.HostActivity, error) {
	activation := &agentpb.StackKitCommand{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE}
	if observation.CommandID == "" && observation.Ignore != nil && !observation.Ignore(activation) {
		return agentcontrol.HostActivity{Pending: s.inFlight, Changing: s.inFlight}, nil
	}
	return s.lastChangeTestSender.HostActivitySinceForTenant(ctx, tenantID, agentID, observation)
}

const restoreTestPlan = "sha256:9999999999999999999999999999999999999999999999999999999999999999"

func (s *restoreTestServer) SendStackKitCommand(ctx context.Context, _ string, command *agentpb.StackKitCommand) (*agentpb.StackKitResult, error) {
	s.sent = append(s.sent, command)
	binding := map[string]any{"binding": map[string]any{"planHash": restoreTestPlan}}
	verification := map[string]any{"apiVersion": "stackkit.local-backup-restore-verification/v1", "ownerRef": "owner", "ownerBindingDigest": restoreTestPlan,
		"pocketIdSubject": "owner", "planHash": restoreTestPlan, "servicesVerified": true, "verifiedAt": s.takenAt}
	staged := "sha256:" + strings.Repeat("c", 64)
	refuse := func(reason string) (*agentpb.StackKitResult, error) {
		failed, _ := json.Marshal(map[string]any{"schemaVersion": stackkitcommand.CommandResultVersion, "command": stackkitcommand.ResultCommandName(command.Operation), "status": "failed",
			"data": map[string]any{"schemaVersion": "stackkit.actionable-error/v1", "reasonCode": reason}})
		return &agentpb.StackKitResult{CommandId: command.CommandId, ExitCode: 1, CommandResultJson: failed, Release: command.Release}, nil
	}
	var data map[string]any
	switch command.Operation {
	case agentpb.StackKitOperation_STACKKIT_OPERATION_PLAN:
		output, _ := json.Marshal(map[string]any{"apiVersion": "stackkit.plan-inspection/v1", "kind": "PlanInspection", "verifiedPhase": "generation",
			"binding": map[string]any{"planHash": restoreTestPlan}, "readiness": map[string]any{"generation": map[string]any{"status": "ready"}}})
		data = map[string]any{"output": string(output)}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_STATUS:
		data = map[string]any{"ready": true, "history": map[string]any{"snapshot": map[string]any{"state": "recorded", "evidenceId": s.backup, "currentPlan": true, "recordedAt": s.takenAt},
			"stagedRestore": map[string]any{"state": "unverified"}, "restoreSize": map[string]any{"bytes": 1000, "evidenceId": s.backup}}}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE:
		if s.stageErr != nil {
			return nil, s.stageErr
		}
		if s.stageFails {
			return refuse("command_failed")
		}
		request := map[string]any{"snapshotAnchorId": command.SnapshotAnchorId, "operationId": command.CommandId}
		data = map[string]any{"apiVersion": "stackkit.local-backup-restore-result/v1", "id": staged, "ownerRef": "owner", "snapshotAnchorId": command.SnapshotAnchorId,
			"operationId": command.CommandId, "authorizationLineage": binding, "snapshotLineage": binding, "recoveryAnchor": request, "request": request,
			"receipt": map[string]any{"operationId": command.CommandId, "repositoryContentVerified": true}, "verification": verification}
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ACTIVATE:
		if s.activates != nil {
			s.activates()
		}
		s.boundTo = fmt.Sprint(ctx)
		if s.activateErr != nil {
			return nil, s.activateErr
		}
		if s.refusal == "" {
			s.safety++
			s.backup, s.takenAt = fmt.Sprintf("sha256:%064d", s.safety), time.Now().UTC()
			data = map[string]any{"apiVersion": "stackkit.restore-activation-result/v1", "operationId": command.ActivationOperationId, "restoreResultId": command.RestoreResultId,
				"safetySnapshotId": s.backup, "planHash": command.ExpectedPlanHash, "managedVolumeSetHash": staged, "status": s.outcome, "verification": verification,
				"signature": map[string]any{"ownerRef": "owner", "keyId": "key", "value": "signature"}}
			break
		}
		return refuse(s.refusal)
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_RECOVER:
		if s.neverBegan {
			return refuse("restore_activation_never_journaled")
		}
		return refuse("command_failed")
	case agentpb.StackKitOperation_STACKKIT_OPERATION_BACKUP_RESTORE_ABANDON:
		if s.abandonFails {
			return refuse("command_failed")
		}
		data = map[string]any{"apiVersion": "stackkit.local-backup-restore-abandonment/v1", "operationId": command.RestoreOperationId}
	default:
		return &agentpb.StackKitResult{CommandId: command.CommandId, ExitCode: 1, Release: command.Release}, nil
	}
	raw, err := json.Marshal(map[string]any{"schemaVersion": stackkitcommand.CommandResultVersion, "command": stackkitcommand.ResultCommandName(command.Operation), "status": "success", "data": data})
	digest := sha256.Sum256(raw)
	return &agentpb.StackKitResult{CommandId: command.CommandId, Success: true, CommandResultJson: raw, Release: command.Release,
		PinnedCliEvidenceVerified: true, PinnedCliEvidenceSha256: "sha256:" + hex.EncodeToString(digest[:])}, err
}

// operations is what the server was sent.
func (s *restoreTestServer) operations() string {
	names := make([]string, len(s.sent))
	for i, command := range s.sent {
		names[i] = strings.ToLower(strings.TrimPrefix(command.Operation.String(), "STACKKIT_OPERATION_"))
	}
	return strings.Join(names, " ")
}

type restoreTestRoom struct {
	blocker string
	asked   []jobs.RestoreSize
}

func (r *restoreTestRoom) RestoreCheckBlocker(_ context.Context, _, _, _ string, size jobs.RestoreSize) (string, error) {
	r.asked = append(r.asked, size)
	return r.blocker, nil
}

type serverRestoreTest struct {
	*lastChangeTest
	server *restoreTestServer
	room   *restoreTestRoom
	target ServerRestoreTarget
}

func newServerRestoreTest(t *testing.T) *serverRestoreTest {
	t.Helper()
	spec := lastChangeTestSpec(nil, "files")
	fx := &serverRestoreTest{lastChangeTest: newLastChangeTest(t, spec, spec), room: &restoreTestRoom{}, target: ServerRestoreTarget{TenantID: "tenant", OwnerID: "owner", StackID: "stack", ServerID: "server"},
		server: &restoreTestServer{backup: "sha256:" + strings.Repeat("b", 64), takenAt: time.Now().UTC().Add(-6 * time.Hour), outcome: "activated"}}
	pinPath := os.Getenv("HOMELAB_STACKKIT_RELEASE_PIN")
	pin, err := os.ReadFile(pinPath) // #nosec G304 G703 -- written by the fixture.
	if err == nil {
		err = os.WriteFile(pinPath, bytes.Replace(pin, []byte("v0.65.4"), []byte("v0.72.26"), 1), 0o600) // #nosec G703 -- test temp directory.
	}
	if err != nil {
		t.Fatal(err)
	}
	fx.orch.cfg.RestoreChecks = fx.room
	fx.orch.ConfigureStackKitCommander(fx.server)
	return fx
}

func (fx *serverRestoreTest) status(t *testing.T) ServerRestoreStatus {
	t.Helper()
	takenAt := fx.server.takenAt.Truncate(time.Microsecond)
	status, err := fx.orch.ServerRestoreStatus(t.Context(), fx.target, &takenAt)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func (fx *serverRestoreTest) request(key, undo string) ServerRestoreRequest {
	request := ServerRestoreRequest{ServerRestoreTarget: fx.target, RestoreID: undo, IdempotencyKey: key, RequestedBy: "agent_instance:agent-7"}
	if undo == "" {
		request.BackupTakenAt = fx.server.takenAt.Truncate(time.Microsecond)
	}
	return request
}

func (fx *serverRestoreTest) refused(t *testing.T, request ServerRestoreRequest, want string) {
	t.Helper()
	sent := len(fx.server.sent)
	var refused *jobs.ServerRestoreRefusedError
	if run, err := fx.orch.StartServerRestore(t.Context(), request); !errors.As(err, &refused) || refused.Reason != want || run != nil || len(fx.server.sent) != sent {
		t.Fatalf("start = %+v %v after %d commands, want %s", run, err, len(fx.server.sent)-sent, want)
	}
}

// What the records do not prove is refused before anything reaches the server.
func TestServerRestoreIsRefusedUnlessItIsSafe(t *testing.T) {
	for name, tc := range map[string]struct {
		with func(*testing.T, *serverRestoreTest)
		want string
	}{
		"another kit": {want: jobs.ServerRestoreKitUnsupported, with: func(t *testing.T, fx *serverRestoreTest) {
			if _, err := fx.store.UpdateStackRuntime(t.Context(), "tenant", "stack", controlplane.RuntimeUpdate{Status: "running", RuntimeSummary: map[string]any{"stackkit": "modern-homelab"}}); err != nil {
				t.Fatal(err)
			}
		}},
		"no room": {want: jobs.RestoreCheckNoRoom, with: func(_ *testing.T, fx *serverRestoreTest) { fx.room.blocker = jobs.RestoreCheckNoRoom }},
		"another operation runs": {want: jobs.ServerRestoreChangeRunning, with: func(t *testing.T, fx *serverRestoreTest) {
			fx.job(t, "job-open", "pending", jobs.StackKitLifecycleApply, nil)
		}},
		"a locked service": {want: jobs.ServerRestoreServiceLocked, with: func(t *testing.T, fx *serverRestoreTest) {
			if _, err := fx.store.UpsertServiceRuntime(t.Context(), controlplane.ServiceRuntime{ID: "service", TenantID: "tenant", StackID: "stack", ServerID: "server", Name: "files", MutationLock: controlplane.ServiceMutationLock{State: "locked"}}); err != nil {
				t.Fatal(err)
			}
		}},
		"the owner's own restore has no end": {want: jobs.ServerRestoreUnresolved, with: func(t *testing.T, fx *serverRestoreTest) {
			fx.job(t, "job-staged", "failed", jobs.StackKitLifecycleBackupRestoreActivate, map[string]any{
				jobs.RestoreActivationCheckpointResultKey: map[string]any{"activation_operation_id": "restore-job-staged"}, "backup": map[string]any{"mode": "recovery-required"}})
		}},
		// The process ended with it: the durable list then shows no operation.
		"a restore that never answered": {want: jobs.ServerRestoreUnresolved, with: func(t *testing.T, fx *serverRestoreTest) {
			fx.job(t, "job-lost", "failed", "", map[string]any{controlplane.RestoreActivationRequestResultKey: map[string]any{"key_sha256": "x"},
				jobs.RestoreActivationCheckpointResultKey: map[string]any{"activation_operation_id": "restore-job-lost"}})
		}},
		"the owner settled their restore": {with: func(t *testing.T, fx *serverRestoreTest) {
			fx.job(t, "job-staged", "failed", jobs.StackKitLifecycleBackupRestoreActivate, map[string]any{
				jobs.RestoreActivationCheckpointResultKey: map[string]any{"activation_operation_id": "restore-job-staged"}, "backup": map[string]any{"mode": "recovery-required"}})
			fx.job(t, "job-recover", "completed", jobs.StackKitLifecycleBackupRestoreRecover, map[string]any{"operation": jobs.StackKitLifecycleBackupRestoreRecover,
				"backup": map[string]any{"mode": "recovered", "activation_operation_id": "restore-job-staged"}})
		}},
		"no backup": {want: jobs.RestoreCheckNoBackup, with: func(_ *testing.T, fx *serverRestoreTest) { fx.server.takenAt = time.Time{} }},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newServerRestoreTest(t)
			tc.with(t, fx)
			if status := fx.status(t); status.RestoreBlocker != tc.want {
				t.Fatalf("status = %+v, want %s", status, tc.want)
			}
			if tc.want == "" {
				return
			}
			fx.refused(t, fx.request("key", ""), tc.want)
			if len(fx.server.sent) != 0 {
				t.Fatalf("sent %s", fx.server.operations())
			}
		})
	}
}

func (fx *serverRestoreTest) job(t *testing.T, id, state, operation string, result map[string]any) {
	t.Helper()
	if _, err := fx.store.UpsertJob(t.Context(), controlplane.UpsertJobRequest{ID: id, TenantID: "tenant", StackID: "stack", Type: string(jobs.JobTypeStackKitLifecycle), State: state,
		Payload: map[string]any{"operation": operation, "agent_id": "worker"}, Result: result}); err != nil {
		t.Fatal(err)
	}
}
