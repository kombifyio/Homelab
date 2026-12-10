package oidcclient

import "strings"

// Namespaced claim names the Gateway projects (kombify-Gateway
// packages/edge-auth/src/lib/organization-claims.ts).
const (
	claimNamespacedOrgID          = "https://kombify.io/org_id"
	claimNamespacedTenantID       = "https://kombify.io/tenant_id"
	claimNamespacedOrganizationID = "https://kombify.io/organization_id"
)

// ProjectOrganization returns the organization a token's claims name, with
// the Gateway's canonical projection, so a browser session, an identity and
// the Gateway agree on the tenant of one token (platform-fdwf7f).
//
// Each namespaced claim shadows its plain alias unless it is absent or null,
// even when it is malformed; the first nonempty trimmed string is taken from
// the org, then the tenant, then the organization family. Only when none of
// those six claims is present at all does it read the plain "org" and
// "project_id" claims that self-hosted identity providers carry; an Auth0
// token never reaches that fallback. Absence returns "".
func ProjectOrganization(raw map[string]interface{}) string {
	if raw == nil {
		return ""
	}
	family := func(namespaced, plain string) string {
		if v, ok := raw[namespaced]; ok && v != nil {
			return trimmedString(v)
		}
		return trimmedString(raw[plain])
	}
	if org := family(claimNamespacedOrgID, "org_id"); org != "" {
		return org
	}
	if tenant := family(claimNamespacedTenantID, "tenant_id"); tenant != "" {
		return tenant
	}
	if organization := family(claimNamespacedOrganizationID, "organization_id"); organization != "" {
		return organization
	}
	for _, key := range []string{claimNamespacedOrgID, "org_id", claimNamespacedTenantID, "tenant_id", claimNamespacedOrganizationID, "organization_id"} {
		if _, present := raw[key]; present {
			return ""
		}
	}
	return firstStringClaim(raw, "org", "project_id")
}

func trimmedString(v interface{}) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}
