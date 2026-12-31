package routes

import (
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/containerruntime"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

const (
	workerInventoryArchKey           = "arch"
	workerInventoryChannelsKey       = "channels"
	workerInventoryCPUPercentKey     = "cpu_percent"
	workerInventoryDiskTotalBytesKey = "disk_total_bytes"
	workerInventoryDiskUsedBytesKey  = "disk_used_bytes"
	workerInventoryEndpointsKey      = "endpoints"
	workerInventoryHealthKey         = "health"
	workerInventoryHostKey           = "host"
	workerInventoryLastSeenKey       = "last_seen"
	workerInventoryMemoryTotalKey    = "memory_total_bytes"
	workerInventoryMemoryUsedKey     = "memory_used_bytes"
	workerInventoryObservedAtKey     = "observed_at"
	workerInventoryObservedOSKey     = "observed_os"
	workerInventoryRuntimeAgentIDKey = "runtime_agent_id"
	workerInventorySourceGuard       = "guard-inventory"
	workerInventoryUptimeSecondsKey  = "uptime_seconds"
	workerRuntimeStatusConnected     = "connected"
)

type workerInventoryRequest struct {
	Substrate        json.RawMessage `json:"substrate,omitempty"`
	SourceEpoch      string          `json:"source_epoch"`
	SourceSequence   int64           `json:"source_sequence"`
	ObservedAt       time.Time       `json:"observed_at"`
	TenantID         string          `json:"tenant_id"`
	OwnerID          string          `json:"owner_id"`
	StackID          string          `json:"stack_id"`
	LeaseID          string          `json:"lease_id"`
	ServerID         string          `json:"server_id"`
	RuntimeAgentID   string          `json:"runtime_agent_id"`
	Hostname         string          `json:"hostname"`
	OS               string          `json:"os"`
	Arch             string          `json:"arch"`
	AgentVersion     string          `json:"agent_version"`
	StackKit         string          `json:"stackkit"`
	StackKitVersion  string          `json:"stackkit_version"`
	StackKitMode     string          `json:"stackkit_mode"`
	Domain           string          `json:"domain"`
	SignInOriginURL  string          `json:"sign_in_origin_url,omitempty"`
	ManifestObserved bool            `json:"manifest_observed"`
	// ManifestServiceCount distinguishes "manifest declares zero services"
	// (legitimate prune-to-zero) from "probing produced none" (no evidence).
	ManifestServiceCount int `json:"manifest_service_count"`
	// DiscoveryObserved reports whether the Guard's unmanaged-service probes
	// actually ran on this host. It separates "the host runs nothing we can
	// see" from "discovery produced no evidence at all", which an empty
	// services array cannot express on its own.
	DiscoveryObserved       bool `json:"discovery_observed"`
	DiscoveryComplete       bool `json:"discovery_complete"`
	DockerDiscoveryComplete bool `json:"docker_discovery_complete"`
	// DiscoveredServiceCount is how many unmanaged services the Guard
	// enumerated before any control-plane filtering.
	DiscoveredServiceCount int `json:"discovered_service_count"`
	hostMaintenanceFacts
	Host                    workerInventoryHost          `json:"host"`
	Services                []workerInventoryService     `json:"services"`
	Channels                []workerInventoryChannel     `json:"channels"`
	Endpoints               []workerInventoryEndpoint    `json:"endpoints"`
	RuntimeConvergence      *runtimeconvergence.Snapshot `json:"runtime_convergence,omitempty"`
	OpenPorts               []string                     `json:"open_ports"`
	PortsObserved           bool                         `json:"ports_observed"`
	InventoryMaterialDigest string                       `json:"inventory_material_digest,omitempty"`
	// TerminalEligibility is the executor's per-container terminal fact
	// (design 9.5), computed with the rule it enforces at open. It is stored
	// on the matching service runtime rows as evidence and decides nothing:
	// the host checks again at every open.
	TerminalEligibility []guardbinding.TerminalEligibility `json:"terminal_eligibility,omitempty"`
	// MeasuredAfterCommands names the changing commands that had ended on the
	// server before it began this measurement. An older Guard sends none.
	MeasuredAfterCommands []string `json:"measured_after_commands,omitempty"`
	// HomeNames is reported for a home whose names only its own DNS server knows.
	HomeNames *httpguard.HomeNames `json:"home_names,omitempty"`
}

type workerInventoryHost struct {
	Hostname         string   `json:"hostname"`
	OS               string   `json:"os"`
	OSVersion        string   `json:"os_version"`
	Arch             string   `json:"arch"`
	PublicIP         string   `json:"public_ip"`
	PublicIPs        []string `json:"public_ips,omitempty"`
	PrivateIP        string   `json:"private_ip"`
	LocalIP          string   `json:"local_ip"`
	CPUCores         int      `json:"cpu_cores"`
	RAMMB            int      `json:"ram_mb"`
	DiskGB           int      `json:"disk_gb"`
	DockerVersion    string   `json:"docker_version"`
	CPUPercent       *float64 `json:"cpu_percent"`
	MemoryUsedBytes  int64    `json:"memory_used_bytes"`
	MemoryTotalBytes int64    `json:"memory_total_bytes"`
	DiskUsedBytes    int64    `json:"disk_used_bytes"`
	DiskTotalBytes   int64    `json:"disk_total_bytes"`
	UptimeSeconds    float64  `json:"uptime_seconds"`
	SSHHostKeys      []string `json:"ssh_host_keys"`
	// Network is the optional observed network position; a changed fingerprint
	// is how a home network move is detected.
	Network *workerInventoryNetwork `json:"network,omitempty"`
	// AddressCheck is absent from earlier Guards.
	AddressCheck *httpguard.HostAddressCheck `json:"address_check,omitempty"`
	// Hardware is the Guard's machine-level probe; absent from a Guard without it.
	Hardware *httpguard.HostHardware `json:"hardware,omitempty"`
	// Volumes are mounted filesystems other than the root disk.
	Volumes []httpguard.HostVolume `json:"volumes,omitempty"`
	// StorageCapacity is the observed data-root filesystem and free GiB.
	StorageCapacity *httpguard.HostStorageCapacity `json:"storage_capacity,omitempty"`
	// ObservedOS is the host's own os-release fact; absent from an older Guard.
	ObservedOS *httpguard.HostObservedOS `json:"observed_os,omitempty"`
	// ContainerRuntime is the measured state of the container engine; absent
	// from an older Guard, which reads as unknown.
	ContainerRuntime *containerruntime.Observation `json:"container_runtime,omitempty"`
}

type workerInventoryService struct {
	ID        string `json:"id"`
	ServiceID string `json:"service_id"`
	Key       string `json:"key"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	// Source is the Guard-reported provenance on the closed
	// pkg/serviceregistry vocabulary. See inventoryServiceSource for why an
	// absent value stays `stackkits-inventory`.
	Source                 string                    `json:"source"`
	URL                    string                    `json:"url"`
	OwnerStack             string                    `json:"owner_stack"`
	TargetServer           string                    `json:"target_server"`
	ContainerID            string                    `json:"container_id"`
	PlatformID             string                    `json:"platform_id"`
	PlatformType           string                    `json:"platform_type"`
	Image                  string                    `json:"image"`
	ImageVersion           string                    `json:"image_version"`
	Description            string                    `json:"description"`
	Instance               string                    `json:"instance"`
	StackKit               string                    `json:"stackkit_version"`
	Actions                []string                  `json:"actions"`
	DesiredState           string                    `json:"desired_state"`
	EvidenceRef            string                    `json:"evidence_ref"`
	Health                 map[string]any            `json:"health"`
	Endpoints              []workerInventoryEndpoint `json:"endpoints"`
	ApplicationKey         string                    `json:"application_key"`
	ApplicationDisplayName string                    `json:"application_display_name"`
	Role                   string                    `json:"role"`
	Lifecycle              string                    `json:"lifecycle"`
	OperationalImpact      string                    `json:"operational_impact"`
	InternalAddress        string                    `json:"internal_address"`
	RuntimeIdentity        map[string]string         `json:"runtime_identity"`
	// Labels are the container's allow-listed recognition labels and
	// Fingerprint the application the Guard proved over HTTP on the unit's
	// own port; both feed pkg/appcatalog recognition on read.
	Labels      map[string]string `json:"labels"`
	Fingerprint string            `json:"fingerprint"`
	// Favicon is the unit's own icon as an inline image, sent for a unit the
	// Guard could not name; it is drawn for this account only.
	Favicon string `json:"favicon"`
	// ObservedRelations are the per-service relations the Guard read, each
	// with its own observed_complete (httpguard.ObservedRelation). An older
	// Guard sends none.
	ObservedRelations map[string]workerInventoryRelation `json:"observed_relations"`
	// omitted names the container-supplied texts normalize left out because
	// they may not be stored.
	omitted []string
}

type workerInventoryRelation struct {
	Members          []string `json:"members"`
	ObservedComplete bool     `json:"observed_complete"`
}

type workerInventoryEndpoint struct {
	URL              string `json:"url"`
	Address          string `json:"address"`
	Visibility       string `json:"visibility"`
	Provenance       string `json:"provenance"`
	Kind             string `json:"kind"`
	Health           string `json:"health"`
	TargetType       string `json:"target_type"`
	RouteID          string `json:"route_id"`
	AccessProfileRef string `json:"access_profile_ref"`
}

type workerInventoryChannel struct {
	Kind       string `json:"kind"`
	URL        string `json:"url"`
	Status     string `json:"status"`
	Provenance string `json:"provenance"`
}

type runtimeAgentAuthContext struct {
	TenantID       string
	OwnerID        string
	StackID        string
	LeaseID        string
	ServerID       string
	RuntimeAgentID string
	Worker         *controlplane.Worker
	// IdentityBinding reports how this request proved the worker's identity:
	// host_key (key-bound access token plus proof) or legacy_bearer.
	IdentityBinding string
	// ProofThumbprint is the thumbprint of the key that signed the request's
	// proof; empty for bearer requests.
	ProofThumbprint string
	// Identity is the bound host key this request was checked against; nil for
	// bearer requests.
	Identity *controlplane.WorkerIdentity
}

type committedWorkerInventory struct {
	worker     *controlplane.Worker
	observedAt time.Time
	revision   int64
}

func (h workerRouteHandlers) inventory(e *httpx.Event) error {
	id := strings.TrimSpace(e.Request.PathValue("id"))
	if id == "" {
		return httpx.BadRequest(e, "runtime agent id is required", nil)
	}
	var req workerInventoryRequest
	if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	if normalizeErr := req.normalize(id); normalizeErr != nil {
		return httpx.BadRequest(e, "Invalid runtime convergence", nil)
	}

	authCtx, authenticated := h.authenticateRuntimeAgent(e, id, req)
	if !authenticated {
		return nil
	}
	bindInventoryToRuntimeAuthority(&req, authCtx)
	now := time.Now().UTC()
	position, positionErr := validateGuardEventPosition(now, guardEventPosition{
		Epoch: req.SourceEpoch, Sequence: req.SourceSequence, ObservedAt: req.ObservedAt,
	})
	if positionErr != nil {
		return httpx.BadRequest(e, "Invalid Guard event position", nil)
	}
	observedAt := position.ObservedAt
	worker := inventoryWorker(authCtx, req, observedAt)
	nodeID := firstNonEmpty(runtimeidentity.LeaseServerID(authCtx.LeaseID), authCtx.ServerID, runtimeServerIDForWorker(id))
	release, admitted := h.inventoryGate.acquire(e.Request.Context())
	if !admitted {
		slog.Warn("guard_inventory_deferred", "runtime_agent_id", id, "reason_code", "inventory_projection_busy")
		return httpx.Success(e, http.StatusAccepted, map[string]any{
			workerFieldServerID: nodeID, "applied": false, "reason_code": "inventory_projection_busy",
		})
	}
	defer release()
	committed, proceed, commitErr := h.commitWorkerInventory(e, authCtx, nodeID, req, worker, observedAt, now)
	if commitErr != nil || !proceed {
		return commitErr
	}
	logOmittedInventoryTexts(id, req.Services)
	if committed.revision == 0 {
		if compatibilityErr := h.persistInventoryCompatibilityViews(e, *committed.worker, nodeID, req, committed.observedAt); compatibilityErr != nil {
			return compatibilityErr
		}
	}
	if portsErr := h.recordInventoryPorts(e, authCtx, id, req, position, committed); portsErr != nil {
		return portsErr
	}
	if move := detectNetworkMove(previousHostFacts(authCtx.Worker), req.Host, observedAt); move != nil {
		h.queueNetworkRebind(e.Request.Context(), committed.worker, move)
	}
	h.notifyApplicationVulnerabilities(e.Request.Context(), committed.worker, nodeID, req.Services)
	h.observeStackedApplications(e.Request.Context(), committed.worker, nodeID, req.Services)
	if h.connectorReconciler != nil && committed.worker.Capabilities["identity_binding"] == controlplane.IdentityBindingHostKey {
		h.connectorReconciler.ReconcileApplicationConnectors(e.Request.Context(), committed.worker.TenantID, committed.worker.OwnerSubjectID, committed.worker.StackID, nodeID)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{
		workerFieldServerID:              nodeID,
		workerInventoryRuntimeAgentIDKey: id,
		preCheckWorkerIDField:            committed.worker.ID,
		preCheckStatusField:              committed.worker.Status,
		registryCollectionServices:       len(req.Services),
		workerInventoryEndpointsKey:      inventoryEndpointCount(req),
		workerInventoryLastSeenKey:       committed.observedAt.Format(time.RFC3339Nano),
	})
}

func (h workerRouteHandlers) inventoryUnchanged(e *httpx.Event) error {
	id := strings.TrimSpace(e.Request.PathValue("id"))
	if id == "" {
		return httpx.BadRequest(e, "runtime agent id is required", nil)
	}
	var req workerInventoryRequest
	if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	req.SourceEpoch = strings.TrimSpace(req.SourceEpoch)
	req.TenantID = strings.TrimSpace(req.TenantID)
	req.OwnerID = strings.TrimSpace(req.OwnerID)
	req.StackID = strings.TrimSpace(req.StackID)
	req.LeaseID = strings.TrimSpace(req.LeaseID)
	req.ServerID = strings.TrimSpace(req.ServerID)
	req.RuntimeAgentID = firstNonEmpty(strings.TrimSpace(req.RuntimeAgentID), id)
	req.InventoryMaterialDigest = strings.ToLower(strings.TrimSpace(req.InventoryMaterialDigest))

	authCtx, authenticated := h.authenticateRuntimeAgent(e, id, req)
	if !authenticated {
		return nil
	}
	bindInventoryToRuntimeAuthority(&req, authCtx)
	if !controlplane.IsValidInventoryMaterialDigest(req.InventoryMaterialDigest) {
		return httpx.BadRequest(e, "Invalid inventory material digest", nil)
	}
	now := time.Now().UTC()
	position, positionErr := validateGuardEventPosition(now, guardEventPosition{
		Epoch: req.SourceEpoch, Sequence: req.SourceSequence, ObservedAt: req.ObservedAt,
	})
	if positionErr != nil {
		return httpx.BadRequest(e, "Invalid Guard event position", nil)
	}
	nodeID := firstNonEmpty(runtimeidentity.LeaseServerID(authCtx.LeaseID), authCtx.ServerID, runtimeServerIDForWorker(id))
	touchStore, ok := h.serverStore.(controlplane.GuardInventoryFreshnessStore)
	if !ok {
		return httpx.Success(e, http.StatusOK, map[string]any{
			workerFieldServerID:     nodeID,
			"applied":               false,
			"full_refresh_required": true,
		})
	}
	release, admitted := h.inventoryGate.acquire(e.Request.Context())
	if !admitted {
		slog.Warn("guard_inventory_unchanged_deferred", "runtime_agent_id", id, "reason_code", "inventory_projection_busy")
		return httpx.Success(e, http.StatusAccepted, map[string]any{
			workerFieldServerID: nodeID, "applied": false, "reason_code": "inventory_projection_busy",
		})
	}
	defer release()

	touchRes, touchErr := touchStore.TouchGuardInventoryFreshness(e.Request.Context(), controlplane.GuardInventoryFreshnessTouch{
		TenantID:       authCtx.TenantID,
		ServerID:       nodeID,
		SourceID:       id,
		SourceEpoch:    position.Epoch,
		SourceSequence: position.Sequence,
		ObservedAt:     position.ObservedAt,
		ReceiptAt:      now,
		MaterialDigest: req.InventoryMaterialDigest,
	})
	if touchErr != nil {
		if errors.Is(touchErr, controlplane.ErrConflict) {
			slog.Warn("guard_inventory_refused", "runtime_agent_id", id, "stage", "freshness", "reason_code", guardInventoryConflictReason(touchErr))
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Guard inventory conflicts with the accepted source position", map[string]any{
				walletAuditReasonKey: guardInventoryConflictReason(touchErr),
			})
		}
		httpx.RecordDependencyFailure(e, "workers.inventory.touch_freshness", touchErr)
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to refresh canonical server inventory", nil)
	}
	if touchRes == nil || touchRes.FullRefreshRequired {
		return httpx.Success(e, http.StatusOK, map[string]any{
			workerFieldServerID:     nodeID,
			"applied":               false,
			"full_refresh_required": true,
		})
	}
	if !touchRes.Applied {
		return httpx.Success(e, http.StatusAccepted, map[string]any{
			workerFieldServerID: nodeID,
			"applied":           false,
		})
	}
	if refreshed, err := h.refreshUnchangedInventoryPorts(e, authCtx, id, position, touchRes, nodeID); err != nil || !refreshed {
		return err
	}
	return httpx.Success(e, http.StatusOK, map[string]any{
		workerFieldServerID:              nodeID,
		workerInventoryRuntimeAgentIDKey: id,
		"applied":                        true,
		"unchanged":                      true,
		workerInventoryLastSeenKey:       touchRes.ObservedAt.Format(time.RFC3339Nano),
	})
}
