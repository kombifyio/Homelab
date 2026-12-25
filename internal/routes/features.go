// Package routes provides custom HTTP routes for kombifyHomelab API.
package routes

import (
	"net/http"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
)

// featureResponseTypeKey is the shared JSON key for type fields in route
// responses (also used by registry and managed-runtime projections).
const featureResponseTypeKey = "type"

// FeatureFlagsResponse represents the feature flags API response
type FeatureFlagsResponse struct {
	Security []features.FlagState `json:"security"`
	Beta     []features.FlagState `json:"beta"`
	UX       []features.FlagState `json:"ux"`
	// HomeChanges says why this account cannot change a running homelab:
	// plan_required or owner_decides, the reason code the refused change
	// itself carries. Empty when nothing is known to stand in the way, and
	// always on a self-hosted installation.
	HomeChanges string `json:"home_changes,omitempty"`
}

// RegisterFeatureFlagRoutes adds the read-only feature flag API endpoint.
// Flag management is central (Cloudflare Edge/OpenFeature entitlements); the local API only lists
// effective flags for the authenticated user.
func RegisterFeatureFlagRoutes(r *httpx.Router, svc *features.Service) {
	if svc == nil {
		return
	}

	handlers := featureRouteHandlers{svc: svc}
	r.GET("/api/v1/features", handlers.listFeatures)
}

type featureRouteHandlers struct {
	svc *features.Service
}

func (h featureRouteHandlers) listFeatures(e *httpx.Event) error {
	userID, isInstanceOwner, ok := authenticatedUser(e)
	if !ok {
		return httpx.Unauthorized(e, "")
	}

	flagsByCategory, err := h.svc.GetFlagsByCategory(e.Request.Context(), userID, isInstanceOwner)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to load features", nil)
	}
	response := featureFlagsResponse(flagsByCategory)
	response.HomeChanges = homeChangesRefusal(e, userID)
	return httpx.Success(e, http.StatusOK, response)
}

func homeChangesRefusal(e *httpx.Event, userID string) string {
	if !middleware.OwnerInPerson(e.Request.Context()) {
		return ""
	}
	if household := householdOwnerFromEvent(e); household != "" && household != userID {
		return tenantguard.ReasonOwnerDecides
	}
	if tenantguard.PlanMissing(e.Request.Context(), requestExplicitTenantID(e), userID, tenantguard.ChangeEntitlement) {
		return tenantguard.ReasonPlanRequired
	}
	return ""
}

func featureFlagsResponse(flagsByCategory map[features.Category][]features.FlagState) FeatureFlagsResponse {
	return FeatureFlagsResponse{
		Security: flagsByCategory[features.CategorySecurity],
		Beta:     flagsByCategory[features.CategoryBeta],
		UX:       flagsByCategory[features.CategoryUX],
	}
}
