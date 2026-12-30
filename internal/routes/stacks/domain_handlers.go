package stacks

import (
	"errors"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/golang-jwt/jwt/v5"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

// Domain handover (kombify-Cloud -> Homelab control-plane).
//
// kombify-Cloud buys a managed .com and hands it to the user's stack by calling this
// endpoint with a short-lived HS256 SERVICE JWT (iss=kombify-cloud, aud=kombify-homelab,
// scope stack:domain.attach, claims sub=owner, org_id=tenant). Cloud reads the exact
// home from domain-target first and sends the complete tuple back; the attach delegates
// to the same desired-routing application service as the public API. It never edits
// immutable intent, auto-selects a target, moves the address of a home that is set up,
// fabricates a rollout job, or allocates a provider VM.
const (
	cloudServiceIssuer     = "kombify-cloud"
	cloudServiceAudience   = "kombify-homelab"
	stackDomainAttachScope = "stack:domain.attach"
	routingStatusKey       = "status"
	routingServerIDKey     = "server_id"
	routingLeaseIDKey      = "lease_id"
)

type cloudServiceClaims struct {
	Subject string
	OrgID   string
}

type attachDomainRequest struct {
	StackID          string `json:"stack_id"`
	ServerID         string `json:"server_id"`
	LeaseID          string `json:"lease_id"`
	Domain           string `json:"domain"`
	CFZoneID         string `json:"cf_zone_id"`
	DNSProvider      string `json:"dns_provider"`
	Source           string `json:"source"`
	ExternalDomainID string `json:"external_domain_id,omitempty"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	EnsureRollout    *bool  `json:"ensure_rollout,omitempty"`
}

// cloudServiceSecrets returns every explicitly configured verification slot.
// Current and NEXT are independent so rotation never relies on one value
// shadowing or falling back to another. KOMBIFY_CLOUD_SERVICE_SECRET remains a
// compatibility alias and is verified as its own slot.
func cloudServiceSecrets() []string {
	return []string{
		strings.TrimSpace(os.Getenv("STACK_CONTROL_PLANE_SECRET")),
		strings.TrimSpace(os.Getenv("STACK_CONTROL_PLANE_SECRET_NEXT")),
		strings.TrimSpace(os.Getenv("KOMBIFY_CLOUD_SERVICE_SECRET")),
	}
}

// verifyCloudServiceToken validates the inbound service JWT. On failure it writes the
// error response and returns ok=false (httpx.Error writes + returns nil, so callers
// must branch on ok, not on an error value).
func verifyCloudServiceToken(e *httpx.Event) (*cloudServiceClaims, bool) {
	secrets := cloudServiceSecrets()
	configured := false
	for _, secret := range secrets {
		configured = configured || secret != ""
	}
	if !configured {
		_ = httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeInternal,
			"Domain attach is not configured", nil)
		return nil, false
	}

	authz := e.Request.Header.Get("Authorization")
	if !strings.HasPrefix(authz, "Bearer ") {
		_ = httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Missing service token", nil)
		return nil, false
	}
	raw := strings.TrimSpace(strings.TrimPrefix(authz, "Bearer "))

	var claims jwt.MapClaims
	valid := false
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		candidateClaims := jwt.MapClaims{}
		token, err := jwt.ParseWithClaims(raw, candidateClaims, func(_ *jwt.Token) (any, error) {
			return []byte(secret), nil
		},
			jwt.WithValidMethods([]string{"HS256"}),
			jwt.WithIssuer(cloudServiceIssuer),
			jwt.WithAudience(cloudServiceAudience),
			jwt.WithExpirationRequired(),
		)
		if err == nil && token.Valid && !valid {
			claims = candidateClaims
			valid = true
		}
	}
	if !valid {
		_ = httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Invalid service token", nil)
		return nil, false
	}
	if !claimsHaveScope(claims, stackDomainAttachScope) {
		_ = httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Insufficient scope for domain attach", nil)
		return nil, false
	}

	sub, _ := claims["sub"].(string)
	sub = strings.TrimSpace(sub)
	if sub == "" {
		_ = httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"Service token missing subject", nil)
		return nil, false
	}
	org, _ := claims["org_id"].(string)
	return &cloudServiceClaims{Subject: sub, OrgID: strings.TrimSpace(org)}, true
}

func claimsHaveScope(claims jwt.MapClaims, want string) bool {
	if arr, ok := claims["scopes"].([]any); ok {
		for _, s := range arr {
			if str, ok := s.(string); ok && str == want {
				return true
			}
		}
	}
	if s, ok := claims["scope"].(string); ok {
		for _, sc := range strings.Fields(s) {
			if sc == want {
				return true
			}
		}
	}
	return false
}

// attachDomainToStack handles POST /api/internal/stacks/domain-attach.
func (h crudRouteHandlers) attachDomainToStack(e *httpx.Event) error {
	claims, ok := verifyCloudServiceToken(e)
	if !ok {
		return nil
	}

	var req attachDomainRequest
	if bindErr := e.BindBody(&req); bindErr != nil {
		return httpx.BadRequest(e, "Invalid request body")
	}
	tenant := claims.OrgID
	if tenant == "" {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeBadRequest,
			"Tenant (org_id) is required to attach a domain",
			map[string]any{detailsKeyReasonCode: "tenant_unresolved"})
	}
	missingTarget := make([]string, 0, 4)
	if strings.TrimSpace(req.StackID) == "" {
		missingTarget = append(missingTarget, specResponseStackIDKey)
	}
	if strings.TrimSpace(req.ServerID) == "" {
		missingTarget = append(missingTarget, routingServerIDKey)
	}
	if strings.TrimSpace(req.LeaseID) == "" {
		missingTarget = append(missingTarget, routingLeaseIDKey)
	}
	if strings.TrimSpace(req.CFZoneID) == "" && strings.EqualFold(strings.TrimSpace(req.DNSProvider), "cloudflare") {
		missingTarget = append(missingTarget, "cf_zone_id")
	}
	if len(missingTarget) > 0 {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
			"Cloud domain handover requires an exact stack, canonical server and managed lease, and the zone of a Cloudflare domain",
			map[string]any{detailsKeyReasonCode: "routing_target_required", "required_fields": missingTarget})
	}

	expectedRevision, err := parseRoutingIfMatch(e.Request.Header.Get("If-Match"))
	if err != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, err.Error(), map[string]any{detailsKeyReasonCode: "invalid_if_match"})
	}
	if expectedRevision == nil {
		expectedRevision = req.ExpectedRevision
	} else if req.ExpectedRevision != nil && *expectedRevision != *req.ExpectedRevision {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest,
			"If-Match and expected_revision must identify the same routing revision",
			map[string]any{detailsKeyReasonCode: "routing_revision_mismatch"})
	}
	ensureRollout := true
	if req.EnsureRollout != nil {
		ensureRollout = *req.EnsureRollout
	}
	view, err := h.routingService().Ensure(e.Request.Context(), stackrouting.Principal{
		TenantID: tenant, OwnerSubjectID: claims.Subject,
	}, strings.TrimSpace(req.StackID), stackrouting.EnsureInput{
		ServerID:      req.ServerID,
		LeaseID:       req.LeaseID,
		Mode:          stackrouting.ModeCustomDomain,
		Domain:        req.Domain,
		Provenance:    stackrouting.Provenance{Source: req.Source, DNSProvider: req.DNSProvider, ZoneID: req.CFZoneID, ExternalDomainID: req.ExternalDomainID},
		EnsureRollout: ensureRollout,
		RequireLease:  true,
	}, stackrouting.MutationOptions{
		IdempotencyKey:   e.Request.Header.Get("Idempotency-Key"),
		ExpectedRevision: expectedRevision,
	})
	if err != nil {
		return writeRoutingError(e, err)
	}
	writeRoutingHeaders(e, view.Desired.Revision)
	status := http.StatusOK
	if ensureRollout && view.Rollout.Status == stackrouting.RolloutPending {
		status = http.StatusAccepted
	}
	response := map[string]any{
		"attachId":             view.Rollout.JobID,
		routingStatusKey:       view.Rollout.Status,
		specResponseStackIDKey: view.Desired.StackID,
		routingServerIDKey:     view.Desired.ServerID,
		routingLeaseIDKey:      view.Desired.LeaseID,
		"domain":               view.Desired.Domain,
		"revision":             view.Desired.Revision,
		"applied":              view.Observed.Applied,
		detailsKeyReasonCode:   view.Rollout.ReasonCode,
		"routing":              view,
	}
	if additional := view.Desired.AdditionalDomainNames(); len(additional) > 0 {
		response["additional_domains"] = additional
	}
	return httpx.Success(e, status, response)
}

type detachDomainRequest struct {
	StackID          string `json:"stack_id"`
	Domain           string `json:"domain"`
	ExpectedRevision *int64 `json:"expected_revision,omitempty"`
	EnsureRollout    *bool  `json:"ensure_rollout,omitempty"`
}

// detachDomainFromStack handles POST /api/internal/stacks/domain-detach.
func (h crudRouteHandlers) detachDomainFromStack(e *httpx.Event) error {
	claims, ok := verifyCloudServiceToken(e)
	if !ok {
		return nil
	}
	var req detachDomainRequest
	if bindErr := e.BindBody(&req); bindErr != nil {
		return httpx.BadRequest(e, "Invalid request body")
	}
	tenant := claims.OrgID
	if tenant == "" {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeBadRequest,
			"Tenant (org_id) is required to detach a domain",
			map[string]any{detailsKeyReasonCode: "tenant_unresolved"})
	}
	if strings.TrimSpace(req.StackID) == "" || strings.TrimSpace(req.Domain) == "" {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation,
			"stack_id and domain are required to detach an additional domain",
			map[string]any{detailsKeyReasonCode: "routing_validation_failed"})
	}
	expectedRevision, err := parseRoutingIfMatch(e.Request.Header.Get("If-Match"))
	if err != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, err.Error(),
			map[string]any{detailsKeyReasonCode: "invalid_if_match"})
	}
	if req.ExpectedRevision != nil {
		if expectedRevision != nil && *expectedRevision != *req.ExpectedRevision {
			return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest,
				"If-Match and expected_revision must identify the same routing revision",
				map[string]any{detailsKeyReasonCode: "routing_revision_mismatch"})
		}
		expectedRevision = req.ExpectedRevision
	}
	ensureRollout := true
	if req.EnsureRollout != nil {
		ensureRollout = *req.EnsureRollout
	}
	view, err := h.routingService().RemoveAdditionalDomain(e.Request.Context(), stackrouting.Principal{
		TenantID: tenant, OwnerSubjectID: claims.Subject,
	}, strings.TrimSpace(req.StackID), stackrouting.RemoveAdditionalDomainInput{
		Domain:        strings.TrimSpace(req.Domain),
		EnsureRollout: ensureRollout,
	}, stackrouting.MutationOptions{
		IdempotencyKey:   e.Request.Header.Get("Idempotency-Key"),
		ExpectedRevision: expectedRevision,
	})
	if err != nil {
		return writeRoutingError(e, err)
	}
	writeRoutingHeaders(e, view.Desired.Revision)
	status := http.StatusOK
	if ensureRollout && view.Rollout.Status == stackrouting.RolloutPending {
		status = http.StatusAccepted
	}
	response := map[string]any{
		"detachId":             view.Rollout.JobID,
		routingStatusKey:       view.Rollout.Status,
		specResponseStackIDKey: view.Desired.StackID,
		routingServerIDKey:     view.Desired.ServerID,
		routingLeaseIDKey:      view.Desired.LeaseID,
		"domain":               view.Desired.Domain,
		"revision":             view.Desired.Revision,
		"applied":              view.Observed.Applied,
		detailsKeyReasonCode:   view.Rollout.ReasonCode,
		"routing":              view,
	}
	if additional := view.Desired.AdditionalDomainNames(); len(additional) > 0 {
		response["additional_domains"] = additional
	}
	if removed := view.Desired.RemovedAdditionalDomainNames(); len(removed) > 0 {
		response["removed_additional_domains"] = removed
	}
	return httpx.Success(e, status, response)
}

// stackDomainTarget handles GET /api/internal/stacks/domain-target?domain=.
//
// It names the owner's home for a domain: the exact stack, server and lease that
// domain-attach requires, the routing revision and rollout the attach acts on, and
// the main server's IPv4 the domain has to point at (empty until it has one). It
// changes nothing. 404 home_pending: no home yet. 409 home_choice_required: several
// homes could take the domain. 409 home_address_fixed: the home cannot take the
// domain (for example, a failed/unallocated home with no bound primary address or
// a reserved domain).
func (h crudRouteHandlers) stackDomainTarget(e *httpx.Event) error {
	claims, ok := verifyCloudServiceToken(e)
	if !ok {
		return nil
	}
	if claims.OrgID == "" {
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeBadRequest,
			"Tenant (org_id) is required", map[string]any{detailsKeyReasonCode: "tenant_unresolved"})
	}
	home, err := h.routingService().FindHomeForDomain(e.Request.Context(), stackrouting.Principal{
		TenantID: claims.OrgID, OwnerSubjectID: claims.Subject,
	}, e.Request.URL.Query().Get("domain"))
	switch {
	case errors.Is(err, stackrouting.ErrHomePending):
		return httpx.Error(e, http.StatusNotFound, ksapi.ErrCodeNotFound,
			"No homelab with a running main server yet", map[string]any{detailsKeyReasonCode: "home_pending"})
	case errors.Is(err, stackrouting.ErrHomeChoiceRequired):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict,
			"Several homelabs could take this domain", map[string]any{detailsKeyReasonCode: "home_choice_required"})
	case err != nil:
		return writeRoutingError(e, err)
	}
	ingressIP := ""
	if ip := net.ParseIP(strings.TrimSpace(home.Address)); ip != nil && ip.To4() != nil {
		ingressIP = ip.To4().String()
	}
	writeRoutingHeaders(e, home.Revision)
	return httpx.Success(e, http.StatusOK, map[string]any{
		specResponseStackIDKey: home.StackID,
		routingServerIDKey:     home.ServerID,
		routingLeaseIDKey:      home.LeaseID,
		"ingress_ip":           ingressIP,
		"revision":             home.Revision,
		"rollout_status":       home.RolloutStatus,
		"rollout_job_id":       home.RolloutJobID,
	})
}
