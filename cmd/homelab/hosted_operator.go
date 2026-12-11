package main

import (
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/authlocal"
	"github.com/kombifyio/homelab/internal/gocommon/authsession"
	"github.com/kombifyio/homelab/pkg/auth/operatortenant"
	"github.com/kombifyio/homelab/pkg/httpx"
)

func localAuthTenantID(deps routeDeps) string {
	if deps.v2.saasMode {
		return operatortenant.ID
	}
	if tenantID := strings.TrimSpace(deps.v2.defaultTenant); tenantID != "" {
		return tenantID
	}
	return v2DefaultTenantIDFromEnv()
}

func isBreakglassSubject(subject string) bool {
	return strings.HasPrefix(strings.TrimSpace(subject), "breakglass:")
}

// Only a locally signed credential session may authenticate in the operator
// scope. Old shared-tenant sessions and Edge identities gain no operator access.
func hostedOperatorSession(claims *authsession.Claims) bool {
	return claims != nil && claims.Subject == "breakglass:"+authlocal.BreakGlassRecordID &&
		claims.Provider == authlocal.DefaultProviderID && claims.TenantID == operatortenant.ID &&
		(claims.OrgID == "" || claims.OrgID == operatortenant.ID)
}

func operatorSessionPath(method, path string) bool {
	if method == http.MethodGet {
		switch path {
		case "/api/v2/whoami", "/api/v1/auth/logout", "/api/v2/auth/logout", "/auth/logout":
			return true
		}
	}
	return method == http.MethodPost && path == "/api/v1/auth/logout"
}

func operatorDataRefusal() *httpx.APIError {
	return httpx.NewAPIError(http.StatusForbidden, "operator_tenant_data_refused", operatortenant.ErrReserved.Error(),
		map[string]any{"reason_code": "operator_tenant_data_refused", "retryable": false})
}
