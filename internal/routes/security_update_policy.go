package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/securityupdate"
)

// The customer's security-update authorization (platform-d298i3): a tenant
// default and per-server overrides of which security updates kombify may
// apply on the customer's behalf. The policy is staged: storing a tier
// starts nothing, and the remote-action guard refuses every tier until its
// Terms text has a recorded legal approval. Advisories are never gated by it.

const securityUpdatePolicyBodyLimit = 1 << 10

// securityUpdatePolicyScope is one stored scope of the policy.
type securityUpdatePolicyScope struct {
	Tier  securityupdate.Tier `json:"tier"`
	SetBy string              `json:"set_by,omitempty"`
	SetAt *time.Time          `json:"set_at,omitempty"`
}

// securityUpdateRemoteAction is the guard's verdict for the scope.
type securityUpdateRemoteAction struct {
	Admitted bool   `json:"admitted"`
	Reason   string `json:"reason,omitempty"`
}

type securityUpdatePolicyView struct {
	// ServerID is empty for the tenant default.
	ServerID      string                     `json:"server_id,omitempty"`
	TenantDefault securityUpdatePolicyScope  `json:"tenant_default"`
	Override      *securityUpdatePolicyScope `json:"override,omitempty"`
	Effective     securityupdate.Tier        `json:"effective"`
	RemoteAction  securityUpdateRemoteAction `json:"remote_action"`
	Tiers         []securityupdate.TierInfo  `json:"tiers"`
}

type securityUpdatePolicyRequest struct {
	Tier string `json:"tier"`
}

func policyScope(policy *controlplane.SecurityUpdatePolicy) securityUpdatePolicyScope {
	if policy == nil {
		return securityUpdatePolicyScope{Tier: securityupdate.Default}
	}
	scope := securityUpdatePolicyScope{Tier: policy.Tier, SetBy: policy.SetBy}
	if !policy.SetAt.IsZero() {
		at := policy.SetAt.UTC()
		scope.SetAt = &at
	}
	return scope
}

func (h workerRouteHandlers) securityUpdatePolicies() (controlplane.SecurityUpdatePolicyStore, bool) {
	store, ok := h.wst.(controlplane.SecurityUpdatePolicyStore)
	return store, ok && store != nil
}

// securityUpdatePolicyScopeOf resolves the caller's tenant and, on a server
// route, a server the caller owns.
func (h workerRouteHandlers) securityUpdatePolicyScopeOf(e *httpx.Event, capability string, server bool) (ownerID, tenantID string, worker *controlplane.Worker, err error) {
	ownerID, err = requireWorkerOwner(e)
	if err != nil || ownerID == "" {
		return "", "", nil, err
	}
	tenantID, err = tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if err != nil {
		return "", "", nil, err
	}
	if !server {
		return ownerID, tenantID, nil, nil
	}
	worker, err = h.wst.GetWorker(e.Request.Context(), tenantID, strings.TrimSpace(e.Request.PathValue("id")))
	if err != nil || worker == nil || worker.OwnerSubjectID != ownerID {
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			return "", "", nil, httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to read the server", nil)
		}
		return "", "", nil, httpx.NotFound(e, "Worker not found")
	}
	return ownerID, tenantID, worker, nil
}

func (h workerRouteHandlers) securityUpdatePolicyView(e *httpx.Event, tenantID string, worker *controlplane.Worker) error {
	store, ok := h.securityUpdatePolicies()
	if !ok {
		return securityUpdatePolicyUnavailable(e)
	}
	serverID := ""
	if worker != nil {
		serverID = worker.ID
	}
	tenantDefault, override, err := store.SecurityUpdatePolicies(e.Request.Context(), tenantID, serverID)
	if err != nil {
		return securityUpdatePolicyFailure(e, err, "read")
	}
	view := securityUpdatePolicyView{ServerID: serverID, TenantDefault: policyScope(tenantDefault), Tiers: securityupdate.Tiers()}
	effective := view.TenantDefault.Tier
	if override != nil {
		scope := policyScope(override)
		view.Override = &scope
		effective = scope.Tier
	}
	view.Effective = effective
	// The verdict the guard would give now. The tenant view has no node, so it
	// reports what the tier itself allows; a server view adds its evidence.
	observed := worker == nil || controlplane.SecurityNodeObserved(worker, time.Now())
	verdict := securityupdate.AuthorizeRemoteAction(securityupdate.RemoteActionRequest{Tier: effective, NodeObserved: observed})
	view.RemoteAction = securityUpdateRemoteAction{Admitted: verdict == nil, Reason: securityupdate.RefusalReason(verdict)}
	return httpx.Success(e, http.StatusOK, view)
}

func securityUpdatePolicyUnavailable(e *httpx.Event) error {
	return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The security-update policy is unavailable", nil)
}

func securityUpdatePolicyFailure(e *httpx.Event, err error, verb string) error {
	if errors.Is(err, controlplane.ErrSecurityUpdatePolicyUnavailable) {
		return securityUpdatePolicyUnavailable(e)
	}
	httpx.RecordDependencyFailure(e, "security_update_policy.store", err)
	return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to "+verb+" the security-update policy", nil)
}

// readSecurityUpdatePolicyRequest parses the chosen tier. Unknown tiers and the
// modelled tiers that are not offered are refused; `inherit` removes a
// server's override (or resets the tenant default).
func readSecurityUpdatePolicyRequest(e *httpx.Event) (securityupdate.Tier, error) {
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, securityUpdatePolicyBodyLimit+1))
	var request securityUpdatePolicyRequest
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if readErr != nil || len(raw) > securityUpdatePolicyBodyLimit || decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF {
		return "", httpx.BadRequest(e, "tier must be off, advisory_only, automatic_checked_fixes or inherit", nil)
	}
	if strings.TrimSpace(request.Tier) == securityupdate.Inherit {
		return "", nil
	}
	tier, err := securityupdate.ParseSelectable(request.Tier)
	if err != nil {
		return "", httpx.BadRequest(e, "tier must be off, advisory_only, automatic_checked_fixes or inherit", map[string]any{
			"error_code": "security_update_tier_not_offered", "tier": request.Tier,
		})
	}
	return tier, nil
}

func (h workerRouteHandlers) getTenantSecurityUpdatePolicy(e *httpx.Event) error {
	ownerID, tenantID, _, err := h.securityUpdatePolicyScopeOf(e, "homelab.security_update_policy.read", false)
	if err != nil || ownerID == "" {
		return err
	}
	if tenantguard.Active() {
		if err := h.requireTenantPolicyAuthority(e, ownerID, tenantID); err != nil {
			return err
		}
	}
	return h.securityUpdatePolicyView(e, tenantID, nil)
}

func (h workerRouteHandlers) setTenantSecurityUpdatePolicy(e *httpx.Event) error {
	ownerID, tenantID, _, err := h.securityUpdatePolicyScopeOf(e, "homelab.security_update_policy.write", false)
	if err != nil || ownerID == "" {
		return err
	}
	if err := h.requireTenantPolicyAuthority(e, ownerID, tenantID); err != nil {
		return err
	}
	return h.storeSecurityUpdatePolicy(e, ownerID, tenantID, nil)
}

// requireTenantPolicyAuthority admits hosted personal tenants and active tenant administrators.
func (h workerRouteHandlers) requireTenantPolicyAuthority(e *httpx.Event, ownerID, tenantID string) error {
	if !tenantguard.Active() {
		_, err := requireInstanceOwnerAccess(e)
		return err
	}
	if tenantID == "usr:"+ownerID {
		return nil
	}
	store, ok := h.wst.(interface {
		GetMembership(context.Context, string, string) (*controlplane.Membership, error)
	})
	if ok {
		membership, err := store.GetMembership(e.Request.Context(), tenantID, ownerID)
		if err != nil && !errors.Is(err, controlplane.ErrNotFound) {
			httpx.RecordDependencyFailure(e, "security_update_policy.membership", err)
			return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The security-update policy is unavailable", nil)
		}
		if membership != nil && membership.TenantID == tenantID && membership.UserID == ownerID && membership.Status == "active" && !strings.EqualFold(membership.ProviderKey, "cloud") && (membership.RoleKey == "owner" || membership.RoleKey == "admin") {
			// A Cloud sign-in membership never brings a role, whatever its stored role_key says (appendMembershipRole).
			return nil
		}
	}
	return httpx.Reject(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "Security-update policy not found", nil)
}

func (h workerRouteHandlers) getServerSecurityUpdatePolicy(e *httpx.Event) error {
	ownerID, tenantID, worker, err := h.securityUpdatePolicyScopeOf(e, "homelab.workers.security_update_policy.read", true)
	if err != nil || ownerID == "" {
		return err
	}
	return h.securityUpdatePolicyView(e, tenantID, worker)
}

func (h workerRouteHandlers) setServerSecurityUpdatePolicy(e *httpx.Event) error {
	ownerID, tenantID, worker, err := h.securityUpdatePolicyScopeOf(e, "homelab.workers.security_update_policy.write", true)
	if err != nil || ownerID == "" {
		return err
	}
	return h.storeSecurityUpdatePolicy(e, ownerID, tenantID, worker)
}

func (h workerRouteHandlers) storeSecurityUpdatePolicy(e *httpx.Event, ownerID, tenantID string, worker *controlplane.Worker) error {
	store, ok := h.securityUpdatePolicies()
	if !ok {
		return securityUpdatePolicyUnavailable(e)
	}
	tier, err := readSecurityUpdatePolicyRequest(e)
	if err != nil {
		return err
	}
	serverID := ""
	if worker != nil {
		serverID = worker.ID
	}
	if err := store.SetSecurityUpdatePolicy(e.Request.Context(), tenantID, serverID, tier, ownerID); err != nil {
		return securityUpdatePolicyFailure(e, err, "store")
	}
	return h.securityUpdatePolicyView(e, tenantID, worker)
}
