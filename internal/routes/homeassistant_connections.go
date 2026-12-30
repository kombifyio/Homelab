package routes

import (
	"errors"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/homeassistant"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
)

// homeAssistantConnection is one read-only connection a person can disconnect
// here, either an operator file entry or a registry link.
type homeAssistantConnection struct {
	homeassistant.Connection
	StackName string `json:"stack_name"`
	// ServerID names the server of a link, which is what its detach call takes.
	ServerID string `json:"server_id,omitempty"`
}

type homeAssistantConnectionHandlers struct {
	store        *homeassistant.EnrollmentStore
	hostedCopies *homeassistant.HostedCopyReader
	stacks       controlplane.StackStore
	registry     controlplane.RegistryStore
	// copyReads: copies of a removed homelab can be read here.
	copyReads bool
}

// RegisterHomeAssistantConnectionRoutes serves the person's view of every
// read-only connection. Without a local executor the store is nil and only
// recorded links and durably confirmed retained copies can exist.
func RegisterHomeAssistantConnectionRoutes(r *httpx.Router, store *homeassistant.EnrollmentStore, hostedCopies *homeassistant.HostedCopyReader, stacks controlplane.StackStore, registry controlplane.RegistryStore, copyReads bool) {
	h := homeAssistantConnectionHandlers{store: store, hostedCopies: hostedCopies, stacks: stacks, registry: registry, copyReads: copyReads}
	r.GET("/api/v1/home-assistant/connections", h.list)
	r.POST("/api/v1/home-assistant/owners/reattach", h.reattach)
}

// list reads what is recorded here. It never contacts Home Assistant and never
// answers a token. A source that cannot be read fails the whole list: a missing
// connection would look like a disconnected one.
func (h homeAssistantConnectionHandlers) list(e *httpx.Event) error {
	owner, err := requireAuth(e)
	if err != nil {
		return err
	}
	tenant, err := requireRegistryRouteTenant(e, owner, "homelab.home_assistant.bind")
	if err != nil {
		return err
	}
	unavailable := func(source string, err error) error {
		httpx.RecordDependencyFailure(e, "home_assistant_connections."+source, err)
		return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The Home Assistant connections could not be read", nil)
	}
	if h.stacks == nil || h.registry == nil {
		return unavailable("stores", errors.New("canonical stores are unavailable"))
	}
	ctx := e.Request.Context()
	stacks, err := h.stacks.ListStacksByTenant(ctx, tenant)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return unavailable("stacks", err)
	}
	names := map[string]string{}
	for _, stack := range stacks {
		if stack.OwnerSubjectID == owner {
			names[stack.ID] = stack.Name
		}
	}
	out := []homeAssistantConnection{}
	if h.store != nil {
		connections, err := h.store.Connections(ctx, tenant, owner)
		if err != nil {
			return unavailable("bindings", err)
		}
		for _, connection := range connections {
			out = append(out, homeAssistantConnection{Connection: connection, StackName: names[connection.StackID]})
		}
	}
	retained := []homeassistant.RetainedCopies{}
	// An agent or a tool key that carries the person's subject gets the field too,
	// but not what was left of their homelabs: like the copies it is only for them.
	if h.copyReads && inventoryOwnerInPersonFor(e, tenant, owner) {
		seen := map[[2]string]bool{}
		if h.store != nil {
			if retained, err = h.store.RetainedCopies(ctx, tenant, owner); err != nil {
				return unavailable("retained_copies", err)
			}
			for _, item := range retained {
				seen[[2]string{item.StackID, item.BindingRef}] = true
			}
		}
		if h.hostedCopies != nil {
			hosted, err := h.hostedCopies.RetainedCopies(ctx, tenant, owner)
			if err != nil {
				return unavailable("retained_copies", err)
			}
			for _, item := range hosted {
				if !seen[[2]string{item.StackID, item.BindingRef}] {
					retained = append(retained, item)
				}
			}
		}
	}
	services, err := h.registry.ListServicesByTenant(ctx, tenant)
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return unavailable("links", err)
	}
	for _, service := range services {
		name, owned := names[service.StackID]
		if !owned || !linkedHomeAssistant(service) || !controlplane.RecordedByHand(service) || service.ID != runtimeidentity.ServiceID(service.StackID, service.NodeID, "home-assistant", "default") {
			continue
		}
		out = append(out, homeAssistantConnection{
			Connection: homeassistant.Connection{Source: "link", StackID: service.StackID, Address: service.URL},
			StackName:  name, ServerID: service.NodeID,
		})
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"connections": out, "retained_copies": retained})
}

// reattach lets an operator file entry be used again. Only the signed-in owner
// decides that, never an agent or a tool key that carries their subject.
func (h homeAssistantConnectionHandlers) reattach(e *httpx.Event) error {
	owner, err := requireAuth(e)
	if err != nil {
		return err
	}
	tenant, err := requireRegistryRouteTenant(e, owner, "homelab.home_assistant.bind")
	if err != nil {
		return err
	}
	if !inventoryOwnerInPerson(e) {
		return httpx.NewAPIError(http.StatusForbidden, ksapi.ErrCodeForbidden, "The owner of this homelab reconnects Home Assistant themselves, with their own sign-in", map[string]any{"reason_code": "owner_confirmation_required"})
	}
	if h.store == nil {
		return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Local owner enrollment is unavailable", nil)
	}
	var req struct {
		StackID    string `json:"stack_id"`
		BindingRef string `json:"binding_ref"`
	}
	valid := decodeOneDocument(e, &req)
	req.StackID, req.BindingRef = strings.TrimSpace(req.StackID), strings.TrimSpace(req.BindingRef)
	if !valid || req.StackID == "" || req.BindingRef == "" {
		return httpx.BadRequest(e, "Name the stack and the binding to reconnect", nil)
	}
	err = h.store.Reattach(e.Request.Context(), tenant, owner, req.StackID, req.BindingRef)
	switch {
	case errors.Is(err, homeassistant.ErrUnauthorized):
		return httpx.NewAPIError(http.StatusNotFound, ksapi.ErrCodeNotFound, "Instance binding unavailable", nil)
	case errors.Is(err, homeassistant.ErrManagedAttachment):
		return httpx.NewAPIError(http.StatusConflict, "managed_attachment", "kombify operates this instance", nil)
	case err != nil:
		return httpx.NewInternalServerError("The connection could not be reconnected", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"binding_ref": req.BindingRef, "attached": true})
}
