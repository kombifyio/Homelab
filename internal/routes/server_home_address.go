package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/pkg/agentcontrol"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifyme"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// The home's own kombify.me address, for a Homelab that has no kombify account
// to register one with. StackKits on the server owns the registration; these
// routes only start its typed steps and pass on the closed answer. The owner
// proves the e-mail address with one click in a mail before the home is set up,
// because its sign-in is bound to that address.

const (
	homeAddressActionRequest  = "request"
	homeAddressActionOpen     = "open"
	homeAddressActionWithdraw = "withdraw"
	homeAddressActionHomeOnly = "home_only"

	// homeAddressInUse refuses to give back an address the homelab on this
	// server still answers at.
	homeAddressInUse = "address_in_use"
	// homeAddressNotSetUp refuses to open an address before the homelab on
	// this server answers at it.
	homeAddressNotSetUp = "home_not_installed"
	// homeAddressNotPending refuses home_only when the stack is no longer
	// awaiting initial post-boot kombify.me confirmation.
	homeAddressNotPending = "home_address_not_pending"
)

// HomeAddressSteps runs one step on a node's agent (jobs.HomeAddressDispatcher).
type HomeAddressSteps interface {
	Request(ctx context.Context, target jobs.HostOperationTarget, email, name, language string) (stackkitcommand.HomeAddress, error)
	Status(ctx context.Context, target jobs.HostOperationTarget) (stackkitcommand.HomeAddress, error)
	Open(ctx context.Context, target jobs.HostOperationTarget) (stackkitcommand.HomeAddress, error)
	Withdraw(ctx context.Context, target jobs.HostOperationTarget) (stackkitcommand.HomeAddress, error)
}

var _ HomeAddressSteps = (*jobs.HomeAddressDispatcher)(nil)

// ServerHomeAddressRouteConfig wires GET and POST
// /api/v1/servers/{serverId}/home-address. While it is nil the routes are absent.
type ServerHomeAddressRouteConfig struct {
	Steps HomeAddressSteps
	// Workers reads the capabilities the server's agent advertised.
	Workers controlplane.WorkerStore
	// Stacks tells which address the homelab on the server was set up with.
	Stacks DriveStackReader
	// PendingHomeOnly switches a Proxmox VE guest founding stack awaiting its
	// kombify.me confirmation to home-only (lab.home) when the owner chooses it.
	PendingHomeOnly func(ctx context.Context, tenantID, ownerID, stackID string) error
	// RecordPendingEmail records an owner-approved e-mail address requested on
	// the guest while awaiting pending home-address confirmation.
	RecordPendingEmail func(ctx context.Context, tenantID, ownerID, stackID, email string) error
}

type serverHomeAddressResponse struct {
	ServerID string `json:"server_id"`
	// Support is available, update_required, offline or not_applicable.
	Support string `json:"support"`
	State   string `json:"state,omitempty"`
	Reason  string `json:"reason_code,omitempty"`
	Address string `json:"address,omitempty"`
	// Email is where the mail went, KeyLabel the name the mail gives the home.
	Email    string `json:"email,omitempty"`
	KeyLabel string `json:"key_label,omitempty"`
}

type serverHomeAddressRequest struct {
	Action        string `json:"action"`
	OwnerApproved bool   `json:"owner_approved"`
	Email         string `json:"email,omitempty"`
	HomelabName   string `json:"homelab_name,omitempty"`
	// Language is the confirmation mail's, one of the seven kombify languages.
	Language string `json:"language,omitempty"`
}

// homeAddressSupport reuses the drives' answer to "can this server be changed
// now": the same agent, the same heartbeat, another capability.
func (h serverRuntimeHandlers) homeAddressSupport(ctx context.Context, server controlplane.ServerRuntime) (string, error) {
	if kombifyme.InstallZoneRegistrationAvailable() {
		// In kombify Cloud only a home that enrolled its address under the
		// person's account has one of its own.
		stack, err := h.homeAddressStack(ctx, server)
		if err != nil {
			return "", err
		}
		if stack == nil {
			return driveSupportNotApplicable, nil
		}
		if _, own := meenrollment.FromStackConfig(stack.Config); !own {
			return driveSupportNotApplicable, nil
		}
	}
	return h.agentCommandSupport(ctx, server, h.homeAddress.Workers, stackkitcommand.HomeAddressCapability)
}

func (h serverRuntimeHandlers) serverHomeAddress(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.read")
	if err != nil || server == nil {
		return err
	}
	ctx := e.Request.Context()
	support, err := h.homeAddressSupport(ctx, *server)
	if err != nil {
		return writeHomeAddressUnavailable(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	if support != driveSupportAvailable {
		return httpx.Success(e, http.StatusOK, serverHomeAddressResponse{ServerID: server.ID, Support: support})
	}
	_ = httpx.ExtendWriteDeadline(e.Response, jobs.HomeAddressCommandTimeout)
	answer, err := h.homeAddress.Steps.Status(ctx, driveTarget(*server))
	if err != nil {
		return writeHomeAddressError(e, err)
	}
	return httpx.Success(e, http.StatusOK, homeAddressResponse(server.ID, answer))
}

// serverHomeAddressAction asks for, opens or gives back the home's address. It
// is the person's own decision: an agent acting for them, a delegated token or
// a bearer token is refused, whatever its approval field says.
func (h serverRuntimeHandlers) serverHomeAddressAction(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.home-address.operate")
	if err != nil || server == nil {
		return err
	}
	ownerID, _, _ := authenticatedUser(e)
	ctx := e.Request.Context()
	if !agentActionsSwitchAdmitted(e, *server, ownerID, false) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The home's public address is the owner's own decision", map[string]any{inventoryReasonCodeField: terminalReasonOwnerSessionRequired})
	}
	if err := authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, inventoryScope{tenantID: server.TenantID, ownerID: ownerID}, server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	var request serverHomeAddressRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 2048))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return httpx.BadRequest(e, "Invalid address request", nil)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return httpx.BadRequest(e, "An address request must contain one JSON object", nil)
	}
	if !request.OwnerApproved {
		return httpx.BadRequest(e, "The home's address changes only with the owner's approval", nil)
	}
	email := strings.ToLower(strings.TrimSpace(request.Email))
	if request.Action == homeAddressActionRequest {
		if !stackkitcommand.ValidOwnerEmail(email) {
			return httpx.BadRequest(e, "Enter an e-mail address", map[string]any{inventoryReasonCodeField: "email_invalid"})
		}
		if request.Language != "" && !stackkitcommand.ValidHomeAddressLanguage(request.Language) {
			return httpx.BadRequest(e, "Unknown language", nil)
		}
	} else if email != "" || request.HomelabName != "" || request.Language != "" {
		return httpx.BadRequest(e, "Only a new request names an e-mail address", nil)
	}
	support, err := h.homeAddressSupport(ctx, *server)
	if err != nil {
		return writeHomeAddressUnavailable(e, err)
	}
	if support == driveSupportAvailable && request.Action == homeAddressActionRequest && kombifyme.InstallZoneRegistrationAvailable() {
		// The account confirmed the address; no mail is needed or sent.
		support = driveSupportNotApplicable
	}
	if support != driveSupportAvailable {
		return writeHomeAddressConflict(e, support)
	}
	_ = httpx.ExtendWriteDeadline(e.Response, 2*jobs.HomeAddressCommandTimeout)
	target := driveTarget(*server)
	var answer stackkitcommand.HomeAddress
	switch request.Action {
	case homeAddressActionRequest:
		answer, err = h.homeAddress.Steps.Request(ctx, target, email, jobs.HomeAddressName(request.HomelabName), request.Language)
		if err == nil && h.homeAddress.RecordPendingEmail != nil && strings.TrimSpace(server.StackID) != "" {
			if recErr := h.homeAddress.RecordPendingEmail(ctx, server.TenantID, ownerID, server.StackID, email); recErr != nil {
				slog.WarnContext(ctx, "server_home_address_record_pending_email_failed", "server_id", server.ID, "stack_id", server.StackID, "error", recErr)
			}
		}
	case homeAddressActionOpen, homeAddressActionWithdraw:
		// Both are decided by the address this homelab was set up with, never
		// by what a browser says.
		var current stackkitcommand.HomeAddress
		if current, err = h.homeAddress.Steps.Status(ctx, target); err != nil {
			break
		}
		var served string
		if served, err = h.homeAddressOfStack(ctx, *server); err != nil {
			return writeHomeAddressUnavailable(e, err)
		}
		inUse := current.Domain != "" && strings.EqualFold(served, current.Domain)
		switch {
		case request.Action == homeAddressActionOpen && !inUse:
			return writeHomeAddressConflict(e, homeAddressNotSetUp)
		case request.Action == homeAddressActionOpen:
			answer, err = h.homeAddress.Steps.Open(ctx, target)
		case inUse:
			return writeHomeAddressConflict(e, homeAddressInUse)
		default:
			answer, err = h.homeAddress.Steps.Withdraw(ctx, target)
		}
	case homeAddressActionHomeOnly:
		if h.homeAddress.PendingHomeOnly == nil || strings.TrimSpace(server.StackID) == "" {
			return writeHomeAddressConflict(e, driveSupportNotApplicable)
		}
		// Atomically verify pending state (sh.kombify.me placeholder) and
		// switch the stack to home-only under its stack lock FIRST, before
		// touching the guest's address registration.
		if switchErr := h.homeAddress.PendingHomeOnly(ctx, server.TenantID, ownerID, server.StackID); switchErr != nil {
			if errors.Is(switchErr, controlplane.ErrConflict) {
				return writeHomeAddressConflict(e, homeAddressNotPending)
			}
			if errors.Is(switchErr, controlplane.ErrNotFound) {
				return writeHomeAddressConflict(e, driveSupportNotApplicable)
			}
			return writeHomeAddressUnavailable(e, switchErr)
		}
		// Only after the pending stack has been switched to home-only,
		// best-effort withdraw any unconfirmed address request on the guest.
		if current, statusErr := h.homeAddress.Steps.Status(ctx, target); statusErr == nil && current.State != "" && current.State != stackkitcommand.HomeAddressNone {
			_, _ = h.homeAddress.Steps.Withdraw(ctx, target)
		}
		answer = stackkitcommand.HomeAddress{State: stackkitcommand.HomeAddressNone}
	default:
		return httpx.BadRequest(e, "Unknown address action", nil)
	}
	if err != nil {
		return writeHomeAddressError(e, err)
	}
	slog.InfoContext(ctx, "server_home_address_changed", "server_id", server.ID, "action", request.Action, "state", answer.State, "reason_code", answer.Reason)
	return httpx.Success(e, http.StatusOK, homeAddressResponse(server.ID, answer))
}

// homeAddressOfStack is the address the homelab on this server was set up
// with, or "" without one.
func (h serverRuntimeHandlers) homeAddressOfStack(ctx context.Context, server controlplane.ServerRuntime) (string, error) {
	stack, err := h.homeAddressStack(ctx, server)
	if err != nil || stack == nil {
		return "", err
	}
	return jobs.StackDomainBase(stack.Config), nil
}

// homeAddressStack is the homelab on this server, or nil without one.
func (h serverRuntimeHandlers) homeAddressStack(ctx context.Context, server controlplane.ServerRuntime) (*controlplane.Stack, error) {
	if strings.TrimSpace(server.StackID) == "" || h.homeAddress.Stacks == nil {
		return nil, nil
	}
	stack, err := h.homeAddress.Stacks.GetStack(ctx, server.TenantID, server.StackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	return stack, err
}

func homeAddressResponse(serverID string, answer stackkitcommand.HomeAddress) serverHomeAddressResponse {
	return serverHomeAddressResponse{
		ServerID: serverID, Support: driveSupportAvailable, State: answer.State, Reason: answer.Reason,
		Address: answer.Domain, Email: answer.Email, KeyLabel: answer.KeyLabel,
	}
}

func writeHomeAddressUnavailable(e *httpx.Event, err error) error {
	httpx.RecordDependencyFailure(e, "servers.home_address", err)
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The home's address is unavailable", map[string]any{inventoryReasonCodeField: "home_address_unavailable"})
}

func writeHomeAddressConflict(e *httpx.Event, reason string) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The home's address cannot be changed like this now", map[string]any{inventoryReasonCodeField: reason})
}

func writeHomeAddressError(e *httpx.Event, err error) error {
	var missing *agentcontrol.MissingCapabilityError
	switch {
	case errors.As(err, &missing):
		return writeHomeAddressConflict(e, driveSupportUpdateRequired)
	case errors.Is(err, context.DeadlineExceeded):
		return httpx.Error(e, http.StatusGatewayTimeout, ksapi.ErrCodeUnavailable, "The server did not answer in time", map[string]any{inventoryReasonCodeField: "server_timeout"})
	default:
		return writeHomeAddressUnavailable(e, err)
	}
}

// NewWizardHomeAddress reads a home's confirmed address for the founding run.
// It returns nil without a command channel, which refuses such a run.
func NewWizardHomeAddress(servers serverRuntimeReader, steps *jobs.HomeAddressDispatcher) stacks.WizardHomeAddress {
	if servers == nil || steps == nil {
		return nil
	}
	return wizardHomeAddress{servers: servers, steps: steps}
}

type serverRuntimeReader interface {
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}

type wizardHomeAddress struct {
	servers serverRuntimeReader
	steps   HomeAddressSteps
}

func (a wizardHomeAddress) Confirmed(ctx context.Context, tenantID, ownerID, serverID string) (string, string, error) {
	server, err := a.servers.GetServerRuntime(ctx, tenantID, serverID)
	if err != nil {
		return "", "", err
	}
	if server.TenantID != tenantID || !serverRuntimeOwnedBy(*server, ownerID) {
		return "", "", controlplane.ErrNotFound
	}
	answer, err := a.steps.Status(ctx, driveTarget(*server))
	return answer.Domain, answer.Email, err
}
