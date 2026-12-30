package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/kombifyio/homelab/internal/routes"
)

const appWishesPath = "/api/v1/internal/app-wishes"

// cloudAppWishes keeps a person's app wishes in the platform account, where
// Administration counts them. Homelab stores none.
type cloudAppWishes struct{ cloud *managedAppBudgetReader }

func (w cloudAppWishes) List(ctx context.Context, ownerID string) ([]routes.AppWish, error) {
	var answer struct {
		Wishes []routes.AppWish `json:"wishes"`
	}
	_, err := w.cloud.call(ctx, http.MethodGet, appWishesPath, "app-wishes:read", ownerID, "", nil, &answer)
	return answer.Wishes, err
}

func (w cloudAppWishes) Set(ctx context.Context, ownerID string, app routes.WishedApp, wanted bool) error {
	body, err := json.Marshal(map[string]any{"app_key": app.Key, "app_name": app.Name, "recognised": app.Recognised, "wanted": wanted})
	if err != nil {
		return err
	}
	var answer struct {
		Outcome string `json:"outcome"`
	}
	_, err = w.cloud.call(ctx, http.MethodPut, appWishesPath, "app-wishes:write", ownerID, "", body, &answer)
	var refusal *cloudRefusal
	if errors.As(err, &refusal) && refusal.reason == "app_wish_limit_reached" {
		return routes.ErrAppWishLimit
	}
	return err
}
