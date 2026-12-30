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
	"time"
)

const (
	cloudRunTestProject = "test-project-1"
	cloudRunTestToken   = "cloud-run-test-token"
	cloudRunTestImage   = "europe-west3-docker.pkg.dev/example/workloads/app:1"
	cloudRunTestPrefix  = "/v2/projects/test-project-1/locations/"
	cloudRunTestBase    = "/v2/projects/test-project-1/locations/europe-west3/services"
)

func cloudRunTestKey(location, serviceID string) string {
	return location + "/" + serviceID
}

type cloudRunTestAPI struct {
	sync.Mutex
	t                    *testing.T
	requests             []string
	latest               cloudRunService
	services             map[string]cloudRunService
	pendingIngress       map[string]string
	opRemaining          map[string]int
	pendingPolls         int
	omitIngressUntilDone bool
	opErrorCode          int
	opNameOverride       string
	hasOpNameOverride    bool
	delayDeletion        bool
	deleteStatus         int
	createStatus         int
	createLocation       string
	tamperImage          string
	dropOnCreate         bool
}

func (api *cloudRunTestAPI) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	api.Lock()
	defer api.Unlock()
	api.requests = append(api.requests, request.Method+" "+request.URL.RequestURI())
	if request.Header.Get("Authorization") != "Bearer "+cloudRunTestToken {
		api.t.Error("missing project-scoped token")
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	rest, ok := strings.CutPrefix(request.URL.Path, cloudRunTestPrefix)
	if !ok {
		api.t.Errorf("unexpected Cloud Run path: %s", request.URL.Path)
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) == 2 && parts[0] != "" && parts[1] == "services" && request.Method == http.MethodPost {
		if api.createStatus != 0 {
			writer.WriteHeader(api.createStatus)
			return
		}
		serviceID := request.URL.Query().Get("serviceId")
		var decoded cloudRunService
		if err := json.NewDecoder(request.Body).Decode(&decoded); err != nil {
			api.t.Errorf("decode Cloud Run create: %v", err)
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		api.latest = decoded
		reqLocation := parts[0]
		respLocation := reqLocation
		if api.createLocation != "" {
			respLocation = api.createLocation
		}
		created := decoded
		created.Name = "projects/" + cloudRunTestProject + "/locations/" + respLocation + "/services/" + serviceID
		created.TerminalCondition = &cloudRunCondition{Type: "Ready", State: cloudRunConditionSucceeded}
		if api.tamperImage != "" {
			created.Template.Containers = slices.Clone(created.Template.Containers)
			created.Template.Containers[0].Image = api.tamperImage
		}
		svcKey := cloudRunTestKey(reqLocation, serviceID)
		if api.omitIngressUntilDone {
			if api.pendingIngress == nil {
				api.pendingIngress = map[string]string{}
			}
			api.pendingIngress[svcKey] = created.Ingress
			created.Ingress = ""
			created.Reconciling = true
		}
		if !api.dropOnCreate {
			api.services[svcKey] = created
		}
		if api.opRemaining == nil {
			api.opRemaining = map[string]int{}
		}
		opName := "projects/" + cloudRunTestProject + "/locations/" + respLocation + "/operations/create-1"
		if api.hasOpNameOverride {
			opName = api.opNameOverride
		}
		api.opRemaining[cloudRunTestKey(reqLocation, "create-1")] = api.pendingPolls
		writer.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(writer).Encode(map[string]string{"name": opName})
		return
	}
	if len(parts) == 3 && parts[0] != "" && parts[1] == "operations" && parts[2] != "" && request.Method == http.MethodGet {
		opKey := cloudRunTestKey(parts[0], parts[2])
		if rem := api.opRemaining[opKey]; rem > 0 {
			api.opRemaining[opKey] = rem - 1
			writer.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(writer).Encode(cloudRunOperation{
				Name: "projects/" + cloudRunTestProject + "/locations/" + parts[0] + "/operations/" + parts[2],
				Done: false,
			})
			return
		}
		if api.opErrorCode != 0 {
			writer.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(writer).Encode(cloudRunOperation{
				Name:  "projects/" + cloudRunTestProject + "/locations/" + parts[0] + "/operations/" + parts[2],
				Done:  true,
				Error: &cloudRunOpError{Code: api.opErrorCode},
			})
			return
		}
		for svcKey, ingress := range api.pendingIngress {
			if svc, exists := api.services[svcKey]; exists {
				svc.Ingress = ingress
				svc.Reconciling = false
				api.services[svcKey] = svc
			}
			delete(api.pendingIngress, svcKey)
		}
		writer.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(writer).Encode(cloudRunOperation{
			Name: "projects/" + cloudRunTestProject + "/locations/" + parts[0] + "/operations/" + parts[2],
			Done: true,
		})
		return
	}
	if len(parts) != 3 || parts[0] == "" || parts[1] != "services" || parts[2] == "" {
		api.t.Errorf("unexpected Cloud Run path: %s", request.URL.Path)
		writer.WriteHeader(http.StatusNotFound)
		return
	}
	reqLocation, serviceID := parts[0], parts[2]
	key := cloudRunTestKey(reqLocation, serviceID)
	service, exists := api.services[key]
	switch request.Method {
	case http.MethodGet:
		if !exists {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(writer).Encode(service)
	case http.MethodDelete:
		if api.deleteStatus != 0 {
			writer.WriteHeader(api.deleteStatus)
			return
		}
		if !exists {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		if !api.delayDeletion {
			delete(api.services, key)
		}
		writer.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(writer).Encode(map[string]string{"name": "operations/delete-1"})
	default:
		api.t.Errorf("unexpected Cloud Run operation: %s %s", request.Method, request.URL.Path)
		writer.WriteHeader(http.StatusBadRequest)
	}
}

type cloudRunTestR2 struct {
	backups  []CloudRunHandle
	restores []CloudRunBackupManifest
}

func (store *cloudRunTestR2) Backup(_ context.Context, target CloudRunHandle) (CloudRunBackupArtifact, error) {
	store.backups = append(store.backups, target)
	return CloudRunBackupArtifact{Ref: "r2-backup-1", SHA256: strings.Repeat("a", 64)}, nil
}

func (store *cloudRunTestR2) Restore(_ context.Context, target CloudRunHandle, artifact CloudRunBackupArtifact) error {
	store.restores = append(store.restores, CloudRunBackupManifest{Source: target, Artifact: artifact})
	return nil
}

func cloudRunTestOwner(tenant string) CloudRunOwner {
	return CloudRunOwner{TenantID: tenant, WorkloadID: "workload-1", SlotRef: "slot-1", CustodyHash: "custody-hash-1"}
}

func cloudRunTestSetup(t *testing.T) (*cloudRunTestAPI, func(string, CloudRunR2Store) *CloudRunAdapter) {
	t.Helper()
	api := &cloudRunTestAPI{t: t, services: map[string]cloudRunService{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	return api, func(tenant string, store CloudRunR2Store) *CloudRunAdapter {
		t.Helper()
		adapter, err := newCloudRunAdapter(cloudRunTestProject, "svc-"+tenant, cloudRunTestToken, cloudRunTestOwner(tenant), store, server.URL+"/v2")
		if err != nil {
			t.Fatal(err)
		}
		adapter.pollInterval = time.Millisecond
		return adapter
	}
}

func cloudRunTestSpec() CloudRunSpec {
	return CloudRunSpec{Region: "europe-west3", IsolationClass: "microvm", MemoryMB: 512, Image: cloudRunTestImage, InternalPort: 8080}
}

func TestCloudRunBoundary(t *testing.T) {
	t.Run("invalid policy never reaches provider", func(t *testing.T) {
		api, makeAdapter := cloudRunTestSetup(t)
		adapter := makeAdapter("tenant-a", nil)
		for _, region := range []string{"", "europe-west1", "EUROPE-WEST3", "europe-west3 ", "us-central1"} {
			spec := cloudRunTestSpec()
			spec.Region = region
			_, err := adapter.Provision(t.Context(), spec)
			var denied *CloudRunRegionError
			if !errors.As(err, &denied) || denied.Region != region {
				t.Fatalf("region %q: expected explicit placement denial, got %v", region, err)
			}
		}
		for _, memory := range []int{0, 127, 128, 256, 384, 513, 1024, 2048} {
			spec := cloudRunTestSpec()
			spec.MemoryMB = memory
			if _, err := adapter.Provision(t.Context(), spec); !errors.Is(err, ErrCloudRunMemory) {
				t.Fatalf("memory %d: expected Cloud Run size denial, got %v", memory, err)
			}
		}
		for _, mutate := range []func(*CloudRunSpec){
			func(spec *CloudRunSpec) { spec.IsolationClass = "docker" },
			func(spec *CloudRunSpec) { spec.IsolationClass = "gvisor" },
			func(spec *CloudRunSpec) { spec.IsolationClass = "firecracker" },
			func(spec *CloudRunSpec) { spec.IsolationClass = "gen1" },
			func(spec *CloudRunSpec) { spec.IsolationClass = "" },
			func(spec *CloudRunSpec) { spec.DockerSocket = true },
			func(spec *CloudRunSpec) { spec.SharedDocker = true },
		} {
			spec := cloudRunTestSpec()
			mutate(&spec)
			if _, err := adapter.Provision(t.Context(), spec); !errors.Is(err, ErrCloudRunIsolation) {
				t.Fatalf("expected workload isolation denial, got %v", err)
			}
		}
		for _, mutate := range []func(*CloudRunSpec){
			func(spec *CloudRunSpec) { spec.RejectedVPCConnector = "projects/p/locations/l/connectors/c" },
			func(spec *CloudRunSpec) { spec.RejectedCloudSQL = []string{"p:europe-west3:db"} },
			func(spec *CloudRunSpec) { spec.RejectedVolumes = []string{"gcs:bucket"} },
			func(spec *CloudRunSpec) { spec.RejectedBindings = []string{"secretmanager:key"} },
			func(spec *CloudRunSpec) { spec.Image = "" },
			func(spec *CloudRunSpec) { spec.Image = "image with space" },
			func(spec *CloudRunSpec) { spec.Image = "-flag" },
			func(spec *CloudRunSpec) { spec.Image = "example.com/app:1\nevil" },
			func(spec *CloudRunSpec) { spec.InternalPort = 0 },
			func(spec *CloudRunSpec) { spec.InternalPort = 65536 },
			func(spec *CloudRunSpec) { spec.Ingress = "INGRESS_TRAFFIC_ALL" },
			func(spec *CloudRunSpec) { spec.Ingress = "internal" },
		} {
			spec := cloudRunTestSpec()
			mutate(&spec)
			if _, err := adapter.Provision(t.Context(), spec); !errors.Is(err, ErrCloudRunSpec) {
				t.Fatalf("expected specification denial for %+v, got %v", spec, err)
			}
		}
		api.Lock()
		defer api.Unlock()
		if len(api.requests) != 0 {
			t.Fatalf("unexpected provider traffic: %v", api.requests)
		}
	})
	t.Run("foreign tenant and copied handle fail closed", func(t *testing.T) {
		api, makeAdapter := cloudRunTestSetup(t)
		store := &cloudRunTestR2{}
		adapterA, adapterB := makeAdapter("tenant-a", store), makeAdapter("tenant-b", store)
		handleA, err := adapterA.Provision(t.Context(), cloudRunTestSpec())
		if err != nil {
			t.Fatal(err)
		}
		handleB, err := adapterB.Provision(t.Context(), cloudRunTestSpec())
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
		forgedService := handleA
		forgedService.ServiceName = handleB.ServiceName
		badLocation := handleA
		badLocation.Location = "bad/loc"
		emptyLocation := handleA
		emptyLocation.Location = ""
		forgedOwner := handleA
		forgedOwner.Owner = handleB.Owner
		forgedProject := handleA
		forgedProject.Project = "other-project-1"
		for _, handle := range []CloudRunHandle{handleB, forgedService, badLocation, emptyLocation, forgedOwner, forgedProject} {
			_, observeErr := adapterA.Observe(t.Context(), handle)
			_, backupErr := adapterA.Backup(t.Context(), handle)
			_, deleteErr := adapterA.Decommission(t.Context(), handle)
			checks := []error{
				adapterA.Start(t.Context(), handle), adapterA.Stop(t.Context(), handle), adapterA.Wake(t.Context(), handle),
				observeErr, backupErr, adapterA.Restore(t.Context(), handle, CloudRunBackupManifest{Source: handle, Artifact: manifestB.Artifact}), deleteErr,
			}
			for _, err := range checks {
				if !errors.Is(err, ErrCloudRunOwnership) {
					t.Fatalf("expected ownership denial for %+v, got %v", handle, err)
				}
			}
		}
		if err := adapterA.Restore(t.Context(), handleA, manifestB); !errors.Is(err, ErrCloudRunOwnership) {
			t.Fatalf("foreign manifest: %v", err)
		}
		api.Lock()
		defer api.Unlock()
		if after := api.requests[before:]; len(after) != 0 || len(store.backups) != 1 || len(store.restores) != 0 {
			t.Fatalf("unexpected provider/R2 access %v, %+v", after, store)
		}
	})
	t.Run("provider-side label tampering fails closed before any mutation", func(t *testing.T) {
		api, makeAdapter := cloudRunTestSetup(t)
		store := &cloudRunTestR2{}
		adapter := makeAdapter("tenant-a", store)
		handle, err := adapter.Provision(t.Context(), cloudRunTestSpec())
		if err != nil {
			t.Fatal(err)
		}
		api.Lock()
		service := api.services[cloudRunTestKey(CloudRunRegion, "svc-tenant-a")]
		labels := map[string]string{}
		for key, value := range service.Labels {
			labels[key] = value
		}
		labels["tenant_id"] = "tenant-b"
		service.Labels = labels
		api.services[cloudRunTestKey(CloudRunRegion, "svc-tenant-a")] = service
		before := len(api.requests)
		api.Unlock()
		_, observeErr := adapter.Observe(t.Context(), handle)
		_, backupErr := adapter.Backup(t.Context(), handle)
		_, deleteErr := adapter.Decommission(t.Context(), handle)
		for _, err := range []error{
			adapter.Start(t.Context(), handle), adapter.Stop(t.Context(), handle), adapter.Wake(t.Context(), handle),
			observeErr, backupErr, adapter.Restore(t.Context(), handle, CloudRunBackupManifest{Source: handle, Artifact: CloudRunBackupArtifact{Ref: "r2-backup-1", SHA256: strings.Repeat("a", 64)}}), deleteErr,
		} {
			if !errors.Is(err, ErrCloudRunOwnership) {
				t.Fatalf("expected ownership denial for foreign labels, got %v", err)
			}
		}
		api.Lock()
		defer api.Unlock()
		for _, request := range api.requests[before:] {
			if !strings.HasPrefix(request, "GET ") {
				t.Fatalf("unauthorized side effect: %s", request)
			}
		}
		if len(store.backups) != 0 || len(store.restores) != 0 {
			t.Fatalf("R2 touched for a foreign service: %+v", store)
		}
	})
}
