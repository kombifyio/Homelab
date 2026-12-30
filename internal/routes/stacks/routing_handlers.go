package stacks

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/stackrouting"
)

type putStackRoutingRequest struct {
	ServerID      string                     `json:"server_id"`
	LeaseID       string                     `json:"lease_id,omitempty"`
	Mode          string                     `json:"mode"`
	Domain        string                     `json:"domain"`
	Provenance    stackrouting.Provenance    `json:"provenance"`
	Expectations  *stackrouting.Expectations `json:"expectations,omitempty"`
	EnsureRollout bool                       `json:"ensure_rollout"`
}

func (h crudRouteHandlers) getStackRouting(e *httpx.Event) error {
	principal, err := routingPrincipal(e, "homelab.stack.routing.read")
	if err != nil {
		return err
	}
	view, err := h.routingService().Get(e.Request.Context(), principal, strings.TrimSpace(e.Request.PathValue("id")))
	if err != nil {
		return writeRoutingError(e, err)
	}
	writeRoutingHeaders(e, view.Desired.Revision)
	return httpx.Success(e, http.StatusOK, view)
}

func (h crudRouteHandlers) listStackRoutingTargets(e *httpx.Event) error {
	principal, err := routingPrincipal(e, "homelab.stack.routing.targets.read")
	if err != nil {
		return err
	}
	targets, err := h.routingService().ListTargets(e.Request.Context(), principal, strings.TrimSpace(e.Request.PathValue("id")))
	if err != nil {
		return writeRoutingError(e, err)
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return httpx.Success(e, http.StatusOK, map[string]any{"targets": targets})
}

func (h crudRouteHandlers) putStackRouting(e *httpx.Event) error {
	principal, err := routingPrincipal(e, "homelab.stack.routing.update")
	if err != nil {
		return err
	}
	var req putStackRoutingRequest
	if err := e.BindBody(&req); err != nil {
		return httpx.BadRequest(e, "Invalid routing request body")
	}
	expectedRevision, err := parseRoutingIfMatch(e.Request.Header.Get("If-Match"))
	if err != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, err.Error(), map[string]any{detailsKeyReasonCode: "invalid_if_match"})
	}
	if refusal := tenantguard.RequireChangePlan(e.Request.Context(), principal.TenantID, principal.OwnerSubjectID); refusal != nil {
		stack, stackErr := h.findOwnedStoreStack(e, e.Request.PathValue("id"))
		if stackErr != nil {
			return stackErr
		}
		if HomeRuns(stack) {
			return refusal
		}
	}
	view, err := h.routingService().Ensure(e.Request.Context(), principal, strings.TrimSpace(e.Request.PathValue("id")), stackrouting.EnsureInput{
		ServerID:      req.ServerID,
		LeaseID:       req.LeaseID,
		Mode:          req.Mode,
		Domain:        req.Domain,
		Provenance:    req.Provenance,
		Expectations:  req.Expectations,
		EnsureRollout: req.EnsureRollout,
	}, stackrouting.MutationOptions{
		IdempotencyKey:   e.Request.Header.Get("Idempotency-Key"),
		ExpectedRevision: expectedRevision,
	})
	if err != nil {
		logger.Default().Error("stack_routing_ensure_failed",
			"stack_id", strings.TrimSpace(e.Request.PathValue("id")),
			"error", err,
		)
		return writeRoutingError(e, err)
	}
	writeRoutingHeaders(e, view.Desired.Revision)
	status := http.StatusOK
	if req.EnsureRollout && view.Rollout.Status == stackrouting.RolloutPending {
		status = http.StatusAccepted
	}
	return httpx.Success(e, status, view)
}

func (h crudRouteHandlers) deleteStackRoutingAdditionalDomain(e *httpx.Event) error {
	principal, err := routingPrincipal(e, "homelab.stack.routing.update")
	if err != nil {
		return err
	}
	domain := strings.TrimSpace(e.Request.PathValue("domain"))
	expectedRevision, err := parseRoutingIfMatch(e.Request.Header.Get("If-Match"))
	if err != nil {
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeBadRequest, err.Error(), map[string]any{detailsKeyReasonCode: "invalid_if_match"})
	}
	if refusal := tenantguard.RequireChangePlan(e.Request.Context(), principal.TenantID, principal.OwnerSubjectID); refusal != nil {
		stack, stackErr := h.findOwnedStoreStack(e, e.Request.PathValue("id"))
		if stackErr != nil {
			return stackErr
		}
		if HomeRuns(stack) {
			return refusal
		}
	}
	ensureRollout := strings.EqualFold(strings.TrimSpace(e.Request.URL.Query().Get("ensure_rollout")), "true")
	view, err := h.routingService().RemoveAdditionalDomain(e.Request.Context(), principal, strings.TrimSpace(e.Request.PathValue("id")), stackrouting.RemoveAdditionalDomainInput{
		Domain:        domain,
		EnsureRollout: ensureRollout,
	}, stackrouting.MutationOptions{
		IdempotencyKey:   e.Request.Header.Get("Idempotency-Key"),
		ExpectedRevision: expectedRevision,
	})
	if err != nil {
		logger.Default().Error("stack_routing_remove_additional_domain_failed",
			"stack_id", strings.TrimSpace(e.Request.PathValue("id")),
			"domain", domain,
			"error", err,
		)
		return writeRoutingError(e, err)
	}
	writeRoutingHeaders(e, view.Desired.Revision)
	status := http.StatusOK
	if ensureRollout && view.Rollout.Status == stackrouting.RolloutPending {
		status = http.StatusAccepted
	}
	return httpx.Success(e, status, view)
}

func (h crudRouteHandlers) routingService() stackrouting.Service {
	leases := h.routingLeases
	if leases == nil {
		leases = currentManagedRuntimeLeaseLister()
	}
	dispatcher := h.routingDispatch
	if dispatcher == nil && h.orch != nil {
		dispatcher = h.orch
	}
	return stackrouting.Service{Stacks: h.stackStore, Servers: h.serverStore, Store: h.routingStore, Leases: leases, Dispatcher: dispatcher}
}

func routingPrincipal(e *httpx.Event, capability string) (stackrouting.Principal, error) {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return stackrouting.Principal{}, authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, capability)
	if tenantErr != nil {
		return stackrouting.Principal{}, tenantErr
	}
	return stackrouting.Principal{TenantID: tenantID, OwnerSubjectID: ownerID}, nil
}

func parseRoutingIfMatch(value string) (*int64, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	if strings.HasPrefix(value, "W/") {
		value = strings.TrimSpace(strings.TrimPrefix(value, "W/"))
	}
	value = strings.Trim(value, `"`)
	value = strings.TrimPrefix(value, "routing-")
	revision, err := strconv.ParseInt(value, 10, 64)
	if err != nil || revision < 0 {
		return nil, fmt.Errorf("If-Match must contain a non-negative routing revision")
	}
	return &revision, nil
}

func writeRoutingHeaders(e *httpx.Event, revision int64) {
	e.Response.Header().Set("ETag", fmt.Sprintf(`"%d"`, revision))
	e.Response.Header().Set("Cache-Control", "no-store")
}

func writeRoutingError(e *httpx.Event, err error) error {
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	switch {
	case errors.Is(err, stackrouting.ErrNotFound), errors.Is(err, stackrouting.ErrForbidden):
		// ErrForbidden means the stack, server or lease belongs to another
		// owner; it answers exactly like a missing one so a tenant member
		// cannot confirm a guessed id (platform-s95wlq).
		return httpx.Error(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Stack routing was not found", map[string]any{detailsKeyReasonCode: "routing_not_found"})
	case errors.Is(err, stackrouting.ErrIdempotencyConflict):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Idempotency-Key was already used for a different routing request", map[string]any{detailsKeyReasonCode: "idempotency_conflict"})
	case errors.Is(err, stackrouting.ErrHomeAddressFixed):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "This homelab keeps the address it was set up with; another domain cannot replace it", map[string]any{detailsKeyReasonCode: "home_address_fixed"})
	case errors.Is(err, stackrouting.ErrRevisionConflict):
		return httpx.Error(e, http.StatusPreconditionFailed, ksapi.ErrCodeConflict, "Routing revision does not match If-Match", map[string]any{detailsKeyReasonCode: "routing_revision_conflict"})
	case errors.Is(err, stackrouting.ErrRolloutInProgress):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "A rollout for the current routing revision is still in progress", map[string]any{detailsKeyReasonCode: "routing_rollout_in_progress"})
	case errors.Is(err, stackrouting.ErrChangeUnfinished):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, modernChangeUnfinishedMessage, map[string]any{detailsKeyReasonCode: modernChangeUnfinishedReason, "retryable": true})
	case errors.Is(err, stackrouting.ErrInvalid):
		return httpx.Error(e, http.StatusUnprocessableEntity, ksapi.ErrCodeValidation, err.Error(), map[string]any{detailsKeyReasonCode: "routing_validation_failed"})
	case errors.Is(err, stackrouting.ErrUnavailable):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Stack routing is temporarily unavailable", map[string]any{detailsKeyReasonCode: "routing_unavailable"})
	default:
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to update stack routing", nil)
	}
}
