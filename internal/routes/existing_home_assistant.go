package routes

import (
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// What a person can do next with one existing installation. None of them is a
// promise that it can be adopted: that is decided by the draft of the exact
// installation (adoption-draft) and by the person.
const (
	existingNextReview        = "review"
	existingNextFinishHomelab = "finish_homelab"
	existingNextCreateHomelab = "create_homelab"
)

// existingInstallation is one Home Assistant the Guard inventory of an own
// server names, also when that server belongs to no homelab yet.
type existingInstallation struct {
	DetectedExistingApp
	ServerName string `json:"server_name"`
	StackID    string `json:"kit_deployment_id,omitempty"`
	NextStep   string `json:"next_step"`
}

type existingInstallations struct {
	Items            []existingInstallation `json:"items"`
	Servers          int                    `json:"servers"`
	ConnectedServers int                    `json:"connected_servers"`
	// SearchedServers tells "nothing was found" from "nobody looked yet": only
	// when it equals Servers does an empty list mean that none runs there. A
	// server counts only when its entries were read from that finished search.
	SearchedServers int `json:"searched_servers"`
	// MovesState tells "no move" from "the moves could not be read".
	MovesState string              `json:"moves_state"`
	Moves      []homeAssistantMove `json:"moves"`
}

// listExistingHomeAssistant reads what is already recorded. It asks no server
// for its installations and selects nothing for the person. Only the two
// systems of an own move are observed, without changing them.
func (h *serviceRuntimeHandlers) listExistingHomeAssistant(e *httpx.Event) error {
	owner, _, ok := authenticatedUser(e)
	if !ok {
		return httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.services.adoption")
	if err != nil {
		return err
	}
	if err := checkCreationScope(e, tenant, owner); err != nil {
		return err
	}
	ctx := e.Request.Context()
	servers, err := h.servers.ListServerRuntimesByTenant(ctx, tenant, "")
	if err != nil {
		httpx.RecordDependencyFailure(e, "existing_home_assistant.servers", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
	}
	stacks, err := h.stacks.ListStacksByTenant(ctx, tenant)
	if err != nil {
		httpx.RecordDependencyFailure(e, "existing_home_assistant.stacks", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service authorization is unavailable", nil)
	}
	owned := make(map[string]controlplane.Stack, len(stacks))
	for _, stack := range stacks {
		if stack.OwnerSubjectID == owner {
			owned[stack.ID] = stack
		}
	}
	names := ownServerNames(servers, owner)
	result := existingInstallations{Items: []existingInstallation{}}
	for _, server := range servers {
		if server.OwnerSubjectID != owner || controlplane.ServerHiddenFromCurrentInventory(server) {
			continue
		}
		stack, inStack := owned[strings.TrimSpace(server.StackID)]
		if strings.TrimSpace(server.StackID) != "" && !inStack {
			continue
		}
		result.Servers++
		found, err := detectExistingServerApps(ctx, h.servers, h.store, tenant, owner, server.ID)
		if err != nil {
			httpx.RecordDependencyFailure(e, "existing_home_assistant.inventory", err)
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
		}
		if serverConnected(server) {
			result.ConnectedServers++
		}
		if found.Searched {
			result.SearchedServers++
		}
		next := existingNextCreateHomelab
		if inStack {
			next = existingNextReview
			if stack.StackKitInstanceID == "" {
				next = existingNextFinishHomelab
			}
		}
		for _, app := range found.Apps {
			if app.AppID != homeAssistantAppID {
				continue
			}
			result.Items = append(result.Items, existingInstallation{
				DetectedExistingApp: app, ServerName: firstNonEmptyString(names[server.ID], server.ID),
				StackID: strings.TrimSpace(server.StackID), NextStep: next,
			})
		}
	}
	result.MovesState, result.Moves = movesRead, []homeAssistantMove{}
	if h.moves != nil {
		moves, err := h.moves.moves(ctx, tenant, owner)
		if err != nil {
			httpx.RecordDependencyFailure(e, "existing_home_assistant.moves", err)
			result.MovesState = movesUnavailable
		} else {
			result.Moves = moves
		}
	}
	return httpx.Success(e, http.StatusOK, result)
}
