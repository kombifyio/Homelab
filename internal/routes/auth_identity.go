package routes

import (
	"context"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func authenticatedUserID(e *httpx.Event) (string, bool) {
	userID, _, ok := authenticatedUser(e)
	return userID, ok
}

// authenticatedUser returns the signed-in subject, whether it is the instance
// owner, and whether a subject exists at all.
func authenticatedUser(e *httpx.Event) (string, bool, bool) {
	if e == nil {
		return "", false, false
	}
	if e.Auth != nil && e.Auth.Id != "" {
		return e.Auth.Id, identityIsInstanceOwner(e.Auth.Identity), true
	}
	if e.Request != nil {
		if id := identity.FromContext(e.Request.Context()); id != nil && id.IsAuthenticated() {
			return id.UserID, identityIsInstanceOwner(id), true
		}
	}
	return "", false, false
}

// authenticatedRequestContext returns e.Request.Context() for owner-only
// projections, with the caller also present when authentication was attached via
// e.Auth. The user and the organization always come from one identity: when
// e.Auth and the context name different users or organizations, the context
// carries no identity and nothing owner-only is shown.
func authenticatedRequestContext(e *httpx.Event) context.Context {
	if e == nil || e.Request == nil {
		return context.Background()
	}
	ctx := e.Request.Context()
	if e.Auth == nil || strings.TrimSpace(e.Auth.Id) == "" {
		return ctx
	}
	attached := &identity.Identity{UserID: strings.TrimSpace(e.Auth.Id), OrgID: strings.TrimSpace(e.Auth.GetString("org_id"))}
	if own := e.Auth.Identity; own != nil {
		if strings.TrimSpace(own.UserID) != attached.UserID {
			return identity.NewContext(ctx, nil)
		}
		attached = own
	}
	current := identity.FromContext(ctx)
	if current == nil {
		return identity.NewContext(ctx, attached)
	}
	currentOrg, attachedOrg := strings.TrimSpace(current.OrgID), strings.TrimSpace(attached.OrgID)
	if strings.TrimSpace(current.UserID) != strings.TrimSpace(attached.UserID) ||
		(currentOrg != "" && attachedOrg != "" && currentOrg != attachedOrg) {
		return identity.NewContext(ctx, nil)
	}
	if currentOrg == "" && attachedOrg != "" {
		return identity.NewContext(ctx, attached)
	}
	return ctx
}

// identityIsInstanceOwner reports owner rights over one self-hosted
// installation: the local owner holds the "admin" membership of their own
// installation. The hosted product has no instance owner. A kombify platform
// role (admin, super_admin, global_admin, developer, manager) is not owner
// authority there: a signed-in person of the hosted product sees and does what
// their own subscription and their own data allow, whatever role the platform
// holds for them.
func identityIsInstanceOwner(id *identity.Identity) bool {
	if id == nil || tenantguard.Active() {
		return false
	}
	return id.HasRole("admin")
}

// inventoryOwnerInPerson complements the resource's owner check. A hosted
// call needs the Gateway's signed personal session. A local call also needs
// the cookie pair set at sign-in, as for owner decisions on action cards.
func inventoryOwnerInPerson(e *httpx.Event) bool {
	owner, _, ok := authenticatedUser(e)
	if !ok {
		return false
	}
	return inventoryOwnerInPersonFor(e, "", owner)
}

// inventoryOwnerInPersonFor verifies that the request carries the personal
// sign-in of the named household owner (and tenant, when scoped), never an
// agent, tool key, delegated token or a different signed person.
func inventoryOwnerInPersonFor(e *httpx.Event, tenant, owner string) bool {
	authOwner, _, ok := authenticatedUser(e)
	return ok && strings.TrimSpace(authOwner) == strings.TrimSpace(owner) && stacks.OwnerInPersonFor(e, tenant, owner)
}

func requireInstanceOwner(e *httpx.Event) error {
	ok, err := requireInstanceOwnerAccess(e)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.ErrResponseWritten
	}
	return nil
}

func requireInstanceOwnerAccess(e *httpx.Event) (bool, error) {
	if e != nil && e.Request != nil && identityIsInstanceOwner(identity.FromContext(e.Request.Context())) {
		return true, nil
	}
	return false, httpx.Reject(e, http.StatusForbidden, api.ErrCodeForbidden, "Instance owner access required", nil)
}
