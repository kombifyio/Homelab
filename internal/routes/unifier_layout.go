package routes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/layoutadvice"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	kscore "github.com/kombifyio/homelab/pkg/core"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// LayoutRecommendationRouteConfig wires the layout recommendation routes.
type LayoutRecommendationRouteConfig struct {
	Service *layoutadvice.Service
	// Features reads the owner's modern_homelab_founding flag; without it a
	// layout with a Modern Cloud placement is never verified.
	Features interface {
		IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error)
	}
}

// NewLayoutWorkerInventory exposes the Unifier's owner-scoped worker
// inventory (the same facts the wizard recommendation reads) to the layout
// advice service.
func NewLayoutWorkerInventory(workers controlplane.WorkerStore) (layoutadvice.WorkerInventory, error) {
	api, err := NewUnifierAPI(workers)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, tenantID, ownerID string) ([]kscore.Worker, error) {
		inventory, _, err := api.fetchRecommendationInventory(ctx, tenantID, ownerID, "")
		// Preserve the registry's heartbeat cut-off when projecting this
		// inventory to layout advice, which otherwise sees only workers.
		for index, worker := range inventory.Workers {
			if inventory.StaleWorkerIDs[worker.ID] {
				inventory.Workers[index].Status = "stale"
			}
		}
		return inventory.Workers, err
	}, nil
}

// RegisterLayoutRecommendationRoutes adds the Recommendation/v1 surface for
// layouts. Acceptance happens inside the wizard run that carries it out, so
// the advice and its execution share one revalidation (owner decision D2).
func RegisterLayoutRecommendationRoutes(r *httpx.Router, cfg LayoutRecommendationRouteConfig) {
	h := layoutRecommendationHandlers{service: cfg.Service, features: cfg.Features}
	r.GET("/api/v1/unifier/layout/blueprints/gallery", h.blueprintGallery)
	r.POST("/api/v1/unifier/layout/blueprints/preview", h.previewBlueprint)
	r.POST("/api/v1/unifier/layout/blueprints/fork", h.forkBlueprint)
	r.POST("/api/v1/unifier/layout/recommendations", h.preview)
	r.GET("/api/v1/unifier/layout/recommendations", h.list)
	r.GET("/api/v1/unifier/layout/recommendations/{id}", h.get)
	r.POST("/api/v1/unifier/layout/recommendations/{id}/reject", h.reject)
	r.POST("/api/v1/unifier/layout/recommendations/{id}/snooze", h.snooze)
}

type layoutRecommendationHandlers struct {
	service  *layoutadvice.Service
	features interface {
		IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error)
	}
}

func (h layoutRecommendationHandlers) scope(e *httpx.Event) (layoutadvice.Scope, error) {
	ownerID, err := requireUnifierAuth(e)
	if err != nil {
		return layoutadvice.Scope{}, err
	}
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.unifier.layout")
	if tenantErr != nil {
		return layoutadvice.Scope{}, tenantErr
	}
	if h.service == nil {
		return layoutadvice.Scope{}, httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Layout recommendations are unavailable", map[string]any{"reason_code": "layout_recommendations_unavailable", "retryable": true})
	}
	cloudPlacement := false
	if h.features != nil {
		enabled, flagErr := h.features.IsEnabled(e.Request.Context(), features.ModernHomelabFounding, ownerID)
		cloudPlacement = flagErr == nil && enabled
	}
	return layoutadvice.Scope{TenantID: tenantID, OwnerID: ownerID, CloudPlacement: cloudPlacement,
		WikiAdmitted: features.ManagedWikiInstallEnabled(e.Request.Context(), ownerID, tenantID)}, nil
}

func (h layoutRecommendationHandlers) blueprintGallery(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	view, err := h.service.BlueprintGallery(e.Request.Context(), scope)
	if err != nil {
		return layoutAdviceError(e, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

func (h layoutRecommendationHandlers) previewBlueprint(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	var request layoutadvice.BlueprintRequest
	if err := decodeClosedJSON(e, &request); err != nil {
		return err
	}
	preview, err := h.service.PreviewBlueprint(e.Request.Context(), scope, request)
	if err != nil {
		return layoutAdviceError(e, err)
	}
	return httpx.Success(e, http.StatusOK, preview)
}

func (h layoutRecommendationHandlers) forkBlueprint(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	var request layoutadvice.BlueprintForkInput
	if err := decodeClosedJSON(e, &request); err != nil {
		return err
	}
	result, err := h.service.ForkBlueprint(e.Request.Context(), scope, request)
	if err != nil {
		return layoutAdviceError(e, err)
	}
	return httpx.Success(e, http.StatusOK, result)
}

func (h layoutRecommendationHandlers) preview(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	var selection layoutadvice.Selection
	if err := decodeClosedJSON(e, &selection); err != nil {
		return err
	}
	if selection.Flow != layoutadvice.FlowAddServer && selection.Flow != layoutadvice.FlowAddUseCase {
		return httpx.BadRequest(e, "flow must be add-server or add-use-case")
	}
	if len(selection.Goals) == 0 {
		return httpx.BadRequest(e, "goals are required")
	}
	view, err := h.service.Preview(e.Request.Context(), scope, selection)
	if err != nil {
		return layoutAdviceError(e, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

func (h layoutRecommendationHandlers) list(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	stackID := strings.TrimSpace(e.Request.URL.Query().Get("stack_id"))
	if stackID == "" {
		return httpx.BadRequest(e, "stack_id is required")
	}
	views, err := h.service.List(e.Request.Context(), scope, stackID)
	if err != nil {
		return layoutAdviceError(e, err)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"recommendations": views})
}

func (h layoutRecommendationHandlers) get(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	view, err := h.service.Get(e.Request.Context(), scope, e.Request.PathValue("id"))
	if err != nil {
		return layoutAdviceError(e, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

func (h layoutRecommendationHandlers) reject(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	if h.service.Records == nil {
		return layoutAdviceError(e, layoutadvice.ErrUnavailable)
	}
	if _, err := h.service.Records.Reject(e.Request.Context(), scope.TenantID, scope.OwnerID, e.Request.PathValue("id"), "", time.Now().UTC()); err != nil {
		return layoutAdviceError(e, err)
	}
	return h.get(e)
}

func (h layoutRecommendationHandlers) snooze(e *httpx.Event) error {
	scope, err := h.scope(e)
	if err != nil {
		return err
	}
	var body struct {
		Until time.Time `json:"until"`
	}
	if err := decodeClosedJSON(e, &body); err != nil {
		return err
	}
	if h.service.Records == nil {
		return layoutAdviceError(e, layoutadvice.ErrUnavailable)
	}
	if _, err := h.service.Records.Snooze(e.Request.Context(), scope.TenantID, scope.OwnerID, e.Request.PathValue("id"), body.Until, "", time.Now().UTC()); err != nil {
		return layoutAdviceError(e, err)
	}
	return h.get(e)
}

func decodeClosedJSON(e *httpx.Event, target any) error {
	body, tooLarge, err := readRequestBodyLimited(e.Request.Body, maxUnifierRequestBodyBytes)
	if err != nil {
		return httpx.BadRequest(e, "failed to read request")
	}
	if tooLarge {
		return httpx.Error(e, http.StatusRequestEntityTooLarge, ksapi.ErrCodeBadRequest, "request body exceeds size limit", nil)
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		if errors.Is(err, specv2.ErrBlueprintInput) {
			return layoutAdviceError(e, err)
		}
		return httpx.BadRequest(e, "invalid request: "+err.Error())
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return httpx.BadRequest(e, "request must contain one JSON object")
	}
	return nil
}

func layoutAdviceError(e *httpx.Event, err error) error {
	switch {
	case errors.Is(err, layoutadvice.ErrStackNotFound), errors.Is(err, actions.ErrRecommendationNotFound):
		return httpx.Error(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Not found", nil)
	case errors.Is(err, layoutadvice.ErrNoSpec):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This homelab has no canonical setup yet", map[string]any{"reason_code": "layout_spec_unavailable", "retryable": false})
	case errors.Is(err, actions.ErrRecommendationState), errors.Is(err, actions.ErrRecommendationDigest):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The recommendation changed; reload it", map[string]any{"reason_code": "layout_recommendation_changed", "retryable": true})
	case errors.Is(err, jobs.ErrManagedWikiInstallNotAdmitted):
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Managed Wiki installation is not enabled for this selection", map[string]any{"reason_code": "managed_wiki_install_disabled", "retryable": false})
	case errors.Is(err, specv2.ErrBlueprintEvaluation):
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "StackKits could not evaluate this configuration", map[string]any{"reason_code": "blueprint_evaluation_failed", "retryable": false})
	case errors.Is(err, specv2.ErrBlueprintInput):
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "Choose one configuration and one target with a valid local binding", map[string]any{"reason_code": "blueprint_input_invalid", "retryable": false})
	case errors.Is(err, layoutadvice.ErrUnavailable), errors.Is(err, specv2.ErrCandidateValidationBusy):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Layout recommendations are unavailable", map[string]any{"reason_code": "layout_recommendations_unavailable", "retryable": true})
	case errors.Is(err, layoutadvice.ErrPinServer):
		// One answer for a foreign, unknown or bare server: nothing tells
		// whether a server id exists outside the owner's deployments.
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "The chosen server is not one of your StackKit deployments' servers", map[string]any{"reason_code": "layout_pin_server_unavailable", "retryable": false})
	case errors.Is(err, layoutadvice.ErrPinInvalid):
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "The chosen server does not fit this selection", map[string]any{"reason_code": "layout_pin_invalid", "retryable": false})
	case errors.Is(err, layoutadvice.ErrSelectionMismatch):
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "The selection cannot be distributed", map[string]any{"reason_code": "layout_selection_invalid", "retryable": false})
	default:
		httpx.RecordDependencyFailure(e, "unifier.layout", err)
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, "The selection cannot be distributed right now", map[string]any{"reason_code": "layout_selection_invalid", "retryable": true})
	}
}
