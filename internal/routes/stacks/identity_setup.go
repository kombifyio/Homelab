package stacks

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/readcoalesce"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/routes/trust"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardreach"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
	"golang.org/x/sync/errgroup"
)

const identityCapabilityPending = "identity_runtime_capability_pending"

type stackKitIdentityCommandRunner interface {
	RunStackKitIdentityCommand(context.Context, orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error)
}

type orchestratorWizardIdentityRuntime struct{ orch stackKitIdentityCommandRunner }

type stackKitIdentityEnvelope struct {
	Data json.RawMessage `json:"data"`
}

type stackKitOwnerActivationData struct {
	CompanionAddress string `json:"companionAddress"`
	RecoveryReady    *bool  `json:"recoveryReady"`
	OwnerDeviceReady *bool  `json:"ownerDeviceReady"`
	RemoteReach      string `json:"remoteReach"`
	Status           string `json:"status"`
	Origin           string `json:"origin"`
	ExpiresAt        string `json:"expiresAt"`
	ActivationURL    string `json:"activationURL"`
	// Recovery is reported since StackKits ships recovery without a terminal.
	Recovery *struct {
		Action        string `json:"action"`
		Acknowledged  bool   `json:"acknowledged"`
		Verified      bool   `json:"verified"`
		OffServerCopy bool   `json:"offServerCopy"`
		// CopiesNeedFormerKey is reported since the owner can hold the key of the copies.
		CopiesNeedFormerKey bool `json:"copiesNeedFormerKey"`
	} `json:"recovery"`
}

type stackKitHouseholdListData struct {
	Users []struct {
		Username    string          `json:"username"`
		Email       string          `json:"email"`
		DisplayName string          `json:"displayName"`
		Status      string          `json:"status"`
		Apps        json.RawMessage `json:"apps"`
	} `json:"users"`
}

func (runtime orchestratorWizardIdentityRuntime) Snapshot(ctx context.Context, request WizardIdentityRuntimeRequest) (WizardIdentitySnapshot, error) {
	var snapshot WizardIdentitySnapshot
	var ownerErr, membersErr error
	var group errgroup.Group
	group.Go(func() error {
		result, err := runtime.run(ctx, request, orchestrator.StackKitIdentityCommandRequest{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_STATUS})
		if err == nil {
			snapshot.Owner, err = decodeOwnerActivation(result.CommandResultJson)
			runtime.admitOwnerRecovery(ctx, request, &snapshot.Owner)
		}
		ownerErr = err
		return nil
	})
	group.Go(func() error {
		result, err := runtime.run(ctx, request, orchestrator.StackKitIdentityCommandRequest{Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_LIST})
		if err == nil {
			snapshot.Members, err = decodeHouseholdMembers(result.CommandResultJson)
		}
		membersErr = err
		return nil
	})
	_ = group.Wait()
	if ownerErr != nil {
		snapshot.Owner = identityReadFailure(ownerErr)
	}
	snapshot.MembersIncomplete = membersErr != nil
	if ownerErr != nil && membersErr != nil {
		return snapshot, ownerErr
	}
	return snapshot, nil
}

// identityServerOffline reports whether the home server that answers for the
// sign-in is known to be offline. It asks the server nothing.
func identityServerOffline(ctx context.Context, runtime WizardIdentityRuntime, request WizardIdentityRuntimeRequest) bool {
	checker, ok := runtime.(interface {
		CheckConnection(ctx context.Context, request WizardIdentityRuntimeRequest) error
	})
	return ok && errors.Is(checker.CheckConnection(ctx, request), orchestrator.ErrIdentityServerOffline)
}

func (runtime orchestratorWizardIdentityRuntime) CheckConnection(ctx context.Context, request WizardIdentityRuntimeRequest) error {
	checker, ok := runtime.orch.(interface {
		CheckStackKitIdentityConnection(ctx context.Context, tenantID, ownerID, deploymentID string) error
	})
	if !ok {
		return nil
	}
	return checker.CheckStackKitIdentityConnection(ctx, request.TenantID, request.OwnerID, request.DeploymentID)
}

func identityReadFailure(err error) WizardOwnerActivation {
	switch {
	case errors.Is(err, readcoalesce.ErrPending):
		return WizardOwnerActivation{Status: "unavailable", ReasonCode: "identity_status_pending"}
	case errors.Is(err, orchestrator.ErrIdentityServerOffline):
		return WizardOwnerActivation{Status: "failed", ReasonCode: "identity_server_offline"}
	default:
		return WizardOwnerActivation{Status: "failed", ReasonCode: "identity_status_failed"}
	}
}

func (runtime orchestratorWizardIdentityRuntime) IssueOwnerActivation(ctx context.Context, request WizardIdentityRuntimeRequest) (WizardOwnerActivation, error) {
	result, err := runtime.run(ctx, request, orchestrator.StackKitIdentityCommandRequest{
		Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_ACTIVATION_ISSUE, OwnerApproved: true,
	})
	if err != nil {
		return WizardOwnerActivation{}, err
	}
	raw := append([]byte(nil), result.SensitiveResultJson...)
	clear(result.SensitiveResultJson)
	result.SensitiveResultJson = nil
	return decodeOwnerActivation(raw)
}

func (runtime orchestratorWizardIdentityRuntime) InviteHouseholdMember(ctx context.Context, request WizardHouseholdInvitationRequest) (WizardHouseholdInvitation, error) {
	// StackKits user add with no --app grants every user-tier app.
	if !request.OwnerApproved || !validWizardApps(request.Apps) {
		return WizardHouseholdInvitation{}, errors.New("owner approval and named household apps required")
	}
	result, err := runtime.run(ctx, request.WizardIdentityRuntimeRequest, orchestrator.StackKitIdentityCommandRequest{
		Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_HOUSEHOLD_INVITE, OwnerApproved: request.OwnerApproved,
		HouseholdUsername: request.Username, HouseholdEmail: request.Email, HouseholdDisplayName: request.DisplayName,
		HouseholdApps: request.Apps, HouseholdAppsSet: true,
		HouseholdApproveExpiredReissue: request.ApproveExpiredReissue,
	})
	if err != nil {
		return WizardHouseholdInvitation{}, err
	}
	raw := append([]byte(nil), result.SensitiveResultJson...)
	clear(result.SensitiveResultJson)
	result.SensitiveResultJson = nil
	var envelope stackKitIdentityEnvelope
	var data struct {
		Username, Email, DisplayName, Status, ExpiresAt, SetupURL string
		Apps                                                      []string
	}
	if json.Unmarshal(raw, &envelope) != nil || json.Unmarshal(envelope.Data, &data) != nil {
		return WizardHouseholdInvitation{}, errors.New("decode StackKits household invitation")
	}
	// StackKits sorts app IDs. Never release a setup link for an unconfirmed
	// grant, a different user, or the open-access sentinel "all".
	slices.Sort(data.Apps)
	expected := slices.Clone(request.Apps)
	slices.Sort(expected)
	if !slices.Equal(data.Apps, expected) || data.Username != request.Username || !strings.EqualFold(data.Email, request.Email) {
		return WizardHouseholdInvitation{}, errors.New("StackKits did not confirm the requested household access")
	}
	invitation := WizardHouseholdInvitation{ClientRef: request.ClientRef, Apps: data.Apps, Username: data.Username, Email: data.Email, DisplayName: data.DisplayName, Status: data.Status, ActivationURL: data.SetupURL}
	if invitation.Status == "" {
		invitation.Status = "pending"
	}
	invitation.ExpiresAt = parseIdentityTime(data.ExpiresAt)
	return invitation, nil
}

func (runtime orchestratorWizardIdentityRuntime) run(ctx context.Context, request WizardIdentityRuntimeRequest, command orchestrator.StackKitIdentityCommandRequest) (*agentpb.StackKitResult, error) {
	command.TenantID, command.OwnerID, command.DeploymentID = request.TenantID, request.OwnerID, request.DeploymentID
	return runtime.orch.RunStackKitIdentityCommand(ctx, command)
}

func decodeOwnerActivation(raw []byte) (WizardOwnerActivation, error) {
	var envelope stackKitIdentityEnvelope
	var data stackKitOwnerActivationData
	if json.Unmarshal(raw, &envelope) != nil || json.Unmarshal(envelope.Data, &data) != nil || strings.TrimSpace(data.Status) == "" {
		return WizardOwnerActivation{}, errors.New("decode StackKits owner activation")
	}
	activation := WizardOwnerActivation{CompanionAddress: data.CompanionAddress, Status: data.Status, Origin: data.Origin, RecoveryReady: data.RecoveryReady, OwnerDeviceReady: data.OwnerDeviceReady, RemoteReach: data.RemoteReach, ExpiresAt: parseIdentityTime(data.ExpiresAt), ActivationURL: data.ActivationURL}
	if data.Recovery != nil {
		activation.Recovery = &WizardOwnerRecovery{Action: data.Recovery.Action, Acknowledged: data.Recovery.Acknowledged, Verified: data.Recovery.Verified, OffServerCopy: data.Recovery.OffServerCopy,
			CopiesNeedFormerKey: data.Recovery.CopiesNeedFormerKey}
	}
	return activation, nil
}

func decodeHouseholdMembers(raw []byte) ([]WizardHouseholdMember, error) {
	var envelope stackKitIdentityEnvelope
	var data stackKitHouseholdListData
	if json.Unmarshal(raw, &envelope) != nil || json.Unmarshal(envelope.Data, &data) != nil {
		return nil, errors.New("decode StackKits household members")
	}
	members := make([]WizardHouseholdMember, 0, len(data.Users))
	for _, user := range data.Users {
		status := strings.TrimSpace(user.Status)
		if status == "" {
			status = "pending"
		}
		member := WizardHouseholdMember{Username: user.Username, Email: user.Email, DisplayName: user.DisplayName, Status: status}
		if string(user.Apps) == `"all"` {
			member.AllApps = true
		} else if len(user.Apps) != 0 && json.Unmarshal(user.Apps, &member.Apps) != nil {
			return nil, errors.New("decode StackKits household access")
		}
		members = append(members, member)
	}
	return members, nil
}

func parseIdentityTime(value string) *time.Time {
	parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	parsed = parsed.UTC()
	return &parsed
}

type WizardIdentityRuntime interface {
	Snapshot(context.Context, WizardIdentityRuntimeRequest) (WizardIdentitySnapshot, error)
	IssueOwnerActivation(context.Context, WizardIdentityRuntimeRequest) (WizardOwnerActivation, error)
	InviteHouseholdMember(context.Context, WizardHouseholdInvitationRequest) (WizardHouseholdInvitation, error)
	SetupOwnerRecovery(ctx context.Context, request WizardIdentityRuntimeRequest, envelopeKey, attemptID string) (WizardOwnerRecoverySetup, error)
	AcknowledgeOwnerRecovery(ctx context.Context, request WizardIdentityRuntimeRequest, setupID, confirmation string) error
	WriteOwnerRecoverySet(context.Context, WizardIdentityRuntimeRequest) error
}

type WizardIdentityRuntimeRequest struct {
	TenantID     string
	OwnerID      string
	DeploymentID string
}

type WizardIdentitySnapshot struct {
	Owner             WizardOwnerActivation
	Members           []WizardHouseholdMember
	MembersIncomplete bool
}

type WizardOwnerActivation struct {
	CompanionAddress string
	RecoveryReady    *bool
	Recovery         *WizardOwnerRecovery
	OwnerDeviceReady *bool
	RemoteReach      string
	Status           string
	Origin           string
	ExpiresAt        *time.Time
	ActivationURL    string
	ReasonCode       string
}

type WizardHouseholdMember struct {
	Apps        []string `json:"apps"`
	AllApps     bool     `json:"all_apps,omitempty"`
	Username    string   `json:"username"`
	Email       string   `json:"email"`
	DisplayName string   `json:"display_name,omitempty"`
	Status      string   `json:"status"`
}

type WizardHouseholdInvitationRequest struct {
	ApproveExpiredReissue bool
	Apps                  []string
	WizardIdentityRuntimeRequest
	ClientRef     string
	Username      string
	Email         string
	DisplayName   string
	OwnerApproved bool
}

type WizardHouseholdInvitation struct {
	Apps          []string
	ClientRef     string
	Username      string
	Email         string
	DisplayName   string
	Status        string
	ExpiresAt     *time.Time
	ActivationURL string
}

type ownerActivationRequest struct {
	OwnerApproved bool `json:"owner_approved"`
}

type householdInvitationBody struct {
	ApproveExpiredReissue bool     `json:"approve_expired_reissue,omitempty"`
	Apps                  []string `json:"apps"`
	ClientRef             string   `json:"client_ref"`
	Username              string   `json:"username"`
	Email                 string   `json:"email"`
	DisplayName           string   `json:"display_name,omitempty"`
	OwnerApproved         bool     `json:"owner_approved"`
}

func (h wizardRunHandlers) getStackIdentity(e *httpx.Event) error {
	request, stack, err := h.authorizeIdentityStack(e, "homelab.stacks.identity.read")
	if err != nil {
		return err
	}
	ctx := e.Request.Context()
	configured, err := h.stackIdentityConfigured(ctx, request, stack)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve sign-in service", nil)
	}
	snapshot := WizardIdentitySnapshot{}
	var observedAt time.Time
	refreshing := false
	if !configured {
		snapshot.Owner = WizardOwnerActivation{Status: "unavailable", ReasonCode: "identity_not_configured"}
	} else if h.cfg.IdentityRuntime == nil {
		snapshot.Owner = WizardOwnerActivation{Status: "unavailable", ReasonCode: identityCapabilityPending}
	} else {
		// A write that depends on the state asks for a read made now and waits
		// for it like for an identity command.
		readNow := e.Request.URL.Query().Get("current") == "true"
		readCtx := ctx
		if readNow {
			window, cancel := ownerRecoveryWindow(e)
			defer cancel()
			readCtx = window
		}
		current, err := h.identitySnapshots.Snapshot(readCtx, h.cfg.IdentityRuntime, request, readNow)
		snapshot, observedAt, refreshing = current.Value, current.At, current.Refreshing
		if err == nil && refreshing && identityServerOffline(ctx, h.cfg.IdentityRuntime, request) {
			// What an unreachable server said before is not its state, also for
			// a caller that reads neither observed_at nor refreshing.
			snapshot, refreshing = WizardIdentitySnapshot{}, false
			err = orchestrator.ErrIdentityServerOffline
		}
		if err != nil {
			// A failed read reported nothing.
			observedAt = time.Time{}
			snapshot.Owner = identityReadFailure(err)
			snapshot.MembersIncomplete = true
		}
	}
	response := h.identityResponse(ctx, request, stack, snapshot)
	if !observedAt.IsZero() {
		response["observed_at"] = observedAt.UTC().Format(time.RFC3339)
	}
	if refreshing {
		// A newer answer is on its way: the page reads again.
		response["refreshing"] = true
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return httpx.Success(e, http.StatusOK, response)
}

// A satellite without Pocket ID has no local household to query. The canonical
// authority remains configured even while its service inventory is unavailable.
func (h wizardRunHandlers) stackIdentityConfigured(ctx context.Context, request WizardIdentityRuntimeRequest, stack *controlplane.Stack) (bool, error) {
	if h.crud.homelabStore != nil && stack.HomelabID != "" {
		homelab, err := h.crud.homelabStore.GetHomelabByOwner(ctx, request.TenantID, request.OwnerID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return false, err
		}
		if homelab != nil && homelab.ID == stack.HomelabID && homelab.IdentityAuthority != nil && homelab.IdentityAuthority.StackID == stack.ID {
			return true, nil
		}
	}
	if h.crud.serviceStore != nil {
		services, err := h.crud.serviceStore.ListServiceRuntimes(ctx, request.TenantID, stack.ID, "")
		if err != nil {
			return false, err
		}
		for _, service := range services {
			if service.ManagementState == "managed" && (controlplane.IsPocketIDServiceName(service.ServiceKey) || controlplane.IsPocketIDServiceName(service.Name)) {
				return true, nil
			}
		}
	}
	for _, service := range stack.Services {
		if controlplane.IsPocketIDServiceName(stringFromMaps("name", service)) || controlplane.IsPocketIDServiceName(stringFromMaps("service_key", service)) {
			return true, nil
		}
	}
	spec, _ := stackSpecMapFromValue(stack.Config[stackConfigKeySpecV2])
	metadata, _ := stackSpecMapFromValue(spec["metadata"])
	if provider, _ := metadata["identity_provider"].(string); strings.TrimSpace(provider) != "" && provider != "none" {
		return true, nil
	}
	workloads, _ := stackSpecMapFromValue(spec["workloads"])
	for key, value := range workloads {
		workload, _ := stackSpecMapFromValue(value)
		if enabled, _ := workload["enabled"].(bool); enabled && controlplane.IsPocketIDServiceName(key) {
			return true, nil
		}
	}
	return false, nil
}

// agentGuidanceField names, in an answer to an agent, where the person gets
// what the answer withholds.
const agentGuidanceField = "guidance"

const (
	// ownerActivationAgentGuidance is the answer to an agent, which gets no
	// sign-in link.
	ownerActivationAgentGuidance = "No sign-in link was created. The person opens Sign-in in the Homelab settings " +
		"(/settings?tab=homelab&kit_deployment_id=%s&step=login) with their own sign-in and chooses \"Set up my passkey\", " +
		"or \"Create a fresh setup link\" when an earlier link has expired."

	// householdInvitationPersonOnly refuses an agent's invitation: it admits
	// another person to the home, which a person has to decide
	// (D-2026-11-20-06), and owner_approved is only the caller's own word.
	householdInvitationPersonOnly    = "household_invitation_owner_person_only"
	householdInvitationAgentGuidance = "Nobody was invited. The person opens People in the Homelab settings " +
		"(/settings?tab=homelab&kit_deployment_id=%s) with their own sign-in, chooses the apps for the planned person, " +
		"prepares the access and copies the link for them there."
)

func (h wizardRunHandlers) issueOwnerActivation(e *httpx.Event) error {
	request, stack, err := h.authorizeIdentityStack(e, "homelab.stacks.identity.owner-activation")
	if err != nil {
		return err
	}
	var body ownerActivationRequest
	if decodeStrictJSONBody(e.Request.Body, &body) != nil || !body.OwnerApproved {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "Explicit owner approval is required", map[string]any{"reason_code": "owner_approval_required"})
	}
	if h.cfg.IdentityRuntime == nil {
		return identityCapabilityUnavailable(e)
	}
	// The link signs in as the owner, so an agent gets the person's route
	// instead, and no link is created that nobody could read.
	if trust.CredentialWithheld(e.Request.Context()) {
		configured, err := h.stackIdentityConfigured(e.Request.Context(), request, stack)
		if err != nil {
			return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve sign-in service", nil)
		}
		if !configured {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This homelab has no sign-in service", map[string]any{"reason_code": "identity_not_configured", "retryable": false})
		}
		return httpx.Success(e, http.StatusOK, map[string]any{agentGuidanceField: fmt.Sprintf(ownerActivationAgentGuidance, url.QueryEscape(request.DeploymentID))})
	}
	ctx, cancel := ownerRecoveryWindow(e)
	defer cancel()
	activation, err := h.cfg.IdentityRuntime.IssueOwnerActivation(ctx, request)
	if err != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Owner activation is unavailable", map[string]any{"reason_code": "owner_activation_failed", "retryable": true})
	}
	h.identitySnapshots.Forget(request)
	e.Response.Header().Set("Cache-Control", "no-store")
	return httpx.Success(e, http.StatusOK, map[string]any{"owner": ownerActivationWire(activation, true)})
}

// The wizard offers the same four node apps as the Cloud household catalog.
// Broader CLI grants, including the open-access default, are not wizard choices.
func validWizardApps(apps []string) bool {
	if len(apps) == 0 || len(apps) > 4 {
		return false
	}
	for i, app := range apps {
		switch app {
		case "photos", "files", "media", "smart-home":
			if slices.Contains(apps[:i], app) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (h wizardRunHandlers) createHouseholdInvitation(e *httpx.Event) error {
	request, stack, err := h.authorizeIdentityStack(e, "homelab.stacks.identity.household-invite")
	if err != nil {
		return err
	}
	if trust.CredentialWithheld(e.Request.Context()) {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can invite someone to this homelab, signed in personally", map[string]any{
			"reason_code": householdInvitationPersonOnly, "retryable": false,
			agentGuidanceField: fmt.Sprintf(householdInvitationAgentGuidance, url.QueryEscape(request.DeploymentID)),
		})
	}
	var body householdInvitationBody
	if decodeStrictJSONBody(e.Request.Body, &body) != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "Invalid household invitation", map[string]any{"reason_code": "household_invitation_invalid"})
	}
	body.ClientRef = strings.TrimSpace(body.ClientRef)
	body.Username = strings.TrimSpace(body.Username)
	body.Email = strings.TrimSpace(body.Email)
	body.DisplayName = strings.TrimSpace(body.DisplayName)
	if !body.OwnerApproved || body.ClientRef == "" || body.Username == "" || body.Email == "" {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "Household invitation requires owner approval and one complete person", map[string]any{"reason_code": "household_invitation_invalid"})
	}
	if !validWizardApps(body.Apps) {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation, "Choose one or more distinct household apps: photos, files, media, smart-home", map[string]any{"reason_code": "household_invitation_apps_invalid"})
	}
	planned, ok := h.plannedHouseholdPerson(e.Request.Context(), request, stack, body.ClientRef)
	if !ok || !strings.EqualFold(planned.Email, body.Email) || (planned.Name != "" && planned.Name != body.DisplayName) {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Household invitation does not match the persisted Wizard intent", map[string]any{"reason_code": "household_invitation_intent_mismatch", "retryable": false})
	}
	if h.cfg.IdentityRuntime == nil {
		return identityCapabilityUnavailable(e)
	}
	ctx, cancel := ownerRecoveryWindow(e)
	defer cancel()
	snapshot, err := h.cfg.IdentityRuntime.Snapshot(ctx, request)
	if err != nil || snapshot.Owner.Status != "active" {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Activate the owner before inviting household members", map[string]any{"reason_code": "owner_activation_required", "retryable": true})
	}
	invitation, err := h.cfg.IdentityRuntime.InviteHouseholdMember(ctx, WizardHouseholdInvitationRequest{
		WizardIdentityRuntimeRequest: request, ClientRef: body.ClientRef, Username: body.Username,
		Email: body.Email, DisplayName: body.DisplayName, OwnerApproved: true, Apps: body.Apps, ApproveExpiredReissue: body.ApproveExpiredReissue,
	})
	if err != nil {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Household invitation failed", map[string]any{"reason_code": "household_invitation_failed", "retryable": true})
	}
	h.identitySnapshots.Forget(request)
	e.Response.Header().Set("Cache-Control", "no-store")
	return httpx.Success(e, http.StatusCreated, map[string]any{"invitation": householdInvitationWire(invitation)})
}

func (h wizardRunHandlers) plannedHouseholdPerson(ctx context.Context, request WizardIdentityRuntimeRequest, stack *controlplane.Stack, clientRef string) (specv2.PlannedPersonIntent, bool) {
	if h.crud.homelabStore == nil || stack == nil || stack.HomelabID == "" {
		return specv2.PlannedPersonIntent{}, false
	}
	homelab, err := h.crud.homelabStore.GetHomelabByOwner(ctx, request.TenantID, request.OwnerID)
	if err != nil || homelab == nil || homelab.ID != stack.HomelabID {
		return specv2.PlannedPersonIntent{}, false
	}
	for _, person := range householdIntentFromHomelab(homelab).PlannedPeople {
		if person.ClientRef == clientRef {
			return person, true
		}
	}
	return specv2.PlannedPersonIntent{}, false
}

func (h wizardRunHandlers) authorizeIdentityStack(e *httpx.Event, action string) (WizardIdentityRuntimeRequest, *controlplane.Stack, error) {
	ownerID, err := requireStackAuth(e)
	if err != nil {
		return WizardIdentityRuntimeRequest{}, nil, err
	}
	tenantID, err := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, action)
	if err != nil {
		return WizardIdentityRuntimeRequest{}, nil, err
	}
	stackID := strings.TrimSpace(e.Request.PathValue("id"))
	if stackID == "" || h.crud.stackStore == nil {
		return WizardIdentityRuntimeRequest{}, nil, httpx.NewNotFoundError("Stack not found", nil)
	}
	stack, err := h.crud.stackStore.GetStack(e.Request.Context(), tenantID, stackID)
	if err != nil || stack == nil || stack.OwnerSubjectID != ownerID {
		return WizardIdentityRuntimeRequest{}, nil, httpx.NewNotFoundError("Stack not found", nil)
	}
	return WizardIdentityRuntimeRequest{TenantID: tenantID, OwnerID: ownerID, DeploymentID: stackID}, stack, nil
}

func (h wizardRunHandlers) identityResponse(ctx context.Context, request WizardIdentityRuntimeRequest, stack *controlplane.Stack, snapshot WizardIdentitySnapshot) map[string]any {
	owner := snapshot.Owner
	if h.cfg.IdentityRuntime == nil && owner.Status == "" {
		owner = WizardOwnerActivation{Status: "unavailable", ReasonCode: identityCapabilityPending}
	}
	household := map[string]any{"profile": specv2.HouseholdProfileSolo, "planned_people": []any{}, "members": snapshot.Members}
	if snapshot.MembersIncomplete {
		household["members_incomplete"] = true
	}
	if h.crud.homelabStore != nil && stack != nil && stack.HomelabID != "" {
		if homelab, err := h.crud.homelabStore.GetHomelabByOwner(ctx, request.TenantID, request.OwnerID); err == nil && homelab != nil && homelab.ID == stack.HomelabID {
			if planned := householdIntentFromHomelab(homelab); planned.Profile != "" {
				household["profile"] = planned.Profile
				people := make([]map[string]any, 0, len(planned.PlannedPeople))
				for _, person := range planned.PlannedPeople {
					people = append(people, map[string]any{"client_ref": person.ClientRef, "name": person.Name, "email": person.Email, "status": "draft"})
				}
				household["planned_people"] = people
			}
		}
	}
	wire := ownerActivationWire(owner, false)
	if stack != nil && stack.DeletedAt == nil && owner.Status == "active" && wire["hub_url"] == nil {
		if hub, pin, ok := guardreach.KeyBoundEnrollment(stack.Config, owner.Origin, owner.CompanionAddress); ok {
			writeOwnerDeviceLinks(wire, hub, pin)
		}
	}
	return map[string]any{"owner": wire, "household": household}
}

func householdIntentFromHomelab(homelab *controlplane.Homelab) specv2.HouseholdIntent {
	if homelab == nil {
		return specv2.HouseholdIntent{}
	}
	wizard, _ := homelab.Intent["wizard"].(map[string]any)
	raw, ok := wizard["household"]
	if !ok {
		return specv2.HouseholdIntent{}
	}
	data, _ := json.Marshal(raw)
	var intent specv2.HouseholdIntent
	_ = json.Unmarshal(data, &intent)
	return intent
}

// Only accept the companion address of this exact identity, including flat
// hosted layouts. Never forward a node-supplied link or activation token.
var enrollmentIssuer = regexp.MustCompile(`^https://([a-z0-9-]+-)?id\.([a-z0-9-]+(?:\.[a-z0-9-]+)*)(:[1-9][0-9]{0,4})?$`)

func ownerDeviceLinks(value WizardOwnerActivation, out map[string]any) {
	issuer := enrollmentIssuer.FindStringSubmatch(value.Origin)
	if issuer == nil {
		return
	}
	if issuer[3] != "" {
		port, err := strconv.ParseUint(issuer[3][1:], 10, 16)
		if err != nil || port == 443 {
			return
		}
	}
	base := "https://" + issuer[1] + "base." + issuer[2] + issuer[3]
	address, fingerprint, ok := strings.Cut(value.CompanionAddress, "#okf=")
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(fingerprint)
	if !ok || address != base || len(fingerprint) != 43 || err != nil || len(decoded) != 32 {
		return
	}
	writeOwnerDeviceLinks(out, base, fingerprint)
}

func writeOwnerDeviceLinks(out map[string]any, base, fingerprint string) {
	out["hub_url"] = base + "/device/"
	out["companion_link"] = "https://kombify.io/app/homelab/enroll#address=" + url.QueryEscape(base+"#okf="+fingerprint)
	out["owner_key_fingerprint"] = fingerprint
}

func ownerActivationWire(value WizardOwnerActivation, includeURL bool) map[string]any {
	status := strings.TrimSpace(value.Status)
	if status == "" {
		status = "unavailable"
	}
	out := map[string]any{"status": status}
	if value.Origin != "" {
		out["origin"] = value.Origin
	}
	if value.ExpiresAt != nil {
		out["expires_at"] = value.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if value.ReasonCode != "" {
		out["reason_code"] = value.ReasonCode
	}
	if !includeURL && status == "active" {
		ownerDeviceLinks(value, out)
		if value.RecoveryReady != nil {
			out["recovery_ready"] = *value.RecoveryReady
		}
		if value.Recovery != nil {
			out["recovery"] = ownerRecoveryWire(*value.Recovery)
		}
		if value.OwnerDeviceReady != nil {
			out["owner_device_ready"] = *value.OwnerDeviceReady
		}
		switch value.RemoteReach {
		case "off", "connected", "disconnected", "unknown":
			out["remote_reach"] = value.RemoteReach
		}
	}
	if includeURL && value.ActivationURL != "" {
		out["activation_url"] = value.ActivationURL
	}
	return out
}

func householdInvitationWire(value WizardHouseholdInvitation) map[string]any {
	out := map[string]any{
		"client_ref": value.ClientRef, "username": value.Username, "email": value.Email,
		"display_name": value.DisplayName, "status": value.Status, "apps": value.Apps,
	}
	if value.ExpiresAt != nil {
		out["expires_at"] = value.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if value.ActivationURL != "" {
		out["activation_url"] = value.ActivationURL
	}
	return out
}

func identityCapabilityUnavailable(e *httpx.Event) error {
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Identity activation requires a compatible pinned StackKits runtime", map[string]any{
		"reason_code": identityCapabilityPending, "retryable": true,
	})
}
