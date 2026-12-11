package main

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	commonauthflow "github.com/kombifyio/homelab/internal/gocommon/authflow"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/oidcclient"

	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/auth/testidentity"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/demoguard"
	"github.com/kombifyio/homelab/pkg/logger"
)

// orgTenantPrefix marks control-plane tenants that mirror an Auth0
// organization id (the portal stamps these into app_metadata.org_id).
const orgTenantPrefix = "org_"

// personalTenantPrefix is the cross-product owner-tenant namespace minted by
// kombify-Gateway for identities without an organization claim.
const personalTenantPrefix = "usr:"

// sharedFallbackTenantID is the single-installation default tenant. In SaaS mode no
// hosted identity may resolve to, be provisioned into or be bound to it, nor to
// the configured default tenant (platform-5oo7ft).
const sharedFallbackTenantID = "default"

// isSharedFallbackTenant reports whether tenantID is a shared fallback tenant:
// the literal "default" or the configured default tenant
// (HOMELAB_V2_DEFAULT_TENANT_ID / HOMELAB_AUTH_CLOUD_PROJECT_ID, boot.defaultTenant).
func isSharedFallbackTenant(tenantID string, configuredDefaults ...string) bool {
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return false
	}
	if strings.EqualFold(tenantID, sharedFallbackTenantID) {
		return true
	}
	for _, configured := range configuredDefaults {
		if configured = strings.TrimSpace(configured); configured != "" && strings.EqualFold(tenantID, configured) {
			return true
		}
	}
	return false
}

// hostedSharedTenantRefused reports whether subject must not use tenantID: in
// SaaS mode a shared fallback tenant would let every member read every other
// member's Homelab objects, so only test and demo identities
// (testidentity.IsTestSubject covers both) may still use it.
func hostedSharedTenantRefused(saasMode bool, subject, tenantID, configuredDefault string) bool {
	return saasMode && (operatortenant.IsReserved(tenantID) || isSharedFallbackTenant(tenantID, configuredDefault) && !testidentity.IsTestSubject(subject))
}

// hostedMembershipTenants is the membership probe list for subject: unchanged
// outside SaaS mode. Hosted requests never probe the operator scope; only
// test and demo identities may probe the shared fallback tenant.
func hostedMembershipTenants(saasMode bool, subject, configuredDefault string, tenantIDs ...string) []string {
	if !saasMode {
		return tenantIDs
	}
	kept := make([]string, 0, len(tenantIDs))
	for _, tenantID := range tenantIDs {
		if !operatortenant.IsReserved(tenantID) && (testidentity.IsTestSubject(subject) || !isSharedFallbackTenant(tenantID, configuredDefault)) {
			kept = append(kept, tenantID)
		}
	}
	return kept
}

// errSharedTenantRefused ends a hosted request whose identity would bind to a
// shared fallback tenant: it is no store fault, so the session is cleared and
// a fresh sign-in resolves the person's own tenant.
var errSharedTenantRefused = errors.New("a hosted identity may not use the shared fallback tenant")

// kombifyClaimNamespace prefixes the custom claims minted by the Auth0
// post-login action (kombify-add-roles-to-token); the Cloudflare edge derives
// x-org-id from the same claims.
const kombifyClaimNamespace = "https://kombify.io/"

// v2CloudTenantResolver resolves the tenant stamped into the v2 session at
// cloud-login time. It resolves exactly the tenant the Gateway signs as
// x-org-id for the same identity on /v1/homelab, so the browser session, the
// device sign-in and every Gateway caller (Companion, Workbench, agents) land
// in one tenant per identity and organization context: demo tenant -> test
// identity's own tenant -> the token's organization claim (the Gateway's
// projection, gatewayOrganizationClaim) -> owner tenant usr:<subject>.
// Stored memberships and Auth0 organization listings never pick the tenant:
// the Gateway does not see them, so a tenant chosen from them is a tenant the
// same person never reaches through the Gateway (platform-5oo7ft). Malformed
// identities fail closed instead of entering a shared fixture tenant, and an
// organization claim naming a shared fallback tenant ("default" or
// configuredDefault) is refused. Installed only in SaaS mode.
//
// Parity scope: this mirrors the Gateway only for human ID tokens. The Gateway
// also signs tenants for principals that never sign in here: RIL identities
// get their RIL tenant and machine principals get no personal tenant
// (kombify-Gateway cloudflare-edge/src/worker-http.ts).
func v2CloudTenantResolver(configuredDefault string) commonauthflow.TenantResolver {
	return func(_ context.Context, claims *oidcclient.Claims, _ string, _ string) (string, error) {
		if claims == nil {
			return "", fmt.Errorf("cloud identity claims are required")
		}
		subject := strings.TrimSpace(claims.Subject)
		if subject == "" {
			return "", fmt.Errorf("cloud identity subject is required")
		}
		if demoguard.IsDemoUser(subject) {
			if tenantID := demoguard.DemoTenantID(); tenantID != "" {
				return tenantID, nil
			}
		}
		// Any other test identity signs in only to its own test tenant, whatever
		// organization claims or memberships it carries (D-2026-10-22-02).
		if testidentity.IsTestSubject(subject) {
			return testidentity.OwnerTenant(subject), nil
		}
		if orgID := gatewayOrganizationClaim(claims); orgID != "" {
			if operatortenant.IsReserved(orgID) {
				return "", operatortenant.ErrReserved
			}
			if isSharedFallbackTenant(orgID, configuredDefault) {
				return "", fmt.Errorf("an organization claim may not name the shared fallback tenant")
			}
			return orgID, nil
		}
		return canonicalOwnerTenantID(subject), nil
	}
}

// gatewayOrganizationClaim mirrors the Gateway's organization projection
// (kombify-Gateway packages/edge-auth/src/lib/organization-claims.ts), the
// value the edge signs as x-org-id: the org, tenant and organization claim
// families in that order, each namespaced claim shadowing its plain alias
// whenever it is present, even when it is not a usable string.
func gatewayOrganizationClaim(claims *oidcclient.Claims) string {
	if claims == nil || claims.Raw == nil {
		return ""
	}
	for _, family := range []string{"org_id", "tenant_id", "organization_id"} {
		value, ok := claims.Raw[kombifyClaimNamespace+family]
		if !ok || value == nil {
			value = claims.Raw[family]
		}
		if text, isString := value.(string); isString {
			if text = strings.TrimSpace(text); text != "" {
				return text
			}
		}
	}
	return ""
}

func canonicalOwnerTenantID(subject string) string {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return ""
	}
	return personalTenantPrefix + subject
}

func isOwnerTenantID(tenantID, subject string) bool {
	tenantID = strings.TrimSpace(tenantID)
	subject = strings.TrimSpace(subject)
	if tenantID == "" || subject == "" {
		return false
	}
	return tenantID == canonicalOwnerTenantID(subject)
}

// preferredMembership picks deterministically among a user's memberships:
// org_* tenants win, then the newest membership (list order is newest first;
// ties broken by tenant id).
func preferredMembership(memberships []controlplane.Membership, userID string) *controlplane.Membership {
	if len(memberships) == 0 {
		return nil
	}
	seenOrgTenants := map[string]struct{}{}
	for _, membership := range memberships {
		if tenantID := strings.TrimSpace(membership.TenantID); strings.HasPrefix(tenantID, orgTenantPrefix) {
			seenOrgTenants[tenantID] = struct{}{}
		}
	}
	if len(seenOrgTenants) > 1 {
		logger.Default().Warn("org_resolution_ambiguous", "source", "memberships", "subject", userID, "count", len(seenOrgTenants))
	}
	sorted := make([]controlplane.Membership, len(memberships))
	copy(sorted, memberships)
	sort.SliceStable(sorted, func(i, j int) bool {
		iOrg := strings.HasPrefix(strings.TrimSpace(sorted[i].TenantID), orgTenantPrefix)
		jOrg := strings.HasPrefix(strings.TrimSpace(sorted[j].TenantID), orgTenantPrefix)
		if iOrg != jOrg {
			return iOrg
		}
		if sorted[i].UpdatedAt.Equal(sorted[j].UpdatedAt) {
			return sorted[i].TenantID < sorted[j].TenantID
		}
		return sorted[i].UpdatedAt.After(sorted[j].UpdatedAt)
	})
	picked := sorted[0]
	if strings.TrimSpace(picked.TenantID) == "" {
		return nil
	}
	return &picked
}

// preferredOrgMembershipForIdentity is the per-request variant used for
// legacy v2 sessions whose claims carry no tenant. It only promotes org_*
// memberships (the default-tenant chain already covers the rest).
func preferredOrgMembershipForIdentity(ctx context.Context, store controlplane.AuthStore, id *identity.Identity) (*controlplane.Membership, error) {
	if store == nil || id == nil || !id.IsAuthenticated() {
		return nil, nil
	}
	memberships, err := store.ListMembershipsByUser(ctx, strings.TrimSpace(id.UserID))
	if err != nil {
		return nil, err
	}
	membership := preferredMembership(memberships, id.UserID)
	if membership == nil || !strings.HasPrefix(strings.TrimSpace(membership.TenantID), orgTenantPrefix) {
		return nil, nil
	}
	return membership, nil
}
