package routes

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/trust"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/nodehandoff"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// BindingRepairMinter issues the one-time install command that pairs one
// existing server again. The token is returned to the caller once.
type BindingRepairMinter interface {
	MintServerRePair(ctx context.Context, tenantID, userID string, server controlplane.ServerRuntime) (token string, expiresAt time.Time, err error)
	// CanPair reports what would refuse MintServerRePair before it mints, so a
	// caller that gets no token is not sent to a page that refuses the person.
	CanPair(ctx context.Context, tenantID, userID string, server controlplane.ServerRuntime) error
}

// ErrBindingRepairStackMissing is returned when the server names a stack this
// owner cannot pair against.
var ErrBindingRepairStackMissing = errors.New("binding repair stack missing")

type bindingRepairAuthority struct {
	stores trust.RouteStores
}

// NewBindingRepairAuthority returns the minter, or nil when the stack or
// worker store is not wired.
func NewBindingRepairAuthority(stores trust.RouteStores) BindingRepairMinter {
	if stores.Stacks == nil || stores.Workers == nil {
		return nil
	}
	return bindingRepairAuthority{stores: stores}
}

// repairStack loads the stack the server pairs against; nil when it names none.
func (a bindingRepairAuthority) repairStack(ctx context.Context, tenantID, userID string, server controlplane.ServerRuntime) (*controlplane.Stack, error) {
	stackID := strings.TrimSpace(server.StackID)
	if stackID == "" {
		return nil, nil
	}
	loaded, err := a.stores.Stacks.GetStack(ctx, tenantID, stackID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return nil, ErrBindingRepairStackMissing
		}
		return nil, err
	}
	if loaded == nil || strings.TrimSpace(loaded.OwnerSubjectID) != strings.TrimSpace(userID) {
		return nil, ErrBindingRepairStackMissing
	}
	return loaded, nil
}

func (a bindingRepairAuthority) CanPair(ctx context.Context, tenantID, userID string, server controlplane.ServerRuntime) error {
	_, err := a.repairStack(ctx, tenantID, userID, server)
	return err
}

func (a bindingRepairAuthority) MintServerRePair(ctx context.Context, tenantID, userID string, server controlplane.ServerRuntime) (string, time.Time, error) {
	stack, err := a.repairStack(ctx, tenantID, userID, server)
	if err != nil {
		return "", time.Time{}, err
	}
	role := strings.TrimSpace(stringFromAnyMap(server.Metadata, nodehandoff.KeyServerNodeRole))
	if role == "" {
		role = "foundation"
	} else {
		role = nodehandoff.NormalizeNodeRole(role)
	}
	var services []string
	if server.Metadata != nil {
		services = nodehandoff.ServiceKeysFromAny(server.Metadata[nodehandoff.KeyRequestedServices])
	}
	req := trust.WithPlannedServer(trust.PairingTokenParams{
		ServerProvisioningMode: "install-command",
		EnvironmentClass:       bindingRepairEnvironment(server),
		NodeRole:               role,
		StackKit:               stringFromAnyMap(server.Metadata, "stackkit"),
		Services:               services,
	}, server.ID)
	minted, err := trust.MintStackPairingToken(ctx, a.stores, tenantID, userID, stack, req)
	if err != nil || minted.Token == "" {
		if err == nil {
			err = errors.New("pairing token was not issued")
		}
		return "", time.Time{}, err
	}
	return minted.Token, minted.ExpiresAt, nil
}

func bindingRepairEnvironment(server controlplane.ServerRuntime) string {
	switch serverregistry.NormalizeRuntimeTarget(server.RuntimeTarget).EnvironmentClass {
	case serverregistry.EnvironmentLocal:
		return string(serverregistry.EnvironmentLocal)
	case serverregistry.EnvironmentCloud:
		return string(serverregistry.EnvironmentCloud)
	default:
		return ""
	}
}

// bindingRepairAgentGuidance is the answer to an agent, which gets no token.
const bindingRepairAgentGuidance = "No pairing command was prepared. The person opens this server on the Homelab Dashboard with their own " +
	"sign-in, chooses \"Re-pair this server\" and runs the command shown there on the server."

func (h serverRuntimeHandlers) bindingRepairPair(e *httpx.Event) error {
	e.Response.Header().Set("Cache-Control", "private, no-store")
	server, err := h.ownedServer(e, "homelab.servers.binding-repair")
	if err != nil || server == nil {
		return err
	}
	if h.bindingRepair == nil || strings.TrimSpace(server.WorkerID) == "" || h.workers == nil {
		return bindingRepairNotRequired(e)
	}
	worker, err := h.workers.GetWorker(e.Request.Context(), server.TenantID, strings.TrimSpace(server.WorkerID))
	if err != nil || worker == nil {
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Server inventory is unavailable", nil)
		}
		return bindingRepairNotRequired(e)
	}
	capabilities := serverCapabilitiesFromWorker(*worker)
	if capabilities == nil || capabilities.BindingRepair == nil || !capabilities.BindingRepair.Required {
		return bindingRepairNotRequired(e)
	}
	// The token enrols a host as this server, so an agent gets the person's
	// route instead, and nothing is minted that nobody could read. It meets
	// the refusals the person would meet there first.
	if trust.PairingTokenWithheld(e.Request.Context()) {
		if err := h.bindingRepair.CanPair(e.Request.Context(), server.TenantID, server.OwnerSubjectID, *server); err != nil {
			return bindingRepairRefused(e, server.ID, err)
		}
		return httpx.Success(e, http.StatusOK, map[string]any{
			"server_id":   server.ID,
			"reason_code": capabilities.BindingRepair.Code,
			"guidance":    bindingRepairAgentGuidance,
		})
	}
	token, expiresAt, err := h.bindingRepair.MintServerRePair(e.Request.Context(), server.TenantID, server.OwnerSubjectID, *server)
	if err != nil {
		return bindingRepairRefused(e, server.ID, err)
	}
	return httpx.Success(e, http.StatusCreated, map[string]any{
		"token":      token,
		"expires_at": expiresAt,
	})
}

func bindingRepairRefused(e *httpx.Event, serverID string, err error) error {
	if errors.Is(err, ErrBindingRepairStackMissing) {
		return httpx.NotFound(e, "Stack not found")
	}
	slog.Warn("server_binding_repair_mint_failed", "server_id", serverID, "error", err.Error())
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "A pairing command could not be prepared", nil)
}

func bindingRepairNotRequired(e *httpx.Event) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This server does not need to be paired again", map[string]any{
		"reason_code": "binding_repair_not_required",
	})
}
