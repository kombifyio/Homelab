package routes

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

type registryServiceRequest struct {
	StackID     string `json:"stack_id"`
	ServerID    string `json:"server_id"`
	ServiceID   string `json:"service_id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
	Port        int    `json:"port"`
	URL         string `json:"url"`
}

func (h registryRouteHandlers) importUnmanagedService(e *httpx.Event) error {
	ownerID, err := requireAuth(e)
	if err != nil {
		return err
	}
	req, err := readRegistryServiceRequest(e)
	if err != nil {
		return httpx.BadRequest(e, err.Error(), nil)
	}

	name := normalizeServiceKey(firstNonEmptyString(req.Name, req.ServiceID))
	if name == "" {
		return httpx.BadRequest(e, "Service name is required", nil)
	}

	tenantID, err := h.requireRegistryMutationTenant(e, ownerID, "homelab.registry.services.import")
	if err != nil {
		return err
	}
	stack, node, ok, err := h.ownedRegistryNode(e, tenantID, ownerID, req.StackID, req.ServerID)
	if err != nil || !ok {
		return err
	}
	metadata := map[string]any{
		"display_name": firstNonEmptyString(req.DisplayName, canonicalServiceDisplayName(name), name),
		"type":         firstNonEmptyString(req.Type, registryCustomService),
	}
	if req.Port > 0 {
		metadata["port"] = req.Port
	}
	// Repeating the call updates the row it recorded. It never replaces what a
	// server reported or what kombify manages.
	service, err := h.registryStore.RecordService(e.Request.Context(), controlplane.Service{
		ID: runtimeidentity.ServiceID(stack.ID, node.ID, name, "default"), TenantID: tenantID,
		InstanceID: stack.InstanceID, StackID: stack.ID, NodeID: node.ID, ServiceKey: name,
		Name: name, Status: registryObservedState, Source: serviceregistry.SourceObserved,
		URL: strings.TrimSpace(req.URL), Metadata: metadata,
	}, true)
	if errors.Is(err, controlplane.ErrConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This service is already known and is not changed by an import", map[string]any{"reason_code": "service_already_known"})
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to import unmanaged service", nil)
	}

	return httpx.Success(e, http.StatusOK, map[string]any{
		"service": serviceRegistryRecordFromStore(*service, *stack, *node),
	})
}

func (h registryRouteHandlers) ownedRegistryNode(e *httpx.Event, tenantID, ownerID, stackID, nodeID string) (*controlplane.Stack, *controlplane.Node, bool, error) {
	stackID = strings.TrimSpace(stackID)
	nodeID = strings.TrimSpace(nodeID)
	if stackID == "" {
		return nil, nil, false, httpx.BadRequest(e, "Stack ID is required", nil)
	}
	if nodeID == "" {
		return nil, nil, false, httpx.BadRequest(e, "Server ID is required", nil)
	}
	stack, err := h.stackStore.GetStack(e.Request.Context(), tenantID, stackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil, false, httpx.NotFound(e, "Stack not found")
	}
	if err != nil {
		return nil, nil, false, httpx.NewInternalServerError("Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Indistinguishable from a missing stack (platform-s95wlq).
		return nil, nil, false, httpx.NotFound(e, "Stack not found")
	}
	node, err := h.registryStore.GetNode(e.Request.Context(), tenantID, nodeID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil, false, httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return nil, nil, false, httpx.NewInternalServerError("Failed to fetch server", nil)
	}
	if node.StackID != stack.ID {
		return nil, nil, false, httpx.NotFound(e, "Server not found for stack")
	}
	return stack, node, true, nil
}

func readRegistryServiceRequest(e *httpx.Event) (registryServiceRequest, error) {
	var req registryServiceRequest
	if err := json.NewDecoder(e.Request.Body).Decode(&req); err != nil {
		return req, err
	}
	req.StackID = strings.TrimSpace(req.StackID)
	req.ServerID = strings.TrimSpace(req.ServerID)
	req.ServiceID = normalizeServiceKey(req.ServiceID)
	req.Name = normalizeServiceKey(req.Name)
	req.DisplayName = strings.TrimSpace(req.DisplayName)
	req.Type = normalizeServiceKey(req.Type)
	req.URL = strings.TrimSpace(req.URL)
	return req, nil
}

func (h registryRouteHandlers) deleteService(e *httpx.Event) error {
	ownerID, err := requireAuth(e)
	if err != nil {
		return err
	}
	serviceID := e.Request.PathValue("id")
	if serviceID == "" {
		return httpx.BadRequest(e, "Service ID is required", nil)
	}
	tenantID, err := h.requireRegistryMutationTenant(e, ownerID, "homelab.registry.services.delete")
	if err != nil {
		return err
	}
	handled, err := h.deleteServiceFromStore(e, tenantID, ownerID, serviceID)
	if !handled && err == nil {
		return httpx.NotFound(e, "Service not found")
	}
	return err
}

func (h registryRouteHandlers) requireRegistryMutationTenant(e *httpx.Event, ownerID, capability string) (string, error) {
	tenantID, err := requireRegistryRouteTenant(e, ownerID, capability)
	if err != nil {
		return "", err
	}
	if h.registryStore == nil || h.stackStore == nil {
		return "", httpx.NewInternalServerError("Canonical registry stores are unavailable", nil)
	}
	return tenantID, nil
}

func (h registryRouteHandlers) deleteServiceFromStore(e *httpx.Event, tenantID, ownerID, serviceID string) (bool, error) {
	if blocked, response := h.blockUnfencedCanonicalServiceMutation(e, "delete"); blocked {
		return true, response
	}
	ctx := e.Request.Context()
	service, err := h.registryStore.GetService(ctx, tenantID, serviceID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch service", nil)
	}
	stack, err := h.stackStore.GetStack(ctx, tenantID, service.StackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return true, httpx.NotFound(e, "Stack not found")
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch stack", nil)
	}
	if stack.OwnerSubjectID != ownerID {
		// Another owner's service answers exactly like a missing one, and
		// before its server is read, so a tenant member cannot confirm a
		// guessed id (platform-s95wlq).
		return false, nil
	}
	_, err = h.registryStore.GetNode(ctx, tenantID, service.NodeID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return true, httpx.NotFound(e, "Server not found")
	}
	if err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to fetch server", nil)
	}
	if service.Status != registryStatusArchived {
		return true, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Only archived application copies can be deleted from the Registry", map[string]any{
			"service_id": serviceID,
			"status":     service.Status,
		})
	}
	if err := h.registryStore.DeleteService(ctx, tenantID, serviceID); err != nil {
		return true, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to delete service", nil)
	}
	return true, httpx.Success(e, http.StatusOK, map[string]any{
		"message": "Service successfully deleted",
		"id":      serviceID,
	})
}

// blockUnfencedCanonicalServiceMutation keeps the current canonical
// PostgreSQL/Memory inventory lane read-only for service-control transitions.
// Those transitions must join the same server-row fence as Guard before they
// can safely change migration/archival state; the former multi-transaction
// Registry sequence could race an authoritative inventory prune.
func (h registryRouteHandlers) blockUnfencedCanonicalServiceMutation(e *httpx.Event, action string) (bool, error) {
	if h.registryStore == nil {
		return false, nil
	}
	if _, canonical := h.registryStore.(controlplane.GuardInventoryProjectionStore); !canonical {
		return false, nil
	}
	return true, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal,
		"Service control is temporarily unavailable until the atomic server fence is active",
		map[string]any{"action": action, "reason": "service_control_server_fence_unavailable"})
}
