package routes

import (
	"errors"
	"net/http"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/unifier"
)

func (api *UnifierAPI) handleListStackKits(e *httpx.Event) error {
	if _, err := requireUnifierAuth(e); err != nil {
		return err
	}
	result, err := api.engine.ListStackKitInfo()
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "StackKits metadata could not be read", err.Error())
	}

	return httpx.Success(e, http.StatusOK, result)
}

func (api *UnifierAPI) handleGetStackKit(e *httpx.Event) error {
	if _, err := requireUnifierAuth(e); err != nil {
		return err
	}
	name := e.Request.PathValue("name")
	if name == "" {
		return httpx.BadRequest(e, "StackKit name is required")
	}

	info, err := api.engine.GetStackKitInfo(name)
	if err != nil {
		if errors.Is(err, stackkitrelease.ErrKitMetadataNotFound) {
			return httpx.NotFound(e, "StackKit not found")
		}
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "StackKits metadata could not be read", err.Error())
	}
	return httpx.Success(e, http.StatusOK, info)
}

func (api *UnifierAPI) handleListAddons(e *httpx.Event) error {
	if _, err := requireUnifierAuth(e); err != nil {
		return err
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Add-on catalog could not be read", err.Error())
	}

	result := catalog.AddOnViews()
	return httpx.Success(e, http.StatusOK, map[string]any{"addons": result, "count": len(result)})
}

func (api *UnifierAPI) handleDetectAddons(e *httpx.Event) error {
	if _, err := requireUnifierAuth(e); err != nil {
		return err
	}
	body, tooLarge, err := readRequestBodyLimited(e.Request.Body, maxUnifierRequestBodyBytes)
	if err != nil {
		return httpx.BadRequest(e, "failed to read request body")
	}
	if tooLarge {
		return httpx.Error(e, http.StatusRequestEntityTooLarge, ksapi.ErrCodeBadRequest, "request body exceeds size limit", nil)
	}
	if len(body) == 0 {
		return httpx.BadRequest(e, "request body cannot be empty")
	}

	input, err := api.loader.LoadInputBytes(body)
	if err != nil {
		return httpx.BadRequest(e, "parse error: "+err.Error())
	}
	spec := unifier.NormalizeInputSpec(input)
	if spec == nil {
		return httpx.BadRequest(e, "spec cannot be nil")
	}

	result := api.pipeline.DetectAddons(spec)
	return httpx.Success(e, http.StatusOK, map[string]any{
		"addons":       result.Addons,
		"skippedCount": result.SkippedCount,
		"totalChecked": result.TotalChecked,
	})
}

// handleUseCaseCatalog serves the StackKits use-case catalog. The Unifier and
// Wizard consume the image-published catalog when HOMELAB_STACKKIT_USE_CASE_CATALOG
// is set, otherwise the catalog generated from the pinned StackKits module.
// They never load CUE from a STACKKITS_REPO checkout.
func (api *UnifierAPI) handleUseCaseCatalog(e *httpx.Event) error {
	return serveUseCaseCatalog(e, func(catalog stackkitrelease.UseCaseCatalog, delivery specv2.CatalogDelivery) map[string]any {
		payload := stackkitrelease.CreationCatalogPayload(catalog, delivery.Goals, delivery.Known, delivery.Statuses)
		payload["catalog_sha256"] = catalog.OfferedDigest()
		return payload
	})
}

// handleUseCaseSummary answers the same offer in short, for an agent that
// looks whether a use case covers an application before it creates one as an
// own application. The full catalog is too large for a conversation.
func (api *UnifierAPI) handleUseCaseSummary(e *httpx.Event) error {
	return serveUseCaseCatalog(e, func(catalog stackkitrelease.UseCaseCatalog, delivery specv2.CatalogDelivery) map[string]any {
		return stackkitrelease.UseCaseSummaryPayload(catalog, delivery.Goals, delivery.Known)
	})
}

func serveUseCaseCatalog(e *httpx.Event, project func(stackkitrelease.UseCaseCatalog, specv2.CatalogDelivery) map[string]any) error {
	ownerID, err := requireUnifierAuth(e)
	if err != nil {
		return err
	}
	// Without a tenant scope the catalog is still readable; it then offers
	// no use case that needs a per-tenant admission.
	tenantID, tenantErr := tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, "homelab.stackkits.use-cases")
	if tenantErr != nil {
		tenantID = ""
	}
	catalog, err := stackkitrelease.ResolveUseCaseCatalog()
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"StackKits use-case catalog could not be read", err.Error())
	}
	// Offer only what this person receives in full: the same flag decision
	// that admits a Wiki installation in a Wizard run decides its card.
	catalog = jobs.OfferedUseCaseCatalog(catalog, features.ManagedWikiInstallEnabled(e.Request.Context(), ownerID, tenantID))
	// Deliverability comes from the same compatibility manifest that
	// AuthorGoals gates on, so the card cannot promise something the
	// authoring path will drop. Five of the ten catalogued use cases have no
	// standalone-compose delivery in the pinned release; the wizard offered
	// them with nothing said, and a selected undeliverable goal is stored as
	// an unmapped goal and activated later by design - so this reports the
	// fact rather than removing the choice.
	delivery, deliverErr := specv2.CatalogDeliveryForRelease(catalog.Release)
	if deliverErr != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal,
			"StackKits delivery compatibility could not be read", deliverErr.Error())
	}
	return httpx.Success(e, http.StatusOK, project(catalog, delivery))
}
