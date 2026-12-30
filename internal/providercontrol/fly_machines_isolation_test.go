package providercontrol

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

type flyMachinesTestAPI struct {
	sync.Mutex
	t                   *testing.T
	baseURL             string
	requests            []string
	latest              flyMachineCreate
	machines            map[string]flyMachine
	delayDeletion       bool
	stopAutostop        bool
	deleteStatus        int
	createStatus        int
	createLostAfterSave bool
	createRegion        string
	tamperImage         string
	dropOnCreate        bool
	destroyState        string
	expectAuth          string
	allowedApps         map[string]string
	appNetworks         map[string]string
}

func (api *flyMachinesTestAPI) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	api.Lock()
	defer api.Unlock()
	api.requests = append(api.requests, request.Method+" "+request.URL.RequestURI())
	rest, ok := strings.CutPrefix(request.URL.Path, "/v1/apps/")
	if !ok {
		api.t.Errorf("unexpected path: %s", request.URL.Path)
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	if !strings.Contains(rest, "/") && request.Method == http.MethodGet {
		appName := rest
		expectedAuth := api.expectAuth
		if expectedAuth == "" {
			if token, ok := api.allowedApps[appName]; ok {
				expectedAuth = "Bearer " + token
			} else if appName == "isolated-app" {
				expectedAuth = "Bearer app-test-token"
			}
		}
		if expectedAuth == "" || request.Header.Get("Authorization") != expectedAuth {
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		network := api.appNetworks[appName]
		if network == "" && appName == "isolated-app" {
			network = "net-tenant-a"
		}
		_ = json.NewEncoder(writer).Encode(flyAppInfo{Name: appName, Network: network})
		return
	}
	appName, afterApp, ok := strings.Cut(rest, "/machines")
	if !ok {
		api.t.Errorf("unexpected path: %s", request.URL.Path)
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	expectedAuth := api.expectAuth
	if expectedAuth == "" {
		if token, ok := api.allowedApps[appName]; ok {
			expectedAuth = "Bearer " + token
		} else if appName == "isolated-app" {
			expectedAuth = "Bearer app-test-token"
		}
	}
	if expectedAuth == "" || request.Header.Get("Authorization") != expectedAuth {
		api.t.Errorf("missing or wrong app-scoped token for app %s", appName)
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	if afterApp == "" && request.Method == http.MethodGet {
		wantTenant := request.URL.Query().Get("metadata.tenant_id")
		wantWorkload := request.URL.Query().Get("metadata.workload_id")
		matches := make([]flyMachine, 0)
		for _, m := range api.machines {
			if (wantTenant == "" || m.Config.Metadata["tenant_id"] == wantTenant) &&
				(wantWorkload == "" || m.Config.Metadata["workload_id"] == wantWorkload) {
				matches = append(matches, m)
			}
		}
		_ = json.NewEncoder(writer).Encode(matches)
		return
	}
	if afterApp == "" && request.Method == http.MethodPost {
		if err := json.NewDecoder(request.Body).Decode(&api.latest); err != nil {
			api.t.Errorf("decode Fly create: %v", err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		if api.createStatus != 0 && !api.createLostAfterSave {
			writer.WriteHeader(api.createStatus)
			return
		}
		region := api.latest.Region
		if api.createRegion != "" {
			region = api.createRegion
		}
		machine := flyMachine{
			ID: "machine-" + api.latest.Config.Metadata["tenant_id"], Name: api.latest.Name,
			Region: region, State: "started", Config: api.latest.Config,
			Checks: []flyMachineCheckStatus{{Name: "workload", Status: "passing"}},
		}
		if api.tamperImage != "" {
			machine.Config.Image = api.tamperImage
		}
		if api.stopAutostop {
			machine.Config.Services = slices.Clone(machine.Config.Services)
			machine.Config.Services[0].Autostop = json.RawMessage(`true`)
		}
		if !api.dropOnCreate {
			api.machines[machine.ID] = machine
		}
		if api.createLostAfterSave {
			status := api.createStatus
			if status == 0 {
				status = http.StatusBadGateway
			}
			writer.WriteHeader(status)
			return
		}
		writer.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(writer).Encode(map[string]string{"id": machine.ID})
		return
	}
	path, found := strings.CutPrefix(afterApp, "/")
	if !found {
		api.t.Errorf("unexpected collection: %s", request.URL.Path)
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	machineID, verb, _ := strings.Cut(path, "/")
	machine, exists := api.machines[machineID]
	if !exists {
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	switch request.Method + " " + verb {
	case "GET ":
		_ = json.NewEncoder(writer).Encode(machine)
	case "POST start":
		machine.State = "started"
		api.machines[machineID] = machine
		writer.WriteHeader(http.StatusOK)
	case "POST stop":
		machine.State = "stopped"
		api.machines[machineID] = machine
		writer.WriteHeader(http.StatusOK)
	case "DELETE ":
		if request.URL.Query().Get("force") != "true" {
			api.t.Error("expected forced delete of exact machine")
		}
		if api.deleteStatus != 0 {
			writer.WriteHeader(api.deleteStatus)
			return
		}
		if api.destroyState != "" {
			machine.State = api.destroyState
			api.machines[machineID] = machine
		} else if !api.delayDeletion {
			delete(api.machines, machineID)
		}
		writer.WriteHeader(http.StatusAccepted)
	default:
		api.t.Errorf("unexpected Fly operation: %s %s", request.Method, request.URL.Path)
		writer.WriteHeader(http.StatusBadRequest)
	}
}

type flyMachinesTestR2 struct {
	backups  []FlyMachineHandle
	restores []FlyBackupManifest
}

func (store *flyMachinesTestR2) Backup(_ context.Context, target FlyMachineHandle) (FlyBackupArtifact, error) {
	store.backups = append(store.backups, target)
	return FlyBackupArtifact{Ref: "r2-backup-1", SHA256: strings.Repeat("a", 64)}, nil
}

func (store *flyMachinesTestR2) Restore(_ context.Context, target FlyMachineHandle, artifact FlyBackupArtifact) error {
	store.restores = append(store.restores, FlyBackupManifest{Source: target, Artifact: artifact})
	return nil
}

func flyMachineTestSetup(t *testing.T) (*flyMachinesTestAPI, func(string, FlyMachineR2Store) *FlyMachinesAdapter) {
	t.Helper()
	api := &flyMachinesTestAPI{t: t, machines: map[string]flyMachine{}}
	server := httptest.NewServer(api)
	api.baseURL = server.URL + "/v1"
	t.Cleanup(server.Close)
	return api, func(tenant string, store FlyMachineR2Store) *FlyMachinesAdapter {
		t.Helper()
		owner := FlyMachineOwner{TenantID: tenant, WorkloadID: "workload-1", SlotRef: "slot-1", CustodyHash: "custody-hash-1"}
		adapter, err := newFlyMachinesAdapter("isolated-app", "app-test-token", owner, store, server.URL+"/v1")
		if err != nil {
			t.Fatal(err)
		}
		return adapter
	}
}

func flyMachineTestSpec() FlyMachineSpec {
	return FlyMachineSpec{Region: "fra", IsolationClass: "firecracker", MemoryMB: 256, Image: "example.com/workload:1", InternalPort: 8080}
}

func TestFlyMachinesBoundary(t *testing.T) {
	t.Run("invalid policy never reaches provider", func(t *testing.T) {
		api, makeAdapter := flyMachineTestSetup(t)
		adapter := makeAdapter("tenant-a", nil)
		for _, region := range []string{"", "ams", "FRA", "fra "} {
			spec := flyMachineTestSpec()
			spec.Region = region
			_, err := adapter.Provision(t.Context(), spec)
			var denied *FlyMachineRegionError
			if !errors.As(err, &denied) || denied.Region != region {
				t.Fatalf("region %q: expected explicit placement denial, got %v", region, err)
			}
		}
		for _, memory := range []int{0, 127, 128, 384, 513, 1024} {
			spec := flyMachineTestSpec()
			spec.MemoryMB = memory
			if _, err := adapter.Provision(t.Context(), spec); !errors.Is(err, ErrFlyMachineMemory) {
				t.Fatalf("memory %d: expected Fly size denial, got %v", memory, err)
			}
		}
		for _, spec := range []FlyMachineSpec{
			{Region: "fra", IsolationClass: "docker"},
			{Region: "fra", IsolationClass: "firecracker", DockerSocket: true},
			{Region: "fra", IsolationClass: "firecracker", SharedDocker: true},
		} {
			if _, err := adapter.Provision(t.Context(), spec); !errors.Is(err, ErrFlyMachineIsolation) {
				t.Fatalf("expected workload isolation denial, got %v", err)
			}
		}
		api.Lock()
		defer api.Unlock()
		if len(api.requests) != 0 {
			t.Fatalf("unexpected provider traffic: %v", api.requests)
		}
	})
	t.Run("foreign tenant and copied handle fail closed", func(t *testing.T) {
		api, makeAdapter := flyMachineTestSetup(t)
		store := &flyMachinesTestR2{}
		adapterA, adapterB := makeAdapter("tenant-a", store), makeAdapter("tenant-b", store)
		handleA, err := adapterA.Provision(t.Context(), flyMachineTestSpec())
		if err != nil {
			t.Fatal(err)
		}
		handleB, err := adapterB.Provision(t.Context(), flyMachineTestSpec())
		if err != nil {
			t.Fatal(err)
		}
		manifestB, err := adapterB.Backup(t.Context(), handleB)
		if err != nil {
			t.Fatal(err)
		}
		api.Lock()
		before := len(api.requests)
		api.Unlock()
		forged := handleA
		forged.MachineID = handleB.MachineID
		for _, handle := range []FlyMachineHandle{handleB, forged} {
			_, observeErr := adapterA.Observe(t.Context(), handle)
			_, backupErr := adapterA.Backup(t.Context(), handle)
			_, deleteErr := adapterA.Decommission(t.Context(), handle)
			checks := []error{
				adapterA.Start(t.Context(), handle), adapterA.Stop(t.Context(), handle), adapterA.Wake(t.Context(), handle),
				observeErr, backupErr, adapterA.Restore(t.Context(), handle, FlyBackupManifest{Source: handle, Artifact: manifestB.Artifact}), deleteErr,
			}
			for _, err := range checks {
				if !errors.Is(err, ErrFlyMachineOwnership) {
					t.Fatalf("expected ownership denial, got %v", err)
				}
			}
		}
		if err := adapterA.Restore(t.Context(), handleA, manifestB); !errors.Is(err, ErrFlyMachineOwnership) {
			t.Fatalf("foreign manifest: %v", err)
		}
		api.Lock()
		defer api.Unlock()
		after := api.requests[before:]
		if len(after) != 7 || len(store.backups) != 1 || len(store.restores) != 0 {
			t.Fatalf("unexpected provider/R2 access %v, %+v", after, store)
		}
		for _, request := range after {
			if request != "GET /v1/apps/isolated-app/machines/machine-tenant-b" {
				t.Fatalf("unauthorized side effect: %s", request)
			}
		}
	})
}
