package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	commonauthflow "github.com/kombifyio/homelab/internal/gocommon/authflow"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/middleware"
)

func enrichV2SessionIdentityFromMembership(ctx context.Context, store controlplane.AuthStore, defaultTenant string, saasMode bool, claims *authsession.Claims, id *identity.Identity) (*controlplane.Membership, error) {
	if claims == nil {
		return nil, nil
	}
	claimedTenant, claimedOrg := claims.TenantID, claims.OrgID
	if saasMode {
		// An older session's organization membership is no source for the
		// person's own home: its role is not carried over.
		claimedTenant, claimedOrg = personTenantID(claimedTenant, id.UserID), personTenantID(claimedOrg, id.UserID)
	}
	// A hosted session never probes a shared fallback tenant; one whose own
	// tenant is shared finds no membership and is refused at projection, so
	// the person signs in again (platform-5oo7ft).
	return enrichIdentityFromMembership(ctx, store, id, hostedMembershipTenants(saasMode, id.UserID, defaultTenant,
		id.OrgID, claimedTenant, claimedOrg, defaultTenant, sharedFallbackTenantID)...)
}

// Preserve the established membership semantics for stable and preview:
// blank status is active, otherwise compare active case-insensitively.
func activeMembership(membership *controlplane.Membership) bool {
	if membership == nil {
		return false
	}
	status := strings.TrimSpace(membership.Status)
	return status == "" || strings.EqualFold(status, "active")
}

// membershipLookupFault refuses a membership read that stopped because the
// caller left, the deadline fired, or the store failed. That result is not a
// missing membership: it must not clear the session or ask for reprojection,
// and it must not continue as an authenticated request. It names the service
// fault with 503, never a sign-in matter (workspace AUTHENTICATION.md §6).
func membershipLookupFault(tenantID string, err error) error {
	if err == nil {
		return nil
	}
	logger.Default().Warn("membership_lookup_failed", "error", err, "tenant_id", tenantID)
	return httpx.NewAPIError(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Membership lookup did not finish", nil)
}

func enrichIdentityFromMembership(ctx context.Context, store controlplane.AuthStore, id *identity.Identity, tenantIDs ...string) (*controlplane.Membership, error) {
	if store == nil || id == nil || !id.IsAuthenticated() || strings.TrimSpace(id.UserID) == "" {
		return nil, nil
	}
	tenantIDs = uniqueNonEmptyStrings(tenantIDs...)
	if len(tenantIDs) == 0 {
		return nil, nil
	}
	// A Gateway context token is bound by the database to one subject and org.
	// After that tenant has no membership, probing legacy/default tenants would
	// turn their expected absence into ErrContextMismatch and reject every
	// request from a signed-in owner whose personal membership is not projected
	// yet. The owner-tenant projection below remains the recovery path.
	if tenantdb.ContextTokenFromContext(ctx) != "" {
		tenantIDs = tenantIDs[:1]
	}
	for _, tenantID := range tenantIDs {
		membership, err := store.GetMembership(ctx, tenantID, id.UserID)
		// Absence is an answer; a store fault is not. Falling through to a nil
		// membership would make the session middleware clear the cookie of a
		// signed-in person over a database hiccup.
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return nil, err
		}
		if membership == nil || !activeMembership(membership) {
			continue
		}
		appendMembershipRole(id, membership)
		return membership, nil
	}
	return nil, nil
}

// applyOwnerTenantFallback resolves a SaaS identity without any tenant scope
// onto its own subject (owner tenant). This is the deterministic last rung
// shared by the gateway and browser-session paths: a user without an
// organization claim and without any control-plane membership resolves the
// SAME tenant on every surface (one-truth rule) instead of silently seeing
// the legacy path, the shared default tenant, or a fail-closed denial.
func applyOwnerTenantFallback(id *identity.Identity, saasMode bool) {
	if !saasMode || id == nil || !id.IsAuthenticated() {
		return
	}
	if strings.TrimSpace(id.OrgID) != "" {
		return
	}
	if userID := strings.TrimSpace(id.UserID); userID != "" {
		id.OrgID = canonicalOwnerTenantID(userID)
	}
}

func hydrateIdentityTenantFromMembership(id *identity.Identity, membership *controlplane.Membership) {
	if id == nil || membership == nil {
		return
	}
	if strings.TrimSpace(id.OrgID) != "" {
		return
	}
	if tenantID := strings.TrimSpace(membership.TenantID); tenantID != "" {
		id.OrgID = tenantID
	}
}

// appendMembershipRole is the one place a stored membership role enters the
// identity. A membership that came from kombify Cloud sign-in never contributes
// a role, whatever its stored role_key says: a kombify platform role must not
// count as owner or administrator, and rows written before Cloud sign-in
// stopped storing it may still carry one. Only the local owner membership of a
// self-hosted installation (provider "local") brings its role.
func appendMembershipRole(id *identity.Identity, membership *controlplane.Membership) {
	if membership == nil || strings.EqualFold(strings.TrimSpace(membership.ProviderKey), "cloud") {
		return
	}
	appendIdentityRole(id, membership.RoleKey)
}

func appendIdentityRole(id *identity.Identity, role string) {
	if id == nil {
		return
	}
	role = strings.TrimSpace(role)
	if role == "" {
		return
	}
	for _, existing := range id.Roles {
		if strings.EqualFold(strings.TrimSpace(existing), role) {
			return
		}
	}
	id.Roles = append(id.Roles, role)
}

func uniqueNonEmptyStrings(values ...string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		key := strings.ToLower(value)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, value)
	}
	return out
}

// v2CloudUserUpsert persists the authenticated cloud identity into the Postgres
// control plane (techstack_users + techstack_memberships) at login time,
// replacing the retired PocketBase users/user_links collections. The OIDC
// subject is the canonical user id; the membership carries the provider link
// (provider_key=cloud, subject_id=<oidc subject>). Auth is now a single
// Postgres-backed authority. The membership lands only under the tenant
// resolved by the login-time TenantResolver; cloud identities never gain a
// second membership in a shared fallback tenant.
func v2CloudUserUpsert(authStore controlplane.AuthStore, saasMode bool, configuredDefault string, entitlements cloudEntitlementReader) commonauthflow.UserUpsert {
	if authStore == nil {
		return nil
	}
	return func(ctx context.Context, claims *oidcclient.Claims, resolvedTenant string, _ string) error {
		if claims == nil {
			return fmt.Errorf("cloud user claims are required")
		}
		subject := strings.TrimSpace(claims.Subject)
		if subject == "" {
			return fmt.Errorf("cloud user subject is required")
		}
		email := strings.TrimSpace(claims.Email)
		if email == "" {
			return fmt.Errorf("cloud user email is required")
		}
		tenantID := strings.TrimSpace(resolvedTenant)
		if tenantID == "" {
			return fmt.Errorf("resolved cloud tenant is required")
		}
		if operatortenant.IsReserved(tenantID) {
			return operatortenant.ErrReserved
		}
		// A shared fallback tenant ("default" or the configured default) is never
		// a hosted person's home: a membership there lets every member read every
		// other member's Homelab objects (platform-5oo7ft). Only test and demo
		// identities may still land in it.
		if hostedSharedTenantRefused(saasMode, subject, tenantID, configuredDefault) {
			return errSharedTenantRefused
		}
		const activeStatus = "active"
		tenantRecord := controlplane.Tenant{ID: tenantID}
		if saasMode {
			tenantRecord = controlplane.Tenant{
				ID: tenantID, DisplayName: tenantID, Kind: "saas", Status: activeStatus,
			}
			if strings.HasPrefix(tenantID, orgTenantPrefix) {
				tenantRecord.ExternalOrgID = tenantID
			}
		}
		if _, err := authStore.UpsertTenant(ctx, tenantRecord); err != nil {
			return fmt.Errorf("upsert tenant: %w", err)
		}
		if _, err := authStore.UpsertUser(ctx, controlplane.User{
			ID:           subject,
			PrimaryEmail: email,
			DisplayName:  strings.TrimSpace(claims.Name),
			Metadata:     map[string]any{"email_verified": claims.Raw["email_verified"] == true},
		}); err != nil {
			return fmt.Errorf("upsert cloud user: %w", err)
		}
		// A kombify platform role is no membership role: every Cloud sign-in is a
		// plain member of its tenant and the role claim is not stored.
		membershipMetadata := map[string]any{}
		// The membership fallback grants come from Administration's committed projection, never from
		// a token claim. An unreadable projection persists none (fail closed); the next login retries.
		if saasMode && entitlements != nil {
			granted, err := entitlements.Current(ctx, subject, tenantID)
			switch {
			case err != nil:
				slog.Warn("cloud_membership_entitlements_unavailable", "error", err)
			case len(granted) > 0:
				membershipMetadata["entitlements"] = granted
			}
		}
		if _, err := authStore.UpsertMembership(ctx, controlplane.Membership{
			ID:          tenantID + ":" + subject,
			TenantID:    tenantID,
			UserID:      subject,
			RoleKey:     "member",
			ProviderKey: "cloud",
			SubjectID:   subject,
			Metadata:    membershipMetadata,
		}); err != nil {
			return fmt.Errorf("upsert cloud membership: %w", err)
		}
		return nil
	}
}

// contextWithMembershipAuthorization retains server-owned membership grants
// for Inventory authorization. Membership metadata is never a flag decision.
func contextWithMembershipAuthorization(ctx context.Context, membership *controlplane.Membership) context.Context {
	if ctx == nil || membership == nil {
		return ctx
	}
	entitlements := stringSliceFromAny(membership.Metadata["entitlements"])
	if len(entitlements) == 0 {
		return ctx
	}
	// Membership grants are persisted, not Edge-signed: they go into their
	// own bucket so provider-mutating consumers (capacity policy, job authority
	// snapshots) keep failing closed without a verified v2 envelope, while
	// Inventory reads may accept the fallback explicitly.
	if _, ok := middleware.MembershipEntitlementsFromContext(ctx); !ok {
		ctx = middleware.WithMembershipEntitlements(ctx, entitlements...)
	}
	return ctx
}

func stringSliceFromAny(value any) []string {
	switch v := value.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if item = strings.TrimSpace(item); item != "" {
				out = append(out, item)
			}
		}
		return out
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
		return out
	default:
		return nil
	}
}
