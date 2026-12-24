package stacks

import (
	"context"
	"errors"
	"net/http"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Recovery of the homelab identity from the app. The node creates the recovery
// key and code and seals both to the public key of the Owner's browser. This
// service passes the envelope on once: it cannot open it, and neither stores nor
// logs it.
const (
	ownerRecoveryActionSetup       = "setup"
	ownerRecoveryActionWrite       = "write"
	ownerRecoveryActionAcknowledge = "acknowledge"

	ownerRecoveryUnsupported = "recovery_unsupported"
	// ownerRecoveryPersonOnly refuses every caller that is not the Owner's own
	// sign-in; ownerRecoveryStepUp asks that person for a fresh second factor.
	ownerRecoveryPersonOnly = "recovery_owner_person_only"
	ownerRecoveryStepUp     = "recovery_step_up_required"

	ownerRecoveryMFAMaxAge = 5 * time.Minute
	// ownerRecoveryWait bounds one request. It ends before a proxy in front of
	// Homelab gives up (Cloudflare after about 100 seconds), so the Owner reads
	// this answer and not the proxy's. StackKits spends at most 45 seconds on
	// its pause of the identity runtime and 20 on the copy to a backup target
	// (recoveryPauseLimit and recoveryCopyLimit in its break-glass command); the
	// other 30 are for the server to fetch the command, read the set back and
	// answer. A server that answers later leaves a recovery that is not ready,
	// and the Owner starts again.
	ownerRecoveryWait = 95 * time.Second
)

// WizardOwnerRecovery is the node's secret-free recovery state. Action is what
// the Owner can do from the app; it is empty when the installed Guard or
// StackKits cannot do it.
type WizardOwnerRecovery struct {
	Action        string
	Acknowledged  bool
	Verified      bool
	OffServerCopy bool
	// CopiesNeedFormerKey: the copies in another location still open with the
	// recovery key before this one.
	CopiesNeedFormerKey bool
	// ServerID is the server that holds this recovery, empty when unknown.
	ServerID string
}

// WizardOwnerRecoverySetup is the sealed answer of one setup.
type WizardOwnerRecoverySetup struct {
	Envelope stackkitcommand.OwnerRecoveryEnvelope
}

type ownerRecoverySupporter interface {
	SupportsOwnerRecovery(ctx context.Context, tenantID, ownerID, deploymentID string) (bool, error)
}

type identityServerResolver interface {
	ResolveStackKitIdentityTarget(ctx context.Context, tenantID, ownerID, deploymentID string) (orchestrator.StackKitIdentityTarget, error)
}

// admitOwnerRecovery names the server that holds the recovery and keeps the
// action only when this installation can run it. A recovery from before the
// confirmation existed is ready, and the Owner may still confirm it.
func (runtime orchestratorWizardIdentityRuntime) admitOwnerRecovery(ctx context.Context, request WizardIdentityRuntimeRequest, owner *WizardOwnerActivation) {
	if owner.Recovery == nil {
		return
	}
	if resolver, ok := runtime.orch.(identityServerResolver); ok {
		if target, err := resolver.ResolveStackKitIdentityTarget(ctx, request.TenantID, request.OwnerID, request.DeploymentID); err == nil {
			owner.Recovery.ServerID = target.ServerID
		}
	}
	ready := owner.RecoveryReady != nil && *owner.RecoveryReady
	switch {
	case ready && !owner.Recovery.Acknowledged:
		owner.Recovery.Action = ownerRecoveryActionAcknowledge
	case ready || (owner.Recovery.Action != ownerRecoveryActionSetup && owner.Recovery.Action != ownerRecoveryActionWrite):
		owner.Recovery.Action = ""
		return
	}
	supporter, ok := runtime.orch.(ownerRecoverySupporter)
	if ok {
		ok, _ = supporter.SupportsOwnerRecovery(ctx, request.TenantID, request.OwnerID, request.DeploymentID)
	}
	if !ok {
		owner.Recovery.Action = ""
	}
}

func (runtime orchestratorWizardIdentityRuntime) SetupOwnerRecovery(ctx context.Context, request WizardIdentityRuntimeRequest, envelopeKey, attemptID string) (WizardOwnerRecoverySetup, error) {
	result, err := runtime.run(ctx, request, orchestrator.StackKitIdentityCommandRequest{
		Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_SETUP, OwnerApproved: true,
		OwnerRecoveryEnvelopeKey: envelopeKey, OwnerRecoveryAttemptID: attemptID,
	})
	if err != nil {
		return WizardOwnerRecoverySetup{}, err
	}
	envelope, err := stackkitcommand.ParseOwnerRecoveryEnvelope(result.SensitiveResultJson)
	clear(result.SensitiveResultJson)
	result.SensitiveResultJson = nil
	return WizardOwnerRecoverySetup{Envelope: envelope}, err
}

func (runtime orchestratorWizardIdentityRuntime) AcknowledgeOwnerRecovery(ctx context.Context, request WizardIdentityRuntimeRequest, setupID, confirmation string) error {
	_, err := runtime.run(ctx, request, orchestrator.StackKitIdentityCommandRequest{
		Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_ACKNOWLEDGE, OwnerApproved: true,
		OwnerRecoverySetupID: setupID, OwnerRecoveryConfirmation: confirmation,
	})
	return err
}

func (runtime orchestratorWizardIdentityRuntime) WriteOwnerRecoverySet(ctx context.Context, request WizardIdentityRuntimeRequest) error {
	_, err := runtime.run(ctx, request, orchestrator.StackKitIdentityCommandRequest{
		Operation: agentpb.StackKitOperation_STACKKIT_OPERATION_OWNER_RECOVERY_WRITE, OwnerApproved: true,
	})
	return err
}

func (h wizardRunHandlers) setupOwnerRecovery(e *httpx.Event) error {
	var body struct {
		OwnerApproved bool   `json:"owner_approved"`
		EnvelopeKey   string `json:"envelope_key"`
		AttemptID     string `json:"attempt_id"`
	}
	request, err := h.authorizeOwnerRecovery(e, "homelab.stacks.identity.recovery-setup", &body, &body.OwnerApproved)
	if err != nil {
		return err
	}
	if err := h.requireFreshOwnerRecovery(e); err != nil {
		return err
	}
	if !stackkitcommand.ValidOwnerRecoveryEnvelopeKey(body.EnvelopeKey) {
		return httpx.NewBadRequestError("Recovery setup needs the public key of this browser", map[string]any{"reason_code": "recovery_envelope_key_invalid"})
	}
	if !stackkitcommand.ValidOwnerRecoveryAttemptID(body.AttemptID) {
		return httpx.NewBadRequestError("Recovery setup needs a new attempt ID", map[string]any{"reason_code": "recovery_attempt_id_invalid"})
	}
	ctx, cancel := ownerRecoveryWindow(e)
	defer cancel()
	setup, err := h.cfg.IdentityRuntime.SetupOwnerRecovery(ctx, request, body.EnvelopeKey, body.AttemptID)
	h.identitySnapshots.Forget(request)
	if err != nil {
		return ownerRecoveryFailure(e, err, "recovery_setup_failed", "Recovery setup did not finish")
	}
	envelope := setup.Envelope
	return httpx.Success(e, http.StatusOK, map[string]any{"envelope": map[string]any{
		"schema": envelope.Schema, "algorithm": envelope.Algorithm, "setup_id": envelope.SetupID,
		"ephemeral_key": envelope.EphemeralKey, "nonce": envelope.Nonce, "ciphertext": envelope.Ciphertext,
	}})
}

func (h wizardRunHandlers) acknowledgeOwnerRecovery(e *httpx.Event) error {
	var body struct {
		OwnerApproved bool   `json:"owner_approved"`
		SetupID       string `json:"setup_id,omitempty"`
		Confirmation  string `json:"confirmation,omitempty"`
	}
	request, err := h.authorizeOwnerRecovery(e, "homelab.stacks.identity.recovery-acknowledge", &body, &body.OwnerApproved)
	if err != nil {
		return err
	}
	if body.SetupID != "" || body.Confirmation != "" {
		// The confirmation comes out of the envelope of a setup that asked for
		// a fresh second factor. Asking again would send the Owner to the
		// sign-in and lose the key and code still on the screen.
		if !stackkitcommand.ValidOwnerRecoverySetupID(body.SetupID) || !stackkitcommand.ValidOwnerRecoveryConfirmation(body.Confirmation) {
			return httpx.NewBadRequestError("Invalid recovery confirmation", map[string]any{"reason_code": "recovery_confirmation_invalid"})
		}
	} else if err := h.requireFreshOwnerRecovery(e); err != nil {
		return err
	}
	ctx, cancel := ownerRecoveryWindow(e)
	defer cancel()
	err = h.cfg.IdentityRuntime.AcknowledgeOwnerRecovery(ctx, request, body.SetupID, body.Confirmation)
	h.identitySnapshots.Forget(request)
	if err != nil {
		return ownerRecoveryFailure(e, err, "recovery_acknowledge_failed", "The confirmation was not recorded")
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"acknowledged": true})
}

func (h wizardRunHandlers) writeOwnerRecoverySet(e *httpx.Event) error {
	var body ownerActivationRequest
	request, err := h.authorizeOwnerRecovery(e, "homelab.stacks.identity.recovery-set", &body, &body.OwnerApproved)
	if err != nil {
		return err
	}
	if err := h.requireFreshOwnerRecovery(e); err != nil {
		return err
	}
	ctx, cancel := ownerRecoveryWindow(e)
	defer cancel()
	err = h.cfg.IdentityRuntime.WriteOwnerRecoverySet(ctx, request)
	h.identitySnapshots.Forget(request)
	if err != nil {
		return ownerRecoveryFailure(e, err, "recovery_set_failed", "The recovery set was not written")
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"written": true})
}

// authorizeOwnerRecovery admits only the Owner of the stack in person, with the
// same explicit approval as an owner activation.
func (h wizardRunHandlers) authorizeOwnerRecovery(e *httpx.Event, action string, body any, approved *bool) (WizardIdentityRuntimeRequest, error) {
	request, _, err := h.authorizeIdentityStack(e, action)
	if err != nil {
		return request, err
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	if !OwnerInPerson(e, h.crud.deploymentMode) {
		return request, httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can set up recovery, signed in personally",
			map[string]any{"reason_code": ownerRecoveryPersonOnly, "retryable": false})
	}
	if decodeStrictJSONBody(e.Request.Body, body) != nil || !*approved {
		return request, httpx.NewBadRequestError("Explicit owner approval is required", map[string]any{"reason_code": "owner_approval_required"})
	}
	if h.cfg.IdentityRuntime == nil {
		return request, httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, "Recovery needs a compatible pinned StackKits runtime", map[string]any{"reason_code": identityCapabilityPending, "retryable": true})
	}
	return request, nil
}

// requireFreshOwnerRecovery asks for the same fresh second factor as opening
// administration to the outside (privileged_route_settlement.go). Without a
// Gateway envelope there is no signed second factor to verify; those callers
// passed OwnerInPerson with their local session.
func (h wizardRunHandlers) requireFreshOwnerRecovery(e *httpx.Event) error {
	return requireFreshOwner(e, h.crud.deploymentMode, ownerRecoveryStepUp, "Recovery needs a fresh multi-factor sign-in")
}

func requireFreshOwner(e *httpx.Event, mode config.DeploymentMode, reasonCode, message string) error {
	claims, verified := middleware.VerifiedStepUpFromContext(e.Request.Context())
	if !verified && mode.IsSelfHosted() {
		return nil
	}
	if claims.FreshMultiFactor(time.Now().UTC(), ownerRecoveryMFAMaxAge) {
		return nil
	}
	return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, message,
		map[string]any{"reason_code": reasonCode, "retryable": true, "guidance": "Confirm with your second factor, then repeat the request within five minutes."})
}

// ownerRecoveryWindow gives the server time for one identity command, at the
// longest to copy, encrypt and check the identity databases; the answer is
// written after the default write deadline.
func ownerRecoveryWindow(e *httpx.Event) (context.Context, context.CancelFunc) {
	_ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(ownerRecoveryWait + 15*time.Second))
	return context.WithTimeout(e.Request.Context(), ownerRecoveryWait)
}

func ownerRecoveryFailure(e *httpx.Event, err error, reason, message string) error {
	retryable := true
	switch {
	case errors.Is(err, orchestrator.ErrOwnerRecoveryUnsupported):
		reason, message, retryable = ownerRecoveryUnsupported, "Update StackKits and kombify Guard on this server to set up recovery here", false
	case errors.Is(err, orchestrator.ErrIdentityServerOffline):
		reason, message = "identity_server_offline", "The server is offline"
	}
	return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, message, map[string]any{"reason_code": reason, "retryable": retryable})
}

func ownerRecoveryWire(value WizardOwnerRecovery) map[string]any {
	out := map[string]any{"acknowledged": value.Acknowledged, "verified": value.Verified, "off_server_copy": value.OffServerCopy}
	if value.Action != "" {
		out["action"] = value.Action
	}
	if value.CopiesNeedFormerKey {
		out["copies_need_former_key"] = true
	}
	if value.ServerID != "" {
		out["server_id"] = value.ServerID
	}
	return out
}
