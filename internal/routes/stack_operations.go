//nolint:goconst
package routes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/readcoalesce"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/monitoring"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/nodehome"
	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/vmleases"
	"github.com/prometheus/prometheus/promql"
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
}

func RegisterStackOperationsRoutesWithStores(r *httpx.Router, backend monitoring.MetricsQueryBackend, metadata MonitoringStatusMetadata, alerts *monitoring.AlertEngine, ingestHealth monitoring.IngestHealthProvider, stores StackOperationsRouteStores, managedRuntimeLeases ...managedRuntimeLeaseLister) {
	var leaseLister managedRuntimeLeaseLister
	if len(managedRuntimeLeases) > 0 {
		leaseLister = managedRuntimeLeases[0]
	}
	h := stackOperationsRouteHandlers{
		stackStore:           stores.Stacks,
		serverStore:          stores.Servers,
		serviceStore:         stores.Services,
		workerStore:          stores.Workers,
		registryStore:        stores.Registry,
		jobStore:             stores.Jobs,
		activityStore:        stores.Activity,
		backend:              backend,
		metadata:             metadata,
		alerts:               alerts,
		ingestHealth:         ingestHealth,
		managedRuntimeLeases: leaseLister,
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
	stackStore           controlplane.StackStore
	serverStore          controlplane.ServerRuntimeStore
	serviceStore         controlplane.ServiceRuntimeStore
	workerStore          controlplane.WorkerStore
	registryStore        controlplane.RegistryStore
	jobStore             controlplane.JobStore
	activityStore        controlplane.ActivityStore
	backend              monitoring.MetricsQueryBackend
	metadata             MonitoringStatusMetadata
	alerts               *monitoring.AlertEngine
	ingestHealth         monitoring.IngestHealthProvider
	managedRuntimeLeases managedRuntimeLeaseLister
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

type monitorCockpitPayload struct {
	HomelabID          string `json:"homelab_id,omitempty"`
	KitDeploymentCount int    `json:"kit_deployment_count"`
	ConnectedServers   int    `json:"connected_server_count"`
	// KitDeploymentID identifies the requested deployment scope. Stacks and
	// Stack are deprecated projections emitted only for the legacy scoped query.
	Stacks          []map[string]any           `json:"stacks,omitempty"`
	KitDeploymentID string                     `json:"kit_deployment_id,omitempty"`
	Stack           map[string]any             `json:"stack,omitempty"`
	Readiness       stackReadiness             `json:"readiness"`
	NextSteps       []stackNextStep            `json:"nextSteps"`
	KPIs            stackOperationKPIs         `json:"kpis"`
	Servers         []stackOperationServer     `json:"servers"`
	Services        []stackOperationService    `json:"services"`
	Monitoring      stackOperationMonitoring   `json:"monitoring"`
	Alerts          []stackOperationAlertState `json:"alerts"`
	Jobs            []monitorCockpitJob        `json:"jobs"`
}

type monitorCockpitJob struct {
	ID                string `json:"id"`
	Type              string `json:"type"`
	State             string `json:"state"`
	Progress          int    `json:"progress"`
	Step              string `json:"step,omitempty"`
	Message           string `json:"message,omitempty"`
	Error             string `json:"error,omitempty"`
	WaitReason        string `json:"wait_reason,omitempty"`
	NextResumeAt      string `json:"next_resume_at,omitempty"`
	ResumeAvailableAt string `json:"resume_available_at,omitempty"`
	ResumeAvailable   bool   `json:"resume_available,omitempty"`
	// ServerID and AgentID name the one server the job runs on, so the
	// dashboard shows the job on that Node's card. LeaseID and RuntimeIP are
	// kept for rows recorded before the job carried its target server.
	ServerID  string `json:"server_id,omitempty"`
	AgentID   string `json:"agent_id,omitempty"`
	LeaseID   string `json:"lease_id,omitempty"`
	RuntimeIP string `json:"runtime_ip,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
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

type stackServerDetailsPayload struct {
	Stack      map[string]any           `json:"stack"`
	Server     stackOperationServer     `json:"server"`
	Services   []stackOperationService  `json:"services"`
	Checks     []map[string]any         `json:"checks"`
	Logs       []map[string]any         `json:"logs"`
	Health     stackServerHealth        `json:"health"`
	Monitoring stackOperationMonitoring `json:"monitoring"`
	// PrivilegedRouteDecision is the prepared settlement of a StackSpec saved
	// before the owner opt-in rule for privileged routes; absent otherwise.
	PrivilegedRouteDecision *specv2.PrivilegedRouteDecision `json:"privileged_route_decision,omitempty"`
	// StackSpec is the stored StackSpec v2 a change set starts from; absent for
	// a stack without one.
	StackSpec map[string]any `json:"stack_spec,omitempty"`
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

func (h stackOperationsRouteHandlers) monitorCockpit(e *httpx.Event) error {
	if h.stackStore == nil || h.serverStore == nil || h.serviceStore == nil || h.workerStore == nil || h.registryStore == nil || h.jobStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Monitor cockpit authority is temporarily unavailable", map[string]any{
				"reason_code": "monitor_cockpit_authority_unavailable",
				"retryable":   true,
			})
	}
	return h.monitorCockpitFromStore(e)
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

func (h stackOperationsRouteHandlers) monitorCockpitFromStore(e *httpx.Event) error {
	ownerID, err := requireAuth(e)
	if err != nil {
		return err
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.monitor.cockpit")
	if tenantErr != nil {
		return tenantErr
	}
	stacks, err := h.ownedControlPlaneStacks(e.Request.Context(), tenantID, ownerID)
	if err != nil {
		return httpx.NewInternalServerError("Failed to fetch stacks", nil)
	}
	if len(stacks) == 0 {
		return httpx.Success(e, http.StatusOK, monitorCockpitPayload{
			Stacks:     []map[string]any{},
			Servers:    []stackOperationServer{},
			Services:   []stackOperationService{},
			Alerts:     []stackOperationAlertState{},
			Jobs:       []monitorCockpitJob{},
			Monitoring: h.monitoringSummary(e.Request.Context()),
		})
	}

	selectedID := strings.TrimSpace(e.Request.URL.Query().Get("kit_deployment_id"))
	if selectedID == "" {
		return h.monitorHomelabCockpitFromStore(e, ownerID, tenantID, stacks)
	}
	var selected *controlplane.Stack
	for i := range stacks {
		if stacks[i].ID == selectedID {
			selected = &stacks[i]
			break
		}
	}
	if selected == nil {
		return httpx.NotFound(e, "StackKit deployment not found")
	}

	ctx := e.Request.Context()
	reads := newStackOperationReads(tenantID, ownerID, *selected)
	servers, _, err := h.operationServersFromStoreWithReads(ctx, ownerID, tenantID, selected.ID, reads)
	if err != nil {
		return managedRuntimeInventoryUnavailable(e)
	}
	services := h.operationServicesFromStoreWithReads(ctx, tenantID, selected, servers, reads)
	alerts, unscopedAlerts := h.operationAlerts(ctx, tenantID, selected.ID, servers)
	// One read feeds both the jobs list and the readiness message. Two reads
	// would not only double the query on a 10s poll, they could also observe
	// different snapshots - readiness naming a failure the rendered jobs list
	// no longer contains.
	jobs, latestFailure := stackJobsAndFailureFromJobs(reads.jobs(ctx, h, selected.ID))
	latestFailure = resolveFailureTarget(latestFailure, servers, nil)
	readiness := buildStackReadinessFromStore(selected, servers, latestFailure)
	monitoring := h.monitoringSummary(ctx)
	monitoring.UnscopedAlerts = unscopedAlerts

	stackItems := make([]map[string]any, 0, len(stacks))
	for i := range stacks {
		stackItems = append(stackItems, stackListItemFromControlPlane(&stacks[i]))
	}

	return httpx.Success(e, http.StatusOK, monitorCockpitPayload{
		Stacks:          stackItems,
		KitDeploymentID: selected.ID,
		Stack:           stackListItemFromControlPlane(selected),
		Readiness:       readiness,
		NextSteps:       buildStackNextStepsFromStore(selected, readiness),
		KPIs:            buildStackKPIs(servers, services, alerts),
		Servers:         servers,
		Services:        services,
		Monitoring:      monitoring,
		Alerts:          alerts,
		Jobs:            jobs,
	})
}

// monitorHomelabCockpitFromStore is the product-facing monitoring read. One
// owner has one Homelab; the canonical stacks beneath it are StackKit
// deployments, never selectable Homelabs.
func (h stackOperationsRouteHandlers) monitorHomelabCockpitFromStore(e *httpx.Event, ownerID, tenantID string, deployments []controlplane.Stack) error {
	ctx := e.Request.Context()
	reads := newStackOperationReads(tenantID, ownerID, deployments...)
	if len(deployments) > 0 {
		// Preload tenant-scoped managed runtime leases and workers once for all
		// deployments instead of repeating identical tenant-wide queries per stack.
		if _, err := reads.managedLeases(ctx, h); err != nil {
			return managedRuntimeInventoryUnavailable(e)
		}
		_, _ = reads.workersList(ctx, h)
	}
	projections := make([]homelabCockpitDeployment, len(deployments))
	if len(deployments) <= 1 {
		for i := range deployments {
			projection, err := h.projectHomelabCockpitDeployment(ctx, ownerID, tenantID, &deployments[i], reads)
			if err != nil {
				return managedRuntimeInventoryUnavailable(e)
			}
			projections[i] = projection
		}
	} else {
		const maxCockpitWorkers = 4
		sem := make(chan struct{}, maxCockpitWorkers)
		errs := make([]error, len(deployments))
		var wg sync.WaitGroup
		for i := range deployments {
			if ctx.Err() != nil {
				errs[i] = ctx.Err()
				break
			}
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				defer func() {
					if r := recover(); r != nil {
						slog.Error("cockpit_deployment_projection_panic",
							"tenant_id", tenantID,
							"deployment_id", deployments[idx].ID,
							"panic", r,
							"stack", string(debug.Stack()),
						)
						errs[idx] = fmt.Errorf("cockpit deployment projection panic: %v", r)
					}
				}()
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					errs[idx] = ctx.Err()
					return
				}
				defer func() { <-sem }()
				if ctx.Err() != nil {
					errs[idx] = ctx.Err()
					return
				}
				projection, err := h.projectHomelabCockpitDeployment(ctx, ownerID, tenantID, &deployments[idx], reads)
				if err != nil {
					errs[idx] = err
					return
				}
				projections[idx] = projection
			}(i)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				return managedRuntimeInventoryUnavailable(e)
			}
		}
	}
	payload, err := h.buildHomelabCockpitPayload(ctx, projections)
	if err != nil {
		return httpx.NewInternalServerError(err.Error(), nil)
	}
	return httpx.Success(e, http.StatusOK, payload)
}

func (h stackOperationsRouteHandlers) projectHomelabCockpitDeployment(
	ctx context.Context,
	ownerID, tenantID string,
	deployment *controlplane.Stack,
	reads *stackOperationReads,
) (homelabCockpitDeployment, error) {
	deploymentServers, _, err := h.operationServersFromStoreWithReads(ctx, ownerID, tenantID, deployment.ID, reads)
	if err != nil {
		return homelabCockpitDeployment{}, err
	}
	deploymentServices := h.operationServicesFromStoreWithReads(ctx, tenantID, deployment, deploymentServers, reads)
	deploymentAlerts, deploymentUnscopedAlerts := h.operationAlerts(ctx, tenantID, deployment.ID, deploymentServers)
	deploymentJobs, latestFailure := stackJobsAndFailureFromJobs(reads.jobs(ctx, h, deployment.ID))
	latestFailure = resolveFailureTarget(latestFailure, deploymentServers, nil)
	return homelabCockpitDeployment{
		HomelabID: strings.TrimSpace(deployment.HomelabID),
		Readiness: buildStackReadinessFromStore(deployment, deploymentServers, latestFailure),
		Servers:   deploymentServers, Services: deploymentServices, Alerts: deploymentAlerts,
		Jobs: deploymentJobs, UnscopedAlerts: deploymentUnscopedAlerts,
	}, nil
}

// homelabCockpitDeployment is the thin canonical storage-adapter output. All
// combining rules live in buildHomelabCockpitPayload.
type homelabCockpitDeployment struct {
	HomelabID      string
	Readiness      stackReadiness
	Servers        []stackOperationServer
	Services       []stackOperationService
	Alerts         []stackOperationAlertState
	Jobs           []monitorCockpitJob
	UnscopedAlerts int
}

func (h stackOperationsRouteHandlers) buildHomelabCockpitPayload(ctx context.Context, deployments []homelabCockpitDeployment) (monitorCockpitPayload, error) {
	readiness := homelabReadiness()
	servers := make([]stackOperationServer, 0)
	services := make([]stackOperationService, 0)
	alerts := make([]stackOperationAlertState, 0)
	jobs := make([]monitorCockpitJob, 0)
	homelabID := ""
	unscopedAlerts := 0
	for _, deployment := range deployments {
		if homelabID != "" && deployment.HomelabID != "" && deployment.HomelabID != homelabID {
			return monitorCockpitPayload{}, fmt.Errorf("owned StackKit deployments span multiple Homelabs")
		}
		if homelabID == "" {
			homelabID = deployment.HomelabID
		}
		mergeHomelabReadiness(&readiness, deployment.Readiness)
		servers = append(servers, deployment.Servers...)
		services = append(services, deployment.Services...)
		alerts = append(alerts, deployment.Alerts...)
		jobs = append(jobs, deployment.Jobs...)
		unscopedAlerts += deployment.UnscopedAlerts
	}
	monitoring := h.monitoringSummary(ctx)
	monitoring.UnscopedAlerts = unscopedAlerts
	return monitorCockpitPayload{
		HomelabID:          homelabID,
		KitDeploymentCount: len(deployments),
		ConnectedServers:   readiness.Connected,
		Readiness:          readiness,
		NextSteps:          []stackNextStep{},
		KPIs:               buildStackKPIs(servers, services, alerts),
		Servers:            servers,
		Services:           services,
		Monitoring:         monitoring,
		Alerts:             alerts,
		Jobs:               jobs,
	}, nil
}

func homelabReadiness() stackReadiness {
	return stackReadiness{Status: "observed", Message: "Combined readiness across this Homelab's StackKit deployments."}
}

func mergeHomelabReadiness(total *stackReadiness, deployment stackReadiness) {
	total.CanStart = total.CanStart || deployment.CanStart
	total.Required += deployment.Required
	total.Approved += deployment.Approved
	total.Connected += deployment.Connected
	total.Pending += deployment.Pending
	total.Assigned += deployment.Assigned
	total.Available += deployment.Available
	total.Unassigned += deployment.Unassigned
	total.ReviewRequired = total.ReviewRequired || deployment.ReviewRequired
}

func (h stackOperationsRouteHandlers) serverDetails(e *httpx.Event) error {
	if h.stackStore == nil || h.serverStore == nil || h.serviceStore == nil || h.workerStore == nil || h.registryStore == nil || h.jobStore == nil || h.activityStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Server details authority is temporarily unavailable", map[string]any{
				"reason_code": "server_details_authority_unavailable",
				"retryable":   true,
			})
	}
	return h.serverDetailsFromStore(e)
}

func (h stackOperationsRouteHandlers) serverDetailsFromStore(e *httpx.Event) error {
	stack, ownerID, tenantID, err := h.ownedControlPlaneStack(e)
	if err != nil {
		return err
	}

	serverID := strings.TrimSpace(e.Request.PathValue("serverId"))
	if serverID == "" {
		return httpx.BadRequest(e, "Server ID is required", nil)
	}

	ctx := e.Request.Context()
	reads := newStackOperationReads(tenantID, ownerID, *stack)
	inventory, err := h.operationServerInventoryFromStoreWithReads(ctx, ownerID, tenantID, stack.ID, reads)
	if err != nil {
		return managedRuntimeInventoryUnavailable(e)
	}
	servers := inventory.Servers
	server, found := findOperationServer(servers, serverID)
	if !found {
		server, found = findOperationServer(inventory.RetiredServers, serverID)
	}
	if !found {
		return httpx.NotFound(e, "Server not found for stack")
	}

	checks := []map[string]any{}
	if server.Source == workerRegistryInventorySource && h.workerStore != nil {
		worker, err := h.workerStore.GetWorker(ctx, tenantID, serverID)
		if err != nil {
			if errors.Is(err, controlplane.ErrNotFound) {
				return httpx.NotFound(e, "Server not found")
			}
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch server", nil)
		}
		if worker.OwnerSubjectID != ownerID {
			// Another owner's server answers exactly like a missing one
			// (platform-s95wlq).
			return httpx.NotFound(e, "Server not found")
		}
		if workerStackID := strings.TrimSpace(worker.StackID); workerStackID != "" && workerStackID != stack.ID {
			return httpx.NotFound(e, "Server not found for stack")
		}
	}

	logs := h.serverLogs(ctx, tenantID, stack.ID, server)

	return httpx.Success(e, http.StatusOK, stackServerDetailsPayload{
		Stack:      stackListItemFromControlPlane(stack),
		Server:     server,
		Services:   servicesForServer(h.operationServicesFromStoreWithReads(ctx, tenantID, stack, servers, reads), server),
		Checks:     checks,
		Logs:       logs,
		Health:     server.Health,
		Monitoring: h.monitoringSummary(ctx),

		PrivilegedRouteDecision: stacks.PrivilegedRouteDecisionForStack(ctx, stack, h.jobStore),
		StackSpec:               stacks.StoredStackSpec(stack),
	})
}

func (h stackOperationsRouteHandlers) assignWorker(e *httpx.Event) error {
	if h.stackStore == nil || h.serverStore == nil || h.workerStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Worker assignment authority is temporarily unavailable", map[string]any{
				"reason_code": "worker_assignment_authority_unavailable",
				"retryable":   true,
			})
	}
	return h.assignWorkerFromStore(e)
}

func (h stackOperationsRouteHandlers) assignWorkerFromStore(e *httpx.Event) error {
	ownerID, authErr := requireAuth(e)
	if authErr != nil {
		return authErr
	}
	stackID := strings.TrimSpace(e.Request.PathValue("id"))
	if stackID == "" {
		return httpx.BadRequest(e, "Stack ID is required", nil)
	}
	workerID := strings.TrimSpace(e.Request.PathValue("workerId"))
	if workerID == "" {
		return httpx.BadRequest(e, "Worker ID is required", nil)
	}

	ctx := e.Request.Context()
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.workers.assign")
	if tenantErr != nil {
		return tenantErr
	}
	stack, err := h.stackStore.GetStack(ctx, tenantID, stackID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "Stack not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Another owner's stack or worker answers exactly like a missing one
		// (platform-s95wlq).
		return httpx.NotFound(e, "Stack not found")
	}

	worker, err := h.workerStore.GetWorker(ctx, tenantID, workerID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "Worker not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch worker", nil)
	}
	if worker.OwnerSubjectID != ownerID {
		return httpx.NotFound(e, "Worker not found")
	}
	if !worker.Approved || !workerAssignmentStatusAllowed(worker.Status) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Confirm the server registration before assigning it to a stack", map[string]any{
			"worker_id": worker.ID,
		})
	}
	currentStackID := strings.TrimSpace(worker.StackID)
	if currentStackID != "" && currentStackID != stack.ID {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Worker is already assigned to another stack", map[string]any{
			"worker_id": worker.ID,
			"stack_id":  currentStackID,
		})
	}

	if _, own := nodehome.StackTakeover(stack.Config); !own && serverCapabilitiesFromWorker(*worker).holdsOwnHome() {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server already runs a home of its own; let that home join on the server's page", map[string]any{
			"worker_id":   worker.ID,
			"reason_code": "server_holds_own_home",
		})
	}

	// Another server changes a home that already runs. One that is already part
	// of it only gets its record completed.
	if currentStackID == "" && stacks.HomeRuns(stack) {
		if refusal := tenantguard.RequireChangePlan(ctx, tenantID, ownerID); refusal != nil && !h.serverOfStack(ctx, tenantID, stack.ID, *worker) {
			return refusal
		}
	}

	updated, bindErr := h.assignCanonicalWorker(ctx, tenantID, ownerID, stack.ID, "", *worker)
	if bindErr != nil {
		switch {
		case errors.Is(bindErr, controlplane.ErrNotFound):
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The worker has no canonical runtime registration to assign", map[string]any{
				"worker_id": worker.ID,
				"stack_id":  stack.ID,
			})
		case errors.Is(bindErr, controlplane.ErrConflict):
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The canonical worker runtime cannot be assigned to this stack", map[string]any{
				"worker_id": worker.ID,
				"stack_id":  stack.ID,
			})
		default:
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal, "Canonical server assignment is unavailable; the worker was not assigned", nil)
		}
	}

	h.operationsReads.Forget(tenantID + "\x00" + ownerID + "\x00" + stack.ID)
	server := h.operationServerFromControlPlaneWorker(ctx, ownerID, stack.ID, updated)
	return httpx.Success(e, http.StatusOK, map[string]any{
		"kit_deployment_id": stack.ID,
		"worker_id":         updated.ID,
		"server":            server,
	})
}

// serverOfStack reports that the worker's server is already bound to the stack.
func (h stackOperationsRouteHandlers) serverOfStack(ctx context.Context, tenantID, stackID string, worker controlplane.Worker) bool {
	serverID, err := assignmentServerID(worker)
	if err != nil {
		return false
	}
	server, err := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
	return err == nil && server != nil && strings.TrimSpace(server.StackID) == stackID
}

// assignCanonicalWorker shares the canonical CAS authority between explicit
// assignment and a wizard first install on an already enrolled host. A
// non-empty specNodeID also binds the server to that StackSpec node, as a
// wizard join of an enrolled host does.
func (h stackOperationsRouteHandlers) assignCanonicalWorker(ctx context.Context, tenantID, ownerID, stackID, specNodeID string, worker controlplane.Worker) (*controlplane.Worker, error) {
	if worker.TenantID != tenantID || worker.OwnerSubjectID != ownerID || !worker.Approved || !workerAssignmentStatusAllowed(worker.Status) {
		return nil, fmt.Errorf("%w: worker is not approved for this owner", controlplane.ErrConflict)
	}
	if current := strings.TrimSpace(worker.StackID); current != "" && current != stackID {
		return nil, fmt.Errorf("%w: worker is already assigned", controlplane.ErrConflict)
	}
	if _, err := h.bindCanonicalWorkerRuntime(ctx, tenantID, ownerID, stackID, specNodeID, worker); err != nil {
		return nil, err
	}
	// workers.stack_id is a projection written after canonical CAS succeeds.
	// Deploy fails closed if a partial write leaves the two bindings unequal.
	worker.StackID = stackID
	return h.workerStore.UpsertWorkerHeartbeat(ctx, worker)
}

func workerAssignmentStatusAllowed(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "approved", "connected":
		return true
	default:
		return false
	}
}

func (h stackOperationsRouteHandlers) bindCanonicalWorkerRuntime(
	ctx context.Context,
	tenantID, ownerID, stackID, specNodeID string,
	worker controlplane.Worker,
) (*controlplane.ServerRuntime, error) {
	if h.serverStore == nil {
		return nil, fmt.Errorf("canonical server store is not configured")
	}
	eventStore, ok := h.serverStore.(controlplane.ServerEventStore)
	if !ok {
		return nil, fmt.Errorf("canonical server store does not support atomic events")
	}
	serverID, err := assignmentServerID(worker)
	if err != nil {
		return nil, err
	}

	for attempt := 0; attempt < 4; attempt++ {
		current, getErr := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
		if getErr != nil {
			return nil, getErr
		}
		if validateErr := validateWorkerRuntimeAssignment(*current, worker, tenantID, ownerID, stackID); validateErr != nil {
			return nil, validateErr
		}
		if bound, boundErr := runtimeBoundToNode(*current, stackID, specNodeID); boundErr != nil || bound {
			return current, boundErr
		}
		patch := controlplane.ServerRuntime{StackID: stackID}
		evidence := map[string]any{
			"worker_id": worker.ID,
			"stack_id":  stackID,
		}
		if specNodeID != "" {
			patch.Metadata = map[string]any{"spec_node_id": specNodeID}
			evidence["spec_node_id"] = specNodeID
		}

		result, applyErr := eventStore.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID: tenantID, ServerID: serverID,
			ExpectedRevision: current.Revision, Generation: current.Generation,
			Authority: controlplane.ServerEventAuthorityControlPlane,
			Source:    "stack-worker-assignment", SourceID: "stack-operations",
			ObservedAt: time.Now().UTC(),
			Evidence:   evidence,
			Runtime:    patch,
		})
		if applyErr == nil {
			if result == nil || result.Server == nil {
				return nil, fmt.Errorf("canonical server assignment returned no bound aggregate")
			}
			if bound, _ := runtimeBoundToNode(*result.Server, stackID, specNodeID); !bound {
				return nil, fmt.Errorf("canonical server assignment returned no bound aggregate")
			}
			return result.Server, nil
		}
		if !errors.Is(applyErr, controlplane.ErrConflict) {
			return nil, applyErr
		}

		latest, retry, resolveErr := h.resolveWorkerRuntimeAssignmentConflict(
			ctx, tenantID, ownerID, stackID, specNodeID, serverID, worker, current.Revision, applyErr,
		)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if !retry {
			return latest, nil
		}
	}
	return nil, fmt.Errorf("%w: canonical worker assignment contention exceeded retry budget", controlplane.ErrConflict)
}

func (h stackOperationsRouteHandlers) resolveWorkerRuntimeAssignmentConflict(
	ctx context.Context,
	tenantID, ownerID, stackID, specNodeID, serverID string,
	worker controlplane.Worker,
	previousRevision int64,
	conflictErr error,
) (*controlplane.ServerRuntime, bool, error) {
	latest, err := h.serverStore.GetServerRuntime(ctx, tenantID, serverID)
	if err != nil {
		return nil, false, err
	}
	if err := validateWorkerRuntimeAssignment(*latest, worker, tenantID, ownerID, stackID); err != nil {
		return nil, false, err
	}
	if bound, boundErr := runtimeBoundToNode(*latest, stackID, specNodeID); boundErr != nil || bound {
		return latest, false, boundErr
	}
	if latest.Revision == previousRevision {
		return nil, false, conflictErr
	}
	return nil, true, nil
}

// runtimeBoundToNode reports whether the runtime already carries the
// assignment: the stack and, when one is named, the StackSpec node. A server
// of the stack that is already another node of it is a conflict.
func runtimeBoundToNode(runtime controlplane.ServerRuntime, stackID, specNodeID string) (bool, error) {
	if strings.TrimSpace(runtime.StackID) != stackID {
		return false, nil
	}
	if specNodeID == "" {
		return true, nil
	}
	switch current := strings.TrimSpace(stringFromAnyMap(runtime.Metadata, "spec_node_id")); current {
	case specNodeID:
		return true, nil
	case "":
		return false, nil
	default:
		return false, fmt.Errorf("%w: canonical runtime is already node %s of this stack", controlplane.ErrConflict, current)
	}
}

func assignmentServerID(worker controlplane.Worker) (string, error) {
	leaseID := strings.TrimSpace(runtimeLeaseIDFromMetadata(worker.Capabilities))
	reportedServerID := strings.TrimSpace(stringFromAny(worker.Capabilities[workerFieldServerID]))
	if leaseID != "" {
		expectedServerID := runtimeidentity.LeaseServerID(leaseID)
		if expectedServerID == "" || (reportedServerID != "" && reportedServerID != expectedServerID) {
			return "", fmt.Errorf("%w: worker lease and server identity do not match", controlplane.ErrConflict)
		}
		return expectedServerID, nil
	}
	serverID := firstNonEmpty(reportedServerID, runtimeServerIDForWorker(worker.ID))
	if serverID == "" {
		return "", fmt.Errorf("%w: worker server identity is missing", controlplane.ErrConflict)
	}
	return serverID, nil
}

func validateWorkerRuntimeAssignment(
	runtime controlplane.ServerRuntime,
	worker controlplane.Worker,
	tenantID, ownerID, stackID string,
) error {
	if runtime.TenantID != tenantID || worker.TenantID != tenantID ||
		runtime.OwnerSubjectID != ownerID || worker.OwnerSubjectID != ownerID ||
		strings.TrimSpace(runtime.WorkerID) == "" || runtime.WorkerID != worker.ID {
		return fmt.Errorf("%w: canonical runtime identity does not match worker authority", controlplane.ErrConflict)
	}
	if currentStackID := strings.TrimSpace(runtime.StackID); currentStackID != "" && currentStackID != stackID {
		return fmt.Errorf("%w: canonical runtime is already assigned to another stack", controlplane.ErrConflict)
	}
	switch serverregistry.LifecycleState(strings.ToLower(strings.TrimSpace(runtime.LifecycleState))) {
	case serverregistry.LifecycleDecommissioning, serverregistry.LifecycleDecommissioned:
		return fmt.Errorf("%w: decommissioned canonical runtime cannot be assigned", controlplane.ErrConflict)
	}
	leaseID := strings.TrimSpace(runtimeLeaseIDFromMetadata(worker.Capabilities))
	if leaseID != "" && strings.TrimSpace(runtime.LeaseID) != leaseID {
		return fmt.Errorf("%w: canonical runtime lease does not match worker", controlplane.ErrConflict)
	}
	return nil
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

// stackJobsAndFailureFromJobs derives both projections from a single recent
// jobs snapshot.
func stackJobsAndFailureFromJobs(jobs []controlplane.Job) ([]monitorCockpitJob, *stackLatestFailure) {
	result := make([]monitorCockpitJob, 0, len(jobs))
	for _, job := range jobs {
		result = append(result, monitorCockpitJobFromStore(job))
	}
	return result, latestStackFailureFromJobs(jobs)
}

func latestStackRuntimeLifecycleFromJobs(jobs []controlplane.Job) (*monitorCockpitJob, *stackRuntimeLifecycle) {
	if len(jobs) == 0 {
		return nil, nil
	}
	job := jobs[0]
	current := monitorCockpitJobFromStore(job)
	return &current, stackRuntimeLifecycleFromResult(job.Result)
}

// stackOperationReads memoizes identical read-only store queries within one
// request computation (strictly scoped to one tenant and owner) so server
// enrichment, service projection, and job/readiness views share a single
// consistent snapshot instead of repeating tenant RLS transactions.
type stackOperationReads struct {
	mu       sync.Mutex
	tenantID string
	ownerID  string

	stacks           map[string]*controlplane.Stack
	serverRuntimes   map[string]cachedServerRuntimes
	serviceRuntimes  map[string]cachedServiceRuntimes
	registryServices map[string]cachedRegistryServices
	jobsByStack      map[string]cachedStackJobs

	workersLoaded bool
	workers       []controlplane.Worker
	workersErr    error

	leasesLoaded bool
	leases       []vmleases.LeaseInventoryRecord
	leasesErr    error
}

type cachedServerRuntimes struct {
	rows []controlplane.ServerRuntime
	err  error
}

type cachedServiceRuntimes struct {
	rows []controlplane.ServiceRuntime
	err  error
}

type cachedRegistryServices struct {
	rows []controlplane.Service
	err  error
}

type cachedStackJobs struct {
	rows []controlplane.Job
}

func newStackOperationReads(tenantID, ownerID string, stacks ...controlplane.Stack) *stackOperationReads {
	r := &stackOperationReads{
		tenantID:         tenantID,
		ownerID:          ownerID,
		stacks:           make(map[string]*controlplane.Stack, len(stacks)),
		serverRuntimes:   make(map[string]cachedServerRuntimes, len(stacks)),
		serviceRuntimes:  make(map[string]cachedServiceRuntimes, len(stacks)),
		registryServices: make(map[string]cachedRegistryServices, len(stacks)),
		jobsByStack:      make(map[string]cachedStackJobs, len(stacks)),
	}
	for i := range stacks {
		copied := stacks[i]
		r.stacks[copied.ID] = &copied
	}
	return r
}

func (r *stackOperationReads) stack(ctx context.Context, h stackOperationsRouteHandlers, stackID string) *controlplane.Stack {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	if s, ok := r.stacks[stackID]; ok {
		r.mu.Unlock()
		return s
	}
	r.mu.Unlock()
	if h.stackStore == nil {
		return nil
	}
	s, err := h.stackStore.GetStack(ctx, r.tenantID, stackID)
	if err != nil {
		s = nil
	}
	r.mu.Lock()
	r.stacks[stackID] = s
	r.mu.Unlock()
	return s
}

func (r *stackOperationReads) managedLeases(ctx context.Context, h stackOperationsRouteHandlers) ([]vmleases.LeaseInventoryRecord, error) {
	if r == nil {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	r.mu.Lock()
	if r.leasesLoaded {
		rows, err := r.leases, r.leasesErr
		r.mu.Unlock()
		return rows, err
	}
	r.mu.Unlock()
	rows, err := listManagedRuntimeLeasesChecked(ctx, h.managedRuntimeLeases, r.tenantID, r.ownerID)
	r.mu.Lock()
	if !r.leasesLoaded {
		r.leases, r.leasesErr, r.leasesLoaded = rows, err, true
	} else {
		rows, err = r.leases, r.leasesErr
	}
	r.mu.Unlock()
	return rows, err
}

func (r *stackOperationReads) workersList(ctx context.Context, h stackOperationsRouteHandlers) ([]controlplane.Worker, error) {
	if r == nil || h.workerStore == nil {
		return nil, nil
	}
	r.mu.Lock()
	if r.workersLoaded {
		rows, err := r.workers, r.workersErr
		r.mu.Unlock()
		return rows, err
	}
	r.mu.Unlock()
	rows, err := h.workerStore.ListWorkersByTenant(ctx, r.tenantID)
	r.mu.Lock()
	if !r.workersLoaded {
		r.workers, r.workersErr, r.workersLoaded = rows, err, true
	} else {
		rows, err = r.workers, r.workersErr
	}
	r.mu.Unlock()
	return rows, err
}

func (r *stackOperationReads) listServerRuntimes(ctx context.Context, h stackOperationsRouteHandlers, tenantID, stackID string) ([]controlplane.ServerRuntime, error) {
	if h.serverStore == nil {
		return nil, nil
	}
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		if cached, ok := r.serverRuntimes[stackID]; ok {
			r.mu.Unlock()
			return cached.rows, cached.err
		}
		r.mu.Unlock()
	}
	rows, err := h.serverStore.ListServerRuntimesByTenant(ctx, tenantID, stackID)
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		r.serverRuntimes[stackID] = cachedServerRuntimes{rows: rows, err: err}
		r.mu.Unlock()
	}
	return rows, err
}

func (r *stackOperationReads) listServiceRuntimes(ctx context.Context, h stackOperationsRouteHandlers, tenantID, stackID string) ([]controlplane.ServiceRuntime, error) {
	if h.serviceStore == nil {
		return nil, nil
	}
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		if cached, ok := r.serviceRuntimes[stackID]; ok {
			r.mu.Unlock()
			return cached.rows, cached.err
		}
		r.mu.Unlock()
	}
	rows, err := h.serviceStore.ListServiceRuntimes(ctx, tenantID, stackID, "")
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		r.serviceRuntimes[stackID] = cachedServiceRuntimes{rows: rows, err: err}
		r.mu.Unlock()
	}
	return rows, err
}

func (r *stackOperationReads) listRegistryServices(ctx context.Context, h stackOperationsRouteHandlers, tenantID, stackID string) ([]controlplane.Service, error) {
	if h.registryStore == nil {
		return nil, nil
	}
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		if cached, ok := r.registryServices[stackID]; ok {
			r.mu.Unlock()
			return cached.rows, cached.err
		}
		r.mu.Unlock()
	}
	rows, err := h.registryStore.ListServicesByStack(ctx, tenantID, stackID)
	if r != nil && r.tenantID == tenantID {
		r.mu.Lock()
		r.registryServices[stackID] = cachedRegistryServices{rows: rows, err: err}
		r.mu.Unlock()
	}
	return rows, err
}

func (r *stackOperationReads) jobs(ctx context.Context, h stackOperationsRouteHandlers, stackID string) []controlplane.Job {
	if r == nil || h.jobStore == nil {
		return nil
	}
	r.mu.Lock()
	if cached, ok := r.jobsByStack[stackID]; ok {
		r.mu.Unlock()
		return cached.rows
	}
	r.mu.Unlock()
	jobs, err := h.jobStore.ListJobsByStack(ctx, r.tenantID, stackID, 20)
	if err != nil {
		jobs = nil
	}
	r.mu.Lock()
	r.jobsByStack[stackID] = cachedStackJobs{rows: jobs}
	r.mu.Unlock()
	return jobs
}

func latestStackFailureFromJobs(jobs []controlplane.Job) *stackLatestFailure {
	// ListJobsByStack is newest-first. "Latest failure" is tied to the current
	// attempt PER OPERATION: a newer attempt at the SAME operation supersedes
	// an older failure of it, but a job of a different type does not.
	//
	// Only comparing jobs[0] made any later job of any type erase the failure.
	// A stack whose rollout failed and that then merely registered another
	// server ("update", completed) kept status=error while reporting no
	// failure at all, so the dashboard could only say "the last operation
	// failed, open the latest job" — and the latest job was the successful
	// one. That dead end is what this per-type rule removes.
	//
	// A completed deploy is the one exception: it rolls the whole StackKit
	// out on the deployment's server, so it also supersedes every older
	// rollout-class failure (provision, lifecycle actions, drift resolution,
	// enrollment). A failed Cloudreve lifecycle action followed by a
	// successful rollout is history, not the deployment's current state.
	supersededTypes := make(map[string]struct{}, len(jobs))
	rolledOut := false
	for _, job := range jobs {
		jobType := strings.ToLower(strings.TrimSpace(job.Type))
		if !isFailedJobState(job.State) {
			supersededTypes[jobType] = struct{}{}
			if jobType == "deploy" && strings.EqualFold(strings.TrimSpace(job.State), "completed") {
				rolledOut = true
			}
			continue
		}
		if _, superseded := supersededTypes[jobType]; superseded {
			continue
		}
		if rolledOut && isRolloutClassJob(jobType) {
			continue
		}
		return stackLatestFailureFromJob(job)
	}
	return nil
}

// isRolloutClassJob lists the job types a completed deploy makes obsolete.
// "update" (server registration) and "destroy" are not rollouts.
func isRolloutClassJob(jobType string) bool {
	switch jobType {
	case "deploy", "provision", "stackkit_lifecycle", "drift_check", "drift_resolve", "remote_enrollment":
		return true
	default:
		return false
	}
}

// resolveFailureTarget projects a recorded rollout failure onto today's
// inventory. A StackKit rollout always runs on exactly one server, so the
// failure is shown on that server:
//
//   - T1: the job recorded its target (server id, agent id, lease id or
//     runtime IP) and that server is in the inventory: it is the target.
//   - T2: the recorded target no longer exists (neither a server nor a custody
//     lease): the failure is history and is not reported.
//   - T3: the job recorded no target (rows written before migration 112 kept
//     no payload, and a job can fail before its handler records one): it
//     belongs to the deployment's server - the only one, or the first server
//     assigned to the deployment in inventory order.
//   - T4: the deployment has no server at all: the failure stays unassigned
//     and the dashboard shows its compact notice.
//
// Destroy failures keep their lease-based rule in activeStackFailure.
func resolveFailureTarget(failure *stackLatestFailure, servers []stackOperationServer, custody []stackCustodyLease) *stackLatestFailure {
	if failure == nil || isDestroyFailure(failure.Type) {
		return failure
	}
	named := strings.TrimSpace(failure.ServerID) != "" || strings.TrimSpace(failure.AgentID) != "" ||
		strings.TrimSpace(failure.LeaseID) != "" || strings.TrimSpace(failure.RuntimeIP) != ""
	if target := failureTargetServer(failure, servers); target != nil {
		return failureOnServer(failure, *target)
	}
	if named {
		if leaseID := strings.TrimSpace(failure.LeaseID); leaseID != "" && leaseStillPresent(leaseID, servers, custody) {
			return failure
		}
		return nil
	}
	var fallback *stackOperationServer
	for index := range servers {
		if servers[index].Assignment == "stack" {
			fallback = &servers[index]
			break
		}
	}
	if fallback == nil && len(servers) > 0 {
		fallback = &servers[0]
	}
	if fallback == nil {
		return failure
	}
	return failureOnServer(failure, *fallback)
}

func failureTargetServer(failure *stackLatestFailure, servers []stackOperationServer) *stackOperationServer {
	serverID := strings.TrimSpace(failure.ServerID)
	agentID := strings.TrimSpace(failure.AgentID)
	leaseID := strings.TrimSpace(failure.LeaseID)
	runtimeIP := strings.TrimSpace(failure.RuntimeIP)
	for index := range servers {
		server := &servers[index]
		switch {
		case serverID != "" && (strings.TrimSpace(server.ServerID) == serverID || strings.TrimSpace(server.ID) == serverID):
			return server
		case agentID != "" && (strings.TrimSpace(server.AgentID) == agentID || strings.TrimSpace(server.ID) == agentID):
			return server
		case leaseID != "" && strings.TrimSpace(server.LeaseID) == leaseID:
			return server
		case runtimeIP != "" && serverHasAddress(*server, runtimeIP):
			return server
		}
	}
	return nil
}

func serverHasAddress(server stackOperationServer, address string) bool {
	if strings.TrimSpace(server.IP) == address {
		return true
	}
	for _, candidate := range server.HostAddresses {
		if strings.TrimSpace(candidate.Address) == address {
			return true
		}
	}
	return false
}

func failureOnServer(failure *stackLatestFailure, server stackOperationServer) *stackLatestFailure {
	resolved := *failure
	resolved.ServerID = firstNonEmptyString(strings.TrimSpace(server.ServerID), strings.TrimSpace(server.ID))
	resolved.AgentID = firstNonEmptyString(strings.TrimSpace(server.AgentID), resolved.AgentID)
	return &resolved
}

func monitorCockpitJobFromStore(job controlplane.Job) monitorCockpitJob {
	state, waitReason, nextResumeAt := apiJobWaitProjection(
		firstNonEmptyString(job.State, "pending"),
		job.Result,
	)
	resumeAvailableAt, resumeAvailable := apiJobResumeAvailability(waitReason, nextResumeAt, time.Now().UTC())
	target := jobTargetServer(job)
	return monitorCockpitJob{
		ID:                job.ID,
		Type:              job.Type,
		State:             state,
		Progress:          job.Progress,
		Step:              job.Step,
		Message:           job.Message,
		Error:             job.Error,
		WaitReason:        waitReason,
		NextResumeAt:      nextResumeAt,
		ResumeAvailableAt: resumeAvailableAt,
		ResumeAvailable:   resumeAvailable,
		ServerID:          target.serverID,
		AgentID:           target.agentID,
		LeaseID:           firstNonEmptyString(stringFromAnyMap(job.Result, "lease_id"), stringFromAnyMap(job.Result, "runtime_lease_id")),
		RuntimeIP:         firstNonEmptyString(stringFromAnyMap(job.Result, "runtime_public_ip"), stringFromAnyMap(job.Result, "public_ip")),
		CreatedAt:         formatTime(job.CreatedAt),
		UpdatedAt:         formatTime(job.UpdatedAt),
	}
}

type jobTarget struct {
	serverID string
	agentID  string
}

// jobTargetServer returns the one server a stack job runs on, from the ids its
// handler records: the deploy rollout's enrollment (e2e_proof), the remote
// enrollment and provisioning results, and the lifecycle job's dispatch
// payload. The payload is read only for these ids and never leaves the route.
func jobTargetServer(job controlplane.Job) jobTarget {
	proof, _ := job.Result["e2e_proof"].(map[string]any)
	serverID := firstNonEmptyString(
		stringFromAnyMap(job.Result, "server_id"),
		stringFromAnyMap(job.Result, "runtime_server_id"),
		stringFromAnyMap(job.Result, "enrollment_resume_server_id"),
		stringFromAnyMap(proof, "server_id"),
		stringFromAnyMap(job.Payload, "server_id"),
	)
	agentID := firstNonEmptyString(
		stringFromAnyMap(job.Result, "agent_id"),
		stringFromAnyMap(job.Result, "runtime_agent_id"),
		stringFromAnyMap(proof, "runtime_agent_id"),
		stringFromAnyMap(job.Payload, "agent_id"),
		stringFromAnyMap(job.Payload, "runtime_agent_id"),
	)
	if serverID == "" && agentID == "" {
		// A deploy dispatched to a connected server lists exactly that server
		// as its only worker before the rollout records its enrollment.
		var workers []map[string]any
		switch raw := job.Payload["workers"].(type) {
		case []map[string]any:
			workers = raw
		case []any:
			for _, item := range raw {
				if worker, ok := item.(map[string]any); ok {
					workers = append(workers, worker)
				}
			}
		}
		if len(workers) == 1 {
			serverID = stringFromAnyMap(workers[0], "server_id")
			agentID = stringFromAnyMap(workers[0], "id")
		}
	}
	return jobTarget{serverID: serverID, agentID: agentID}
}

func stackRuntimeLifecycleFromResult(result map[string]any) *stackRuntimeLifecycle {
	raw, ok := result["runtime_lifecycle"].(map[string]any)
	if !ok || stringFromAnyMap(raw, "version") != "homelab.runtime-lifecycle/v1" {
		return nil
	}
	lifecycle := &stackRuntimeLifecycle{
		Version:            stringFromAnyMap(raw, "version"),
		CurrentPhase:       stringFromAnyMap(raw, "current_phase"),
		LastSafeCheckpoint: stringFromAnyMap(raw, "last_safe_checkpoint"),
		Phases:             []stackRuntimeLifecyclePhase{},
	}
	phases, _ := raw["phases"].([]any)
	for _, item := range phases {
		phase, ok := item.(map[string]any)
		if !ok || stringFromAnyMap(phase, "id") == "" {
			continue
		}
		evidence, _ := phase["evidence"].(map[string]any)
		lifecycle.Phases = append(lifecycle.Phases, stackRuntimeLifecyclePhase{
			ID:         stringFromAnyMap(phase, "id"),
			Status:     firstNonEmptyString(stringFromAnyMap(phase, "status"), "pending"),
			Message:    stringFromAnyMap(phase, "message"),
			ObservedAt: stringFromAnyMap(phase, "observed_at"),
			Evidence:   evidence,
		})
	}
	return lifecycle
}

func isFailedJobState(state string) bool {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "failed", "error", "cancelled", "canceled":
		return true
	default:
		return false
	}
}

func stackLatestFailureFromJob(job controlplane.Job) *stackLatestFailure {
	result := job.Result
	targetBootstrap := sanitizedTargetBootstrap(result["target_bootstrap"])
	runtimeDiagnostics := sanitizedRuntimeDiagnostics(result["runtime_diagnostics"])
	target := jobTargetServer(job)
	failure := &stackLatestFailure{
		JobID:                job.ID,
		Type:                 job.Type,
		State:                firstNonEmptyString(job.State, "failed"),
		Step:                 job.Step,
		Message:              job.Message,
		Error:                job.Error,
		ServerID:             target.serverID,
		SignatureID:          stringFromAnyMap(result, "signature_id"),
		PlaybookRef:          stringFromAnyMap(result, "playbook_ref"),
		AgentID:              target.agentID,
		LeaseID:              firstNonEmptyString(stringFromAnyMap(result, "lease_id"), stringFromAnyMap(result, "runtime_lease_id")),
		RuntimeIP:            firstNonEmptyString(stringFromAnyMap(result, "runtime_public_ip"), stringFromAnyMap(result, "public_ip")),
		RuntimePhase:         stringFromAnyMap(result, "runtime_phase"),
		TargetBootstrap:      targetBootstrap,
		RuntimeDiagnostics:   runtimeDiagnostics,
		DiagnosticsAvailable: len(runtimeDiagnostics) > 0,
		CreatedAt:            formatTime(job.CreatedAt),
		UpdatedAt:            formatTime(job.UpdatedAt),
	}
	// A target-bootstrap receipt is recorded on every managed rollout, success
	// included. Its reason may describe the failure only when the bootstrap
	// itself failed; anything else would mask the real cause (e.g. a rollout
	// action error) behind a success receipt like target_bootstrap_not_applicable.
	bootstrapReason := ""
	bootstrapMessage := ""
	if stringFromAnyMap(targetBootstrap, "status") == "failed" {
		bootstrapReason = stringFromAnyMap(targetBootstrap, "reason_code")
		bootstrapMessage = stringFromAnyMap(targetBootstrap, "message")
	}
	failure.Reason = firstNonEmptyString(
		bootstrapReason,
		stringFromAnyMap(runtimeDiagnostics, "reason"),
		stringFromAnyMap(result, "failure_class"),
		job.Error,
	)
	if failure.Message == "" {
		failure.Message = firstNonEmptyString(
			bootstrapMessage,
			stringFromAnyMap(runtimeDiagnostics, "error"),
		)
	}
	return failure
}

func sanitizedTargetBootstrap(value any) map[string]any {
	raw, ok := mapFromJSONAny(value)
	if !ok {
		return nil
	}
	result := map[string]any{}
	for _, key := range []string{"status", "reason_code", "message", "duration_ms", "attempts"} {
		if v, exists := raw[key]; exists {
			result[key] = v
		}
	}
	if snippet := strings.TrimSpace(stringFromAnyMap(raw, "output_snippet")); snippet != "" {
		result["output_available"] = true
		result["output_hint"] = truncateString(snippet, 320)
	}
	return result
}

func sanitizedRuntimeDiagnostics(value any) map[string]any {
	raw, ok := mapFromJSONAny(value)
	if !ok {
		return nil
	}
	result := map[string]any{}
	for _, key := range []string{"status", "reason", "action", "error", "job_id", "stack_id", "elapsed_before_collection_ms"} {
		if v, exists := raw[key]; exists {
			result[key] = v
		}
	}
	if commands, ok := raw["commands"].([]any); ok {
		result["commands"] = len(commands)
	} else if commands, ok := raw["commands"].([]map[string]any); ok {
		result["commands"] = len(commands)
	}
	return result
}

func annotateManagedRuntimeServersWithFailure(servers []stackOperationServer, failure *stackLatestFailure) []stackOperationServer {
	if failure == nil {
		return servers
	}
	for i := range servers {
		if servers[i].Source != managedRuntimeInventorySource {
			continue
		}
		if failure.LeaseID != "" && servers[i].LeaseID != "" && failure.LeaseID != servers[i].LeaseID {
			continue
		}
		if servers[i].Capabilities == nil {
			servers[i].Capabilities = map[string]any{}
		}
		servers[i].Capabilities["last_job_id"] = failure.JobID
		servers[i].Capabilities["last_step"] = failure.Step
		servers[i].Capabilities["failure_reason"] = failure.Reason
		servers[i].Capabilities["diagnostics_available"] = failure.DiagnosticsAvailable
		servers[i].Health.Notes = appendUniqueString(servers[i].Health.Notes, "latest rollout failure available")
	}
	return servers
}

func truncateString(value string, max int) string {
	if max <= 0 || len(value) <= max {
		return value
	}
	return value[:max] + "..."
}

func appendUniqueString(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func (h stackOperationsRouteHandlers) operationServersFromStoreWithReads(ctx context.Context, ownerID, tenantID, stackID string, reads *stackOperationReads) ([]stackOperationServer, []stackCustodyLease, error) {
	inventory, err := h.operationServerInventoryFromStoreWithReads(ctx, ownerID, tenantID, stackID, reads)
	if err != nil {
		return nil, nil, err
	}
	return inventory.Servers, inventory.CustodyLeases, nil
}

func (h stackOperationsRouteHandlers) operationServerInventoryFromStoreWithReads(ctx context.Context, ownerID, tenantID, stackID string, reads *stackOperationReads) (operationServerInventory, error) {
	var (
		allManagedItems []managedRuntimeInventoryItem
		err             error
	)
	if reads != nil && reads.tenantID == tenantID && reads.ownerID == ownerID {
		records, leaseErr := reads.managedLeases(ctx, h)
		if leaseErr != nil {
			return operationServerInventory{}, leaseErr
		}
		allManagedItems = projectManagedRuntimeLeaseSnapshot(records, stackID)
	} else {
		allManagedItems, err = projectManagedRuntimeLeasesChecked(ctx, h.managedRuntimeLeases, tenantID, ownerID, stackID)
		if err != nil {
			return operationServerInventory{}, err
		}
	}
	canonical, terminal, err := h.canonicalOperationServersWithReads(ctx, ownerID, tenantID, stackID, reads)
	if err != nil {
		return operationServerInventory{}, err
	}
	// A lease only becomes a server with positive machine evidence. Everything
	// else is reported separately so a deleted VM cannot keep presenting as
	// infrastructure.
	managedRuntimeItems, custodyLeases := splitManagedRuntimeLeasesByMachineEvidence(allManagedItems, canonical, terminal)
	terminal = retiredOperationServersWithoutActiveSlot(canonical, terminal)
	servers := h.appendAssignableWorkersWithReads(ctx, nil, ownerID, tenantID, stackID, reads)
	servers = h.appendManagedRuntimeLeaseProjections(ctx, servers, managedRuntimeItems, len(canonical) == 0)
	return operationServerInventory{
		Servers:        h.finalizeOperationServersWithReads(ctx, tenantID, stackID, canonical, terminal, servers, managedRuntimeItems, reads),
		RetiredServers: terminal,
		CustodyLeases:  custodyLeases,
	}, nil
}

func retiredOperationServersWithoutActiveSlot(active, retired []stackOperationServer) []stackOperationServer {
	activeSlots := map[string]struct{}{}
	for _, server := range active {
		if slot, _ := server.Capabilities["runtime_slot_key"].(string); strings.TrimSpace(slot) != "" {
			activeSlots[strings.TrimSpace(slot)] = struct{}{}
		}
	}
	visible := make([]stackOperationServer, 0, len(retired))
	for _, server := range retired {
		slot, _ := server.Capabilities["runtime_slot_key"].(string)
		if _, replaced := activeSlots[strings.TrimSpace(slot)]; strings.TrimSpace(slot) != "" && replaced {
			continue
		}
		visible = append(visible, server)
	}
	return visible
}

// appendAssignableWorkersWithReads keeps unassigned Guard agents available to
// the stack assignment action without treating assigned worker rows as server
// authority.
func (h stackOperationsRouteHandlers) appendAssignableWorkersWithReads(ctx context.Context, servers []stackOperationServer, ownerID, tenantID, stackID string, reads *stackOperationReads) []stackOperationServer {
	var (
		workers []controlplane.Worker
		err     error
	)
	if reads != nil && reads.tenantID == tenantID {
		workers, err = reads.workersList(ctx, h)
	} else {
		workers, err = h.workerStore.ListWorkersByTenant(ctx, tenantID)
	}
	if err != nil {
		return servers
	}
	for index := range workers {
		worker := &workers[index]
		if worker.OwnerSubjectID == ownerID && strings.TrimSpace(worker.StackID) == "" {
			servers = append(servers, h.operationServerFromControlPlaneWorker(ctx, ownerID, stackID, worker))
		}
	}
	return servers
}

// splitManagedRuntimeLeasesByMachineEvidence separates leases that back a real
// machine from custody-only records. A canonical server row bound to the lease
// is the strongest evidence; anything else must satisfy the lease-side
// evidence rule. The lease of a server that is decommissioned, whose provider
// resource is gone, is history once nobody can do anything about it.
func splitManagedRuntimeLeasesByMachineEvidence(
	items []managedRuntimeInventoryItem,
	canonical, retired []stackOperationServer,
) ([]managedRuntimeInventoryItem, []stackCustodyLease) {
	retiredLeases := make(map[string]struct{}, len(retired))
	for i := range retired {
		if leaseID := strings.TrimSpace(retired[i].LeaseID); leaseID != "" {
			retiredLeases[leaseID] = struct{}{}
		}
	}
	canonicalLeases := make(map[string]struct{}, len(canonical))
	for _, server := range canonical {
		if leaseID := strings.TrimSpace(server.LeaseID); leaseID != "" &&
			server.Capabilities["lifecycle_state"] != string(serverregistry.LifecycleDecommissioned) {
			canonicalLeases[leaseID] = struct{}{}
		}
	}
	backed := make([]managedRuntimeInventoryItem, 0, len(items))
	custody := []stackCustodyLease{}
	for _, item := range items {
		if item.CustodyResolved {
			continue
		}
		_, hasCanonical := canonicalLeases[item.LeaseID]
		if isMachine, reason := managedRuntimeLeaseMachineEvidence(item, hasCanonical); isMachine {
			backed = append(backed, item)
		} else {
			actions := managedRuntimeCustodyActions(item)
			if _, gone := retiredLeases[item.LeaseID]; gone && len(actions) == 0 {
				continue
			}
			custody = append(custody, stackCustodyLease{
				LeaseID:        item.LeaseID,
				ServerID:       item.ID,
				Label:          item.Hostname,
				Provider:       item.Provider,
				Reason:         reason,
				Status:         item.Status,
				LastKnownIP:    item.IP,
				UpdatedAt:      item.UpdatedAt,
				AllowedActions: actions,
			})
		}
	}
	return backed, custody
}

func managedRuntimeCustodyActions(item managedRuntimeInventoryItem) []string {
	isProviderControl := vmleases.IsHomelabProviderControlExecutionAuthority(vmleases.LeaseExecutionAuthority(item.ExecutionAuthority))
	if item.NativeActive && isProviderControl {
		return []string{"decommission"}
	}
	if !isProviderControl {
		return []string{"resolve_custody"}
	}
	return nil
}

func isDestroyFailure(jobType string) bool {
	switch strings.ToLower(strings.TrimSpace(jobType)) {
	case "destroy", "decommission":
		return true
	default:
		return false
	}
}

func leaseStillPresent(leaseID string, servers []stackOperationServer, custody []stackCustodyLease) bool {
	leaseID = strings.TrimSpace(leaseID)
	if leaseID == "" {
		return false
	}
	for _, server := range servers {
		if strings.TrimSpace(server.LeaseID) == leaseID {
			return true
		}
	}
	for _, item := range custody {
		if strings.TrimSpace(item.LeaseID) == leaseID {
			return true
		}
	}
	return false
}

func activeStackFailure(failure *stackLatestFailure, servers []stackOperationServer, custody []stackCustodyLease) *stackLatestFailure {
	if failure == nil {
		return nil
	}
	if !isDestroyFailure(failure.Type) {
		return failure
	}
	leaseID := strings.TrimSpace(failure.LeaseID)
	if leaseID != "" {
		if leaseStillPresent(leaseID, servers, custody) {
			return failure
		}
		return nil
	}
	// Unnamed destroy jobs stay on the operations surface only while cleanup
	// inventory remains and no current Node is running. A healthy Node plus a
	// weeks-old destroy record is history, not the default dashboard state.
	if len(servers) == 0 && len(custody) > 0 {
		return failure
	}
	return nil
}

// A failed destroy remains useful history, but it is no longer the current
// lifecycle state once the exact custody records have been resolved and no
// runtime server remains. Keep the persisted job intact while projecting the
// actionable state the owner sees today.
func reconcileResolvedDestroyReadiness(
	readiness stackReadiness,
	recordedFailure, activeFailure *stackLatestFailure,
	servers []stackOperationServer,
	custody []stackCustodyLease,
) stackReadiness {
	if recordedFailure == nil || activeFailure != nil || !isDestroyFailure(recordedFailure.Type) || len(servers) != 0 || len(custody) != 0 {
		return readiness
	}
	readiness.Status = "waiting_for_server"
	readiness.CanStart = false
	readiness.ReviewRequired = false
	readiness.Message = "No server is currently connected. Add a local server, connect your own server or VPS, or create a Managed VPS to continue."
	return readiness
}

func (h stackOperationsRouteHandlers) finalizeOperationServersWithReads(ctx context.Context, tenantID, stackID string, canonical, terminal, projections []stackOperationServer, managedRuntimeItems []managedRuntimeInventoryItem, reads *stackOperationReads) []stackOperationServer {
	servers := mergeCanonicalOperationServers(canonical, terminal, projections)
	markNonCanonicalOperationServerHealthUnverified(servers)
	// Execution authority is an immutable lease boundary. Apply it after the
	// canonical merge so a fresh Guard row cannot make a quarantined lease
	// actionable again.
	applyManagedRuntimeAuthorityToServers(servers, managedRuntimeItems)
	servers = h.enrichOperationServersWithReads(ctx, tenantID, stackID, servers, reads)
	sort.SliceStable(servers, func(i, j int) bool {
		if servers[i].Assignment != servers[j].Assignment {
			return servers[i].Assignment < servers[j].Assignment
		}
		return strings.ToLower(servers[i].Hostname) < strings.ToLower(servers[j].Hostname)
	})
	return servers
}

func markNonCanonicalOperationServerHealthUnverified(servers []stackOperationServer) {
	for index := range servers {
		server := &servers[index]
		if server.Source == "canonical-server" {
			continue
		}
		server.Health.State = "unknown"
		server.Health.CPUPercent = metricUnknown("%")
		server.Health.MemoryPercent = metricUnknown("%")
		server.Health.DiskPercent = metricUnknown("%")
		server.Health.UptimeSeconds = metricUnknown("s")
		server.Health.Notes = appendUniqueString(server.Health.Notes, "current health requires canonical Guard evidence")
	}
}

// canonicalServerPreCheckState derives a truthful pre-check projection from
// the runtime state instead of a perpetual "pending" literal: provider-managed
// servers are vetted by the lease lane, an active Guard enrollment has passed
// its checks, and terminal lifecycle states are reported as such.
func canonicalServerPreCheckState(runtime controlplane.ServerRuntime) string {
	if strings.TrimSpace(runtime.LeaseID) != "" {
		return managedRuntimePreCheckManaged
	}
	switch runtime.LifecycleState {
	case string(serverregistry.LifecycleActive):
		return "passed"
	case string(serverregistry.LifecycleFailed):
		return "failed"
	case string(serverregistry.LifecycleDecommissioning), string(serverregistry.LifecycleDecommissioned):
		return "not_applicable"
	default:
		return "pending"
	}
}

func (h stackOperationsRouteHandlers) canonicalOperationServersWithReads(ctx context.Context, ownerID, tenantID, stackID string, reads *stackOperationReads) ([]stackOperationServer, []stackOperationServer, error) {
	if h.serverStore == nil {
		return nil, nil, nil
	}
	runtimes, err := reads.listServerRuntimes(ctx, h, tenantID, stackID)
	if err != nil {
		return nil, nil, err
	}
	observedAt := time.Now().UTC()
	servers := make([]stackOperationServer, 0, len(runtimes))
	terminal := make([]stackOperationServer, 0)
	for _, runtime := range runtimes {
		if runtime.OwnerSubjectID != ownerID {
			continue
		}
		// The operations dashboard is the current, actionable inventory. A
		// decommissioned aggregate remains available through /api/v1/servers/{id}
		// and its transition history, but must not keep contributing a server
		// card, KPI, or readiness input after lifecycle completion.
		if runtime.LifecycleState == string(serverregistry.LifecycleDecommissioned) {
			terminal = append(terminal, terminalOperationServer(runtime, observedAt))
			continue
		}
		// Persisted canonical state is the truth. The registry sweeper is the
		// demotion authority: heartbeat freshness becomes a durable
		// connection/health write through ApplyServerEvent, so the cockpit,
		// /api/v1/servers, the transitions log, and the aggregate head all
		// report the same state (kombify-Techstack-nzy1.4, builds on #577).
		connection := runtime.ConnectionState
		shownHealth, _ := runtime.ShownHealth()
		health := string(shownHealth)
		lastSeen := ""
		var heartbeatAt *time.Time
		if runtime.LastHeartbeatAt != nil {
			heartbeatObservedAt := runtime.LastHeartbeatAt.UTC()
			heartbeatAt = &heartbeatObservedAt
			lastSeen = heartbeatObservedAt.Format(time.RFC3339Nano)
		}
		dashboardHealth := health
		if connection == string(serverregistry.ConnectionStale) || connection == string(serverregistry.ConnectionOffline) {
			dashboardHealth = connection
		}
		server := stackOperationServer{
			ID: runtime.ID, ServerID: runtime.ID, Hostname: firstNonEmptyString(serverRuntimeDisplayName(runtime, serverregistry.NormalizeRuntimeTarget(runtime.RuntimeTarget)), runtime.ID), Role: "primary",
			Status: connection, Assignment: "stack", KitDeploymentID: runtime.StackID, AgentID: runtime.WorkerID,
			LastSeen: lastSeen, Approved: runtime.LifecycleState == string(serverregistry.LifecycleActive),
			PreCheck: canonicalServerPreCheckState(runtime), Source: "canonical-server", LeaseID: runtime.LeaseID,
			DesiredState: runtime.DesiredState, Assignable: false,
			LastOutcome: outcome.Clone(runtime.LastOutcome),
			Capabilities: map[string]any{
				"lifecycle_state": runtime.LifecycleState, "connection_state": connection,
				"health_state": health, "reason_code": runtime.ReasonCode,
				"inventory_revision": runtime.InventoryRevision, "channels": runtime.Channels,
				"provider": runtime.ProviderRef, "worker_id": runtime.WorkerID,
			},
			Health: stackServerHealth{
				State: dashboardHealth, Source: "canonical-server", UpdatedAt: lastSeen,
				CPUPercent: metricUnknown("%"), MemoryPercent: metricUnknown("%"),
				DiskPercent: metricUnknown("%"), UptimeSeconds: metricUnknown("s"),
			},
			heartbeatAt: heartbeatAt,
			observedAt:  observedAt,
		}
		server.Capabilities = workerOperationCapabilitiesFromMetadata(server.Capabilities, runtime.Metadata)
		applyManagedRuntimeIdentityCapabilities(server.Capabilities, runtime.Metadata)
		applyServerInventoryMetadata(&server, runtime.Metadata, "canonical-server")
		if label := serverregistry.HostingerServerLabel(serverRuntimeDisplayName(runtime, serverregistry.NormalizeRuntimeTarget(runtime.RuntimeTarget))); label != "" {
			server.Hostname = label
		}
		servers = append(servers, server)
	}
	return servers, terminal, nil
}

func terminalOperationServer(runtime controlplane.ServerRuntime, observedAt time.Time) stackOperationServer {
	role := nodehandoff.NormalizeNodeRole(nodehandoff.StringFromMap(runtime.Metadata, nodehandoff.KeyServerNodeRole))
	if role == "" {
		role = nodehandoff.NormalizeNodeRole(nodehandoff.StringFromMap(runtime.Metadata, "node_role"))
	}
	if role == "" {
		role = "worker"
	}
	capabilities := map[string]any{
		"lifecycle_state":  runtime.LifecycleState,
		"connection_state": runtime.ConnectionState,
		"health_state":     runtime.HealthState,
		"reason_code":      runtime.ReasonCode,
		"provider":         runtime.ProviderRef,
	}
	applyManagedRuntimeIdentityCapabilities(capabilities, runtime.Metadata)
	return stackOperationServer{
		ID: runtime.ID, ServerID: runtime.ID, Hostname: firstNonEmptyString(runtime.Name, runtime.ID),
		Role: role, Status: string(serverregistry.LifecycleDecommissioned), Assignment: "stack",
		KitDeploymentID: runtime.StackID, AgentID: runtime.WorkerID, Approved: false,
		PreCheck: "not_applicable", Source: "canonical-tombstone", LeaseID: runtime.LeaseID,
		DesiredState: runtime.DesiredState, Assignable: false, Capabilities: capabilities,
		LastOutcome: outcome.Clone(runtime.LastOutcome),
		Health: stackServerHealth{
			State: "unknown", Source: "canonical-tombstone",
			CPUPercent: metricUnknown("%"), MemoryPercent: metricUnknown("%"),
			DiskPercent: metricUnknown("%"), UptimeSeconds: metricUnknown("s"),
			Notes: []string{"server generation is decommissioned"},
		},
		observedAt: observedAt,
	}
}

func applyManagedRuntimeIdentityCapabilities(capabilities map[string]any, metadata map[string]any) {
	for _, key := range []string{"runtime_slot_key", "runtime_slot_id", "runtime_slot_generation", "runtime_offering_id", "stackkit"} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			capabilities[key] = value
		}
	}
}

func mergeCanonicalOperationServers(canonical, terminal, legacy []stackOperationServer) []stackOperationServer {
	if len(canonical) == 0 {
		result := make([]stackOperationServer, 0, len(legacy))
		for _, candidate := range legacy {
			if !operationServerMatchesAny(candidate, terminal) {
				result = append(result, candidate)
			}
		}
		return dedupeOperationServers(result)
	}
	result := append([]stackOperationServer{}, canonical...)
	for _, candidate := range legacy {
		if operationServerMatchesAny(candidate, terminal) {
			continue
		}
		representedAt := -1
		for index, runtime := range canonical {
			if sameOperationServerIdentity(candidate, runtime) {
				representedAt = index
				break
			}
		}
		if representedAt < 0 {
			result = append(result, candidate)
			continue
		}
		mergeOperationServerFallback(&result[representedAt], candidate)
	}
	return dedupeOperationServers(result)
}

func operationServerMatchesAny(candidate stackOperationServer, references []stackOperationServer) bool {
	for _, reference := range references {
		if sameOperationServerIdentity(candidate, reference) {
			return true
		}
	}
	return false
}

func dedupeOperationServers(servers []stackOperationServer) []stackOperationServer {
	result := make([]stackOperationServer, 0, len(servers))
	for _, candidate := range servers {
		representedAt := -1
		for index := range result {
			if sameOperationServerIdentity(result[index], candidate) {
				representedAt = index
				break
			}
		}
		if representedAt < 0 {
			candidate.ServerID = operationServerCanonicalID(candidate)
			candidate.LeaseID = operationServerLeaseID(candidate)
			result = append(result, candidate)
			continue
		}
		mergeOperationServerFallback(&result[representedAt], candidate)
	}
	return result
}

func sameOperationServerIdentity(left, right stackOperationServer) bool {
	if left.ID != "" && left.ID == right.ID {
		return true
	}
	leftServerID, rightServerID := operationServerCanonicalID(left), operationServerCanonicalID(right)
	if leftServerID != "" && leftServerID == rightServerID {
		return true
	}
	leftLeaseID, rightLeaseID := operationServerLeaseID(left), operationServerLeaseID(right)
	if leftLeaseID != "" && leftLeaseID == rightLeaseID {
		return true
	}
	return left.AgentID != "" && left.AgentID == right.AgentID
}

func operationServerCanonicalID(server stackOperationServer) string {
	if serverID := firstNonEmptyString(server.ServerID, stringFromAnyMap(server.Capabilities, "server_id")); serverID != "" {
		return serverID
	}
	if leaseID := operationServerLeaseID(server); leaseID != "" {
		return runtimeidentity.LeaseServerID(leaseID)
	}
	if strings.HasPrefix(strings.TrimSpace(server.ID), "server_") {
		return strings.TrimSpace(server.ID)
	}
	return ""
}

func operationServerLeaseID(server stackOperationServer) string {
	return firstNonEmptyString(server.LeaseID, stringFromAnyMap(server.Capabilities, "lease_id"), stringFromAnyMap(server.Capabilities, "runtime_lease_id"))
}

// mergeOperationServerFallback keeps the first row authoritative. Callers put
// canonical/agent-observed rows first; lease projections may only fill missing
// inventory and unknown metrics.
func mergeOperationServerFallback(primary *stackOperationServer, fallback stackOperationServer) {
	if primary == nil {
		return
	}
	primary.ServerID = firstNonEmptyString(operationServerCanonicalID(*primary), operationServerCanonicalID(fallback))
	primary.LeaseID = firstNonEmptyString(operationServerLeaseID(*primary), operationServerLeaseID(fallback))
	primary.IP = firstServerAddress(primary.IP, fallback.IP)
	primary.HostAddresses = mergeServerAddresses(primary.HostAddresses, fallback.HostAddresses)
	primary.OS = firstNonEmptyString(primary.OS, fallback.OS)
	primary.OSVersion = firstNonEmptyString(primary.OSVersion, fallback.OSVersion)
	primary.Arch = firstNonEmptyString(primary.Arch, fallback.Arch)
	primary.Domains = mergeUniqueStrings(primary.Domains, fallback.Domains)
	primary.ServiceEndpoints = mergeServerEndpoints(primary.ServiceEndpoints, fallback.ServiceEndpoints)
	primary.StackKit = mergeServerStackKit(primary.StackKit, fallback.StackKit)
	primary.AgentID = firstNonEmptyString(primary.AgentID, fallback.AgentID)
	primary.ApprovedAt = firstNonEmptyString(primary.ApprovedAt, fallback.ApprovedAt)
	if primary.PreCheck == "" {
		primary.PreCheck = fallback.PreCheck
	}
	primary.Capabilities = mergeAnyMaps(fallback.Capabilities, primary.Capabilities)
	if primary.Health.CPUPercent.Status == "unknown" && fallback.Health.CPUPercent.Status != "unknown" {
		primary.Health.CPUPercent = fallback.Health.CPUPercent
	}
	if primary.Health.MemoryPercent.Status == "unknown" && fallback.Health.MemoryPercent.Status != "unknown" {
		primary.Health.MemoryPercent = fallback.Health.MemoryPercent
	}
	if primary.Health.DiskPercent.Status == "unknown" && fallback.Health.DiskPercent.Status != "unknown" {
		primary.Health.DiskPercent = fallback.Health.DiskPercent
	}
	if primary.Health.UptimeSeconds.Status == "unknown" && fallback.Health.UptimeSeconds.Status != "unknown" {
		primary.Health.UptimeSeconds = fallback.Health.UptimeSeconds
	}
}

func applyServerInventoryMetadata(server *stackOperationServer, metadata map[string]any, fallbackProvenance string) {
	if server == nil || len(metadata) == 0 {
		return
	}
	host, _ := mapFromJSONAny(metadata["host"])
	deployment, _ := mapFromJSONAny(metadata["deployment"])
	provenance := firstNonEmptyString(
		stringFromAnyMap(metadata, "inventory_source"),
		stringFromAnyMap(metadata, "source"),
		fallbackProvenance,
	)
	server.LeaseID = firstNonEmptyString(server.LeaseID, stringFromAnyMap(metadata, "lease_id"), stringFromAnyMap(metadata, "runtime_lease_id"))
	server.ServerID = firstNonEmptyString(server.ServerID, stringFromAnyMap(metadata, "server_id"))
	if server.ServerID == "" && server.LeaseID != "" {
		server.ServerID = runtimeidentity.LeaseServerID(server.LeaseID)
	}
	server.Hostname = firstNonEmptyString(stringFromAnyMap(host, "hostname"), server.Hostname)
	server.IP = firstServerAddress(
		server.IP,
		stringFromAnyMap(host, "public_ip"),
		stringFromAnyMap(host, "private_ip"),
		stringFromAnyMap(host, "local_ip"),
	)
	server.OS = firstNonEmptyString(stringFromAnyMap(host, "os"), server.OS)
	server.OSVersion = firstNonEmptyString(stringFromAnyMap(host, "os_version"), stringFromAnyMap(metadata, "os_version"), server.OSVersion)
	server.Arch = firstNonEmptyString(stringFromAnyMap(host, "arch"), server.Arch)
	server.HostAddresses = mergeServerAddresses(server.HostAddresses, inventoryServerAddresses(host, server.IP, provenance))

	if server.Capabilities == nil {
		server.Capabilities = map[string]any{}
	}
	// Agent identity and manifest provenance are what make an empty service
	// list explainable. Without them "0 services" on a healthy, connected
	// server is indistinguishable from a broken projection, and the operator
	// has nothing to act on.
	if agentVersion := strings.TrimSpace(stringFromAnyMap(metadata, "agent_version")); agentVersion != "" {
		server.Capabilities["agent_version"] = agentVersion
	}
	for _, key := range []string{"stackkit_manifest_observed", "service_discovery_observed"} {
		if observed, ok := metadata[key].(bool); ok {
			server.Capabilities[key] = observed
		}
	}
	for _, key := range []string{"cpu_cores", "ram_mb", "disk_gb", "memory_total_bytes", "disk_total_bytes"} {
		if value, ok := float64FromAny(host[key]); ok && value > 0 {
			server.Capabilities[key] = value
		}
	}
	if metric := metricFromAnyMaps("%", []string{"cpu_percent"}, host); metric.Status == "ok" {
		server.Health.CPUPercent = metric
	}
	if metric := metricPercentFromInventory(host, nil, []string{"memory_percent"}, "memory_used_bytes", "memory_total_bytes"); metric.Status == "ok" {
		server.Health.MemoryPercent = metric
	}
	if metric := metricPercentFromInventory(host, nil, []string{"disk_percent"}, "disk_used_bytes", "disk_total_bytes"); metric.Status == "ok" {
		server.Health.DiskPercent = metric
	}
	if metric := metricFromAnyMaps("s", []string{"uptime_seconds"}, host); metric.Status == "ok" {
		server.Health.UptimeSeconds = metric
	}

	server.ServiceEndpoints = mergeServerEndpoints(server.ServiceEndpoints, serverEndpointsFromAny(metadata["endpoints"], stackServerEndpoint{
		Source:     provenance,
		ObservedAt: firstNonEmptyString(stringFromAnyMap(metadata, "observed_at"), stringFromAnyMap(metadata, "inventory_observed_at")),
	}))
	server.Domains = mergeUniqueStrings(server.Domains, []string{observedDomain(firstNonEmptyString(
		stringFromAnyMap(metadata, "domain"),
		stringFromAnyMap(deployment, "domain"),
	))})
	server.Domains = mergeUniqueStrings(server.Domains, endpointDomains(server.ServiceEndpoints))

	stackKit := &stackServerStackKit{
		Name:    firstNonEmptyString(stringFromAnyMap(metadata, "stackkit"), stringFromAnyMap(deployment, "stackkit")),
		Version: firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_version"), stringFromAnyMap(deployment, "stackkit_version")),
		Mode:    firstNonEmptyString(stringFromAnyMap(metadata, "stackkit_mode"), stringFromAnyMap(deployment, "stackkit_mode")),
		State:   "observed",
		Sources: []string{provenance},
	}
	if stackKit.Name != "" || stackKit.Version != "" || stackKit.Mode != "" {
		server.StackKit = mergeServerStackKit(stackKit, server.StackKit)
	}
}

// federationLinkAddressPrefix is the internal WireGuard link range (RFC 2544)
// between Home and Cloud servers; it must never surface as a server's address.
var federationLinkAddressPrefix = netip.MustParsePrefix("198.18.0.0/15")

func isFederationLinkAddress(raw string) bool {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	return err == nil && federationLinkAddressPrefix.Contains(addr.Unmap())
}

func firstServerAddress(candidates ...string) string {
	for _, candidate := range candidates {
		candidate = strings.TrimSpace(candidate)
		if candidate != "" && !isFederationLinkAddress(candidate) {
			return candidate
		}
	}
	return ""
}

func inventoryServerAddresses(host map[string]any, primary, provenance string) []stackServerAddress {
	addresses := make([]stackServerAddress, 0, 4)
	for _, item := range []struct{ scope, key string }{
		{scope: "public", key: "public_ip"},
		{scope: "private", key: "private_ip"},
		{scope: "local", key: "local_ip"},
	} {
		if address := stringFromAnyMap(host, item.key); address != "" && !isFederationLinkAddress(address) {
			addresses = append(addresses, stackServerAddress{Address: address, Scope: item.scope, Provenance: provenance})
		}
	}
	if primary = strings.TrimSpace(primary); primary != "" && !isFederationLinkAddress(primary) {
		addresses = append(addresses, stackServerAddress{Address: primary, Scope: "primary", Provenance: provenance})
	}
	return addresses
}

func mergeServerAddresses(primary, fallback []stackServerAddress) []stackServerAddress {
	result := make([]stackServerAddress, 0, len(primary)+len(fallback))
	for _, item := range primary {
		item.Address = strings.TrimSpace(item.Address)
		if item.Address == "" || isFederationLinkAddress(item.Address) {
			continue
		}
		result = append(result, item)
	}
	for _, candidate := range fallback {
		candidate.Address = strings.TrimSpace(candidate.Address)
		if candidate.Address == "" || isFederationLinkAddress(candidate.Address) {
			continue
		}
		matched := false
		for index := range result {
			if !strings.EqualFold(result[index].Address, candidate.Address) {
				continue
			}
			matched = true
			if result[index].Scope == "primary" && candidate.Scope != "" && candidate.Scope != "primary" {
				result[index].Scope = candidate.Scope
			}
			if result[index].Provenance == "" {
				result[index].Provenance = candidate.Provenance
			}
			break
		}
		if !matched {
			result = append(result, candidate)
		}
	}
	return result
}

func serverEndpointsFromAny(value any, defaults stackServerEndpoint) []stackServerEndpoint {
	items := []map[string]any{}
	switch typed := value.(type) {
	case []map[string]any:
		items = typed
	case []any:
		for _, item := range typed {
			if values, ok := mapFromJSONAny(item); ok {
				items = append(items, values)
			}
		}
	case json.RawMessage:
		var decoded any
		if err := json.Unmarshal(typed, &decoded); err == nil {
			return serverEndpointsFromAny(decoded, defaults)
		}
	case []byte:
		var decoded any
		if err := json.Unmarshal(typed, &decoded); err == nil {
			return serverEndpointsFromAny(decoded, defaults)
		}
	}
	result := make([]stackServerEndpoint, 0, len(items))
	for _, item := range items {
		address := firstNonEmptyString(stringFromAnyMap(item, serviceAccessURLKey), stringFromAnyMap(item, "address"))
		parsed, ok := parseServiceURL(address)
		if !ok {
			continue
		}
		endpoint := defaults
		endpoint.URL = parsed.String()
		endpoint.Domain = observedDomain(parsed.Hostname())
		endpoint.Visibility = stringFromAnyMap(item, "visibility")
		endpoint.Health = stringFromAnyMap(item, "health")
		endpoint.Provenance = firstNonEmptyString(stringFromAnyMap(item, "provenance"), endpoint.Provenance)
		result = append(result, endpoint)
	}
	return result
}

func mergeServerEndpoints(primary, fallback []stackServerEndpoint) []stackServerEndpoint {
	result := append([]stackServerEndpoint{}, primary...)
	for _, candidate := range fallback {
		candidate.URL = strings.TrimSpace(candidate.URL)
		if candidate.URL == "" {
			continue
		}
		matched := -1
		for index := range result {
			if strings.EqualFold(result[index].URL, candidate.URL) {
				matched = index
				break
			}
		}
		if matched < 0 {
			result = append(result, candidate)
			continue
		}
		existing := &result[matched]
		existing.ServiceID = firstNonEmptyString(existing.ServiceID, candidate.ServiceID)
		existing.ServiceKey = firstNonEmptyString(existing.ServiceKey, candidate.ServiceKey)
		existing.Name = firstNonEmptyString(existing.Name, candidate.Name)
		existing.Domain = firstNonEmptyString(existing.Domain, candidate.Domain)
		existing.Visibility = firstNonEmptyString(existing.Visibility, candidate.Visibility)
		existing.Health = firstNonEmptyString(existing.Health, candidate.Health)
		existing.Provenance = firstNonEmptyString(existing.Provenance, candidate.Provenance)
		existing.Source = firstNonEmptyString(existing.Source, candidate.Source)
		existing.ObservedAt = firstNonEmptyString(existing.ObservedAt, candidate.ObservedAt)
	}
	return result
}

func endpointDomains(endpoints []stackServerEndpoint) []string {
	result := make([]string, 0, len(endpoints))
	for _, endpoint := range endpoints {
		result = append(result, endpoint.Domain)
	}
	return result
}

// withoutBareDomain leaves out a name that only stands above the names that
// answer: nothing answers at the name of a home itself, only at the names of its
// parts, such as base.<home>.
func withoutBareDomain(domains, answering []string) []string {
	return slices.DeleteFunc(slices.Clone(domains), func(domain string) bool {
		return !slices.Contains(answering, domain) && slices.ContainsFunc(answering, func(name string) bool {
			return strings.HasSuffix(strings.ToLower(name), "."+strings.ToLower(domain))
		})
	})
}

func observedDomain(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if parsed, ok := parseServiceURL(value); ok {
		value = parsed.Hostname()
	} else if host, _, err := net.SplitHostPort(value); err == nil {
		value = host
	}
	value = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(value), "."))
	if value == "" || net.ParseIP(value) != nil || strings.ContainsAny(value, `/\\@`) {
		return ""
	}
	return value
}

func mergeUniqueStrings(primary, fallback []string) []string {
	result := make([]string, 0, len(primary)+len(fallback))
	seen := map[string]bool{}
	for _, values := range [][]string{primary, fallback} {
		for _, value := range values {
			value = strings.TrimSpace(value)
			key := strings.ToLower(value)
			if value == "" || seen[key] {
				continue
			}
			seen[key] = true
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}

func mergeServerStackKit(primary, fallback *stackServerStackKit) *stackServerStackKit {
	if primary == nil && fallback == nil {
		return nil
	}
	if primary == nil {
		copy := *fallback
		copy.Sources = mergeUniqueStrings(nil, fallback.Sources)
		return &copy
	}
	copy := *primary
	copy.Sources = mergeUniqueStrings(nil, primary.Sources)
	if fallback == nil {
		return &copy
	}
	copy.Name = firstNonEmptyString(copy.Name, fallback.Name)
	copy.CatalogRef = firstNonEmptyString(copy.CatalogRef, fallback.CatalogRef)
	copy.Version = firstNonEmptyString(copy.Version, fallback.Version)
	copy.Mode = firstNonEmptyString(copy.Mode, fallback.Mode)
	copy.Context = firstNonEmptyString(copy.Context, fallback.Context)
	copy.PaaS = firstNonEmptyString(copy.PaaS, fallback.PaaS)
	copy.ComputeTier = firstNonEmptyString(copy.ComputeTier, fallback.ComputeTier)
	if copy.State == "" || fallback.State == "observed" {
		copy.State = fallback.State
	}
	copy.Sources = mergeUniqueStrings(copy.Sources, fallback.Sources)
	return &copy
}

func metricPercentFromInventory(primary, fallback map[string]any, directKeys []string, usedKey, totalKey string) stackMetricValue {
	if metric := metricFromAnyMaps("%", directKeys, primary, fallback); metric.Status == "ok" {
		return metric
	}
	for _, values := range []map[string]any{primary, fallback} {
		used, usedOK := float64FromAny(values[usedKey])
		total, totalOK := float64FromAny(values[totalKey])
		if usedOK && totalOK && used >= 0 && total > 0 {
			return metricKnown(math.Round((used/total)*1000)/10, "%")
		}
	}
	return metricUnknown("%")
}

func (h stackOperationsRouteHandlers) enrichOperationServersWithReads(ctx context.Context, tenantID, stackID string, servers []stackOperationServer, reads *stackOperationReads) []stackOperationServer {
	if len(servers) == 0 {
		return servers
	}
	configured := h.configuredStackKitWithReads(ctx, tenantID, stackID, reads)
	for index := range servers {
		servers[index].StackKit = mergeServerStackKit(servers[index].StackKit, configured)
	}
	if h.serviceStore != nil {
		services, err := reads.listServiceRuntimes(ctx, h, tenantID, stackID)
		if err == nil {
			for _, service := range services {
				index := operationServerIndex(servers, service.ServerID)
				if index < 0 {
					continue
				}
				if address := stringFromAnyMap(service.Access, serviceAccessURLKey); address != "" {
					servers[index].ServiceEndpoints = mergeServerEndpoints(servers[index].ServiceEndpoints, serverEndpointsFromAny([]any{map[string]any{
						serviceAccessURLKey: address,
						"visibility":        serviceVisibilityFromAccess(service.Access),
						"health":            service.HealthState,
						"provenance":        service.Source,
					}}, stackServerEndpoint{
						ServiceID: service.ID, ServiceKey: service.ServiceKey, Name: service.Name,
						Source: "service-runtime", ObservedAt: formatOptionalTime(service.ObservedAt),
					}))
				}
				if version := strings.TrimSpace(service.StackKitVersion); version != "" {
					servers[index].StackKit = mergeServerStackKit(&stackServerStackKit{
						Version: version, State: "observed", Sources: []string{"service-runtime"},
					}, servers[index].StackKit)
				}
			}
		}
	}
	if h.registryStore != nil {
		services, err := reads.listRegistryServices(ctx, h, tenantID, stackID)
		if err == nil {
			for _, service := range services {
				index := operationServerIndex(servers, service.NodeID)
				if index < 0 {
					continue
				}
				defaults := stackServerEndpoint{
					ServiceID: service.ID, ServiceKey: service.ServiceKey, Name: service.Name,
					Health: service.Status, Provenance: service.Source, Source: "registry-store",
					ObservedAt: firstNonEmptyString(stringFromAnyMap(service.Metadata, "observed_at"), formatTime(service.UpdatedAt)),
				}
				endpoints := serverEndpointsFromAny(service.Metadata["endpoints"], defaults)
				if service.URL != "" {
					endpoints = mergeServerEndpoints(endpoints, serverEndpointsFromAny([]any{map[string]any{
						serviceAccessURLKey: service.URL,
						"health":            service.Status,
						"provenance":        service.Source,
					}}, defaults))
				}
				servers[index].ServiceEndpoints = mergeServerEndpoints(servers[index].ServiceEndpoints, endpoints)
			}
		}
	}
	for index := range servers {
		answering := endpointDomains(servers[index].ServiceEndpoints)
		servers[index].Domains = mergeUniqueStrings(withoutBareDomain(servers[index].Domains, answering), answering)
		applyServerEndpointFreshness(&servers[index], time.Now().UTC())
	}
	return servers
}

func applyServerEndpointFreshness(server *stackOperationServer, now time.Time) {
	if server == nil {
		return
	}
	serverState := runtimehealth.ServerState(strings.ToLower(strings.TrimSpace(server.Health.State)))
	serverFresh := serverState == runtimehealth.ServerHealthy || serverState == runtimehealth.ServerDegraded
	for index := range server.ServiceEndpoints {
		endpoint := &server.ServiceEndpoints[index]
		if strings.TrimSpace(endpoint.Health) == "" {
			continue
		}
		observedRaw := strings.TrimSpace(endpoint.ObservedAt)
		observedAt, err := time.Parse(time.RFC3339Nano, observedRaw)
		age := now.Sub(observedAt)
		observationFresh := err == nil && age >= -time.Minute && age <= runtimehealth.FreshHeartbeatWindow
		if !serverFresh || !observationFresh {
			endpoint.Health = monitoringStatusUnknown
		}
	}
}

func (h stackOperationsRouteHandlers) configuredStackKitWithReads(ctx context.Context, tenantID, stackID string, reads *stackOperationReads) *stackServerStackKit {
	var stack *controlplane.Stack
	if reads != nil && reads.tenantID == tenantID {
		stack = reads.stack(ctx, h, stackID)
	} else {
		if h.stackStore == nil {
			return nil
		}
		var err error
		stack, err = h.stackStore.GetStack(ctx, tenantID, stackID)
		if err != nil {
			return nil
		}
	}
	if stack == nil {
		return nil
	}
	runtime, config := stack.RuntimeSummary, stack.Config
	runtimeMetadata, _ := mapFromJSONAny(runtime["metadata"])
	configMetadata, _ := mapFromJSONAny(config["metadata"])
	compute, _ := mapFromJSONAny(config["compute"])
	catalogRef := firstNonEmptyString(
		stringFromAnyMap(runtime, "stackkit_catalog_ref"),
		stringFromAnyMap(runtime, "stackkit_foundation"),
		stringFromAnyMap(runtime, "stackkit"),
		stringFromAnyMap(config, "stackkit_catalog_ref"),
		stringFromAnyMap(config, "stackkit_foundation"),
		stringFromAnyMap(config, "stackkit"),
		stringFromAnyMap(config, "kit"),
	)
	if catalogRef != "" {
		catalogRef = normalizeRegistryStackKitFoundation(catalogRef)
	}
	deployment := &stackServerStackKit{
		Name:       catalogRef,
		CatalogRef: catalogRef,
		Mode: firstNonEmptyString(
			stringFromAnyMap(runtime, "stackkit_mode"), stringFromAnyMap(runtimeMetadata, "stackkit_mode"),
			stringFromAnyMap(config, "stackkit_mode"), stringFromAnyMap(configMetadata, "stackkit_mode"),
		),
		Context: firstNonEmptyString(
			stringFromAnyMap(runtime, "context"), stringFromAnyMap(runtimeMetadata, "context"),
			stringFromAnyMap(config, "context"), stringFromAnyMap(configMetadata, "context"),
		),
		PaaS: firstNonEmptyString(
			stringFromAnyMap(runtime, "paas"), stringFromAnyMap(runtimeMetadata, "paas"),
			stringFromAnyMap(config, "paas"), stringFromAnyMap(configMetadata, "paas"),
		),
		ComputeTier: firstNonEmptyString(
			stringFromAnyMap(runtime, "compute_tier"), stringFromAnyMap(runtimeMetadata, "compute_tier"),
			stringFromAnyMap(config, "compute_tier"), stringFromAnyMap(configMetadata, "compute_tier"), stringFromAnyMap(compute, "tier"),
		),
		State:   "configured",
		Sources: []string{"stack-config"},
	}
	if deployment.Name == "" && deployment.Mode == "" && deployment.Context == "" && deployment.PaaS == "" && deployment.ComputeTier == "" {
		return nil
	}
	return deployment
}

func operationServerIndex(servers []stackOperationServer, serverID string) int {
	serverID = strings.TrimSpace(serverID)
	if serverID == "" {
		return -1
	}
	for index := range servers {
		if servers[index].ID == serverID || servers[index].AgentID == serverID || stringFromAnyMap(servers[index].Capabilities, "worker_id") == serverID {
			return index
		}
	}
	return -1
}

func serviceVisibilityFromAccess(access map[string]any) string {
	switch stringFromAnyMap(access, serviceAccessModeKey) {
	case serviceAccessDirect, serviceAccessRelay:
		return "public"
	default:
		return ""
	}
}

func (h stackOperationsRouteHandlers) appendManagedRuntimeLeaseProjections(ctx context.Context, servers []stackOperationServer, items []managedRuntimeInventoryItem, includeAll bool) []stackOperationServer {
	for _, item := range items {
		if !includeAll && managedRuntimeLeaseRepresented(servers, item) {
			continue
		}
		server := stackServerFromManagedRuntime(item)
		h.applyManagedRuntimeMetrics(ctx, &server)
		servers = append(servers, server)
	}
	applyManagedRuntimeAuthorityToServers(servers, items)
	return servers
}

func applyManagedRuntimeAuthorityToServers(servers []stackOperationServer, items []managedRuntimeInventoryItem) {
	for _, item := range items {
		if item.NativeActive {
			continue
		}
		for index := range servers {
			if !managedRuntimeLeaseRepresentsServer(servers[index], item) {
				continue
			}
			server := &servers[index]
			server.Status = item.Status
			server.Approved = false
			server.Assignable = false
			server.PreCheck = "blocked"
			server.Health.State = item.Status
			server.Health.Notes = append(server.Health.Notes, "provider actions disabled: execution authority is "+firstNonEmptyString(item.AuthorityState, "unknown"))
			if server.Capabilities == nil {
				server.Capabilities = map[string]any{}
			}
			server.Capabilities["execution_authority"] = item.ExecutionAuthority
			server.Capabilities["authority_state"] = item.AuthorityState
		}
	}
}

func managedRuntimeLeaseRepresented(servers []stackOperationServer, item managedRuntimeInventoryItem) bool {
	for _, server := range servers {
		if managedRuntimeLeaseRepresentsServer(server, item) {
			return true
		}
	}
	return false
}

func managedRuntimeLeaseRepresentsServer(server stackOperationServer, item managedRuntimeInventoryItem) bool {
	leaseID := strings.TrimSpace(item.LeaseID)
	if leaseID != "" && (strings.TrimSpace(server.LeaseID) == leaseID || stringFromAnyMap(server.Capabilities, "lease_id") == leaseID) {
		return true
	}
	if item.IP != "" && server.IP == item.IP {
		return true
	}
	return item.RuntimeHost != "" && (server.IP == item.RuntimeHost || stringFromAnyMap(server.Capabilities, "runtime_ssh_host") == item.RuntimeHost)
}

// applyManagedRuntimeMetrics overlays measured telemetry onto a managed-runtime
// projection server. A managed lease projection carries no telemetry of its own,
// so without this overlay it always reports "unknown" health behind the honest
// "provisioned" placeholder. Once the runtime worker reports node_*{agent_id}
// samples into the TSDB (the same worker-heartbeat path manual nodes use), the
// real CPU/RAM/disk/uptime replace the placeholders.
func (h stackOperationsRouteHandlers) applyManagedRuntimeMetrics(ctx context.Context, server *stackOperationServer) {
	if h.backend == nil {
		return
	}
	overlayManagedRuntimeMetrics(server, func(query string) (float64, bool) {
		return h.queryInstantFloat(ctx, query)
	})
}

// overlayManagedRuntimeMetrics is the backend-agnostic core of
// applyManagedRuntimeMetrics: given an instant-query func it overlays the four
// dashboard metrics keyed by the node's agent_id. When at least one value is
// measured it marks the source promql, drops the "no live telemetry" note, and
// promotes a "provisioned" placeholder to measured "healthy". With no samples the
// honest lease-state projection is left untouched.
func overlayManagedRuntimeMetrics(server *stackOperationServer, query func(string) (float64, bool)) {
	if server == nil || query == nil {
		return
	}
	agentID := promLabelValue(server.AgentID)
	if agentID == "" {
		return
	}
	metricQueries := []struct {
		expr   string
		target *stackMetricValue
	}{
		{fmt.Sprintf(`avg(node_cpu_usage_percent{agent_id="%s"})`, agentID), &server.Health.CPUPercent},
		{fmt.Sprintf(`avg(node_memory_usage_percent{agent_id="%s"})`, agentID), &server.Health.MemoryPercent},
		{fmt.Sprintf(`max(node_disk_usage_percent{agent_id="%s"})`, agentID), &server.Health.DiskPercent},
		{fmt.Sprintf(`max(node_uptime_seconds{agent_id="%s"})`, agentID), &server.Health.UptimeSeconds},
	}
	measured := false
	for _, mq := range metricQueries {
		value, ok := query(mq.expr)
		if !ok {
			continue
		}
		*mq.target = metricKnown(value, mq.target.Unit)
		measured = true
	}
	if !measured {
		return
	}
	server.Health.Source = "promql"
	server.Health.Notes = dropManagedNoTelemetryNotes(server.Health.Notes)
	if server.Status == managedRuntimeStatusProvisioned {
		server.Status = "healthy"
		server.Health.State = "healthy"
	}
}

// dropManagedNoTelemetryNotes removes the "no live telemetry" projection note
// once real telemetry has been overlaid, so the placeholder note cannot
// contradict measured values.
func dropManagedNoTelemetryNotes(notes []string) []string {
	if len(notes) == 0 {
		return notes
	}
	filtered := make([]string, 0, len(notes))
	for _, note := range notes {
		if strings.Contains(note, "no live telemetry") {
			continue
		}
		filtered = append(filtered, note)
	}
	return filtered
}

func (h stackOperationsRouteHandlers) operationServerFromControlPlaneWorker(ctx context.Context, ownerID, stackID string, worker *controlplane.Worker) stackOperationServer {
	if worker == nil {
		return stackOperationServer{}
	}
	workerStackID := strings.TrimSpace(worker.StackID)
	assignment := "unassigned"
	if workerStackID == stackID {
		assignment = "stack"
	}
	role := strings.TrimSpace(worker.Type)
	if role == "" {
		role = "worker"
	}
	lastSeen := formatOptionalTime(worker.LastSeenAt)
	approvedAt := formatOptionalTime(worker.ApprovedAt)
	tags := controlPlaneWorkerTags(worker)
	metadata := nodehandoff.MergeMetadata(nodehandoff.MergeMetadata(worker.Resources, worker.Capabilities), nodehandoff.MetadataFromTags(tags))
	capabilities := workerOperationCapabilitiesFromMetadata(map[string]any{
		"cpu_cores":        worker.CPUCores,
		"ram_mb":           worker.RAMMB,
		"disk_gb":          worker.DiskGB,
		"gpu":              worker.GPU,
		"has_nvme":         worker.HasNVME,
		"has_hw_transcode": worker.HasHWTranscode,
		"docker_version":   worker.DockerVersion,
		"provider":         worker.Provider,
		"tags":             tags,
		"tenant_id":        worker.TenantID,
	}, metadata)

	server := stackOperationServer{
		ID:              worker.ID,
		Hostname:        firstNonEmptyString(worker.Hostname, worker.ID),
		Role:            role,
		Status:          controlPlaneWorkerConnectivityStatus(worker),
		Assignment:      assignment,
		KitDeploymentID: workerStackID,
		AgentID:         worker.ID,
		IP:              firstServerAddress(worker.IP),
		OS:              worker.OS,
		Arch:            worker.Arch,
		LastSeen:        lastSeen,
		Approved:        worker.Approved,
		ApprovedAt:      approvedAt,
		PreCheck:        registryUnknownStatus,
		Source:          workerRegistryInventorySource,
		Assignable:      true,
		Capabilities:    capabilities,
		Health:          h.controlPlaneWorkerHealth(ctx, worker),
	}
	applyServerInventoryMetadata(&server, metadata, workerRegistryInventorySource)
	return server
}

func workerOperationCapabilitiesFromMetadata(base map[string]any, metadata map[string]any) map[string]any {
	if base == nil {
		base = map[string]any{}
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		base[nodehandoff.KeyServerNodeRole] = nodehandoff.NormalizeNodeRole(role)
		base["node_role"] = nodehandoff.NormalizeNodeRole(role)
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		base[nodehandoff.KeyRequestedServices] = services
		base["services"] = services
	}
	for _, key := range []string{
		nodehandoff.KeyServerRemoteHost,
		nodehandoff.KeyServerRemoteUser,
		nodehandoff.KeyServerRemoteAuthMethod,
		nodehandoff.KeyServerRemoteCredential,
		nodehandoff.KeyServerRemoteSSHKey,
	} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			base[key] = value
		}
	}
	if port := nodehandoff.IntFromMap(metadata, nodehandoff.KeyServerRemotePort); port > 0 {
		base[nodehandoff.KeyServerRemotePort] = port
	}
	if nodehandoff.BoolFromMap(metadata, nodehandoff.KeyServerRemoteUseSudo) {
		base[nodehandoff.KeyServerRemoteUseSudo] = true
	}
	return base
}

func controlPlaneWorkerConnectivityStatus(worker *controlplane.Worker) string {
	if worker == nil || !worker.Approved {
		return "pending"
	}
	return string(runtimehealth.DeriveServerState(runtimehealth.ServerInput{Now: time.Now().UTC(), HeartbeatAt: worker.LastSeenAt}))
}

func (h stackOperationsRouteHandlers) controlPlaneWorkerHealth(ctx context.Context, worker *controlplane.Worker) stackServerHealth {
	state := controlPlaneWorkerConnectivityStatus(worker)
	updatedAt := ""
	if worker != nil {
		updatedAt = formatOptionalTime(worker.LastSeenAt)
	}
	health := stackServerHealth{
		State:         state,
		Source:        "worker-registry",
		CPUPercent:    metricUnknown("%"),
		MemoryPercent: metricUnknown("%"),
		DiskPercent:   metricUnknown("%"),
		UptimeSeconds: metricUnknown("s"),
		UpdatedAt:     updatedAt,
	}
	if h.backend != nil && worker != nil {
		agentID := promLabelValue(worker.ID)
		source := "worker-registry"
		metricQueries := map[string]*stackMetricValue{
			fmt.Sprintf(`avg(node_cpu_usage_percent{agent_id="%s"})`, agentID):    &health.CPUPercent,
			fmt.Sprintf(`avg(node_memory_usage_percent{agent_id="%s"})`, agentID): &health.MemoryPercent,
			fmt.Sprintf(`max(node_disk_usage_percent{agent_id="%s"})`, agentID):   &health.DiskPercent,
			fmt.Sprintf(`max(node_uptime_seconds{agent_id="%s"})`, agentID):       &health.UptimeSeconds,
		}
		for query, target := range metricQueries {
			value, ok := h.queryInstantFloat(ctx, query)
			if !ok {
				continue
			}
			*target = metricKnown(value, target.Unit)
			source = "promql"
		}
		health.Source = source
		if source != "promql" {
			health.Notes = []string{"metrics unknown"}
		}
		return health
	}
	health.Notes = []string{"metrics unavailable"}
	return health
}

func controlPlaneWorkerTags(worker *controlplane.Worker) string {
	if worker == nil || len(worker.Tags) == 0 {
		return ""
	}
	if raw, ok := worker.Tags["raw"].(string); ok {
		return raw
	}
	values := make([]string, 0, len(worker.Tags))
	for key := range worker.Tags {
		values = append(values, key)
	}
	sort.Strings(values)
	return strings.Join(values, ",")
}

func formatOptionalTime(value *time.Time) string {
	if value == nil || value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func (h stackOperationsRouteHandlers) queryInstantFloat(parent context.Context, query string) (float64, bool) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()

	result, err := h.backend.InstantQuery(ctx, query, time.Now())
	if err != nil {
		return 0, false
	}
	return promQueryFloat(result)
}

func promQueryFloat(result *monitoring.QueryResult) (float64, bool) {
	if result == nil || result.Value == nil {
		return 0, false
	}
	vector, ok := result.Value.(promql.Vector)
	if !ok || len(vector) == 0 {
		return 0, false
	}
	value := vector[0].F
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return math.Round(value*10) / 10, true
}

func metricUnknown(unit string) stackMetricValue {
	return stackMetricValue{Status: "unknown", Unit: unit}
}

func metricKnown(value float64, unit string) stackMetricValue {
	return stackMetricValue{Status: "ok", Value: float64Pointer(value), Unit: unit}
}

func metricFromAnyMaps(unit string, keys []string, maps ...map[string]any) stackMetricValue {
	for _, values := range maps {
		for _, key := range keys {
			if value, ok := float64FromAny(values[key]); ok {
				return metricKnown(value, unit)
			}
		}
	}
	return metricUnknown(unit)
}

func float64FromAny(value any) (float64, bool) {
	switch v := value.(type) {
	case int:
		return float64(v), true
	case int8:
		return float64(v), true
	case int16:
		return float64(v), true
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case uint:
		return float64(v), true
	case uint8:
		return float64(v), true
	case uint16:
		return float64(v), true
	case uint32:
		return float64(v), true
	case uint64:
		return float64(v), true
	case float32:
		return float64(v), true
	case float64:
		return v, true
	case json.Number:
		parsed, err := v.Float64()
		return parsed, err == nil
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return parsed, err == nil
	default:
		return 0, false
	}
}

func float64Pointer(v float64) *float64 {
	return &v
}

func promLabelValue(value string) string {
	value = strings.ReplaceAll(value, `\`, `\\`)
	return strings.ReplaceAll(value, `"`, `\"`)
}

func stringListFromAny(value any) []string {
	switch v := value.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case map[string]any:
		out := make([]string, 0, len(v))
		for key := range v {
			out = append(out, key)
		}
		sort.Strings(out)
		return out
	case json.RawMessage:
		var parsed any
		if err := json.Unmarshal(v, &parsed); err == nil {
			return stringListFromAny(parsed)
		}
	case []byte:
		var parsed any
		if err := json.Unmarshal(v, &parsed); err == nil {
			return stringListFromAny(parsed)
		}
	}
	return nil
}

func mapFromJSONAny(value any) (map[string]any, bool) {
	switch v := value.(type) {
	case map[string]any:
		return v, true
	case json.RawMessage:
		return decodeJSONMap(v)
	case []byte:
		return decodeJSONMap(v)
	case string:
		return decodeJSONMap([]byte(v))
	}
	return nil, false
}

func decodeJSONMap(data []byte) (map[string]any, bool) {
	if len(data) == 0 {
		return nil, false
	}
	var parsed map[string]any
	if err := json.Unmarshal(data, &parsed); err != nil || parsed == nil {
		return nil, false
	}
	return parsed, true
}

func formatTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339)
}

func boolFromAnyMap(primary, fallback map[string]any, key string) bool {
	if value, ok := boolValueFromAny(primary[key]); ok {
		return value
	}
	if value, ok := boolValueFromAny(fallback[key]); ok {
		return value
	}
	return false
}

func boolValueFromAny(value any) (bool, bool) {
	switch typed := value.(type) {
	case bool:
		return typed, true
	case string:
		switch strings.ToLower(strings.TrimSpace(typed)) {
		case "1", "true", "yes", "y":
			return true, true
		case "0", "false", "no", "n":
			return false, true
		default:
			return false, false
		}
	default:
		return false, false
	}
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
