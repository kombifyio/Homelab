package stacks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/homerestore"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
)

const (
	copyKeyPersonOnly = "copy_key_owner_person_only"
	copyKeyStepUp     = "copy_key_step_up_required"
)

// registerCopyKeyRoutes registers who holds the key to the copies of a home in
// the other location. It has no feature flag: only the Owner in person changes
// it, and nothing changes before a complete copy lies under the new key.
func registerCopyKeyRoutes(r *httpx.Router, h homeRestoreHandlers) {
	r.GET("/api/v1/stacks/{id}/copy-key", h.readCopyKey)
	r.POST("/api/v1/stacks/{id}/copy-key", h.changeCopyKey)
	r.POST("/api/v1/stacks/{id}/copy-key/access", h.openCopyAccess)
	r.DELETE("/api/v1/stacks/{id}/copy-key/access", h.endCopyAccess)
}

func (h homeRestoreHandlers) copyKeyHome(e *httpx.Event) (homerestore.Home, error) {
	home, err := h.ownedHome(e)
	if err == nil && h.copyKeys == nil {
		err = httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "This Homelab keeps no copies of a home in another location",
			map[string]any{detailsKeyReasonCode: homerestore.ReasonNotIncluded, "retryable": false})
	}
	return home, err
}

// personalCopyKeyHome admits only the Owner in person with a fresh second
// factor, by the same rule as the start of a restore.
func (h homeRestoreHandlers) personalCopyKeyHome(e *httpx.Event) (homerestore.Home, error) {
	home, err := h.copyKeyHome(e)
	if err != nil {
		return home, err
	}
	if !OwnerInPerson(e, h.crud.deploymentMode) {
		return home, httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can decide who holds the key, signed in personally",
			map[string]any{detailsKeyReasonCode: copyKeyPersonOnly, "retryable": false})
	}
	return home, requireFreshOwner(e, h.crud.deploymentMode, copyKeyStepUp, "The key of the copies needs a fresh multi-factor sign-in")
}

func withCopyKeyServer(e *httpx.Event, home homerestore.Home) homerestore.Home {
	home.ServerID = strings.TrimSpace(e.Request.URL.Query().Get("server_id"))
	return home
}

func (h homeRestoreHandlers) readCopyKey(e *httpx.Event) error {
	home, err := h.copyKeyHome(e)
	if err != nil {
		return err
	}
	home = withCopyKeyServer(e, home)
	view, err := h.copyKeys.ReadCopyKey(e.Request.Context(), home)
	if err != nil {
		return copyKeyFailure(e, home, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

type changeCopyKeyRequest struct {
	Holder    string `json:"holder"`
	Confirmed bool   `json:"confirmed"`
}

func (h homeRestoreHandlers) changeCopyKey(e *httpx.Event) error {
	home, err := h.personalCopyKeyHome(e)
	if err != nil {
		return err
	}
	var request changeCopyKeyRequest
	if decodeErr := decodeStrictJSONBody(e.Request.Body, &request); decodeErr != nil || !request.Confirmed || request.Holder != "owner" && request.Holder != "kombify" {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Confirm who holds the key: owner or kombify",
			map[string]any{detailsKeyReasonCode: "copy_key_confirmation_required", "retryable": false})
	}
	key, err := readStackLifecycleIdempotencyKey(e.Request)
	if err != nil || key == "" {
		return httpx.Reject(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "Exactly one valid Idempotency-Key header is required",
			map[string]any{detailsKeyReasonCode: "idempotency_key_invalid", "retryable": false})
	}
	// The server is asked first; the answer is written after the default write deadline.
	_ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(homerestore.ChangeLimit + 15*time.Second))
	view, err := h.copyKeys.ChangeCopyKey(e.Request.Context(), home, request.Holder, key, func(ctx context.Context) (bool, error) {
		return h.recoveryConfirmed(ctx, home)
	})
	if err != nil {
		return copyKeyFailure(e, home, err)
	}
	return httpx.Success(e, http.StatusAccepted, view)
}

// recoveryConfirmed asks the server itself: the recovery key is set up, the set
// it opens is written and checked, and the Owner confirmed to keep the key.
func (h homeRestoreHandlers) recoveryConfirmed(ctx context.Context, home homerestore.Home) (bool, error) {
	if h.identity == nil {
		return false, errors.New("this installation cannot ask the server for its recovery key")
	}
	snapshot, err := h.identity.Snapshot(ctx, WizardIdentityRuntimeRequest{TenantID: home.TenantID, OwnerID: home.OwnerID, DeploymentID: home.StackID})
	if err != nil {
		return false, err
	}
	owner := snapshot.Owner
	if owner.RecoveryReady == nil && (owner.Status == "failed" || owner.Status == "unavailable") {
		return false, fmt.Errorf("the server did not say how its recovery key stands: %s %s", owner.Status, owner.ReasonCode)
	}
	return owner.RecoveryReady != nil && *owner.RecoveryReady && owner.Recovery != nil && owner.Recovery.Acknowledged, nil
}

type openCopyAccessRequest struct {
	// Earlier asks for the copies whose server has lost its key.
	Earlier bool `json:"earlier"`
}

func (h homeRestoreHandlers) openCopyAccess(e *httpx.Event) error {
	home, err := h.personalCopyKeyHome(e)
	if err != nil {
		return err
	}
	home = withCopyKeyServer(e, home)
	var request openCopyAccessRequest
	if decodeErr := decodeStrictJSONBody(e.Request.Body, &request); decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Say which copies the access is for",
			map[string]any{detailsKeyReasonCode: "copy_access_request_invalid", "retryable": false})
	}
	_ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(homerestore.AccessLimit + 15*time.Second))
	access, err := h.copyKeys.OpenCopyAccess(e.Request.Context(), home, request.Earlier)
	if err != nil {
		return copyKeyFailure(e, home, err)
	}
	return httpx.Success(e, http.StatusCreated, access)
}

func (h homeRestoreHandlers) endCopyAccess(e *httpx.Event) error {
	home, err := h.personalCopyKeyHome(e)
	if err != nil {
		return err
	}
	home = withCopyKeyServer(e, home)
	view, err := h.copyKeys.EndCopyAccess(e.Request.Context(), home)
	if err != nil {
		return copyKeyFailure(e, home, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

func copyKeyFailure(e *httpx.Event, home homerestore.Home, err error) error {
	if errors.Is(err, homerestore.ErrServerNotFound) {
		return httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Server not found in this homelab",
			map[string]any{detailsKeyReasonCode: "server_not_found", "retryable": false})
	}
	var refusal *homerestore.Refusal
	if errors.As(err, &refusal) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "The key of the copies cannot be handled now",
			map[string]any{detailsKeyReasonCode: refusal.Reason, "retryable": refusal.Retryable()})
	}
	logger.Get().Warn("copy_key_unavailable", "stack_id", home.StackID, "error", err)
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The key of the copies cannot be handled right now",
		map[string]any{detailsKeyReasonCode: "copy_key_state_unavailable", "retryable": true})
}
