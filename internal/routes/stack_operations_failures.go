//nolint:goconst
package routes

import (
	"strings"

	"github.com/kombifyio/homelab/pkg/controlplane"
)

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
