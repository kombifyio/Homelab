//nolint:goconst
package routes

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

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
