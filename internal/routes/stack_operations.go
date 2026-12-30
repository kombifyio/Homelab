//nolint:goconst
package routes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/readcoalesce"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/outcome"
)

// The dashboard polls GET /api/v1/stacks/{id}/operations for every stack every
// 5 s while a rollout runs and every 15 s otherwise. One read is a dozen tenant
// transactions plus metric queries. On 2026-10-21 one dashboard sent 280 of
// them in 3.5 minutes to the one-CPU stable instance; reads past the browser's
// 10 s timeout were abandoned and polled again, the CPU sat at 100 % and Guard
// heartbeats and command polls waited for the pool. Each stack's operations
// are now computed once at a time, shared by every waiting read and kept
// briefly, and only a few computations run at once.
const (
	// operationsReadFreshFor covers the dashboard's fastest poll, so an
	// abandoned read still answers the next one.
	operationsReadFreshFor = 5 * time.Second
	// operationsReadBudget bounds one computation, including its slot wait.
	operationsReadBudget = 30 * time.Second
	// operationsComputeSlots leaves the CPU and the pool to Guard traffic.
	operationsComputeSlots = 6
)

var errOperationsInventoryUnavailable = errors.New("managed runtime inventory unavailable")

type StackOperationsRouteStores struct {
	Stacks   controlplane.StackStore
	Servers  controlplane.ServerRuntimeStore
	Services controlplane.ServiceRuntimeStore
	Workers  controlplane.WorkerStore
	Registry controlplane.RegistryStore
	Jobs     controlplane.JobStore
	Activity controlplane.ActivityStore
	// CommandChannelUnsupported: see ServiceActionCards.ChannelUnsupported.
	CommandChannelUnsupported bool
}

func RegisterStackOperationsRoutesWithStores(r *httpx.Router, backend monitoring.MetricsQueryBackend, metadata MonitoringStatusMetadata, alerts *monitoring.AlertEngine, ingestHealth monitoring.IngestHealthProvider, stores StackOperationsRouteStores, managedRuntimeLeases ...managedRuntimeLeaseLister) {
	var leaseLister managedRuntimeLeaseLister
	if len(managedRuntimeLeases) > 0 {
		leaseLister = managedRuntimeLeases[0]
	}
	h := stackOperationsRouteHandlers{
		stackStore:                stores.Stacks,
		serverStore:               stores.Servers,
		serviceStore:              stores.Services,
		workerStore:               stores.Workers,
		registryStore:             stores.Registry,
		jobStore:                  stores.Jobs,
		activityStore:             stores.Activity,
		backend:                   backend,
		metadata:                  metadata,
		alerts:                    alerts,
		ingestHealth:              ingestHealth,
		managedRuntimeLeases:      leaseLister,
		commandChannelUnsupported: stores.CommandChannelUnsupported,
		operationsReads: readcoalesce.New[stackOperationsPayload](readcoalesce.Options{
			FreshFor: operationsReadFreshFor, Budget: operationsReadBudget,
			Slots: make(chan struct{}, operationsComputeSlots),
		}),
	}
	r.GET("/api/v1/stacks/{id}/operations", h.operations)
	r.GET("/api/v1/stacks/{id}/servers/{serverId}", h.serverDetails)
	r.POST("/api/v1/stacks/{id}/workers/{workerId}/assign", h.assignWorker)
	r.GET("/api/v1/monitor/cockpit", h.monitorCockpit)
}

type stackOperationsRouteHandlers struct {
	commandChannelUnsupported bool
	stackStore                controlplane.StackStore
	serverStore               controlplane.ServerRuntimeStore
	serviceStore              controlplane.ServiceRuntimeStore
	workerStore               controlplane.WorkerStore
	registryStore             controlplane.RegistryStore
	jobStore                  controlplane.JobStore
	activityStore             controlplane.ActivityStore
	backend                   monitoring.MetricsQueryBackend
	metadata                  MonitoringStatusMetadata
	alerts                    *monitoring.AlertEngine
	ingestHealth              monitoring.IngestHealthProvider
	managedRuntimeLeases      managedRuntimeLeaseLister
	// operationsReads coalesces the dashboard's per-stack operations reads.
	operationsReads *readcoalesce.Group[stackOperationsPayload]
}

type stackOperationsPayload struct {
	Stack     map[string]any         `json:"stack"`
	Readiness stackReadiness         `json:"readiness"`
	NextSteps []stackNextStep        `json:"nextSteps"`
	KPIs      stackOperationKPIs     `json:"kpis"`
	Servers   []stackOperationServer `json:"servers"`
	// RetiredServers are terminal managed generations kept outside current
	// inventory, KPIs, health, readiness, and services. They remain discoverable
	// only so their exact released lease can be intentionally recreated.
	RetiredServers   []stackOperationServer     `json:"retiredServers,omitempty"`
	Services         []stackOperationService    `json:"services"`
	Monitoring       stackOperationMonitoring   `json:"monitoring"`
	Alerts           []stackOperationAlertState `json:"alerts"`
	CurrentJob       *monitorCockpitJob         `json:"currentJob,omitempty"`
	RuntimeLifecycle *stackRuntimeLifecycle     `json:"runtimeLifecycle,omitempty"`
	LatestFailure    *stackLatestFailure        `json:"latestFailure,omitempty"`
	// CustodyLeases carries managed-runtime leases that still hold custody (and
	// can still cost money) but have no machine behind them. They are
	// deliberately not servers: a lease whose VM was deleted must never present
	// as infrastructure.
	CustodyLeases []stackCustodyLease `json:"custodyLeases,omitempty"`
}

type operationServerInventory struct {
	Servers        []stackOperationServer
	RetiredServers []stackOperationServer
	CustodyLeases  []stackCustodyLease
}

// stackCustodyLease is a lease without machine evidence. It stays visible so
// billing exposure and cleanup work remain discoverable, but it carries no
// health, no metrics, and no fabricated address.
type stackCustodyLease struct {
	LeaseID        string   `json:"lease_id"`
	ServerID       string   `json:"server_id,omitempty"`
	Label          string   `json:"label"`
	Provider       string   `json:"provider,omitempty"`
	Reason         string   `json:"reason"`
	Status         string   `json:"status,omitempty"`
	LastKnownIP    string   `json:"last_known_ip,omitempty"`
	UpdatedAt      string   `json:"updated_at,omitempty"`
	AllowedActions []string `json:"allowed_actions,omitempty"`
}

type stackRuntimeLifecycle struct {
	Version            string                       `json:"version"`
	CurrentPhase       string                       `json:"current_phase,omitempty"`
	LastSafeCheckpoint string                       `json:"last_safe_checkpoint,omitempty"`
	Phases             []stackRuntimeLifecyclePhase `json:"phases"`
}

type stackRuntimeLifecyclePhase struct {
	ID         string         `json:"id"`
	Status     string         `json:"status"`
	Message    string         `json:"message,omitempty"`
	ObservedAt string         `json:"observed_at,omitempty"`
	Evidence   map[string]any `json:"evidence,omitempty"`
}

type stackLatestFailure struct {
	JobID                string         `json:"job_id"`
	Type                 string         `json:"type"`
	State                string         `json:"state"`
	Step                 string         `json:"step,omitempty"`
	Message              string         `json:"message,omitempty"`
	Error                string         `json:"error,omitempty"`
	Reason               string         `json:"reason,omitempty"`
	ServerID             string         `json:"server_id,omitempty"`
	SignatureID          string         `json:"signature_id,omitempty"`
	PlaybookRef          string         `json:"playbook_ref,omitempty"`
	AgentID              string         `json:"agent_id,omitempty"`
	LeaseID              string         `json:"lease_id,omitempty"`
	RuntimeIP            string         `json:"runtime_ip,omitempty"`
	RuntimePhase         string         `json:"runtime_phase,omitempty"`
	TargetBootstrap      map[string]any `json:"target_bootstrap,omitempty"`
	RuntimeDiagnostics   map[string]any `json:"runtime_diagnostics,omitempty"`
	DiagnosticsAvailable bool           `json:"diagnostics_available"`
	CreatedAt            string         `json:"created_at,omitempty"`
	UpdatedAt            string         `json:"updated_at,omitempty"`
}

type stackOperationServer struct {
	ID               string                `json:"id"`
	ServerID         string                `json:"server_id,omitempty"`
	Hostname         string                `json:"hostname"`
	Role             string                `json:"role"`
	Status           string                `json:"status"`
	Assignment       string                `json:"assignment"`
	KitDeploymentID  string                `json:"kit_deployment_id,omitempty"`
	AgentID          string                `json:"agent_id"`
	IP               string                `json:"ip,omitempty"`
	HostAddresses    []stackServerAddress  `json:"host_addresses,omitempty"`
	OS               string                `json:"os,omitempty"`
	OSVersion        string                `json:"os_version,omitempty"`
	Arch             string                `json:"arch,omitempty"`
	Domains          []string              `json:"domains,omitempty"`
	ServiceEndpoints []stackServerEndpoint `json:"service_endpoints,omitempty"`
	StackKit         *stackServerStackKit  `json:"stackkit,omitempty"`
	LastSeen         string                `json:"last_seen,omitempty"`
	Approved         bool                  `json:"approved"`
	ApprovedAt       string                `json:"approved_at,omitempty"`
	PreCheck         string                `json:"precheck_state"`
	Source           string                `json:"source,omitempty"`
	LeaseID          string                `json:"lease_id,omitempty"`
	RuntimeLane      string                `json:"runtime_lane,omitempty"`
	RuntimeOffering  string                `json:"runtime_offering_id,omitempty"`
	DesiredState     string                `json:"desired_state,omitempty"`
	EnrollmentStatus string                `json:"enrollment_status,omitempty"`
	Assignable       bool                  `json:"assignable"`
	Capabilities     map[string]any        `json:"capabilities"`
	LastOutcome      *outcome.Decision     `json:"last_outcome,omitempty"`
	Health           stackServerHealth     `json:"health"`
	heartbeatAt      *time.Time
	observedAt       time.Time
}

type stackServerAddress struct {
	Address    string `json:"address"`
	Scope      string `json:"scope"`
	Provenance string `json:"provenance"`
}

type stackServerEndpoint struct {
	ServiceID  string `json:"service_id,omitempty"`
	ServiceKey string `json:"service_key,omitempty"`
	Name       string `json:"name,omitempty"`
	URL        string `json:"url"`
	Domain     string `json:"domain,omitempty"`
	Visibility string `json:"visibility,omitempty"`
	Health     string `json:"health,omitempty"`
	Provenance string `json:"provenance,omitempty"`
	Source     string `json:"source"`
	ObservedAt string `json:"observed_at,omitempty"`
}

type stackServerStackKit struct {
	Name        string   `json:"name,omitempty"`
	CatalogRef  string   `json:"catalog_ref,omitempty"`
	Version     string   `json:"version,omitempty"`
	Mode        string   `json:"mode,omitempty"`
	Context     string   `json:"context,omitempty"`
	PaaS        string   `json:"paas,omitempty"`
	ComputeTier string   `json:"compute_tier,omitempty"`
	State       string   `json:"state"`
	Sources     []string `json:"sources"`
}

type stackServerHealth struct {
	State         string           `json:"state"`
	Source        string           `json:"source"`
	CPUPercent    stackMetricValue `json:"cpu_percent"`
	MemoryPercent stackMetricValue `json:"memory_percent"`
	DiskPercent   stackMetricValue `json:"disk_percent"`
	UptimeSeconds stackMetricValue `json:"uptime_seconds"`
	UpdatedAt     string           `json:"updated_at,omitempty"`
	Notes         []string         `json:"notes,omitempty"`
}

type stackMetricValue struct {
	Status string   `json:"status"`
	Value  *float64 `json:"value,omitempty"`
	Unit   string   `json:"unit,omitempty"`
}

func (h stackOperationsRouteHandlers) operations(e *httpx.Event) error {
	if h.stackStore == nil || h.serverStore == nil || h.serviceStore == nil || h.workerStore == nil || h.registryStore == nil || h.jobStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack operations authority is temporarily unavailable", map[string]any{
				"reason_code": "stack_operations_authority_unavailable",
				"retryable":   true,
			})
	}
	return h.operationsFromStore(e)
}

func managedRuntimeInventoryUnavailable(e *httpx.Event) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
		"Managed runtime inventory is temporarily unavailable", map[string]any{
			"reason_code": "managed_runtime_authority_unavailable",
			"retryable":   true,
		})
}

func (h stackOperationsRouteHandlers) operationsFromStore(e *httpx.Event) error {
	stack, ownerID, tenantID, err := h.ownedControlPlaneStack(e)
	if err != nil {
		return err
	}
	// Ownership is checked per request above; the computation is shared only
	// with reads of the same tenant, owner and stack.
	key := tenantID + "\x00" + ownerID + "\x00" + stack.ID
	payload, err := h.operationsReads.Do(e.Request.Context(), key, func(ctx context.Context) (stackOperationsPayload, error) {
		return h.stackOperationsFromStore(ctx, stack, ownerID, tenantID)
	})
	switch {
	case errors.Is(err, errOperationsInventoryUnavailable):
		return managedRuntimeInventoryUnavailable(e)
	case err != nil:
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Stack operations are busy", map[string]any{
				"reason_code": "stack_operations_busy",
				"retryable":   true,
			})
	}
	return httpx.Success(e, http.StatusOK, payload)
}

// stackOperationsFromStore computes one stack's operations payload. Its
// result is shared between readers and must not be changed after it returns.
func (h stackOperationsRouteHandlers) stackOperationsFromStore(ctx context.Context, stack *controlplane.Stack, ownerID, tenantID string) (stackOperationsPayload, error) {
	reads := newStackOperationReads(tenantID, ownerID, *stack)
	inventory, err := h.operationServerInventoryFromStoreWithReads(ctx, ownerID, tenantID, stack.ID, reads)
	if err != nil {
		return stackOperationsPayload{}, fmt.Errorf("%w: %v", errOperationsInventoryUnavailable, err)
	}
	servers := inventory.Servers
	custodyLeases := inventory.CustodyLeases
	jobs := reads.jobs(ctx, h, stack.ID)
	currentJob, runtimeLifecycle := latestStackRuntimeLifecycleFromJobs(jobs)
	latestFailure := latestStackFailureFromJobs(jobs)
	latestRecordedFailure := latestFailure
	latestFailure = activeStackFailure(latestFailure, servers, custodyLeases)
	latestFailure = resolveFailureTarget(latestFailure, servers, custodyLeases)
	servers = annotateManagedRuntimeServersWithFailure(servers, latestFailure)
	services := h.operationServicesFromStoreWithReads(ctx, tenantID, stack, servers, reads)
	alerts, unscopedAlerts := h.operationAlerts(ctx, tenantID, stack.ID, servers)
	readiness := buildStackReadinessFromStore(stack, servers, latestFailure)
	readiness = reconcileResolvedDestroyReadiness(readiness, latestRecordedFailure, latestFailure, servers, custodyLeases)
	monitoring := h.monitoringSummary(ctx)
	monitoring.UnscopedAlerts = unscopedAlerts

	return stackOperationsPayload{
		Stack:            stackListItemFromControlPlane(stack),
		Readiness:        readiness,
		NextSteps:        buildStackNextStepsFromStore(stack, readiness),
		KPIs:             buildStackKPIs(servers, services, alerts),
		Servers:          servers,
		RetiredServers:   inventory.RetiredServers,
		Services:         services,
		Monitoring:       monitoring,
		Alerts:           alerts,
		CurrentJob:       currentJob,
		RuntimeLifecycle: runtimeLifecycle,
		LatestFailure:    latestFailure,
		CustodyLeases:    custodyLeases,
	}, nil
}

func (h stackOperationsRouteHandlers) ownedControlPlaneStack(e *httpx.Event) (*controlplane.Stack, string, string, error) {
	ownerID, authErr := requireAuth(e)
	if authErr != nil {
		return nil, "", "", authErr
	}
	stackID := strings.TrimSpace(e.Request.PathValue("id"))
	if stackID == "" {
		return nil, "", "", httpx.NewBadRequestError("Stack ID is required", nil)
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.stack.operations.read")
	if tenantErr != nil {
		return nil, "", "", tenantErr
	}
	stack, err := h.stackStore.GetStack(e.Request.Context(), tenantID, stackID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil, "", "", httpx.NewNotFoundError("Stack not found", nil)
		}
		return nil, "", "", httpx.NewInternalServerError("Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Indistinguishable from a missing stack (platform-s95wlq).
		return nil, "", "", httpx.NewNotFoundError("Stack not found", nil)
	}
	return stack, ownerID, tenantID, nil
}

func (h stackOperationsRouteHandlers) ownedControlPlaneStacks(ctx context.Context, tenantID, ownerID string) ([]controlplane.Stack, error) {
	stacks, err := h.stackStore.ListStacksByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	out := make([]controlplane.Stack, 0, len(stacks))
	for _, stack := range stacks {
		if stack.OwnerSubjectID == ownerID {
			out = append(out, stack)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].UpdatedAt.After(out[j].UpdatedAt)
	})
	return out, nil
}

func stackListItemFromControlPlane(stack *controlplane.Stack) map[string]any {
	if stack == nil {
		return map[string]any{}
	}
	runtime := stack.RuntimeSummary
	config := stack.Config
	catalogRef := normalizeRegistryStackKitFoundation(firstNonEmptyString(
		stringFromAnyMap(runtime, "stackkit_catalog_ref"),
		stringFromAnyMap(config, "stackkit_catalog_ref"),
		stringFromAnyMap(config, "stackkit"),
	))
	return map[string]any{
		"id":                              stack.ID,
		"kit_deployment_id":               stack.ID,
		"name":                            stack.Name,
		"mode":                            stack.Mode,
		"status":                          stack.Status,
		"state":                           stack.Status,
		"runtime_phase":                   firstNonEmptyString(stringFromAnyMap(runtime, "runtime_phase"), stringFromAnyMap(config, "runtime_phase")),
		"server_mode":                     firstNonEmptyString(stringFromAnyMap(runtime, "server_mode"), stringFromAnyMap(config, "server_mode")),
		"runtime_lane":                    firstNonEmptyString(stringFromAnyMap(runtime, "runtime_lane"), stringFromAnyMap(config, "runtime_lane")),
		"runtime_offering_id":             firstNonEmptyString(stringFromAnyMap(runtime, "runtime_offering_id"), stringFromAnyMap(config, "runtime_offering_id")),
		"lease_provider":                  firstNonEmptyString(stringFromAnyMap(runtime, "lease_provider"), stringFromAnyMap(config, "lease_provider")),
		"provider_region":                 firstNonEmptyString(stringFromAnyMap(runtime, "provider_region"), stringFromAnyMap(config, "provider_region")),
		"ionos_datacenter":                firstNonEmptyString(stringFromAnyMap(runtime, "ionos_datacenter"), stringFromAnyMap(config, "ionos_datacenter")),
		"lease_id":                        firstNonEmptyString(stringFromAnyMap(runtime, "lease_id"), stringFromAnyMap(config, "lease_id")),
		"simulate_provider_id":            firstNonEmptyString(stringFromAnyMap(runtime, "simulate_provider_id"), stringFromAnyMap(config, "simulate_provider_id")),
		"simulate_node_lifecycle":         firstNonEmptyString(stringFromAnyMap(runtime, "simulate_node_lifecycle"), stringFromAnyMap(config, "simulate_node_lifecycle")),
		"desired_state":                   firstNonEmptyString(stringFromAnyMap(runtime, "desired_state"), stringFromAnyMap(config, "desired_state")),
		"billing_mode":                    firstNonEmptyString(stringFromAnyMap(runtime, "billing_mode"), stringFromAnyMap(config, "billing_mode")),
		"billing_cadence":                 firstNonEmptyString(stringFromAnyMap(runtime, "billing_cadence"), stringFromAnyMap(config, "billing_cadence")),
		"catalog_ref":                     catalogRef,
		"stackkit_catalog_ref":            catalogRef,
		"verification_status":             firstNonEmptyString(stringFromAnyMap(runtime, "verification_status"), stringFromAnyMap(config, "verification_status")),
		"server_provisioning_mode":        firstNonEmptyString(stringFromAnyMap(runtime, "server_provisioning_mode"), stringFromAnyMap(config, "server_provisioning_mode")),
		"server_connection_mode":          firstNonEmptyString(stringFromAnyMap(runtime, "server_connection_mode"), stringFromAnyMap(config, "server_connection_mode")),
		"server_remote_host_present":      boolFromAnyMap(runtime, config, "server_remote_host_present"),
		"server_remote_user_present":      boolFromAnyMap(runtime, config, "server_remote_user_present"),
		"server_remote_auth_method":       firstNonEmptyString(stringFromAnyMap(runtime, "server_remote_auth_method"), stringFromAnyMap(config, "server_remote_auth_method")),
		"server_remote_credential_ref":    firstNonEmptyString(stringFromAnyMap(runtime, "server_remote_credential_ref"), stringFromAnyMap(config, "server_remote_credential_ref")),
		"server_remote_use_sudo":          boolFromAnyMap(runtime, config, "server_remote_use_sudo"),
		"server_install_command_required": boolFromAnyMap(runtime, config, "server_install_command_required"),
		"created":                         formatTime(stack.CreatedAt),
		"updated":                         formatTime(stack.UpdatedAt),
	}
}
