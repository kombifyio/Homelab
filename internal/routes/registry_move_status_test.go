package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// The registry's move_status (homelab/docs/APPLICATION-MOVE-UNWIND.md,
// section 10; review of part 7, F5 and F6): each application gets the newest
// native move of its owner that covers it on its source node, a use-case move
// covers every member of the use case, a newer move that ended hides an older
// unfinished one, and another owner's or another tenant's move is never
// attached.

func seedRegistryMove(t *testing.T, store *controlplane.MemoryStore, at time.Time, id, tenant, owner, jobState string, request, outcome map[string]any) {
	t.Helper()
	store.SetNow(func() time.Time { return at })
	full := map[string]any{"tenant_id": tenant, "owner_id": owner, "engine": "native",
		"source": map[string]any{"stack_id": "source-stack", "agent_id": "source-agent", "node_ref": "node-src"}}
	for key, value := range request {
		full[key] = value
	}
	payload := map[string]any{"tenant_id": tenant, "owner_id": owner, "workload_relocation": full}
	if _, err := store.CreateJob(t.Context(), controlplane.UpsertJobRequest{ID: id, TenantID: tenant, StackID: "source-stack", Type: "workload_relocation",
		State: jobState, Payload: payload, Result: map[string]any{"workload_relocation": outcome}}); err != nil {
		t.Fatal(err)
	}
}

func TestRegistryMoveStatusAttachesTheNewestMoveOfTheOwner(t *testing.T) {
	store := controlplane.NewMemoryStore()
	base := time.Now().UTC().Add(-time.Hour)
	interrupted := func(state string) map[string]any { return map[string]any{"state": state, "unwind_protocol": 1} }
	photos := map[string]any{"use_case": "photos"}
	paperless := map[string]any{"workloads": []any{"paperless"}}
	nextcloud := map[string]any{"workloads": []any{"nextcloud"}}
	seedRegistryMove(t, store, base.Add(1*time.Minute), "move-photos", "tenant-1", "owner-1", "failed", photos, interrupted("transferring"))
	seedRegistryMove(t, store, base.Add(2*time.Minute), "move-paperless-z-older", "tenant-1", "owner-1", "failed", paperless, interrupted("exporting"))
	seedRegistryMove(t, store, base.Add(3*time.Minute), "move-paperless-a-newer", "tenant-1", "owner-1", "failed", paperless, interrupted("aborted"))
	seedRegistryMove(t, store, base.Add(4*time.Minute), "move-other-owner", "tenant-1", "owner-2", "failed", nextcloud, interrupted("transferring"))
	seedRegistryMove(t, store, base.Add(5*time.Minute), "move-other-tenant", "tenant-2", "owner-1", "failed", nextcloud, interrupted("transferring"))

	stack := controlplane.Stack{ID: "source-stack", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Config: map[string]any{
		"stack_spec_v2": map[string]any{"workloads": map[string]any{
			"immich":    map[string]any{"useCase": "photos"},
			"immich-ml": map[string]any{"useCase": "photos"},
			"paperless": map[string]any{},
			"nextcloud": map[string]any{},
		}},
	}}
	service := func(stackID, runtimeRef string) registryService {
		return registryService{Name: runtimeRef, KitDeploymentID: stackID, statusRuntimeRef: runtimeRef}
	}
	payload := registryPayload{Services: []registryService{
		service("source-stack", "immich-node-src"),
		service("source-stack", "IMMICH-ML-node-src"),
		service("source-stack", "paperless-node-src"),
		service("source-stack", "nextcloud-node-src"),
		service("source-stack", "immich-node-other"),
		service("other-stack", "immich-node-src"),
		service("source-stack", ""),
	}}
	h := registryRouteHandlers{jobStore: store}
	event := &httpx.Event{Request: httptest.NewRequest(http.MethodGet, "/api/v1/registry/services", nil), Response: httptest.NewRecorder()}
	if err := h.attachRegistryMoveStatuses(event, &payload, "tenant-1", "owner-1", []controlplane.Stack{stack, {ID: "other-stack", TenantID: "tenant-1", OwnerSubjectID: "owner-1"}}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	for index, want := range []string{"move-photos", "move-photos", "", "", "", "", ""} {
		got := payload.Services[index].MoveStatus
		switch {
		case want == "" && got != nil:
			t.Fatalf("service %d (%s) shows %+v", index, payload.Services[index].Name, *got)
		case want != "" && (got == nil || got.JobID != want):
			t.Fatalf("service %d (%s) shows %+v, want %s", index, payload.Services[index].Name, got, want)
		}
	}
	photosStatus := payload.Services[0].MoveStatus
	if photosStatus.JobState != "failed" || photosStatus.OutcomeState != "transferring" || photosStatus.UnwindProtocol != 1 || !photosStatus.CanUnwind {
		t.Fatalf("move_status %+v", *photosStatus)
	}

	// Without the newer ended move the older unfinished one is the newest
	// and is shown.
	alone := controlplane.NewMemoryStore()
	seedRegistryMove(t, alone, base.Add(2*time.Minute), "move-paperless-z-older", "tenant-1", "owner-1", "failed", paperless, interrupted("exporting"))
	payload = registryPayload{Services: []registryService{service("source-stack", "paperless-node-src")}}
	if err := (registryRouteHandlers{jobStore: alone}).attachRegistryMoveStatuses(event, &payload, "tenant-1", "owner-1", []controlplane.Stack{stack}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if got := payload.Services[0].MoveStatus; got == nil || got.JobID != "move-paperless-z-older" || got.CanUnwind {
		t.Fatalf("the only move shows %+v", got)
	}
}

// A move holds its application paused and often locked: the runtime ref the
// status is matched on does not depend on the lock or the management state.
func TestRegistryRuntimeRefIgnoresTheMoveLock(t *testing.T) {
	row := controlplane.ServiceRuntime{Source: serviceregistry.SourceStackKitsInventory, ServerID: "server-1",
		Metadata: map[string]any{"runtime_identity": map[string]any{"adapter": "application-compose", "runtime_ref": " immich-node-src "}}}
	row.MutationLock.State = "locked"
	if got := registryRuntimeRef(row); got != "immich-node-src" {
		t.Fatalf("runtime ref %q", got)
	}
	row.Source = "observed"
	if got := registryRuntimeRef(row); got != "" {
		t.Fatalf("a row outside the StackKits inventory gave %q", got)
	}
}

// Review of part 7, D3: the same through GET /api/v1/registry/services, with
// use-case membership from the pinned use-case catalog (no explicit marker in
// the spec): use case photos is the workload photos and configures
// photos-share.
func TestRegistryServicesShowsMoveStatusThroughTheHandler(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: "source-stack", TenantID: "tenant-1", OwnerSubjectID: "owner-1", Name: "Source", Status: "running",
		Config: map[string]any{"stack_spec_v2": map[string]any{"workloads": map[string]any{"photos": map[string]any{}, "photos-share": map[string]any{}, "nextcloud": map[string]any{}}}}}); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{"photos", "photos-share", "nextcloud"} {
		if _, err := store.UpsertServiceRuntime(ctx, controlplane.ServiceRuntime{ID: "svc-" + ref, TenantID: "tenant-1", StackID: "source-stack", ServiceKey: ref, Name: ref,
			Source:   serviceregistry.SourceStackKitsInventory,
			Metadata: map[string]any{"runtime_identity": map[string]any{"adapter": "application-compose", "runtime_ref": ref + "-node-src"}}}); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().UTC().Add(-time.Hour)
	seedRegistryMove(t, store, base, "move-photos", "tenant-1", "owner-1", "failed", map[string]any{"use_case": "photos"},
		map[string]any{"state": "source_resume_required", "unwind_protocol": 1})
	// A newer move of the same use case that changed nothing hides nothing.
	seedRegistryMove(t, store, base.Add(time.Minute), "move-photos-preflight", "tenant-1", "owner-1", "failed", map[string]any{"use_case": "photos"},
		map[string]any{"state": "preflight_failed", "unwind_protocol": 1})
	seedRegistryMove(t, store, base.Add(2*time.Minute), "move-other-owner", "tenant-1", "owner-2", "failed", map[string]any{"workloads": []any{"nextcloud"}},
		map[string]any{"state": "transferring", "unwind_protocol": 1})
	h := registryRouteHandlers{stackStore: store, registryStore: store, jobStore: store, serviceStore: store}
	read := func(who *identity.Identity) (int, map[string]*registryMoveStatus) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/registry/services", nil)
		req = req.WithContext(identity.NewContext(ctx, who))
		rec := httptest.NewRecorder()
		if err := h.services(&httpx.Event{Request: req, Response: rec}); err != nil {
			t.Fatalf("registry read: %v", err)
		}
		var body struct {
			Data struct {
				Services []struct {
					ID         string              `json:"id"`
					MoveStatus *registryMoveStatus `json:"move_status"`
				} `json:"services"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("registry body %s: %v", rec.Body.String(), err)
		}
		out := map[string]*registryMoveStatus{}
		for _, service := range body.Data.Services {
			out[service.ID] = service.MoveStatus
		}
		return rec.Code, out
	}
	code, services := read(&identity.Identity{UserID: "owner-1", OrgID: "tenant-1"})
	if code != http.StatusOK || len(services) != 3 {
		t.Fatalf("registry answered %d with %v", code, services)
	}
	for _, name := range []string{"svc-photos", "svc-photos-share"} {
		if got := services[name]; got == nil || got.JobID != "move-photos" || got.OutcomeState != "source_resume_required" || !got.CanUnwind {
			t.Fatalf("%s shows %+v", name, got)
		}
	}
	if got := services["svc-nextcloud"]; got != nil {
		t.Fatalf("another owner's move shows on nextcloud: %+v", *got)
	}
	// The same tenant and stack read by another owner lists none of them.
	if code, services = read(&identity.Identity{UserID: "owner-2", OrgID: "tenant-1"}); code != http.StatusOK || len(services) != 0 {
		t.Fatalf("another owner reads %d %v", code, services)
	}
}

// registryPageOf answers the page read from the separate reads of a store, or
// fails like a page transaction whose one statement failed.
type registryPageOf struct {
	*controlplane.MemoryStore
	fail error
	read int
}

func (p *registryPageOf) ReadRegistryPage(ctx context.Context, tenantID, ownerID string, now time.Time) (*controlplane.RegistryPage, error) {
	p.read++
	if p.fail != nil {
		return nil, p.fail
	}
	page := &controlplane.RegistryPage{StackJobs: map[string][]controlplane.Job{}}
	var err [6]error
	page.Stacks, err[0] = p.ListStacksByTenant(ctx, tenantID)
	page.Workers, err[1] = p.ListWorkersByTenant(ctx, tenantID)
	page.Servers, err[2] = p.ListServerRuntimesByTenant(ctx, tenantID, "")
	page.Nodes, err[3] = p.ListNodesByTenant(ctx, tenantID)
	page.Runtimes, err[4] = p.ListServiceRuntimes(ctx, tenantID, "", "") // every row is measured, so Services stays empty
	page.Moves, err[5] = p.ListWorkloadRelocationStatuses(ctx, tenantID, ownerID, now)
	return page, errors.Join(err[:]...)
}

type failingRegistryParts struct {
	*controlplane.MemoryStore
	workers, nodes error
}

func (s failingRegistryParts) ListWorkersByTenant(ctx context.Context, tenantID string) ([]controlplane.Worker, error) {
	if s.workers != nil {
		return nil, s.workers
	}
	return s.MemoryStore.ListWorkersByTenant(ctx, tenantID)
}

func (s failingRegistryParts) ListNodesByTenant(ctx context.Context, tenantID string) ([]controlplane.Node, error) {
	if s.nodes != nil {
		return nil, s.nodes
	}
	return s.MemoryStore.ListNodesByTenant(ctx, tenantID)
}

// The page read answers what the separate reads answer, for the owner alone,
// and after a failed page the separate reads decide: workers are optional,
// nodes end the request.
func TestRegistryPageReadAnswersLikeTheSeparateReads(t *testing.T) {
	ctx := t.Context()
	store := controlplane.NewMemoryStore()
	at := time.Now().UTC().Add(-time.Hour)
	for _, stack := range [][2]string{{"source-stack", "owner-1"}, {"foreign-stack", "owner-2"}} {
		if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: stack[0], TenantID: "tenant-1", OwnerSubjectID: stack[1], Name: stack[0], Status: "running"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertServiceRuntime(ctx, controlplane.ServiceRuntime{ID: "svc-" + stack[0], TenantID: "tenant-1", StackID: stack[0], ServiceKey: "photos", Name: "Photos",
			Source:   serviceregistry.SourceStackKitsInventory,
			Metadata: map[string]any{"runtime_identity": map[string]any{"adapter": "application-compose", "runtime_ref": "photos-node-src"}}}); err != nil {
			t.Fatal(err)
		}
	}
	seedRegistryMove(t, store, at, "move-photos", "tenant-1", "owner-1", "failed", map[string]any{"workloads": []any{"photos"}},
		map[string]any{"state": "source_resume_required", "unwind_protocol": 1})
	read := func(h registryRouteHandlers) (string, error) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/registry/services", nil)
		req = req.WithContext(identity.NewContext(ctx, &identity.Identity{UserID: "owner-1", OrgID: "tenant-1"}))
		rec := httptest.NewRecorder()
		err := h.services(&httpx.Event{Request: req, Response: rec})
		var body struct {
			Data json.RawMessage `json:"data"`
		}
		if err == nil && json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("registry body %s", rec.Body.String())
		}
		return string(body.Data), err
	}
	parts := registryRouteHandlers{stackStore: store, workerStore: store, registryStore: store, jobStore: store, serverStore: store, serviceStore: store}
	want, err := read(parts)
	if err != nil || !strings.Contains(want, "move-photos") || strings.Contains(want, "foreign-stack") {
		t.Fatalf("separate reads: %v %s", err, want)
	}
	page := &registryPageOf{MemoryStore: store}
	parts.page = page
	if got, err := read(parts); err != nil || got != want || page.read != 1 {
		t.Fatalf("page read: %v\n got %s\nwant %s", err, got, want)
	}
	// Without its service store the separate reads answer, as before the page.
	withoutServices := parts
	withoutServices.serviceStore = nil
	separate := withoutServices
	separate.page = nil
	wantWithout, _ := read(separate)
	if got, err := read(withoutServices); err != nil || got != wantWithout || page.read != 1 {
		t.Fatalf("without a service store: %v, page reads %d\n got %s\nwant %s", err, page.read, got, wantWithout)
	}
	page.fail = errors.New("one statement failed")
	if got, err := read(parts); err != nil || got != want {
		t.Fatalf("after a failed page: %v %s", err, got)
	}
	parts.workerStore = failingRegistryParts{MemoryStore: store, workers: errors.New("workers down")}
	if got, err := read(parts); err != nil || got != want {
		t.Fatalf("workers are optional: %v %s", err, got)
	}
	parts.registryStore = failingRegistryParts{MemoryStore: store, nodes: errors.New("nodes down")}
	if _, err := read(parts); err == nil {
		t.Fatal("a failed node read must end the request")
	}
}

// A page the database itself keeps failing is skipped for a moment; what one
// caller was refused, or one home's data, never decides for the next caller.
func TestFailedPageReadPausesOnlyForDatabaseFaults(t *testing.T) {
	store := controlplane.NewMemoryStore()
	for name, tc := range map[string]struct {
		err    error
		pauses bool
	}{
		"statement does not fit the schema": {fmt.Errorf("read: %w", &pgconn.PgError{Code: "42703"}), true},
		"no connection left":                {&pgconn.PgError{Code: "53300"}, true},
		"server goes down":                  {&pgconn.PgError{Code: "57P01"}, true},
		"refused privilege":                 {&pgconn.PgError{Code: "42501"}, false},
		"another tenant's context":          {tenantdb.ErrContextMismatch, false},
		"rejected context":                  {tenantdb.ErrContextRejected, false},
		"no identity":                       {tenantdb.ErrNoIdentity, false},
		"caller left":                       {context.Canceled, false},
		"deadline":                          {context.DeadlineExceeded, false},
		"statement cancelled":               {&pgconn.PgError{Code: "57014"}, false},
		"one home's data":                   {&pgconn.PgError{Code: "22P02"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			page := &registryPageOf{MemoryStore: store, fail: tc.err}
			h := registryRouteHandlers{stackStore: store, workerStore: store, registryStore: store, jobStore: store, serverStore: store, serviceStore: store, page: page, pagePause: &pageReadPause{}}
			read := func(owner string) {
				t.Helper()
				req := httptest.NewRequest(http.MethodGet, "/api/v1/registry/services", nil)
				req = req.WithContext(identity.NewContext(t.Context(), &identity.Identity{UserID: owner, OrgID: "usr:" + owner}))
				if err := h.services(&httpx.Event{Request: req, Response: httptest.NewRecorder()}); err != nil {
					t.Fatal(err)
				}
			}
			read("owner-1")
			page.fail = nil
			read("owner-2")
			if paused := page.read == 1; paused != tc.pauses {
				t.Fatalf("paused %v, want %v", paused, tc.pauses)
			}
			h.pagePause.until.Store(time.Now().UnixNano()) // the pause ran out
			before := page.read
			if read("owner-2"); page.read != before+1 {
				t.Fatal("the page must be read again after the pause")
			}
		})
	}
}
