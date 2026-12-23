package stacks

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/kombifyio/homelab/internal/homerestore"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

const (
	homeRestorePersonOnly = "home_restore_owner_person_only"
	homeRestoreStepUp     = "home_restore_step_up_required"
)

// HomeRestorer shows and starts the restore of a home whose managed server is
// lost.
type HomeRestorer interface {
	Read(ctx context.Context, home homerestore.Home) (*homerestore.View, error)
	Start(ctx context.Context, home homerestore.Home, idempotencyKey string, copyAt time.Time) (*homerestore.View, error)
	// AlwaysShown reports a home that needs its answer without the flag; Continue
	// goes on with an open restore and never starts one.
	AlwaysShown(ctx context.Context, home homerestore.Home) (bool, error)
	Continue(ctx context.Context, home homerestore.Home, copyAt time.Time) (*homerestore.View, error)
}

// CopyKeeper shows and changes who holds the key to a home's copies.
type CopyKeeper interface {
	ReadCopyKey(ctx context.Context, home homerestore.Home) (*homerestore.CopyKeyView, error)
	ChangeCopyKey(ctx context.Context, home homerestore.Home, holder, idempotencyKey string, recovery homerestore.RecoveryCheck) (*homerestore.CopyKeyView, error)
	OpenCopyAccess(ctx context.Context, home homerestore.Home, earlier bool) (*homerestore.CopyAccess, error)
	EndCopyAccess(ctx context.Context, home homerestore.Home) (*homerestore.CopyKeyView, error)
}

// HomeRestoreFlags decides the home_restore flag for the Owner who asks.
type HomeRestoreFlags interface {
	IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error)
}

// HomeRestoreRouteConfig wires the Owner's restore of a home. A nil Restorer
// answers that this installation has none, and so does the home_restore flag
// while it is off, cannot be read or is not wired. A restore that is open stays
// readable and can be continued all the same: its home has no server without it.
// An Owner who alone holds the key of a lost home reads that too: it leads them
// to their access file.
type HomeRestoreRouteConfig struct {
	DeploymentMode config.DeploymentMode
	Restorer       HomeRestorer
	Flags          HomeRestoreFlags
	// CopyKeys is independent of the flag: the Owner can keep the key alone
	// before kombify restores anything.
	CopyKeys CopyKeeper
	Orch     *orchestrator.Orchestrator
}

type homeRestoreHandlers struct {
	crud     crudRouteHandlers
	restorer HomeRestorer
	flags    HomeRestoreFlags
	copyKeys CopyKeeper
	identity WizardIdentityRuntime
}

// RegisterHomeRestoreRoutes registers the preview and the start of a restore.
func RegisterHomeRestoreRoutes(r *httpx.Router, cfg HomeRestoreRouteConfig) {
	h := homeRestoreHandlers{crud: crudRouteHandlers{deploymentMode: cfg.DeploymentMode, stackStore: currentControlPlaneStores().Stacks}, restorer: cfg.Restorer, flags: cfg.Flags, copyKeys: cfg.CopyKeys}
	if cfg.Orch != nil {
		h.identity = orchestratorWizardIdentityRuntime{orch: cfg.Orch}
	}
	r.GET("/api/v1/stacks/{id}/home-restore", h.read)
	r.POST("/api/v1/stacks/{id}/home-restore", h.start)
	registerCopyKeyRoutes(r, h)
}

func (h homeRestoreHandlers) ownedHome(e *httpx.Event) (homerestore.Home, error) {
	e.Response.Header().Set("Cache-Control", "no-store")
	stack, err := h.crud.findOwnedStoreStack(e, e.Request.PathValue("id"))
	if err != nil {
		return homerestore.Home{}, err
	}
	return homerestore.Home{TenantID: stack.TenantID, StackID: stack.ID, OwnerID: stack.OwnerSubjectID}, nil
}

// home is the home of the request; offered is false when the flag is off and
// only an open restore may go on.
func (h homeRestoreHandlers) home(e *httpx.Event) (home homerestore.Home, offered bool, err error) {
	home, err = h.ownedHome(e)
	if err != nil {
		return homerestore.Home{}, false, err
	}
	if h.restorer != nil {
		if h.enabled(e.Request.Context(), home.OwnerID) {
			return home, true, nil
		}
		shown, err := h.restorer.AlwaysShown(e.Request.Context(), home)
		if err != nil {
			return homerestore.Home{}, false, homeRestoreFailure(e, home, err)
		}
		if shown {
			return home, false, nil
		}
	}
	return homerestore.Home{}, false, httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "This Homelab does not offer to restore a home from its copy",
		map[string]any{detailsKeyReasonCode: homerestore.ReasonRestoreNotConfigured, "retryable": false})
}

func (h homeRestoreHandlers) enabled(ctx context.Context, ownerID string) bool {
	if h.flags == nil {
		return false
	}
	enabled, err := h.flags.IsEnabled(ctx, features.HomeRestore, ownerID)
	return err == nil && enabled
}

func (h homeRestoreHandlers) read(e *httpx.Event) error {
	home, _, err := h.home(e)
	if err != nil {
		return err
	}
	view, err := h.restorer.Read(e.Request.Context(), home)
	if err != nil {
		return homeRestoreFailure(e, home, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

type startHomeRestoreRequest struct {
	Confirmed bool      `json:"confirmed"`
	CopyAt    time.Time `json:"copy_at"`
}

// start admits only the Owner in person: no agent, no service and no delegated
// token opens the copy of a home. The hosted service also asks for the same
// fresh second factor as identity recovery: a taken-over browser session alone
// must not cut a server off and open its copy.
func (h homeRestoreHandlers) start(e *httpx.Event) error {
	home, offered, err := h.home(e)
	if err != nil {
		return err
	}
	if !OwnerInPerson(e, h.crud.deploymentMode) {
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Only the owner can start a restore, signed in personally",
			map[string]any{detailsKeyReasonCode: homeRestorePersonOnly, "retryable": false})
	}
	if err := requireFreshOwner(e, h.crud.deploymentMode, homeRestoreStepUp, "A restore needs a fresh multi-factor sign-in"); err != nil {
		return err
	}
	var request startHomeRestoreRequest
	if decodeErr := decodeStrictJSONBody(e.Request.Body, &request); decodeErr != nil || !request.Confirmed || request.CopyAt.IsZero() {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Confirm the restore with the date of the copy from the preview",
			map[string]any{detailsKeyReasonCode: "home_restore_confirmation_required", "retryable": false})
	}
	key, err := readStackLifecycleIdempotencyKey(e.Request)
	if err != nil || key == "" {
		return httpx.Reject(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "Exactly one valid Idempotency-Key header is required",
			map[string]any{detailsKeyReasonCode: "idempotency_key_invalid", "retryable": false})
	}
	// The answer is written after the default write deadline.
	_ = http.NewResponseController(e.Response).SetWriteDeadline(time.Now().Add(homerestore.StartLimit + 15*time.Second))
	var view *homerestore.View
	if offered {
		view, err = h.restorer.Start(e.Request.Context(), home, key, request.CopyAt)
	} else {
		view, err = h.restorer.Continue(e.Request.Context(), home, request.CopyAt)
	}
	if err != nil {
		return homeRestoreFailure(e, home, err)
	}
	return httpx.Success(e, http.StatusAccepted, view)
}

func homeRestoreFailure(e *httpx.Event, home homerestore.Home, err error) error {
	var refusal *homerestore.Refusal
	if errors.As(err, &refusal) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "This home cannot be restored now",
			map[string]any{detailsKeyReasonCode: refusal.Reason, "retryable": refusal.Retryable()})
	}
	logger.Get().Warn("home_restore_unavailable", "stack_id", home.StackID, "error", err)
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The restore of this home cannot be read right now",
		map[string]any{detailsKeyReasonCode: "restore_state_unavailable", "retryable": true})
}
