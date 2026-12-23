package routes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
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
