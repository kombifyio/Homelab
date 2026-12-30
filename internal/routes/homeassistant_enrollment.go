package routes

import (
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/internal/homeassistant"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"io"
	"net/http"
	"strings"
)

const (
	observedReadDenied  = "observed_token_not_allowed"
	observedReadMessage = "To read this Home Assistant, connect it from the application with the household owner's approval."
)

// homeAssistantAttachRequest accepts a Wallet item in place of a direct token.
type homeAssistantAttachRequest struct {
	homeassistant.AttachOwner
	TokenWalletItemID string `json:"token_wallet_item_id,omitempty"`
}

func RegisterHomeAssistantEnrollmentRoutes(r *httpx.Router, store *homeassistant.EnrollmentStore, wallet WalletSecretReferences) {
	r.GET("/api/v1/home-assistant/owners", func(e *httpx.Event) error {
		owner, err := requireAuth(e)
		if err != nil {
			return err
		}
		tenant, err := requireRegistryRouteTenant(e, owner, "homelab.home_assistant.bind")
		if err != nil {
			return err
		}
		if store == nil {
			return httpx.NewAPIError(503, "unavailable", "Local owner enrollment is unavailable", nil)
		}
		result, err := store.List(e.Request.Context(), tenant, owner, e.Request.URL.Query().Get("stack_id"))
		if err != nil {
			return httpx.NewAPIError(409, "enrollment_unavailable", "Owned enrollments could not be read", nil)
		}
		return httpx.Success(e, 200, result)
	})
	r.POST("/api/v1/home-assistant/owners/attach", func(e *httpx.Event) error {
		owner, err := requireAuth(e)
		if err != nil {
			return err
		}
		tenant, err := requireRegistryRouteTenant(e, owner, "homelab.home_assistant.bind")
		if err != nil {
			return err
		}
		if store == nil {
			return httpx.NewAPIError(503, "unavailable", "Local owner enrollment is unavailable", nil)
		}
		var body homeAssistantAttachRequest
		decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 16384))
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&body); err != nil {
			return httpx.BadRequest(e, "Invalid owner attachment", nil)
		}
		var trailing any
		if !errors.Is(decoder.Decode(&trailing), io.EOF) {
			return httpx.BadRequest(e, "Invalid owner attachment", nil)
		}
		req := body.AttachOwner
		if req.ExpectedEffect != nil {
			if err = requireHouseholdOwnerFor(e, tenant, owner); err != nil {
				return err
			}
		}
		var resolveWallet func() (string, error)
		var walletErr error
		if strings.TrimSpace(body.TokenWalletItemID) != "" {
			if req.Token != "" {
				return httpx.BadRequest(e, "Name a Wallet item or a token, not both", nil)
			}
			resolveWallet = func() (string, error) {
				value, lookupErr := wallet.Token(e.Request.Context(), tenant, owner, body.TokenWalletItemID, req.URL)
				walletErr = lookupErr
				return value, lookupErr
			}
		}
		if err = store.Attach(e.Request.Context(), tenant, owner, req, resolveWallet); err != nil {
			if walletErr != nil {
				return writeWalletReferenceDenial(e, walletErr)
			}
			if errors.Is(err, homeassistant.ErrVersionUnsupported) {
				return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, homeAssistantVersionUnsupportedMessage, map[string]any{"reason_code": homeAssistantVersionUnsupported})
			}
			if errors.Is(err, homeassistant.ErrObservedAttachmentDisallowed) {
				return httpx.NewAPIError(http.StatusConflict, ksapi.ErrCodeConflict, observedReadMessage, map[string]any{"reason_code": observedReadDenied})
			}
			if errors.Is(err, homeassistant.ErrInstallationChanged) {
				return httpx.NewAPIError(http.StatusConflict, "attachment_rejected", "Another Home Assistant answers at this address than the one in the current active inventory. Nothing was stored.", map[string]any{"reason_code": homeAssistantInstanceChanged})
			}
			if errors.Is(err, homeassistant.ErrInstallationUnproven) {
				return httpx.NewAPIError(http.StatusConflict, "attachment_rejected", "The active Home Assistant installation could not be proven at this address, so nothing was stored. Observed reads do not require a stored token or administrator access: use the confirmed local read instead.", map[string]any{"reason_code": homeAssistantIdentityUnproven})
			}
			if errors.Is(err, homeassistant.ErrExpectedEffectUnknown) {
				return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "Home Assistant no longer shows this automation or device; read it again", map[string]any{inventoryReasonCodeField: reasonExpectedEffectUnknown})
			}
			return httpx.NewAPIError(409, "attachment_rejected", "An owned pending enrollment, current runtime and authenticated native instance are required", nil)
		}
		return httpx.Success(e, 200, map[string]any{"binding_ref": req.BindingRef, "attached": true})
	})
	r.POST("/api/v1/home-assistant/owners/detach", func(e *httpx.Event) error {
		owner, err := requireAuth(e)
		if err != nil {
			return err
		}
		tenant, err := requireRegistryRouteTenant(e, owner, "homelab.home_assistant.bind")
		if err != nil {
			return err
		}
		if store == nil {
			return httpx.NewAPIError(503, "unavailable", "Local owner enrollment is unavailable", nil)
		}
		var req struct {
			StackID    string `json:"stack_id"`
			BindingRef string `json:"binding_ref"`
		}
		valid := decodeOneDocument(e, &req)
		req.StackID, req.BindingRef = strings.TrimSpace(req.StackID), strings.TrimSpace(req.BindingRef)
		if !valid || req.StackID == "" || req.BindingRef == "" {
			return httpx.BadRequest(e, "Name the stack and the binding to detach", nil)
		}
		cleared, err := store.Detach(e.Request.Context(), tenant, owner, req.StackID, req.BindingRef, inventoryOwnerInPerson(e))
		switch {
		case errors.Is(err, homeassistant.ErrUnauthorized):
			return httpx.NewAPIError(404, "not_found", "Instance binding unavailable", nil)
		case errors.Is(err, homeassistant.ErrManagedAttachment):
			return httpx.NewAPIError(409, "managed_attachment", "kombify operates this instance; release it first", nil)
		case errors.Is(err, homeassistant.ErrPersonalDecision):
			return httpx.NewAPIError(http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner disconnects this Home Assistant, with their own sign-in, because that also ends a backup approval they gave. Nothing was changed. Tell the person to disconnect it themselves under /services/existing.", map[string]any{
				inventoryReasonCodeField: reasonHouseholdDecision,
				consentGuidanceField:     "Open the connections in kombify under /services/existing and disconnect it there with your own sign-in. This also ends a backup approval you gave.",
			})
		case err != nil:
			return httpx.NewInternalServerError("The attachment could not be detached", nil)
		}
		return httpx.Success(e, 200, map[string]any{"binding_ref": req.BindingRef, "attached": false, "cleared_binding_refs": cleared})
	})
}

// decodeOneDocument reads exactly one bounded JSON document of known fields.
func decodeOneDocument(e *httpx.Event, into any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 16384))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into) == nil && errors.Is(decoder.Decode(new(any)), io.EOF)
}
