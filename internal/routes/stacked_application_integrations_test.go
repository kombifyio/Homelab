package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

const testServer, testNode = "srv-1", "main"

func ownRow(id, project string, status map[string]any) controlplane.ServiceRuntime {
	metadata := map[string]any{"runtime_identity": map[string]any{
		"kind": "docker_compose_service", "project": project, "service": "app", "container_name": project + "-app-1",
	}}
	if status != nil {
		metadata[jobs.OwnApplicationStatusKey] = status
	}
	return controlplane.ServiceRuntime{ID: id, ServerID: testServer, Metadata: metadata}
}

func adoptionRow(name, state string, security, monitoring bool) controlplane.ServiceRuntime {
	return controlplane.ServiceRuntime{ID: "orig-" + name, ServerID: testServer, Metadata: map[string]any{jobs.OwnApplicationAdoptionKey: map[string]any{
		"profile_ref": stackkitcommand.OwnApplicationAdoptedProfile, "state": state, "name": name,
		"integration_options": map[string]any{"security_observability": security, "monitoring_integration": monitoring},
	}}}
}

func project(name string) string { return "stackkit-own-" + name + "-" + testNode }

// The single resolver: exact project, adoption state, the node's status
// before the Stack it record. No name matches by prefix.
func TestResolveStackedApplicationsMatrix(t *testing.T) {
	rows := []controlplane.ServiceRuntime{
		adoptionRow("blog", "stacked", true, true),
		adoptionRow("notes", "stacked", false, false),
		adoptionRow("restored", "restored", true, true),
		adoptionRow("optout", "stacked", true, true),
		adoptionRow("gone", "released", true, true),
		ownRow("r-blog", project("blog"), nil),
		ownRow("r-blog-staging", project("blog-staging"), nil), // non-adopted sibling, no status
		ownRow("r-notes", project("notes"), nil),
		ownRow("r-restored", project("restored"), nil),
		ownRow("r-optout", project("optout"), map[string]any{"name": "optout", "job_id": "j", "integration_options": map[string]any{"security_observability": false, "monitoring_integration": false}}),
		ownRow("r-gone", project("gone"), map[string]any{"name": "gone", "job_id": "j", "state": "removed"}),
		// A status naming another application on this row is ignored.
		ownRow("r-wrong", project("wrong"), map[string]any{"name": "blog", "job_id": "j", "integration_options": map[string]any{"security_observability": false}}),
	}
	other := adoptionRow("elsewhere", "stacked", true, true)
	other.ServerID = "srv-2"
	rows = append(rows, other)

	apps := jobs.ResolveStackedApplications(rows, testServer, testNode)
	type want struct{ stacked, security, monitoring bool }
	for label, c := range map[string]struct {
		project string
		want    want
	}{
		"opted in":                       {project("blog"), want{true, true, true}},
		"not opted in":                   {project("notes"), want{true, false, false}},
		"restored to the original":       {project("restored"), want{}},
		"opted out later (status first)": {project("optout"), want{true, false, false}},
		"removed (status removed)":       {project("gone"), want{}},
		"sibling sharing a name prefix":  {project("blog-staging"), want{}},
		"unknown application":            {project("wrong"), want{}},
		"another server's application":   {"stackkit-own-elsewhere-" + testNode, want{}},
	} {
		app, ok := apps[c.project]
		if got := (want{ok, app.Security, app.Monitoring}); got != c.want {
			t.Errorf("%s: got %+v, want %+v", label, got, c.want)
		}
	}
	if len(jobs.ResolveStackedApplications(rows, testServer, "")) != 0 {
		t.Error("without the node nothing may resolve")
	}
}

func TestOwnApplicationNodeRef(t *testing.T) {
	for kit, want := range map[string]string{"basement-kit": "main", "modern-homelab": "home-main", "cloud-kit": "", "": ""} {
		got, ok := jobs.OwnApplicationNodeRef(&controlplane.Stack{Config: map[string]any{"stackkit": kit}})
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", kit, got, ok)
		}
	}
}

// Only rows that run exactly an opted-in stacked application store a
// registration; every other row loses one it carries. A release without the
// operation is shown on each opted-in row.
func TestMonitoringRegistrations(t *testing.T) {
	stale := ownRow("r-blog-staging", project("blog-staging"), nil)
	stale.Metadata[controlplane.ServiceMonitoringRegistrationKey] = map[string]any{"registered": true, "job_id": "old"}
	rows := []controlplane.ServiceRuntime{
		adoptionRow("blog", "stacked", false, true),
		adoptionRow("wiki", "stacked", false, true),
		adoptionRow("notes", "stacked", false, false),
		ownRow("r-blog", project("blog"), nil),
		ownRow("r-wiki", project("wiki"), nil),
		ownRow("r-notes", project("notes"), nil),
		stale,
	}
	answer := stackkitcommand.MonitoringReconcileResult{Status: "reconciled", Monitoring: "uptime-kuma",
		Applications: []stackkitcommand.MonitoringApplication{{Name: "blog", Registered: true}, {Name: "blog-staging", Registered: true}}}
	got := jobs.MonitoringRegistrations(rows, testServer, testNode, answer, "job-1", time.Unix(0, 0))
	if r := got["r-blog"]; r == nil || !r.Registered || r.ReasonCode != "" {
		t.Errorf("opted-in application: %+v", r)
	}
	if r := got["r-wiki"]; r == nil || r.Registered || r.ReasonCode != jobs.MonitoringNotReported {
		t.Errorf("an opted-in application the node did not name: %+v", r)
	}
	if r, present := got["r-blog-staging"]; !present || r != nil {
		t.Errorf("a non-adopted sibling must lose its registration, got %+v present=%v", r, present)
	}
	if _, present := got["r-notes"]; present {
		t.Error("a row that is not opted in and carries nothing must stay untouched")
	}
	unavailable := jobs.MonitoringRegistrations(rows, testServer, testNode, stackkitcommand.MonitoringReconcileResult{Status: jobs.MonitoringReleaseUnavailable, Monitoring: "none"}, "job-2", time.Unix(0, 0))
	for _, id := range []string{"r-blog", "r-wiki"} {
		if r := unavailable[id]; r == nil || r.Registered || r.ReasonCode != jobs.MonitoringReleaseUnavailable {
			t.Errorf("%s: release unavailable not shown: %+v", id, r)
		}
	}
}

func TestMonitoringFingerprint(t *testing.T) {
	if monitoringFingerprint(nil, true) != "" || monitoringFingerprint([]string{}, false) != "" {
		t.Fatal("no choice must give no fingerprint")
	}
	a := monitoringFingerprint([]string{"b", "a"}, true)
	if a == "" || a != monitoringFingerprint([]string{"a", "b"}, true) {
		t.Fatal("the fingerprint must be order independent")
	}
	if a == monitoringFingerprint([]string{"a", "b"}, false) || a == monitoringFingerprint([]string{"a"}, true) {
		t.Fatal("Kuma's presence and the chosen set must change the fingerprint")
	}
}

func testReleasePin() *agentpb.StackKitReleasePin {
	return &agentpb.StackKitReleasePin{Version: "v0.66.0", PlatformOs: "linux", PlatformArch: "amd64", ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64)}
}

func reconcileCommand() *agentpb.StackKitCommand {
	return &agentpb.StackKitCommand{CommandId: "mon-1", Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_MONITORING_RECONCILE, WorkingDirectory: "/opt/stackkit", Release: testReleasePin()}
}

func TestMonitoringReconcileContract(t *testing.T) {
	for name, mutate := range map[string]func(*agentpb.StackKitCommand){
		"owner approved": func(c *agentpb.StackKitCommand) { c.OwnerApproved = true },
		"dry run":        func(c *agentpb.StackKitCommand) { c.DryRun = true },
		"service":        func(c *agentpb.StackKitCommand) { c.ServiceKey = "blog" },
		"application":    func(c *agentpb.StackKitCommand) { c.OwnApplicationName = "blog" },
		"capability":     func(c *agentpb.StackKitCommand) { c.AdvancedCapability = []byte("x") },
	} {
		command := reconcileCommand()
		mutate(command)
		if err := stackkitcommand.ValidateCommand(command); err == nil {
			t.Errorf("%s: admitted", name)
		}
	}
	result := func(data any) *agentpb.StackKitResult {
		raw, _ := json.Marshal(map[string]any{"schemaVersion": stackkitcommand.CommandResultVersion, "command": "stackkit monitoring reconcile", "status": "success", "data": data})
		return &agentpb.StackKitResult{CommandId: "mon-1", Release: testReleasePin(), Success: true, CommandResultJson: raw, CommandResultSchemaVersion: stackkitcommand.CommandResultVersion, EventsSchemaVersion: stackkitcommand.RolloutEventVersion}
	}
	for name, data := range map[string]map[string]any{
		"unknown status":    {"apiVersion": stackkitcommand.MonitoringReconcileResultVersion, "monitoring": "uptime-kuma", "status": "fine", "applications": []any{}},
		"unknown stack":     {"apiVersion": stackkitcommand.MonitoringReconcileResultVersion, "monitoring": "nagios", "status": "reconciled", "applications": []any{}},
		"invalid name":      {"apiVersion": stackkitcommand.MonitoringReconcileResultVersion, "monitoring": "uptime-kuma", "status": "reconciled", "applications": []any{map[string]any{"name": "../x", "registered": true}}},
		"unknown reason":    {"apiVersion": stackkitcommand.MonitoringReconcileResultVersion, "monitoring": "uptime-kuma", "status": "reconciled", "applications": []any{map[string]any{"name": "blog", "reasonCode": "free text"}}},
		"wrong api version": {"apiVersion": "x", "monitoring": "uptime-kuma", "status": "reconciled", "applications": []any{}},
	} {
		if _, err := stackkitcommand.ParseMonitoringReconcileResult(reconcileCommand(), result(data)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	valid := map[string]any{"apiVersion": stackkitcommand.MonitoringReconcileResultVersion, "monitoring": "uptime-kuma", "status": "reconciled",
		"applications": []any{map[string]any{"name": "blog", "registered": true}, map[string]any{"name": "wiki", "reasonCode": "monitoring_auth_required"}}}
	if got, err := stackkitcommand.ParseMonitoringReconcileResult(reconcileCommand(), result(valid)); err != nil || len(got.Applications) != 2 || !got.Applications[0].Registered {
		t.Fatalf("a valid answer was refused: %v %+v", err, got)
	}
}

func TestMissingPackageCapabilityIsRecognized(t *testing.T) {
	if !missingPackageCapability(&agentcontrol.MissingCapabilityError{AgentID: "a", Capability: stackkitcommand.HostContainerPackagesCapability}) ||
		!missingPackageCapability(errors.New(`agent "a" does not advertise `+stackkitcommand.HostContainerPackagesCapability)) {
		t.Fatal("an older Guard must be recognized on both command channels")
	}
	if missingPackageCapability(&agentcontrol.MissingCapabilityError{Capability: stackkitcommand.HostInspectCapability}) || missingPackageCapability(errors.New("timeout")) || missingPackageCapability(nil) {
		t.Fatal("other failures are not a missing capability")
	}
}

func withStatus(row controlplane.ServiceRuntime, status map[string]any) controlplane.ServiceRuntime {
	row.Metadata[jobs.OwnApplicationStatusKey] = status
	return row
}

func adoptionAt(row controlplane.ServiceRuntime, id string, at time.Time) controlplane.ServiceRuntime {
	row.ID = id
	row.Metadata[jobs.OwnApplicationAdoptionKey].(map[string]any)["projected_at"] = at.Format(time.RFC3339Nano)
	return row
}

func resolvedOf(rows []controlplane.ServiceRuntime, name string) (jobs.StackedApplication, bool) {
	app, ok := jobs.ResolveStackedApplications(rows, testServer, testNode)[project(name)]
	return app, ok
}

// Several rows of one application never resolve by row order: the newest
// status wins, removal wins a tie, a timed status beats an untimed one, and
// the newest Stack it record of a name wins.
func TestResolverPrecedenceAcrossRows(t *testing.T) {
	t1, t2 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	optIn := map[string]any{"security_observability": true, "monitoring_integration": true}
	optOut := map[string]any{"security_observability": false, "monitoring_integration": false}
	for label, c := range map[string]struct {
		statuses   []map[string]any
		wantOK     bool
		wantSecure bool
	}{
		"newer removal wins":         {[]map[string]any{{"at": t1, "integration_options": optIn}, {"at": t2, "state": "removed"}}, false, false},
		"newer opt-out wins":         {[]map[string]any{{"at": t1, "integration_options": optIn}, {"at": t2, "integration_options": optOut}}, true, false},
		"newer opt-in wins":          {[]map[string]any{{"at": t1, "integration_options": optOut}, {"at": t2, "integration_options": optIn}}, true, true},
		"removal wins a tie":         {[]map[string]any{{"at": t1, "integration_options": optIn}, {"at": t1, "state": "removed"}}, false, false},
		"opt-out wins a tie":         {[]map[string]any{{"at": t1, "integration_options": optIn}, {"at": t1, "integration_options": optOut}}, true, false},
		"timed beats untimed":        {[]map[string]any{{"integration_options": optOut}, {"at": t1, "integration_options": optIn}}, true, true},
		"untimed removal still wins": {[]map[string]any{{"integration_options": optIn}, {"state": "removed"}}, false, false},
	} {
		for _, order := range [][2]int{{0, 1}, {1, 0}} {
			rows := []controlplane.ServiceRuntime{adoptionRow("app", "stacked", true, true)}
			for k, i := range order {
				status := map[string]any{"name": "app", "job_id": fmt.Sprintf("j%d", i)}
				for key, value := range c.statuses[i] {
					if at, ok := value.(time.Time); ok {
						value = at.Format(time.RFC3339Nano)
					}
					status[key] = value
				}
				rows = append(rows, withStatus(ownRow(fmt.Sprintf("r-%c", 'a'+k), project("app"), nil), status))
			}
			app, ok := resolvedOf(rows, "app")
			if ok != c.wantOK || (ok && app.Security != c.wantSecure) {
				t.Errorf("%s (order %v): ok=%v security=%v", label, order, ok, app.Security)
			}
		}
	}
	for _, order := range [][]int{{0, 1}, {1, 0}} {
		records := []controlplane.ServiceRuntime{
			adoptionAt(adoptionRow("app", "stacked", true, true), "orig-1", t1),
			adoptionAt(adoptionRow("app", "restored", true, true), "orig-2", t2),
		}
		rows := []controlplane.ServiceRuntime{records[order[0]], records[order[1]], ownRow("r", project("app"), nil)}
		if _, ok := resolvedOf(rows, "app"); ok {
			t.Errorf("a newer restore must win over an older stack (order %v)", order)
		}
		records[0] = adoptionAt(adoptionRow("app", "stacked", true, true), "orig-1", t2)
		records[1] = adoptionAt(adoptionRow("app", "restored", true, true), "orig-2", t1)
		rows = []controlplane.ServiceRuntime{records[order[0]], records[order[1]], ownRow("r", project("app"), nil)}
		if _, ok := resolvedOf(rows, "app"); !ok {
			t.Errorf("a newer stack must win over an older restore (order %v)", order)
		}
	}
}

func TestResolverSiblingsNamesAndOptions(t *testing.T) {
	malformed := adoptionRow("broken", "stacked", false, false)
	malformed.Metadata[jobs.OwnApplicationAdoptionKey].(map[string]any)["integration_options"] = "yes"
	missing := adoptionRow("plain", "released", false, false)
	delete(missing.Metadata[jobs.OwnApplicationAdoptionKey].(map[string]any), "integration_options")
	rows := []controlplane.ServiceRuntime{
		adoptionRow("blog", "stacked", true, true),
		adoptionRow("blog-staging", "stacked", false, false), // adopted, opted out, shares a prefix
		adoptionRow("main-db", "released", true, false),      // name contains the node ref
		adoptionRow("Blog2", "stacked", true, true),          // not a lower-case project
		missing,
		malformed,
		ownRow("r-blog", project("blog"), nil),
		ownRow("r-staging", project("blog-staging"), nil),
		ownRow("r-nonadopted", project("blog-prod"), map[string]any{"name": "blog-prod", "job_id": "j", "integration_options": map[string]any{"security_observability": true}}),
		ownRow("r-maindb", project("main-db"), nil),
		ownRow("r-blog2", project("blog2"), nil),
		ownRow("r-plain", project("plain"), nil),
	}
	apps := jobs.ResolveStackedApplications(rows, testServer, testNode)
	if app := apps[project("blog")]; !app.Security || !app.Monitoring {
		t.Error("opted-in application lost its choice")
	}
	if app, ok := apps[project("blog-staging")]; !ok || app.Security || app.Monitoring {
		t.Errorf("adopted, opted-out prefix sibling: %+v %v", app, ok)
	}
	if _, ok := apps[project("blog-prod")]; ok {
		t.Error("a non-adopted sibling with its own status must not resolve")
	}
	if app, ok := apps[project("main-db")]; !ok || !app.Security {
		t.Error("a standing released adoption whose name contains the node ref must resolve")
	}
	if _, ok := apps[project("blog2")]; ok {
		t.Error("names match exactly, case included")
	}
	if app, ok := apps[project("plain")]; !ok || app.Security || app.Monitoring {
		t.Errorf("missing options mean off: %+v %v", app, ok)
	}
	if _, ok := apps[project("broken")]; ok {
		t.Error("a malformed Stack it record must not resolve")
	}
}

func ownInventoryService(projectName, image string) workerInventoryService {
	return workerInventoryService{Key: "svc", Image: image, RuntimeIdentity: map[string]string{
		"kind": "docker_compose_service", "project": projectName, "service": "app", "container_name": projectName + "-app-1",
	}}
}

// The feed path (#5475) evaluates only an opted-in stacked application, with
// that application's own source image.
func TestFeedNoticePathUsesTheResolver(t *testing.T) {
	blog := adoptionRow("blog", "stacked", true, true)
	blog.Metadata[jobs.OwnApplicationAdoptionKey].(map[string]any)["source_image"] = "ghcr.io/example/blog:1.2.3"
	rows := []controlplane.ServiceRuntime{
		blog, adoptionRow("optout", "stacked", true, true), adoptionRow("gone", "stacked", true, true),
		ownRow("r-optout", project("optout"), map[string]any{"name": "optout", "job_id": "j", "integration_options": map[string]any{"security_observability": false}}),
		ownRow("r-gone", project("gone"), map[string]any{"name": "gone", "job_id": "j", "state": "removed"}),
	}
	apps := jobs.ResolveStackedApplications(rows, testServer, testNode)
	if image, ok := ownApplicationFeedImage(ownInventoryService(project("blog"), "sha256:local"), apps); !ok || image != "ghcr.io/example/blog:1.2.3" {
		t.Errorf("opted-in application: %q %v", image, ok)
	}
	for _, name := range []string{"blog-staging", "optout", "gone", "unknown"} {
		if image, ok := ownApplicationFeedImage(ownInventoryService(project(name), "x"), apps); ok {
			t.Errorf("%s must not reach the feed (image %q)", name, image)
		}
	}
	if _, ok := ownApplicationFeedImage(workerInventoryService{Image: "nginx"}, apps); ok {
		t.Error("a non-own-application service is not resolved here")
	}
}

func resolverOver(rows []controlplane.ServiceRuntime) *stackedResolver {
	return &stackedResolver{
		stack: func(context.Context, string, string) (*controlplane.Stack, error) {
			return &controlplane.Stack{Config: map[string]any{"stackkit": "basement-kit"}}, nil
		},
		rows: func(context.Context, string, string) ([]controlplane.ServiceRuntime, error) { return rows, nil },
	}
}

// The cut guard: an owner's management of a stacked application on the
// service page is #5475's, unchanged by this change. With a connected server
// and a release that dispatches every own-application step, a running stacked
// application offers exactly main's actions; the optional integration lines
// come only from the resolver.
func TestManagementActionsAsOnMain(t *testing.T) {
	blog := adoptionRow("blog", "stacked", true, false)
	own := ownRow("r-blog", project("blog"), nil)
	rows := []controlplane.ServiceRuntime{blog, own}
	for i := range rows {
		rows[i].TenantID, rows[i].StackID = "t", "s"
	}
	own = rows[1]
	var operations []stackkitrelease.AdvancedOperation
	for _, operation := range stackkitcommand.OwnApplicationOperations() {
		operations = append(operations, stackkitrelease.AdvancedOperation{Operation: operation, Status: "available", Argv: []string{"app", "own"}})
	}
	h := &serviceRuntimeHandlers{releaseCatalog: func(context.Context, string, string) (stackkitrelease.AdvancedOperationsCatalog, error) {
		return stackkitrelease.AdvancedOperationsCatalog{ReleaseVersion: "v0.66.13", Operations: operations}, nil
	}}
	ctx := withOwnApplicationNames(context.Background(), rows)
	ctx = withStackedResolver(ctx, resolverOver(rows))
	server := &controlplane.ServerRuntime{ID: testServer, ConnectionState: string(serverregistry.ConnectionConnected)}
	out := h.ownApplicationProjection(ctx, own, server, "running")
	want := []string{ownAppActionStatus, ownAppActionLogs, ownAppActionStop, ownAppActionRestart, ownAppActionUpdate, ownAppActionRollback, ownAppActionBackup, ownAppActionRemove}
	if out == nil || out.Name != "blog" || out.ReasonCode != "" || !slices.Equal(out.Actions, want) {
		t.Fatalf("management of a stacked application changed: %+v", out)
	}
	if out.Security == nil || out.Monitoring != nil {
		t.Errorf("optional lines must follow the resolver: security=%v monitoring=%v", out.Security, out.Monitoring)
	}
}

// The optional lines resolve by the row's own ID, so a server ID rewritten
// for display does not change them, and a sibling sharing a prefix gets none.
func TestOptionalLinesFromTheResolverOnly(t *testing.T) {
	rows := []controlplane.ServiceRuntime{adoptionRow("blog", "stacked", true, true), ownRow("r-blog", project("blog"), nil), ownRow("r-staging", project("blog-staging"), nil)}
	for i := range rows {
		rows[i].TenantID, rows[i].StackID = "t", "s"
	}
	h := &serviceRuntimeHandlers{}
	ctx := withStackedResolver(context.Background(), resolverOver(rows))
	displayed := rows[1]
	displayed.ServerID = "server-uuid-for-display"
	if security, monitoring := h.optionalIntegrationResults(ctx, displayed); security == nil || monitoring == nil {
		t.Error("a rewritten server ID must not hide the optional lines")
	}
	if security, monitoring := h.optionalIntegrationResults(ctx, rows[2]); security != nil || monitoring != nil {
		t.Error("a sibling sharing a prefix gets no optional line")
	}
	seeded := h.withStackedRows(context.Background(), rows)
	if security, _ := h.optionalIntegrationResults(seeded, rows[1]); security != nil {
		t.Error("without a stack record the resolver must fail closed")
	}
}

func optionsOf(security, monitoring bool) map[string]any {
	return map[string]any{"security_observability": security, "monitoring_integration": monitoring}
}

// The status a row shows follows the node's signed record: an omitted choice
// is off, and an update or checkpoint result neither refreshes the time nor
// re-enables a choice.
func TestStatusMergeForTheOptionalIntegrations(t *testing.T) {
	t1, t2 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	on := jobs.OwnApplicationStatus{Name: "app", State: "running", JobID: "j1", At: t1, IntegrationOptions: &jobs.StackItIntegrationOptions{SecurityObservability: true}}
	omitted := jobs.MergeOwnApplicationStatus(on, "app", stackkitcommand.OwnApplicationStatus, "j2",
		stackkitcommand.OwnApplicationResult{APIVersion: stackkitcommand.OwnApplicationResultVersion, State: "running"}, t2)
	if omitted.IntegrationOptions == nil || omitted.IntegrationOptions.SecurityObservability || !omitted.At.Equal(t2) {
		t.Errorf("an omitted choice must be off: %+v", omitted)
	}
	update := jobs.MergeOwnApplicationStatus(on, "app", stackkitcommand.OwnApplicationUpdateReview, "j3",
		stackkitcommand.OwnApplicationResult{APIVersion: stackkitcommand.OwnApplicationUpdateResultVersion, Checkpoint: &stackkitcommand.OwnApplicationCheckpoint{OperationID: "op", State: "retained"}}, t2)
	if !update.At.Equal(t1) || update.JobID != "j1" || update.Checkpoint == nil {
		t.Errorf("an update result must change only the checkpoint: %+v", update)
	}
	// Multi-service project: web opted in at t1, db opted out at t2, then an
	// update on web: web keeps t1, so db's opt-out stays the newest.
	web := withStatus(ownRow("r-web", project("app"), nil), map[string]any{"name": "app", "job_id": "j1", "at": t1.Format(time.RFC3339Nano), "integration_options": optionsOf(true, true)})
	db := withStatus(ownRow("r-db", project("app"), nil), map[string]any{"name": "app", "job_id": "j2", "at": t2.Format(time.RFC3339Nano), "integration_options": optionsOf(false, false)})
	rows := []controlplane.ServiceRuntime{adoptionRow("app", "stacked", true, true), web, db}
	if app, ok := resolvedOf(rows, "app"); !ok || app.Security || app.Monitoring {
		t.Errorf("the newer opt-out on another service must stand: %+v %v", app, ok)
	}
	tie := []controlplane.ServiceRuntime{adoptionRow("app", "stacked", true, true),
		withStatus(ownRow("r-a", project("app"), nil), map[string]any{"name": "app", "job_id": "a", "at": t1.Format(time.RFC3339Nano), "integration_options": optionsOf(true, false)}),
		withStatus(ownRow("r-b", project("app"), nil), map[string]any{"name": "app", "job_id": "b", "at": t1.Format(time.RFC3339Nano), "integration_options": optionsOf(false, true)})}
	if app, ok := resolvedOf(tie, "app"); !ok || app.Security || app.Monitoring {
		t.Errorf("a tie that enables a different integration on each side must enable neither: %+v", app)
	}
	standingTie := []controlplane.ServiceRuntime{adoptionAt(adoptionRow("app", "stacked", true, false), "o1", t1), adoptionAt(adoptionRow("app", "released", false, true), "o2", t1), ownRow("r", project("app"), nil)}
	if app, ok := resolvedOf(standingTie, "app"); !ok || app.Security || app.Monitoring {
		t.Errorf("a tie between standing records must enable neither: %+v", app)
	}
}

// A re-stack after a removal is a new generation: the earlier removal no
// longer hides it once stacked_at is recorded; a record from before the field
// keeps every status, as before.
func TestRestackAfterRemoval(t *testing.T) {
	t1, t2, t3 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	removed := withStatus(ownRow("r-old", project("app"), nil), map[string]any{"name": "app", "job_id": "j", "at": t2.Format(time.RFC3339Nano), "state": "removed"})
	restacked := adoptionAt(adoptionRow("app", "stacked", true, true), "orig", t3)
	restacked.Metadata[jobs.OwnApplicationAdoptionKey].(map[string]any)["stacked_at"] = t3.Format(time.RFC3339Nano)
	if app, ok := resolvedOf([]controlplane.ServiceRuntime{restacked, removed, ownRow("r-new", project("app"), nil)}, "app"); !ok || !app.Security {
		t.Errorf("a re-stack with stacked_at must not be hidden by the earlier removal: %+v %v", app, ok)
	}
	legacy := adoptionAt(adoptionRow("app", "stacked", true, true), "orig", t3)
	if _, ok := resolvedOf([]controlplane.ServiceRuntime{legacy, removed}, "app"); ok {
		t.Error("a record without stacked_at keeps every status (the removal stands)")
	}
	opted := withStatus(ownRow("r-old", project("app"), nil), map[string]any{"name": "app", "job_id": "j", "at": t1.Format(time.RFC3339Nano), "integration_options": optionsOf(false, false)})
	if app, ok := resolvedOf([]controlplane.ServiceRuntime{restacked, opted}, "app"); !ok || !app.Security || !app.Monitoring {
		t.Errorf("an older generation's opt-out must not override the re-stack's choice: %+v", app)
	}
}

// The kit is found under every storage shape Homelab uses; a kit without a
// single home node, or none, resolves nothing.
func TestOwnApplicationNodeRefStorageShapes(t *testing.T) {
	for label, c := range map[string]struct {
		stack controlplane.Stack
		want  string
	}{
		"stackkit_foundation":    {controlplane.Stack{Config: map[string]any{"stackkit_foundation": "basement-kit"}}, "main"},
		"kit":                    {controlplane.Stack{Config: map[string]any{"kit": "modern-homelab"}}, "home-main"},
		"catalog ref in summary": {controlplane.Stack{RuntimeSummary: map[string]any{"stackkit_catalog_ref": "basement"}}, "main"},
		"nested metadata":        {controlplane.Stack{Config: map[string]any{"metadata": map[string]any{"stackkit": "basement-kit"}}}, "main"},
		"nested options":         {controlplane.Stack{Config: map[string]any{"options": map[string]any{"kit": "basement-kit"}}}, "main"},
		"version suffix":         {controlplane.Stack{Config: map[string]any{"stackkit": "basement-kit@0.66.13"}}, "main"},
		"rollout binding":        {controlplane.Stack{Config: map[string]any{jobs.StackKitRolloutBindingResultField: map[string]any{"stackkit": "modern-homelab@1.2.3", "spec_path": "stack-spec.yaml"}}}, "home-main"},
		"cloud kit":              {controlplane.Stack{Config: map[string]any{"stackkit": "cloud-kit"}}, ""},
		"none":                   {controlplane.Stack{}, ""},
	} {
		got, ok := jobs.OwnApplicationNodeRef(&c.stack)
		if got != c.want || ok != (c.want != "") {
			t.Errorf("%s: %q %v", label, got, ok)
		}
	}
}
