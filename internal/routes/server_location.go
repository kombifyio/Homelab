package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

const serverLocationRequestMaxSize = 1024

type serverLocationRequest struct {
	EnvironmentClass string `json:"environment_class"`
}

type serverLocationResponse struct {
	ServerID         string `json:"server_id"`
	EnvironmentClass string `json:"environment_class"`
	Offering         string `json:"offering"`
	EvidenceRef      string `json:"evidence_ref,omitempty"`
}

// locationSet lets the owner declare or correct whether a self-owned server
// runs at home ("local") or in the cloud ("cloud"). Servers whose location is
// proven by a managed host or substrate VM lease cannot be reclassified here.
func (h serverRuntimeHandlers) locationSet(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.location.set")
	if err != nil || server == nil {
		return err
	}
	if controlplane.ServerHiddenFromCurrentInventory(*server) {
		return httpx.NotFound(e, "Server not found")
	}
	ownerID, _, _ := authenticatedUser(e)
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, serverLocationRequestMaxSize+1))
	if readErr != nil || len(raw) > serverLocationRequestMaxSize {
		return httpx.BadRequest(e, "Invalid request body", nil)
	}
	var request serverLocationRequest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return httpx.BadRequest(e, "Send environment_class as \"local\" or \"cloud\"", nil)
	}
	envClass := strings.ToLower(strings.TrimSpace(request.EnvironmentClass))
	if envClass != string(serverregistry.EnvironmentLocal) && envClass != string(serverregistry.EnvironmentCloud) {
		return httpx.BadRequest(e, "environment_class must be \"local\" or \"cloud\"", nil)
	}

	ctx := e.Request.Context()
	now := h.now().UTC()
	current := server
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			refreshed, getErr := h.store.GetServerRuntime(ctx, server.TenantID, server.ID)
			if errors.Is(getErr, controlplane.ErrNotFound) || refreshed == nil || !serverRuntimeOwnedBy(*refreshed, ownerID) || controlplane.ServerHiddenFromCurrentInventory(*refreshed) {
				return httpx.NotFound(e, "Server not found")
			}
			if getErr != nil {
				httpx.RecordDependencyFailure(e, "servers.location.read", getErr)
				return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The server location could not be saved", nil)
			}
			current = refreshed
		}
		currentTarget := serverregistry.NormalizeRuntimeTarget(current.RuntimeTarget)
		if strings.TrimSpace(current.LeaseID) != "" ||
			currentTarget.Offering == serverregistry.OfferingManagedVPS ||
			currentTarget.Offering == serverregistry.OfferingSubstrateVM {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
				"This server's location is bound to its host lease and cannot be changed manually",
				map[string]any{"reason_code": "server_location_managed"})
		}

		var nextTarget serverregistry.RuntimeTarget
		switch envClass {
		case string(serverregistry.EnvironmentLocal):
			nextTarget = serverregistry.RuntimeTarget{
				EnvironmentClass:  serverregistry.EnvironmentLocal,
				Offering:          serverregistry.OfferingSelfOwnedDevice,
				AvailabilityOwner: serverregistry.AvailabilityCustomer,
				OperationsOwner:   serverregistry.OperationsCustomer,
				EvidenceRef:       "owner-declared:" + current.ID,
				ObservedAt:        &now,
			}
		case string(serverregistry.EnvironmentCloud):
			nextTarget = serverregistry.RuntimeTarget{
				EnvironmentClass:  serverregistry.EnvironmentCloud,
				Offering:          serverregistry.OfferingExternalVPS,
				ProviderID:        firstNonEmpty(strings.ToLower(strings.TrimSpace(current.ProviderRef)), "external"),
				ProviderTargetRef: "owner-declared:" + current.ID,
				AvailabilityOwner: serverregistry.AvailabilityProvider,
				OperationsOwner:   serverregistry.OperationsCustomer,
				EvidenceRef:       "owner-declared:" + current.ID,
				ObservedAt:        &now,
			}
		}

		result, applyErr := h.eventStore.ApplyServerEvent(ctx, controlplane.ServerEvent{
			TenantID:         current.TenantID,
			ServerID:         current.ID,
			ExpectedRevision: current.Revision,
			Generation:       current.Generation,
			Authority:        controlplane.ServerEventAuthorityControlPlane,
			Source:           "owner-location",
			SourceID:         ownerID,
			ObservedAt:       now,
			Runtime: controlplane.ServerRuntime{
				RuntimeTarget: nextTarget,
			},
		})
		if errors.Is(applyErr, controlplane.ErrConflict) {
			continue
		}
		if errors.Is(applyErr, controlplane.ErrNotFound) {
			return httpx.NotFound(e, "Server not found")
		}
		if applyErr != nil || result == nil || result.Server == nil {
			httpx.RecordDependencyFailure(e, "servers.location.set", applyErr)
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The server location could not be saved", nil)
		}
		updated := result.Server
		target := servedRuntimeTarget(*updated)
		slog.Info("server_location_declared", "tenant_id", current.TenantID, "server_id", current.ID, "environment_class", target.EnvironmentClass, "actor", ownerID)
		return httpx.Success(e, http.StatusOK, serverLocationResponse{
			ServerID:         updated.ID,
			EnvironmentClass: string(target.EnvironmentClass),
			Offering:         string(target.Offering),
			EvidenceRef:      target.EvidenceRef,
		})
	}
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The server changed while saving its location; try again", nil)
}
