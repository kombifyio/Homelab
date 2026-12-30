package routes

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/stacks"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/features"
	"github.com/kombifyio/homelab/pkg/httpx"
)

// AppWish is one application a person asked kombify to offer and what became
// of it: open, planned, available or declined with a closed reason.
type AppWish struct {
	Key      string    `json:"app_key"`
	Name     string    `json:"app_name"`
	WishedAt time.Time `json:"wished_at"`
	State    string    `json:"state"`
	Reason   *string   `json:"reason"`
}

// WishedApp names an application. Recognised is true when Homelab's app
// catalogue knows it; the name is then the catalogue's.
type WishedApp struct {
	Key        string `json:"app_key"`
	Name       string `json:"app_name"`
	Recognised bool   `json:"recognised"`
}

// ErrAppWishLimit reports that the person already has as many wishes as one
// account keeps.
var ErrAppWishLimit = errors.New("app wish limit reached")

// AppWishStore keeps the wishes of the platform account. One wish per person
// and application; setting it twice changes nothing.
type AppWishStore interface {
	List(ctx context.Context, ownerID string) ([]AppWish, error)
	Set(ctx context.Context, ownerID string, app WishedApp, wanted bool) error
}

type AppWishRouteConfig struct {
	// Features reads own_application_creation; nil keeps wishes off.
	Features stacks.DecisionReceiptFeatures
	// Store is nil where Homelab runs without the kombify platform.
	Store AppWishStore
}

// RegisterAppWishRoutes registers a person's wishes for applications kombify
// does not offer yet.
func RegisterAppWishRoutes(r *httpx.Router, cfg AppWishRouteConfig) {
	h := &appWishHandlers{cfg}
	r.GET("/api/v1/app-wishes", h.list)
	r.POST("/api/v1/app-wishes", h.wish)
	r.DELETE("/api/v1/app-wishes/{appKey}", h.withdraw)
}

type appWishHandlers struct{ AppWishRouteConfig }

type appWishListResponse struct {
	Wishes []AppWish `json:"wishes"`
}

type appWishRequest struct {
	// Name is the application as the person calls it.
	Name string `json:"name"`
}

func (h *appWishHandlers) owner(e *httpx.Event) (string, error) {
	owner, _, ok := authenticatedUser(e)
	if !ok {
		return "", httpx.RejectUnauthorized(e, "Authentication required")
	}
	enabled := false
	if h.Features != nil {
		var err error
		enabled, err = h.Features.IsEnabled(e.Request.Context(), features.OwnApplicationCreation, owner)
		enabled = enabled && err == nil
	}
	if !enabled {
		return "", httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Own applications are not available yet", map[string]any{"reason_code": "own_application_creation_disabled"})
	}
	if h.Store == nil {
		return "", httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "App wishes need a kombify account", map[string]any{"reason_code": "app_wishes_unavailable"})
	}
	return owner, nil
}

func (h *appWishHandlers) list(e *httpx.Event) error {
	owner, err := h.owner(e)
	if err != nil {
		return err
	}
	wishes, err := h.Store.List(e.Request.Context(), owner)
	if err != nil {
		return appWishFailure(e, err)
	}
	if wishes == nil {
		wishes = []AppWish{}
	}
	return httpx.Success(e, http.StatusOK, appWishListResponse{Wishes: wishes})
}

func (h *appWishHandlers) wish(e *httpx.Event) error {
	owner, err := h.owner(e)
	if err != nil {
		return err
	}
	var request appWishRequest
	if err := e.BindJSON(&request); err != nil {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Invalid request body", nil)
	}
	app, ok := wishedApp(request.Name)
	if !ok {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Name the application with letters and digits, at most 60 characters", map[string]any{"reason_code": "app_wish_name_invalid"})
	}
	if err := h.Store.Set(e.Request.Context(), owner, app, true); err != nil {
		return appWishFailure(e, err)
	}
	return httpx.Success(e, http.StatusOK, app)
}

func (h *appWishHandlers) withdraw(e *httpx.Event) error {
	owner, err := h.owner(e)
	if err != nil {
		return err
	}
	key := e.Request.PathValue("appKey")
	if !appWishKey.MatchString(key) {
		return httpx.Reject(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, "Unknown application", map[string]any{"reason_code": "app_wish_name_invalid"})
	}
	if err := h.Store.Set(e.Request.Context(), owner, WishedApp{Key: key, Name: key}, false); err != nil {
		return appWishFailure(e, err)
	}
	return e.NoContent(http.StatusNoContent)
}

func appWishFailure(e *httpx.Event, err error) error {
	if errors.Is(err, ErrAppWishLimit) {
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, "You have reached the number of wishes one account keeps; withdraw one first", map[string]any{"reason_code": "app_wish_limit_reached"})
	}
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "App wishes are unavailable right now", map[string]any{"reason_code": "app_wishes_unavailable"})
}

var (
	// Both shapes are the checks of the platform's app_wishes table.
	appWishKey  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	appWishName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9 .+_-]{0,58}[A-Za-z0-9+])?$`)
	notKeyChars = regexp.MustCompile(`[^a-z0-9]+`)
)

// wishedApp names the application a person typed. The catalogue's id and name
// win, so that "Paperless NGX" and "paperless-ngx" are one wish.
func wishedApp(typed string) (WishedApp, bool) {
	name := strings.Join(strings.Fields(typed), " ")
	if !appWishName.MatchString(name) {
		return WishedApp{}, false
	}
	key := strings.Trim(notKeyChars.ReplaceAllString(strings.ToLower(strings.ReplaceAll(name, "+", " plus ")), "-"), "-")
	if entry := appcatalog.Match(appcatalog.Subject{Name: key}); entry != nil && !entry.Infra && appWishKey.MatchString(entry.ID) && namesEntry(key, entry) {
		known := WishedApp{Key: entry.ID, Name: entry.DisplayName, Recognised: true}
		if !appWishName.MatchString(known.Name) {
			known.Name = name
		}
		return known, true
	}
	return WishedApp{Key: key, Name: name}, appWishKey.MatchString(key)
}

// namesEntry reports whether every word of the typed key belongs to the entry.
// Match also recognises an application inside a longer name, which is right for
// a container and wrong for "plex alternative".
func namesEntry(key string, entry *appcatalog.Entry) bool {
	own := entry.ID + "-" + strings.Trim(notKeyChars.ReplaceAllString(strings.ToLower(entry.DisplayName), "-"), "-")
	if strings.Contains(strings.ReplaceAll(own, "-", ""), strings.ReplaceAll(key, "-", "")) {
		return true
	}
	words := strings.Split(own, "-")
	for _, word := range strings.Split(key, "-") {
		if !slices.Contains(words, word) {
			return false
		}
	}
	return true
}
