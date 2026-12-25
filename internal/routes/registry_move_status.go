package routes

import (
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// registryMoveStatus is the move_status of one application in the registry
// (homelab/docs/APPLICATION-MOVE-UNWIND.md, section 10): the newest native
// move whose job is pending or running, or whose outcome is shown and not
// final. The Placement Board hydrates from it after a reload or a deploy.
type registryMoveStatus struct {
	JobID            string `json:"job_id"`
	JobState         string `json:"job_state"`
	OutcomeState     string `json:"outcome_state,omitempty"`
	UnwindProtocol   int    `json:"unwind_protocol"`
	UnwindState      string `json:"unwind_state,omitempty"`
	UnwindReasonCode string `json:"unwind_reason_code,omitempty"`
	UnwindJobID      string `json:"unwind_job_id,omitempty"`
	UnwindJobState   string `json:"unwind_job_state,omitempty"`
	CanUnwind        bool   `json:"can_unwind"`
}

func registryMoveStatusFrom(status controlplane.WorkloadRelocationStatus) registryMoveStatus {
	return registryMoveStatus{
		JobID: status.JobID, JobState: status.JobState, OutcomeState: status.OutcomeState,
		UnwindProtocol: status.UnwindProtocol, UnwindState: status.UnwindState, UnwindReasonCode: status.UnwindReasonCode,
		UnwindJobID: status.UnwindJobID, UnwindJobState: status.UnwindJobState, CanUnwind: status.CanUnwind,
	}
}

// attachRegistryMoveStatuses gives every application a native move covers
// its move_status: the move's workloads, or every member workload of its use
// case, on the move's source node of its source stack. The statuses arrive
// newest first, so the first move that covers an application is its newest.
func (h registryRouteHandlers) attachRegistryMoveStatuses(e *httpx.Event, payload *registryPayload, tenantID, ownerID string, stacks []controlplane.Stack, now time.Time) error {
	if len(stacks) == 0 || len(payload.Services) == 0 {
		return nil
	}
	store, ok := h.jobStore.(controlplane.WorkloadRelocationUnwindStore)
	if !ok {
		return nil
	}
	statuses, err := store.ListWorkloadRelocationStatuses(e.Request.Context(), tenantID, ownerID, now)
	if err != nil {
		httpx.RecordDependencyFailure(e, "registry.list.move_status", err)
		return httpx.NewInternalServerError("Failed to fetch application moves", nil)
	}
	applyRegistryMoveStatuses(payload, statuses, stacks)
	return nil
}

func applyRegistryMoveStatuses(payload *registryPayload, statuses []controlplane.WorkloadRelocationStatus, stacks []controlplane.Stack) {
	if len(statuses) == 0 || len(stacks) == 0 || len(payload.Services) == 0 {
		return
	}
	covered := registryMoveStatusCoverage(statuses, stacks)
	for index := range payload.Services {
		service := &payload.Services[index]
		if service.statusRuntimeRef == "" {
			continue
		}
		if view := covered[registryMoveStatusKey(service.KitDeploymentID, service.statusRuntimeRef)]; view != nil {
			service.MoveStatus = view
		}
	}
}

// registryMoveStatusCoverage maps each runtime ref a move covers to the
// newest move's status: nil when that newest move ended (Final), so an older
// unfinished move of the same application is not shown.
func registryMoveStatusCoverage(statuses []controlplane.WorkloadRelocationStatus, stacks []controlplane.Stack) map[string]*registryMoveStatus {
	stackByID := make(map[string]controlplane.Stack, len(stacks))
	for _, stack := range stacks {
		stackByID[stack.ID] = stack
	}
	var catalog *stackkitrelease.UseCaseCatalog
	catalogResolved := false
	covered := map[string]*registryMoveStatus{}
	for _, status := range statuses {
		stack, ok := stackByID[status.SourceStackID]
		nodeRef := strings.TrimSpace(status.SourceNodeRef)
		if !ok || nodeRef == "" {
			continue
		}
		workloads := append([]string(nil), status.Workloads...)
		if useCase := strings.TrimSpace(status.UseCase); useCase != "" {
			if !catalogResolved {
				if resolved, resolveErr := stackkitrelease.ResolveUseCaseCatalog(); resolveErr == nil {
					catalog = &resolved
				}
				catalogResolved = true
			}
			workloads = append(workloads, registryUseCaseWorkloads(stack, useCase, catalog)...)
		}
		var view *registryMoveStatus
		if !status.Final {
			shown := registryMoveStatusFrom(status)
			view = &shown
		}
		for _, workload := range workloads {
			key := registryMoveStatusKey(stack.ID, workload+"-"+nodeRef)
			if _, newer := covered[key]; !newer {
				covered[key] = view
			}
		}
	}
	return covered
}

// registryMoveStatusKey matches a runtime ref <workload>-<node ref> of one
// stack, as registryInstalledWorkload does.
func registryMoveStatusKey(stackID, runtimeRef string) string {
	return stackID + "\x00" + strings.ToLower(strings.TrimSpace(runtimeRef))
}

// registryUseCaseWorkloads are the workloads of the stack's spec that belong
// to useCase.
func registryUseCaseWorkloads(stack controlplane.Stack, useCase string, catalog *stackkitrelease.UseCaseCatalog) []string {
	spec, _ := stack.Config["stack_spec_v2"].(map[string]any)
	workloads, _ := spec["workloads"].(map[string]any)
	members := make([]string, 0, len(workloads))
	for ref, raw := range workloads {
		entry, _ := raw.(map[string]any)
		if strings.EqualFold(registryWorkloadUseCase(ref, entry, catalog), useCase) {
			members = append(members, ref)
		}
	}
	return members
}
