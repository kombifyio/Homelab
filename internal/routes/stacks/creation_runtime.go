package stacks

import (
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/providercatalog"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

const (
	creationAuthorityHomelab         = "homelab"
	creationSourceWizard             = "wizard"
	creationServerProvisionModeField = "server_provisioning_mode"
	creationServerConnectionField    = "server_connection_mode"
	creationOperationsURLField       = "operations_url"
	creationKitDeploymentIDField     = "kit_deployment_id"
	creationStackIDField             = "stack_id"
	creationJobIDField               = "job_id"
	creationNameField                = "name"
	creationMessageField             = "message"
)

// persistCreateServerIntent reserves the server of a new stack before anything
// is installed on it. nodeID is the StackSpec node the server becomes: pairing
// and the queued SSH enrollment derive the same identity from it, so a second
// one here would leave the enrollment refused and this row without a server.
// It is empty for a stack without a spec node.
func (h crudRouteHandlers) persistCreateServerIntent(e *httpx.Event, ownerID, tenantID string, stack *persistedStack, req normalizedCreateStackRequest, nodeID string) (string, error) {
	if h.serverStore == nil || stack == nil {
		return "", nil
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return "", nil
	}
	fields := runtimeFieldsFromConfig(runtimePolicyConfigFromRequest(req))
	managed := hasManagedRuntimeFields(runtimePolicyConfigFromRequest(req), fields)
	leaseID := fieldString(fields, "lease_id")
	if managed && leaseID == "" {
		leaseID = "lease-" + sanitizeRuntimeIdentity(stack.Id)
	}
	serverID := runtimeidentity.StackServerID(stack.Id, nodeID)
	reasonCode := "awaiting_pairing"
	if managed {
		serverID = runtimeidentity.LeaseServerID(leaseID)
		reasonCode = "awaiting_server_allocation"
	}
	if existing, err := h.serverStore.GetServerRuntime(e.Request.Context(), tenantID, serverID); err == nil {
		return existing.ID, nil
	} else if !errors.Is(err, controlplane.ErrNotFound) {
		return "", fmt.Errorf("load server intent: %w", err)
	}
	if managed {
		// Native provider admission creates the lease and runtime server as one
		// closed, deferred-FK aggregate. Before that transaction exists, the
		// Wizard may reserve and return the deterministic server identity, but
		// it must not publish a server row bound to an invented future lease.
		return serverID, nil
	}
	now := time.Now().UTC()
	server, err := h.serverStore.UpsertServerRuntime(e.Request.Context(), controlplane.ServerRuntime{
		ID: serverID, TenantID: tenantID, StackID: stack.Id, OwnerSubjectID: ownerID,
		LeaseID: leaseID, ProviderRef: fieldString(fields, providercatalog.ProviderIDField),
		Name: stack.Name + " primary", LifecycleState: string(serverregistry.LifecyclePlanned),
		DesiredState: string(serverregistry.DesiredRunning), ConnectionState: string(serverregistry.ConnectionPending),
		HealthState: string(serverregistry.HealthUnknown), ReasonCode: reasonCode,
		ConnectionChangedAt: now,
		Metadata: map[string]any{
			"authority": creationAuthorityHomelab, "creation_source": creationSourceWizard,
			creationServerProvisionModeField: fieldString(fields, creationServerProvisionModeField),
			creationServerConnectionField:    fieldString(fields, creationServerConnectionField),
		},
	})
	if err != nil {
		return "", fmt.Errorf("persist server intent: %w", err)
	}
	for _, dimension := range []struct{ name, state string }{
		{"lifecycle", server.LifecycleState}, {"connection", server.ConnectionState}, {"health", server.HealthState},
	} {
		if _, err := h.serverStore.AppendServerTransition(e.Request.Context(), controlplane.ServerStateTransition{
			TenantID: tenantID, ServerID: server.ID, Dimension: dimension.name, ToState: dimension.state,
			ReasonCode: reasonCode, Source: "creation-wizard", ObservedAt: now,
			Evidence: map[string]any{creationStackIDField: stack.Id},
		}); err != nil {
			return "", fmt.Errorf("persist server %s transition: %w", dimension.name, err)
		}
	}
	return server.ID, nil
}

func (h crudRouteHandlers) replayCreateJob(e *httpx.Event, tenantID string, stack *persistedStack, serverIDs ...string) (bool, error) {
	tenantID = strings.TrimSpace(tenantID)
	if h.jobStore == nil || stack == nil || tenantID == "" {
		return false, nil
	}
	jobs, err := h.jobStore.ListJobsByStack(e.Request.Context(), tenantID, stack.Id, 50)
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resume stack creation", map[string]any{
			creationStackIDField: stack.Id, creationOperationsURLField: homelabDashboardURL(),
		})
	}
	if len(jobs) == 0 {
		return false, nil
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].CreatedAt.After(jobs[j].CreatedAt) })
	job := jobs[0]
	response := map[string]any{
		creationKitDeploymentIDField: stack.Id, creationJobIDField: job.ID, creationNameField: stack.Name,
		"state": job.State, creationMessageField: "Stack creation request resumed",
		"idempotent_replay": true, creationOperationsURLField: homelabDashboardURL(),
	}
	if len(serverIDs) > 0 && strings.TrimSpace(serverIDs[0]) != "" {
		response["server_id"] = strings.TrimSpace(serverIDs[0])
	}
	return true, httpx.Success(e, http.StatusAccepted, response)
}

func homelabDashboardURL() string {
	return "/dashboard"
}

func sanitizeRuntimeIdentity(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var result strings.Builder
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '-' {
			result.WriteRune(char)
		} else {
			result.WriteByte('-')
		}
	}
	if sanitized := strings.Trim(result.String(), "-"); sanitized != "" {
		return sanitized
	}
	return "stack"
}
