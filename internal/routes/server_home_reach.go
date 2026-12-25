package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/kombifywallet"
	"github.com/kombifyio/homelab/pkg/meenrollment"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/serverregistry"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

// Where a home that already runs is reached: only at home, or also on the go at
// its own kombify.me address. StackKits on the server does the change in one
// job; these routes say where the home stands and start it.

const (
	homeReachConfirmedByAccount = "account"
	homeReachConfirmedByMail    = "mail"

	homeReachRunning = "home_reach_running"
	homeReachAlready = "home_reach_unchanged"
	homeReachBusy    = "home_busy"
	// homeReachUnconfirmed asks for the click in the mail first.
	homeReachUnconfirmed = "home_address_unconfirmed"

	homeReachAddressBudget = 90 * time.Second
	// homeReachNews is how long a finished change is told: its certificate
	// takes a few minutes, and after that the home simply is where it is.
	homeReachNews = time.Hour
)

// HomeReachChanger starts and reads the change (orchestrator.Orchestrator).
type HomeReachChanger interface {
	StartHomeReachChange(ctx context.Context, change orchestrator.HomeReachChange) (string, error)
	LastHomeReachChange(ctx context.Context, stack *controlplane.Stack) (*controlplane.HomeReachChange, error)
}

// ServerHomeReachRouteConfig wires GET and POST
// /api/v1/servers/{serverId}/home-reach. While it is nil the routes are absent.
type ServerHomeReachRouteConfig struct {
	Changes HomeReachChanger
	Workers controlplane.WorkerStore
	Stacks  DriveStackReader
	// Routing tells of an own domain connected to the home. Every rollout
	// applies it, so such a home is not switched here.
	Routing stackrouting.Store
	// Enrollment gives a home its address under the person's kombify account.
	// Nil on a Homelab without kombify Cloud: there the owner confirms it with a
	// click in a mail and Address reads the answer from the server.
	Enrollment stacks.WizardAddressEnrollment
	Address    HomeAddressSteps
	// CanSave refuses early when the registration cannot reach the server
	// through the owner's Wallet.
	CanSave func(ctx context.Context, ownerID string) error
}

type serverHomeReachResponse struct {
	ServerID string `json:"server_id"`
	// Support is available, update_required, offline or not_applicable.
	Support string `json:"support"`
	// Reach is home or away.
	Reach   string `json:"reach,omitempty"`
	Address string `json:"address,omitempty"`
	// ConfirmedBy is account or mail: how the owner confirms the address.
	ConfirmedBy string `json:"confirmed_by,omitempty"`
	// Change is the last change while it is news: running, not finished, or done
	// a moment ago.
	Change *homeReachChange `json:"change,omitempty"`
}

// homeReachChange is the last change of the home, running or ended.
type homeReachChange struct {
	JobID  string `json:"job_id"`
	Target string `json:"target"`
	// State is running, done, not_changed, unfinished or way_in_missing.
	State  string `json:"state"`
	Reason string `json:"reason_code,omitempty"`
	// GivesUp says that this change takes an earlier one back. It can only be
	// finished; there is nothing to go back to from it.
	GivesUp bool `json:"gives_up,omitempty"`
}

type serverHomeReachRequest struct {
	Target        string `json:"target"`
	GiveUp        bool   `json:"give_up,omitempty"`
	OwnerApproved bool   `json:"owner_approved"`
	// AddressEnrollment is the enrollment the person's client confirmed at
	// kombify Me with the proof of the answer before.
	AddressEnrollment *homeReachEnrollment `json:"address_enrollment,omitempty"`
	// Email is the address the mail was confirmed with.
	Email string `json:"email,omitempty"`
}

type homeReachEnrollment struct {
	ID  string `json:"id,omitempty"`
	Ref string `json:"ref"`
}

// homeReachView is where one home stands, with its stack and its last change.
func (h serverRuntimeHandlers) homeReachView(ctx context.Context, server controlplane.ServerRuntime) (serverHomeReachResponse, *controlplane.Stack, *controlplane.HomeReachChange, error) {
	none := serverHomeReachResponse{ServerID: server.ID, Support: driveSupportNotApplicable}
	stack, err := h.homeReachStack(ctx, server)
	if err != nil || stack == nil {
		return none, nil, nil, err
	}
	view := serverHomeReachResponse{ServerID: server.ID, Address: jobs.StackDomainBase(stack.Config), Reach: stackkitcommand.HomeReachAway}
	if stackkitcommand.HomeReachDomain(stackkitcommand.HomeReachHome, view.Address) {
		view.Reach = stackkitcommand.HomeReachHome
	}
	switch {
	case h.homeReach.Enrollment != nil:
		view.ConfirmedBy = homeReachConfirmedByAccount
	case h.homeReach.Address != nil:
		view.ConfirmedBy = homeReachConfirmedByMail
	default:
		// This Homelab gives no addresses, so there is nothing to switch to.
		return none, nil, nil, nil
	}
	last, err := h.homeReach.Changes.LastHomeReachChange(ctx, stack)
	if err != nil {
		return none, nil, nil, err
	}
	if last != nil && last.ServerID != "" && last.ServerID != server.ID {
		last = nil // It was on a server this home has left.
	}
	if last != nil && (last.State != stackkitcommand.HomeReachStateDone || h.now().Sub(last.EndedAt) <= homeReachNews) {
		view.Change = &homeReachChange{JobID: last.JobID, Target: last.Target, State: last.State, Reason: last.Reason, GivesUp: last.Target == last.From}
	}
	if view.Support, err = h.agentCommandSupport(ctx, server, h.homeReach.Workers, stackkitcommand.HomeReachCapability); err != nil {
		return none, nil, nil, err
	}
	if view.Support == driveSupportNotApplicable {
		if last == nil || !last.Open {
			return none, nil, nil, nil
		}
		// The server reports its home differently while the change is open. The
		// change checks the home itself before it does anything.
		view.Support = driveSupportAvailable
	}
	return view, stack, last, nil
}

// homeReachStack is the home on this server when its address can be switched: a
// Basement on this one server, reached only at home or at an address of its
// own, whose sign-in keeps its host when the address changes. While a change is
// open the home stays one, whatever else is true by now: only here can the
// change be finished or taken back.
func (h serverRuntimeHandlers) homeReachStack(ctx context.Context, server controlplane.ServerRuntime) (*controlplane.Stack, error) {
	if strings.TrimSpace(server.StackID) == "" {
		return nil, nil
	}
	stack, err := h.homeReach.Stacks.GetStack(ctx, server.TenantID, server.StackID)
	if errors.Is(err, controlplane.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	spec, _ := stack.Config["stack_spec_v2"].(map[string]any)
	kit, _ := spec["kit"].(map[string]any)
	slug, _ := kit["slug"].(string)
	domain := jobs.StackDomainBase(stack.Config)
	change, err := controlplane.HomeReachChangeOf(stack.Config)
	if err != nil {
		return nil, err
	}
	if stack.DeletedAt == nil && change != nil && change.Open && (change.ServerID == "" || change.ServerID == server.ID) {
		return stack, nil
	}
	if profile, _ := spec["dataProfile"].(string); profile == "full-local" {
		return nil, nil // Nothing of such a home ever leaves the home network.
	}
	if stack.DeletedAt != nil || jobs.NormalizeStackKitRef(slug) != specv2.KitSlugBasement ||
		!stackkitcommand.HomeReachDomain(stackkitcommand.HomeReachHome, domain) && jobs.OwnHomeAddress(stack.Config) == "" {
		return nil, nil
	}
	signIn, err := controlplane.CommittedSignInSpec(stack.Config)
	if err != nil {
		return nil, err
	}
	if len(signIn) == 0 {
		return nil, nil
	}
	servers, err := h.store.ListServerRuntimesByTenant(ctx, server.TenantID, stack.ID)
	if err != nil {
		return nil, err
	}
	for i := range servers {
		gone := servers[i].DesiredState == "absent" || servers[i].LifecycleState == string(serverregistry.LifecycleDecommissioned)
		if servers[i].ID != server.ID && !gone {
			return nil, nil
		}
	}
	if h.homeReach.Routing != nil {
		if _, err := h.homeReach.Routing.Get(ctx, server.TenantID, stack.ID); err == nil {
			return nil, nil
		} else if !errors.Is(err, stackrouting.ErrNotFound) {
			return nil, err
		}
	}
	return stack, nil
}

func (h serverRuntimeHandlers) serverHomeReach(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.read")
	if err != nil || server == nil {
		return err
	}
	view, _, _, err := h.homeReachView(e.Request.Context(), *server)
	if err != nil {
		return writeHomeAddressUnavailable(e, err)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, view)
}

// serverHomeReachChange starts the change. Like the address itself it is the
// person's own decision; no agent and no token takes it for them.
func (h serverRuntimeHandlers) serverHomeReachChange(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.home-reach.operate")
	if err != nil || server == nil {
		return err
	}
	ownerID, _, _ := authenticatedUser(e)
	ctx := e.Request.Context()
	if !agentActionsSwitchAdmitted(e, *server, ownerID, false) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Where the home is reached is the owner's own decision", map[string]any{inventoryReasonCodeField: terminalReasonOwnerSessionRequired})
	}
	if err := authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, inventoryScope{tenantID: server.TenantID, ownerID: ownerID}, server.ID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	var request serverHomeReachRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 2048))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return httpx.BadRequest(e, "Invalid home reach request", nil)
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return httpx.BadRequest(e, "A home reach request must contain one JSON object", nil)
	}
	away := request.Target == stackkitcommand.HomeReachAway
	if !away && request.Target != stackkitcommand.HomeReachHome {
		return httpx.BadRequest(e, "The home is reached at home or away", nil)
	}
	if !request.OwnerApproved {
		return httpx.BadRequest(e, "The home's address changes only with the owner's approval", nil)
	}
	view, stack, last, err := h.homeReachView(ctx, *server)
	if err != nil {
		return writeHomeAddressUnavailable(e, err)
	}
	// Where the home was before an open change is the way back: that takes the
	// change back, whether the request says so or not, and also when an earlier
	// try to go back did not finish.
	takesBack, open := last.TakesBack(request.Target), last != nil && last.Open
	switch {
	case view.Support != driveSupportAvailable:
		return writeHomeAddressConflict(e, view.Support)
	case view.Change != nil && view.Change.State == jobs.HomeReachStateRunning:
		return writeHomeAddressConflict(e, homeReachRunning)
	case !open && homeReachStackBusy(stack.Status):
		return writeHomeAddressConflict(e, homeReachBusy)
	case request.GiveUp && !takesBack, view.Reach == request.Target && !open:
		return writeHomeAddressConflict(e, homeReachAlready)
	}
	change := orchestrator.HomeReachChange{
		TenantID: server.TenantID, OwnerID: ownerID, StackID: stack.ID, ServerID: server.ID, AgentID: driveTarget(*server).AgentID,
		Target: request.Target, GiveUp: request.GiveUp,
	}
	if away && !takesBack {
		// A home that goes back to its address has it: its server holds the
		// registration, and kombify Me is not asked again.
		_ = httpx.ExtendWriteDeadline(e.Response, homeReachAddressBudget+jobs.HomeAddressCommandTimeout)
		if h.homeReach.Enrollment != nil {
			if change.Enrollment, err = h.enrolledHomeAddress(e, stack, request.AddressEnrollment); change.Enrollment == nil {
				return err
			}
		} else if change.Email, err = h.mailedHomeAddress(e, *server, stack, request.Email); change.Email == "" {
			return err
		}
	}
	jobID, err := h.homeReach.Changes.StartHomeReachChange(ctx, change)
	if err != nil && change.Enrollment != nil {
		h.releaseUnusedAddress(ctx, stack, *change.Enrollment)
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	switch {
	case errors.Is(err, orchestrator.ErrHomeReachUnchanged):
		return writeHomeAddressConflict(e, homeReachAlready)
	case errors.Is(err, orchestrator.ErrHomeReachBusy):
		return writeHomeAddressConflict(e, homeReachBusy)
	case errors.Is(err, orchestrator.ErrHomeReachRunning), errors.Is(err, controlplane.ErrConflict):
		return writeHomeAddressConflict(e, homeReachRunning)
	case err != nil:
		return writeHomeAddressUnavailable(e, err)
	}
	slog.InfoContext(ctx, "server_home_reach_change_started", "server_id", server.ID, "target", request.Target, "gives_up", takesBack, "job_id", jobID)
	view.Change = &homeReachChange{JobID: jobID, Target: request.Target, State: jobs.HomeReachStateRunning, GivesUp: takesBack}
	return httpx.Success(e, http.StatusAccepted, view)
}

// homeReachStackBusy reports a home that is being set up or removed.
func homeReachStackBusy(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "draft", "pending", "provisioning", "deploying", "stopping", "destroying", "decommissioning", "archived":
		return true
	default:
		return false
	}
}

// enrolledHomeAddress is the address the home enrolled under the person's
// kombify account, confirmed the way the creation of a home does it: the first
// request answers 409 with a proof, the client hands it to kombify Me with the
// person's session and repeats the request with the enrollment. The same home
// always signs with the same key, so a home that had an address before gets the
// same one. Without an enrollment the answer is written.
func (h serverRuntimeHandlers) enrolledHomeAddress(e *httpx.Event, stack *controlplane.Stack, confirmed *homeReachEnrollment) (*meenrollment.Enrollment, error) {
	principal := identity.FromContext(e.Request.Context())
	if principal == nil || !strings.Contains(principal.Email, "@") {
		return nil, writeHomeAddressConflict(e, stacks.AddressEmailMissing)
	}
	if h.homeReach.CanSave != nil {
		if err := h.homeReach.CanSave(e.Request.Context(), stack.OwnerSubjectID); err != nil {
			return nil, kombifywallet.Denied(err).Write(e)
		}
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), homeReachAddressBudget)
	defer cancel()
	homelab := meenrollment.Homelab{TenantID: stack.TenantID, OwnerID: stack.OwnerSubjectID, StackID: stack.ID}
	if confirmed == nil || strings.TrimSpace(confirmed.ID) == "" {
		usedRef := stacks.ReleasedAddressRef(stack.ID)
		if confirmed != nil {
			if usedRef = strings.TrimSpace(confirmed.Ref); !meenrollment.ValidRef(usedRef) {
				return nil, httpx.BadRequest(e, "The confirmed kombify.me enrollment is incomplete", nil)
			}
		}
		proof, ref, err := h.homeReach.Enrollment.Request(ctx, homelab, principal.Email, usedRef)
		if err != nil {
			return nil, writeHomeReachRefusal(e, err)
		}
		return nil, httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The kombify.me address still needs the person's confirmation", map[string]any{
			inventoryReasonCodeField: stacks.AddressConfirmationRequired,
			"address_confirmation":   map[string]any{"ref": ref, "proof": proof},
		})
	}
	enrollment := meenrollment.Enrollment{
		ID: strings.ToLower(strings.TrimSpace(confirmed.ID)), Ref: strings.TrimSpace(confirmed.Ref),
		Email: strings.ToLower(strings.TrimSpace(principal.Email)), Name: stack.Name,
	}
	if !enrollment.Valid() {
		return nil, httpx.BadRequest(e, "The confirmed kombify.me enrollment is incomplete", nil)
	}
	_, registration, err := h.homeReach.Enrollment.Enroll(ctx, homelab, enrollment)
	clear(registration)
	if err != nil {
		h.releaseUnusedAddress(ctx, stack, enrollment)
		return nil, writeHomeReachRefusal(e, err)
	}
	return &enrollment, nil
}

// releaseUnusedAddress gives an enrollment up that no home keeps, as the
// creation of a home does, so it does not use up the account's homelabs.
func (h serverRuntimeHandlers) releaseUnusedAddress(ctx context.Context, stack *controlplane.Stack, enrollment meenrollment.Enrollment) {
	ctx = context.WithoutCancel(ctx)
	current, err := h.homeReach.Stacks.GetStack(ctx, stack.TenantID, stack.ID)
	if err != nil {
		return // It may be kept: the removal of the home gives it up then.
	}
	if kept, ok := meenrollment.FromStackConfig(current.Config); ok && kept.ID == enrollment.ID {
		return
	}
	stacks.ReleaseUnusedAddress(ctx, h.homeReach.Enrollment, meenrollment.Homelab{TenantID: stack.TenantID, OwnerID: stack.OwnerSubjectID, StackID: stack.ID}, enrollment)
}

// mailedHomeAddress is the e-mail address the server's own registration was
// confirmed with. It has to be the one the owner names, or the one this home
// was confirmed with before.
func (h serverRuntimeHandlers) mailedHomeAddress(e *httpx.Event, server controlplane.ServerRuntime, stack *controlplane.Stack, email string) (string, error) {
	answer, err := h.homeReach.Address.Status(e.Request.Context(), driveTarget(server))
	if err != nil {
		return "", writeHomeAddressError(e, err)
	}
	named := strings.TrimSpace(email)
	if named == "" {
		named, _ = stack.Config[jobs.HomeAddressEmailConfigKey].(string)
	}
	if answer.Domain == "" || answer.Email == "" || !strings.EqualFold(named, answer.Email) {
		return "", writeHomeAddressConflict(e, homeReachUnconfirmed)
	}
	return answer.Email, nil
}

// writeHomeReachRefusal answers a change kombify Me gave no address for. The
// home stays as it is.
func writeHomeReachRefusal(e *httpx.Event, err error) error {
	slog.WarnContext(e.Request.Context(), "server_home_reach_address_refused", "error", err)
	var refusal *meenrollment.CommandError
	if errors.As(err, &refusal) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The kombify.me address could not be registered", map[string]any{
			inventoryReasonCodeField: stacks.AddressRefused,
			"home_address_reason":    stackkitcommand.HomeAddressReason(refusal.Message),
		})
	}
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The kombify.me address could not be registered", map[string]any{
		inventoryReasonCodeField: stacks.AddressUnavailable,
	})
}
