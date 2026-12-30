package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/apprecipe"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// App recipes (pkg/apprecipe, homelab.app-recipe/v1): what is needed to set up
// one application, drafted from the catalog's templates or from a Compose text
// the caller hands in, and kept once a server of the tenant proved it. Nothing
// here changes a server or contacts an address the caller names, and a Compose
// text is neither stored nor logged.

const (
	ownApplicationRecipeDefaultPage = 50
	ownApplicationRecipeMaxPage     = 200
	// A Compose text is JSON-escaped in the body and comes with its answers.
	maxOwnApplicationRecipeDraftBytes = 4 * apprecipe.MaxComposeBytes
)

type ownApplicationRecipeDraftRequest struct {
	// App is a key or name; Compose is a Docker Compose text. Exactly one is set.
	App     string `json:"app"`
	Compose string `json:"compose"`
	// IgnoreProven drafts from the catalog although the homelab proved a recipe.
	IgnoreProven bool `json:"ignore_proven"`
	apprecipe.Options
}

type ownApplicationRecipeList struct {
	Recipes []apprecipe.Summary `json:"recipes"`
	Total   int                 `json:"total"`
}

// ownApplicationRecipeScope is the tenant of a caller who may create own
// applications: a recipe is the first step of a creation.
func (h *serviceRuntimeHandlers) ownApplicationRecipeScope(e *httpx.Event) (string, error) {
	owner, _, ok := authenticatedUser(e)
	if !ok {
		return "", httpx.RejectUnauthorized(e, "Authentication required")
	}
	tenant, err := tenantguard.TenantScope(requestExplicitTenantID(e), owner, "homelab.own-applications.recipes")
	if err != nil {
		return "", err
	}
	if !h.ownApplicationCreationEnabled(e.Request.Context(), owner) {
		return "", httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Creating own applications is not available yet", map[string]any{"reason_code": "own_application_creation_disabled"})
	}
	return tenant, nil
}

// provenRecipe reads one stored recipe. One a newer contract no longer admits
// counts as absent: the application is drafted again.
func provenRecipe(stored controlplane.OwnApplicationRecipe) (apprecipe.Recipe, bool) {
	var recipe apprecipe.Recipe
	if json.Unmarshal(stored.Recipe, &recipe) != nil || recipe.Key != stored.Key || recipe.Validate() != nil {
		return recipe, false
	}
	return recipe, true
}

func (h *serviceRuntimeHandlers) provenRecipes(ctx context.Context, tenant string) ([]apprecipe.Recipe, error) {
	if h.recipes == nil {
		return nil, nil
	}
	stored, err := h.recipes.ListOwnApplicationRecipes(ctx, tenant)
	if err != nil {
		return nil, err
	}
	recipes := make([]apprecipe.Recipe, 0, len(stored))
	for _, row := range stored {
		if recipe, ok := provenRecipe(row); ok {
			recipes = append(recipes, recipe)
		}
	}
	return recipes, nil
}

func ownApplicationRecipesUnavailable(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the app recipes", nil)
}

// listOwnApplicationRecipes lists the recipes this homelab proved, newest
// first, and then the applications a recipe can be drafted for.
func (h *serviceRuntimeHandlers) listOwnApplicationRecipes(e *httpx.Event) error {
	tenant, err := h.ownApplicationRecipeScope(e)
	if err != nil {
		return err
	}
	query := e.Request.URL.Query()
	limit, offset := ownApplicationRecipeDefaultPage, 0
	for name, into := range map[string]*int{"limit": &limit, "offset": &offset} {
		if raw := query.Get(name); raw != "" {
			value, err := strconv.Atoi(raw)
			if err != nil || value < 0 || (name == "limit" && (value == 0 || value > ownApplicationRecipeMaxPage)) {
				return httpx.BadRequest(e, "limit is 1 to 200 and offset is not negative", map[string]any{"field": name})
			}
			*into = value
		}
	}
	search := strings.ToLower(strings.TrimSpace(query.Get("q")))
	if len(search) > 120 {
		return httpx.BadRequest(e, "q has at most 120 characters", map[string]any{"field": "q"})
	}
	proven, err := h.provenRecipes(e.Request.Context(), tenant)
	if err != nil {
		return ownApplicationRecipesUnavailable(e)
	}
	catalog, err := apprecipe.List()
	if err != nil {
		return ownApplicationRecipesUnavailable(e)
	}
	list, listed := make([]apprecipe.Summary, 0, len(proven)+len(catalog)), map[string]bool{}
	for _, recipe := range proven {
		list, listed[recipe.Key] = append(list, recipe.Summary()), true
	}
	for _, summary := range catalog {
		if !listed[summary.Key] {
			list = append(list, summary)
		}
	}
	if search != "" {
		list = slices.DeleteFunc(list, func(s apprecipe.Summary) bool {
			return !strings.Contains(strings.ToLower(s.Key+"\n"+s.DisplayName+"\n"+s.Category), search)
		})
		// The proven recipes stay first; within each part the name decides.
		slices.SortStableFunc(list, func(a, b apprecipe.Summary) int { return recipeMatch(a, search) - recipeMatch(b, search) })
	}
	page := list[min(offset, len(list)):min(offset+limit, len(list))]
	return httpx.Success(e, http.StatusOK, ownApplicationRecipeList{Recipes: page, Total: len(list)})
}

// recipeMatch orders the found recipes: the ones this homelab proved, then a
// name that starts with the search, a name that contains it, and the rest.
func recipeMatch(s apprecipe.Summary, search string) int {
	rank, name := 2, strings.ToLower(s.DisplayName)
	switch {
	case strings.HasPrefix(name, search) || strings.HasPrefix(s.Key, search):
		rank = 0
	case strings.Contains(name, search):
		rank = 1
	}
	if s.Evidence.State != apprecipe.EvidenceProven {
		rank += 3
	}
	return rank
}

// getOwnApplicationRecipe returns one recipe with what its document does not
// carry: the one this homelab proved, else the draft of the catalog.
func (h *serviceRuntimeHandlers) getOwnApplicationRecipe(e *httpx.Event) error {
	tenant, err := h.ownApplicationRecipeScope(e)
	if err != nil {
		return err
	}
	key := e.Request.PathValue("recipeKey")
	if !apprecipe.ValidKey(key) {
		return ownApplicationRecipeUnknown(e)
	}
	if h.recipes != nil {
		stored, err := h.recipes.GetOwnApplicationRecipe(e.Request.Context(), tenant, key)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return ownApplicationRecipesUnavailable(e)
		}
		if err == nil {
			if recipe, ok := provenRecipe(*stored); ok {
				draft, err := apprecipe.FromProven(recipe, apprecipe.Options{})
				return ownApplicationRecipeAnswer(e, draft, err)
			}
		}
	}
	draft, err := apprecipe.FromCatalog(key, apprecipe.Options{})
	return ownApplicationRecipeAnswer(e, draft, err)
}

// draftOwnApplicationRecipe drafts a recipe with the caller's answers. It
// stores nothing.
func (h *serviceRuntimeHandlers) draftOwnApplicationRecipe(e *httpx.Event) error {
	tenant, err := h.ownApplicationRecipeScope(e)
	if err != nil {
		return err
	}
	var request ownApplicationRecipeDraftRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, maxOwnApplicationRecipeDraftBytes+1))
	decoder.DisallowUnknownFields()
	var trailing any
	if decoder.Decode(&request) != nil || !errors.Is(decoder.Decode(&trailing), io.EOF) {
		return httpx.BadRequest(e, "One bounded recipe draft request is required", nil)
	}
	app := strings.TrimSpace(request.App)
	if (app == "") == (strings.TrimSpace(request.Compose) == "") {
		return httpx.BadRequest(e, "Name either app or compose", nil)
	}
	if app == "" {
		draft, err := apprecipe.FromCompose([]byte(request.Compose), request.Options)
		return ownApplicationRecipeAnswer(e, draft, err)
	}
	if !request.IgnoreProven {
		proven, err := h.provenRecipes(e.Request.Context(), tenant)
		if err != nil {
			return ownApplicationRecipesUnavailable(e)
		}
		if recipe, ok := apprecipe.FindProven(proven, app); ok {
			draft, err := apprecipe.FromProven(recipe, request.Options)
			return ownApplicationRecipeAnswer(e, draft, err)
		}
	}
	draft, err := apprecipe.FromCatalog(app, request.Options)
	return ownApplicationRecipeAnswer(e, draft, err)
}

func ownApplicationRecipeUnknown(e *httpx.Event) error {
	return httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "No recipe of this application is known. A draft can be made from its Docker Compose text.",
		map[string]any{"reason_code": "app_recipe_unknown"})
}

func ownApplicationRecipeAnswer(e *httpx.Event, draft apprecipe.Draft, err error) error {
	var refused *apprecipe.ComposeError
	switch {
	case errors.Is(err, apprecipe.ErrUnknownApp):
		return ownApplicationRecipeUnknown(e)
	case errors.As(err, &refused):
		return httpx.BadRequest(e, "No recipe can be drafted: "+refused.Error(), map[string]any{"reason_code": "app_recipe_source_refused"})
	case err != nil:
		return ownApplicationRecipesUnavailable(e)
	}
	return httpx.Success(e, http.StatusOK, draft)
}
