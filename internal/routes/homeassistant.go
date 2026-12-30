package routes

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/internal/homeassistant"
	ksapi "github.com/kombifyio/homelab/pkg/api"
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
		return homeAssistantProbeRequest{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid Home Assistant probe request", nil)
	}
	return req, nil
}

func (h registryRouteHandlers) resolveHomeAssistantProbeToken(e *httpx.Event, tenant, owner string, req *homeAssistantProbeRequest) (func(), error) {
	if strings.TrimSpace(req.TokenWalletItemID) != "" {
		if req.Token != "" {
			return nil, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Name a Wallet item or a token, not both", nil)
		}
		token, err := h.wallet.Token(e.Request.Context(), tenant, owner, req.TokenWalletItemID, req.URL)
		if err != nil {
			if err = writeWalletReferenceDenial(e, err); err == nil {
				err = httpx.ErrResponseWritten
			}
			return nil, err
		}
		req.Token = token
		return func() { req.Token = "" }, nil
	}
	return func() {}, nil
}

// probeHomeAssistantEndpoint answers a refusal itself and then returns an error,
// so a caller never goes on without a client.
func (h registryRouteHandlers) probeHomeAssistantEndpoint(e *httpx.Event, tenant, owner string, req *homeAssistantProbeRequest) (*homeassistant.Client, homeassistant.Observation, error) {
	if !h.allowLocalHomeAssistant {
		return nil, homeassistant.Observation{}, httpx.Reject(e, http.StatusServiceUnavailable, "lan_executor_unavailable", "Home Assistant requires an authorized local executor", nil)
	}
	cleanup, err := h.resolveHomeAssistantProbeToken(e, tenant, owner, req)
	if err != nil {
		return nil, homeassistant.Observation{}, err
	}
	defer cleanup()
	client, err := homeassistant.NewLocalClient(e.Request.Context(), req.URL, req.Token)
	if err != nil {
		return nil, homeassistant.Observation{}, httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, err.Error(), nil)
	}
	observed, err := client.ProbeCapabilities(e.Request.Context())
	if err != nil {
		client.Close()
		return nil, homeassistant.Observation{}, httpx.Reject(e, http.StatusBadGateway, "home_assistant_probe_failed", err.Error(), nil)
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
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NewInternalServerError("Failed to read existing Home Assistant link", nil)
	}
	if err == nil && (!linkedHomeAssistant(*existing) || deviatesFromHomeAssistantLink(*existing, req.URL, req.InstallationMethod)) {
		// Neither answer depends on who answers at the address.
		return answerExistingHomeAssistant(e, *existing, *stack, *node, req.URL, req.InstallationMethod, homeassistant.Observation{}, "")
	}
	probe := homeAssistantProbeRequest{URL: req.URL, Token: req.Token, TokenWalletItemID: req.TokenWalletItemID}
	client, observed, err := h.probeHomeAssistantEndpoint(e, tenant, owner, &probe)
	if err != nil {
		return err
	}
	defer client.Close()
	if observed.RequireSupportedVersion() != nil {
		return refuseHomeAssistantLink(e, homeAssistantVersionUnsupported)
	}
	installation, err := client.InstallationID(ctx)
	if err != nil {
		return httpx.Error(e, http.StatusBadGateway, "home_assistant_probe_failed", err.Error(), nil)
	}
	if existing != nil {
		return answerExistingHomeAssistant(e, *existing, *stack, *node, req.URL, req.InstallationMethod, observed, installation)
	}
	if contradictsInstallationMethod(observed, req.InstallationMethod) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This Home Assistant is not installed the way you chose. Nothing was linked.", map[string]any{"reason_code": "home_assistant_type_conflict"})
	}
	service, err := h.registryStore.RecordService(ctx, controlplane.Service{
		ID: id, TenantID: tenant, InstanceID: stack.InstanceID, StackID: stack.ID, NodeID: node.ID, ServiceKey: "home-assistant", Name: "home-assistant", Status: registryObservedState, Source: serviceregistry.SourceObserved, ManagementState: registryObservedState, URL: client.Endpoint(),
		Metadata: map[string]any{"display_name": "Home Assistant", "type": "smart-home", "platform": "home-assistant", "installation_method": req.InstallationMethod, "installation_method_source": "user-declared", "installation_type": detectedUnknown, "instance_origin": "existing", "configuration_policy": "preserve-user-changes", homeAssistantLinkKey: observed, homeAssistantInstallationKey: installation},
	}, false)
	if errors.Is(err, controlplane.ErrConflict) {
		// Someone linked or reported it while this call was probing.
		if existing, err = h.registryStore.GetService(ctx, tenant, id); err == nil {
			return answerExistingHomeAssistant(e, *existing, *stack, *node, req.URL, req.InstallationMethod, observed, installation)
		}
	}
	if err != nil {
		return httpx.NewInternalServerError("Failed to record Home Assistant link", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"service": serviceRegistryRecordFromStore(*service, *stack, *node), "observation": observed, "installation_type": detectedUnknown, "management_scope": "observed"})
}

// contradictsInstallationMethod compares the declared type with what the
// instance loads: hassio runs exactly where a Supervisor manages Home Assistant.
// Agreement proves no type: a Supervised installation also has a Supervisor, and
// Home Assistant Core has none like a container. So a link that is not refused
// keeps the type unknown. An instance that names no component contradicts nothing.
func contradictsInstallationMethod(observed homeassistant.Observation, method string) bool {
	return len(observed.Components) > 0 && slices.Contains(observed.Components, "hassio") != (method == "haos")
}

// homeAssistantLinkKey marks a registry row that importHomeAssistant recorded.
const homeAssistantLinkKey = "home_assistant_observation"

// homeAssistantInstallationKey keeps which installation was linked, "" where it did
// not say so.
const homeAssistantInstallationKey = "home_assistant_installation"

const (
	homeAssistantLinkConflict       = "home_assistant_link_conflict"
	homeAssistantInstanceChanged    = "home_assistant_instance_changed"
	homeAssistantIdentityUnproven   = "home_assistant_identity_unproven"
	homeAssistantVersionUnsupported = homeassistant.ReasonVersionUnsupported
)

var homeAssistantVersionUnsupportedMessage = homeassistant.UnsupportedVersionMessage

// refuseHomeAssistantLink says why nothing was changed.
func refuseHomeAssistantLink(e *httpx.Event, reason string) error {
	message := map[string]string{
		homeAssistantLinkConflict:       "This server is already linked to a Home Assistant with another address or installation method. Detach that link first.",
		homeAssistantInstanceChanged:    "Another Home Assistant answers at this address than the one that was linked. Nothing was changed. Detach the link first if you replaced it.",
		homeAssistantIdentityUnproven:   "It is not proven that the linked Home Assistant answers at this address. Nothing was changed. Detach the link before you link it again.",
		homeAssistantVersionUnsupported: homeAssistantVersionUnsupportedMessage,
	}[reason]
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, message, map[string]any{"reason_code": reason})
}

func deviatesFromHomeAssistantLink(existing controlplane.Service, url, method string) bool {
	return !homeassistant.SameEndpoint(existing.URL, url) || existing.Metadata["installation_method"] != method
}

// answerExistingHomeAssistant answers a repeated link with the row that exists,
// once the instance that answers now proves to be the one that was linked and
// runs a supported version. A reported or managed service is no link, so nothing
// is compared.
func answerExistingHomeAssistant(e *httpx.Event, existing controlplane.Service, stack controlplane.Stack, node controlplane.Node, url, method string, observed homeassistant.Observation, now string) error {
	answer := map[string]any{"service": serviceRegistryRecordFromStore(existing, stack, node), "existing": true}
	if !linkedHomeAssistant(existing) {
		return httpx.Success(e, http.StatusOK, answer)
	}
	if deviatesFromHomeAssistantLink(existing, url, method) {
		return refuseHomeAssistantLink(e, homeAssistantLinkConflict)
	}
	linked, _ := existing.Metadata[homeAssistantInstallationKey].(string)
	switch {
	case linked == "" || now == "":
		return refuseHomeAssistantLink(e, homeAssistantIdentityUnproven)
	case linked != now:
		return refuseHomeAssistantLink(e, homeAssistantInstanceChanged)
	}
	answer["observation"], answer["installation_type"] = observed, detectedUnknown
	return httpx.Success(e, http.StatusOK, answer)
}

func linkedHomeAssistant(service controlplane.Service) bool {
	return service.Metadata[homeAssistantLinkKey] != nil
}

// detachHomeAssistant removes the record importHomeAssistant made and nothing
// else. It never contacts the instance. No credential was stored with the link,
// so none remains. A row a server reported or kombify manages is refused.
func (h registryRouteHandlers) detachHomeAssistant(e *httpx.Event) error {
	owner, err := requireAuth(e)
	if err != nil {
		return err
	}
	tenant, err := h.requireRegistryMutationTenant(e, owner, "homelab.registry.services.detach")
	if err != nil {
		return err
	}
	var req struct {
		StackID  string `json:"stack_id"`
		ServerID string `json:"server_id"`
	}
	if !decodeOneDocument(e, &req) {
		return httpx.BadRequest(e, "Name the stack and the server of the link", nil)
	}
	stack, node, ok, err := h.ownedRegistryNode(e, tenant, owner, req.StackID, req.ServerID)
	if err != nil || !ok {
		return err
	}
	id := runtimeidentity.ServiceID(stack.ID, node.ID, "home-assistant", "default")
	err = h.registryStore.DeleteRecordedService(e.Request.Context(), tenant, id, homeAssistantLinkKey)
	if errors.Is(err, controlplane.ErrConflict) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This Home Assistant is not a read-only link", map[string]any{"reason_code": "home_assistant_not_a_link"})
	}
	if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NewInternalServerError("Failed to detach the Home Assistant link", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"service_id": id, "linked": false, "removed": err == nil})
}
