package routes

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/runtimeidentity"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

type homeAssistantProbeRequest struct {
	URL   string `json:"url"`
	Token string `json:"token"`
	// TokenWalletItemID names the Wallet item holding the token, in place
	// of Token.
	TokenWalletItemID string `json:"token_wallet_item_id"`
}

func decodeHomeAssistantProbeRequest(e *httpx.Event) (homeAssistantProbeRequest, error) {
	var req homeAssistantProbeRequest
	decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 16384))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return homeAssistantProbeRequest{}, httpx.BadRequest(e, "Invalid Home Assistant probe request", nil)
	}
	return req, nil
}

func (h registryRouteHandlers) resolveHomeAssistantProbeToken(e *httpx.Event, tenant, owner string, req *homeAssistantProbeRequest) (func(), error) {
	if strings.TrimSpace(req.TokenWalletItemID) != "" {
		if req.Token != "" {
			return nil, httpx.BadRequest(e, "Name a Wallet item or a token, not both", nil)
		}
		token, err := h.wallet.Token(e.Request.Context(), tenant, owner, req.TokenWalletItemID, req.URL)
		if err != nil {
			return nil, writeWalletReferenceDenial(e, err)
		}
		req.Token = token
		return func() { req.Token = "" }, nil
	}
	return func() {}, nil
}

func (h registryRouteHandlers) probeHomeAssistantEndpoint(e *httpx.Event, tenant, owner string, req *homeAssistantProbeRequest) (*homeassistant.Client, homeassistant.Observation, error) {
	if !h.allowLocalHomeAssistant {
		return nil, homeassistant.Observation{}, httpx.Error(e, http.StatusServiceUnavailable, "lan_executor_unavailable", "Home Assistant requires an authorized local executor", nil)
	}
	cleanup, err := h.resolveHomeAssistantProbeToken(e, tenant, owner, req)
	if err != nil {
		return nil, homeassistant.Observation{}, err
	}
	defer cleanup()
	client, err := homeassistant.NewLocalClient(e.Request.Context(), req.URL, req.Token)
	if err != nil {
		return nil, homeassistant.Observation{}, httpx.BadRequest(e, err.Error(), nil)
	}
	observed, err := client.ProbeCapabilities(e.Request.Context())
	if err != nil {
		client.Close()
		return nil, homeassistant.Observation{}, httpx.Error(e, http.StatusBadGateway, "home_assistant_probe_failed", err.Error(), nil)
	}
	return client, observed, nil
}

// probeHomeAssistant validates a Home Assistant URL and performs the read-only
// capability probe against the existing probe endpoint. It never stores the
// credential and never creates or mutates a registry link; it is the
// non-custody half of the guided external-HA connect flow.
func (h registryRouteHandlers) probeHomeAssistant(e *httpx.Event) error {
	owner, err := requireAuth(e)
	if err != nil {
		return err
	}
	tenant, err := h.requireRegistryMutationTenant(e, owner, "homelab.registry.services.import")
	if err != nil {
		return err
	}
	req, err := decodeHomeAssistantProbeRequest(e)
	if err != nil {
		return err
	}
	// URL-only admission: validate and normalize the endpoint without touching
	// a credential or probing the instance. This supports the first click of the
	// guided connect flow before OAuth/custody provides a token.
	if strings.TrimSpace(req.Token) == "" && strings.TrimSpace(req.TokenWalletItemID) == "" {
		if !h.allowLocalHomeAssistant {
			return httpx.Error(e, http.StatusServiceUnavailable, "lan_executor_unavailable", "Home Assistant requires an authorized local executor", nil)
		}
		validated, err := homeassistant.ValidateLocalEndpoint(e.Request.Context(), req.URL)
		if err != nil {
			return httpx.BadRequest(e, err.Error(), nil)
		}
		return httpx.Success(e, http.StatusOK, map[string]any{
			"endpoint":  validated.Endpoint.String(),
			"validated": true,
		})
	}
	client, observed, err := h.probeHomeAssistantEndpoint(e, tenant, owner, &req)
	if err != nil {
		return err
	}
	defer client.Close()
	return httpx.Success(e, http.StatusOK, map[string]any{
		"endpoint":    client.Endpoint(),
		"observation": observed,
	})
}

// importHomeAssistant records a read-only link. The submitted credential is
// used only for this probe, never stored in a registry row or workflow input.
func (h registryRouteHandlers) importHomeAssistant(e *httpx.Event) error {
	owner, err := requireAuth(e)
	if err != nil {
		return err
	}
	tenant, err := h.requireRegistryMutationTenant(e, owner, "homelab.registry.services.import")
	if err != nil {
		return err
	}
	var req struct {
		StackID  string `json:"stack_id"`
		ServerID string `json:"server_id"`
		URL      string `json:"url"`
		Token    string `json:"token"`
		// TokenWalletItemID names the Wallet item holding the token, in place
		// of Token.
		TokenWalletItemID  string `json:"token_wallet_item_id"`
		InstallationMethod string `json:"installation_method"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 16384))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		return httpx.BadRequest(e, "Invalid Home Assistant connection request", nil)
	}
	if req.InstallationMethod != "haos" && req.InstallationMethod != "container" {
		return httpx.BadRequest(e, "Explicit installation method haos or container required", nil)
	}
	stack, node, ok, err := h.ownedRegistryNode(e, tenant, owner, strings.TrimSpace(req.StackID), strings.TrimSpace(req.ServerID))
	if err != nil || !ok {
		return err
	}
	ctx := e.Request.Context()
	// Use the same service identity as the registry. Re-linking cannot reset a
	// managed service, replace configuration, or change its original endpoint.
	id := runtimeidentity.ServiceID(stack.ID, node.ID, "home-assistant", "default")
	existing, err := h.registryStore.GetService(ctx, tenant, id)
	if err == nil {
		return httpx.Success(e, http.StatusOK, map[string]any{"service": serviceRegistryRecordFromStore(*existing, *stack, *node), "existing": true})
	}
	if !errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NewInternalServerError("Failed to read existing Home Assistant link", nil)
	}
	probe := homeAssistantProbeRequest{URL: req.URL, Token: req.Token, TokenWalletItemID: req.TokenWalletItemID}
	client, observed, err := h.probeHomeAssistantEndpoint(e, tenant, owner, &probe)
	if err != nil {
		return err
	}
	defer client.Close()
	service, err := h.registryStore.UpsertService(ctx, controlplane.Service{
		ID: id, TenantID: tenant, InstanceID: stack.InstanceID, StackID: stack.ID, NodeID: node.ID, ServiceKey: "home-assistant", Name: "home-assistant", Status: registryObservedState, Source: serviceregistry.SourceObserved, ManagementState: registryObservedState, URL: client.Endpoint(),
		Metadata: map[string]any{"display_name": "Home Assistant", "type": "smart-home", "platform": "home-assistant", "installation_method": req.InstallationMethod, "installation_method_source": "user-declared", "instance_origin": "existing", "configuration_policy": "preserve-user-changes", "home_assistant_observation": observed},
	})
	if err != nil {
		return httpx.NewInternalServerError("Failed to record Home Assistant link", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"service": serviceRegistryRecordFromStore(*service, *stack, *node), "observation": observed, "management_scope": "observed"})
}
