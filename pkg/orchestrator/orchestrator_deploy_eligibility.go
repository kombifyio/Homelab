package orchestrator

import (
	"context"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// workerIsDeployCandidate applies only the owner-approved assignment gate. It
// deliberately does not infer connection from Worker.Status; canonical Guard
// runtime evidence is checked separately by workerDeployEligibleRuntime.
func workerIsDeployCandidate(worker controlplane.Worker) bool {
	if !worker.Approved {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(worker.Status)) {
	case "approved", "connected":
		return true
	default:
		return false
	}
}

func workerDeployEligibleRuntime(worker controlplane.Worker, runtimes []controlplane.ServerRuntime, now time.Time) (controlplane.ServerRuntime, bool) {
	for _, runtime := range runtimes {
		if serverRuntimeAllowsWorkerDeploy(worker, runtime, now) {
			return runtime, true
		}
	}
	return controlplane.ServerRuntime{}, false
}

func managedRuntimeDeployEligibleRuntime(
	stack *orchestratorStack,
	payload map[string]interface{},
	opts ProvisionStackOptions,
	runtimes []controlplane.ServerRuntime,
	now time.Time,
) (controlplane.ServerRuntime, bool) {
	leaseID := strings.TrimSpace(stringFromAny(payload[runtimeFieldLeaseID]))
	if leaseID == "" || !payloadHasManagedRuntimeLease(payload) {
		return controlplane.ServerRuntime{}, false
	}
	serverID := runtimeidentity.LeaseServerID(leaseID)
	if serverID == "" ||
		(strings.TrimSpace(opts.RequiredLeaseID) != "" && strings.TrimSpace(opts.RequiredLeaseID) != leaseID) ||
		(strings.TrimSpace(opts.RequiredServerID) != "" && strings.TrimSpace(opts.RequiredServerID) != serverID) {
		return controlplane.ServerRuntime{}, false
	}
	return exactManagedRuntimeDeployEligibleRuntime(stack, leaseID, serverID, runtimes, now)
}

func exactManagedRuntimeHasDeployEligibleRuntime(
	stack *orchestratorStack,
	leaseID, serverID string,
	runtimes []controlplane.ServerRuntime,
	now time.Time,
) bool {
	_, ok := exactManagedRuntimeDeployEligibleRuntime(stack, leaseID, serverID, runtimes, now)
	return ok
}

func exactManagedRuntimeDeployEligibleRuntime(
	stack *orchestratorStack,
	leaseID, serverID string,
	runtimes []controlplane.ServerRuntime,
	now time.Time,
) (controlplane.ServerRuntime, bool) {
	leaseID = strings.TrimSpace(leaseID)
	serverID = strings.TrimSpace(serverID)
	if leaseID == "" || serverID == "" || runtimeidentity.LeaseServerID(leaseID) != serverID {
		return controlplane.ServerRuntime{}, false
	}
	for _, runtime := range runtimes {
		if runtime.ID == serverID && runtime.LeaseID == leaseID && serverRuntimeAllowsStackDeploy(stack, runtime, now) {
			return runtime, true
		}
	}
	return controlplane.ServerRuntime{}, false
}

func (o *Orchestrator) requireExactManagedRuntimeDeploy(
	ctx context.Context,
	stack *orchestratorStack,
	leaseID, serverID string,
) error {
	runtimes, observedAt, err := o.canonicalDeployRuntimeEvidence(ctx, stack.id, stack)
	if err != nil {
		return err
	}
	if !exactManagedRuntimeHasDeployEligibleRuntime(stack, leaseID, serverID, runtimes, observedAt) {
		return ErrNoAssignedWorkers
	}
	return nil
}

// serverRuntimeAllowsWorkerDeploy is the single deploy-admission predicate for
// Guard state. Approval and legacy Worker.LastSeenAt are not health evidence.
func serverRuntimeAllowsWorkerDeploy(worker controlplane.Worker, runtime controlplane.ServerRuntime, now time.Time) bool {
	if strings.TrimSpace(worker.ID) == "" ||
		runtime.WorkerID != worker.ID ||
		runtime.TenantID != worker.TenantID ||
		runtime.StackID != worker.StackID ||
		runtime.OwnerSubjectID != worker.OwnerSubjectID {
		return false
	}
	stack := &orchestratorStack{id: worker.StackID, tenantID: worker.TenantID, ownerID: worker.OwnerSubjectID}
	return serverRuntimeAllowsStackDeploy(stack, runtime, now)
}

func serverRuntimeAllowsStackDeploy(stack *orchestratorStack, runtime controlplane.ServerRuntime, now time.Time) bool {
	if stack == nil ||
		strings.TrimSpace(stack.id) == "" ||
		runtime.TenantID != stack.tenantID ||
		runtime.StackID != stack.id ||
		runtime.OwnerSubjectID != stack.ownerID {
		return false
	}
	return GuardRuntimeDeployEligible(runtime, now)
}

// GuardRuntimeDeployEligible is the shared current Guard observation gate for
// both unassigned first-install targets and assigned deployment admission.
func GuardRuntimeDeployEligible(runtime controlplane.ServerRuntime, now time.Time) bool {
	if serverregistry.LifecycleState(strings.ToLower(strings.TrimSpace(runtime.LifecycleState))) != serverregistry.LifecycleActive ||
		runtime.LastHeartbeatAt == nil || runtime.LastHeartbeatAt.IsZero() {
		return false
	}
	age := now.UTC().Sub(runtime.LastHeartbeatAt.UTC())
	if age < -30*time.Second || age > runtimehealth.FreshHeartbeatWindow {
		return false
	}
	connection := serverregistry.ConnectionState(strings.ToLower(strings.TrimSpace(runtime.ConnectionState)))
	if connection != serverregistry.ConnectionConnected && connection != serverregistry.ConnectionDegraded {
		return false
	}
	health := serverregistry.HealthState(strings.ToLower(strings.TrimSpace(runtime.HealthState)))
	return health == serverregistry.HealthHealthy || health == serverregistry.HealthDegraded
}

func deployWorkerPayloadFromControlPlane(worker controlplane.Worker, runtime controlplane.ServerRuntime) map[string]any {
	tags := ""
	if raw, ok := worker.Tags["raw"].(string); ok {
		tags = raw
	}
	metadata := nodehandoff.MergeMetadata(nodehandoff.MergeMetadata(worker.Resources, worker.Capabilities), nodehandoff.MetadataFromTags(tags))
	payload := map[string]any{
		"id":                  worker.ID,
		"server_id":           runtime.ID,
		"node_id":             firstNonEmptyString(runtime.NodeID, runtime.ID),
		stackKitNodeNameField: worker.Hostname,
		"type":                worker.Type,
		"provider":            worker.Provider,
		"ip":                  worker.IP,
		// core.Worker.Status is the legacy placement eligibility vocabulary:
		// the placement engine only accepts "online". Reaching this builder
		// already proves connected/degraded Guard admission; preserve that exact
		// observation separately instead of mislabeling it as placement status.
		"status":           "online",
		"connection_state": strings.ToLower(strings.TrimSpace(runtime.ConnectionState)),
		"capabilities": map[string]any{
			"cpu":            worker.CPUCores,
			"ram":            worker.RAMMB,
			"disk":           worker.DiskGB,
			"arch":           worker.Arch,
			"os":             worker.OS,
			"dockerVersion":  worker.DockerVersion,
			"hasNVMe":        worker.HasNVME,
			"hasHWTranscode": worker.HasHWTranscode,
		},
	}
	return applyDeployWorkerHandoff(payload, metadata)
}

func applyDeployWorkerHandoff(payload map[string]any, metadata map[string]any) map[string]any {
	capabilities, _ := payload["capabilities"].(map[string]any)
	if capabilities == nil {
		capabilities = map[string]any{}
		payload["capabilities"] = capabilities
	}
	if role := nodehandoff.StringFromMap(metadata, nodehandoff.KeyServerNodeRole); role != "" {
		role = nodehandoff.NormalizeNodeRole(role)
		payload[nodehandoff.KeyServerNodeRole] = role
		payload["node_role"] = role
		payload["type"] = nodehandoff.WorkerTypeForNodeRole(role)
		capabilities[nodehandoff.KeyServerNodeRole] = role
		capabilities["node_role"] = role
	}
	if services := nodehandoff.ServiceKeysFromAny(metadata[nodehandoff.KeyRequestedServices]); len(services) > 0 {
		payload[nodehandoff.KeyRequestedServices] = services
		payload["services"] = services
		capabilities[nodehandoff.KeyRequestedServices] = services
		capabilities["services"] = services
	}
	for _, key := range []string{
		nodehandoff.KeyServerRemoteHost,
		nodehandoff.KeyServerRemoteUser,
		nodehandoff.KeyServerRemoteAuthMethod,
		nodehandoff.KeyServerRemoteCredential,
		nodehandoff.KeyServerRemoteSSHKey,
	} {
		if value := nodehandoff.StringFromMap(metadata, key); value != "" {
			payload[key] = value
			capabilities[key] = value
		}
	}
	if port := nodehandoff.IntFromMap(metadata, nodehandoff.KeyServerRemotePort); port > 0 {
		payload[nodehandoff.KeyServerRemotePort] = port
		capabilities[nodehandoff.KeyServerRemotePort] = port
	}
	if nodehandoff.BoolFromMap(metadata, nodehandoff.KeyServerRemoteUseSudo) {
		payload[nodehandoff.KeyServerRemoteUseSudo] = true
		capabilities[nodehandoff.KeyServerRemoteUseSudo] = true
	}
	return payload
}
