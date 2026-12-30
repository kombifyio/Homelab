package stacks

import (
	"errors"
	"net/http"
	"strings"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// startHomelabIdentityJoin joins one kit deployment of the caller's homelab
// to the homelab's identity Authority (homelab identity target §4, ADR-036).
// The Authority is the homelab's authority pointer, never a client choice;
// the Owner enters the Authority's root fingerprint as the Authority's
// console or Hub shows it, and approves the join and the sign-in client with
// passkey step-ups in the Authority's Hub while the job waits.
func (h crudRouteHandlers) startHomelabIdentityJoin(e *httpx.Event) error {
	owner, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenant, err := tenantguard.TenantScope(tenantIDFromRequest(e), owner, "homelab.homelab.identity-join")
	if err != nil {
		return err
	}
	if h.orch == nil || h.homelabStore == nil || h.stackStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Homelab identity join is unavailable", map[string]any{
			detailsKeyReasonCode: "homelab_authority_unavailable", detailsKeyRetryable: true,
		})
	}
	var body struct {
		AuthorityRoot string   `json:"authority_root"`
		Hostnames     []string `json:"hostnames,omitempty"`
		OwnerApproved bool     `json:"owner_approved"`
	}
	if err := decodeStrictJSONBody(e.Request.Body, &body); err != nil {
		return httpx.BadRequest(e, "Invalid identity join request")
	}
	if !body.OwnerApproved {
		return httpx.BadRequest(e, "Explicit Owner approval is required")
	}
	if len(e.Request.Header.Values("Idempotency-Key")) != 1 {
		return httpx.BadRequest(e, "Exactly one Idempotency-Key is required")
	}
	ctx := e.Request.Context()
	homelab, err := h.homelabStore.GetHomelabByOwner(ctx, tenant, owner)
	if errors.Is(err, controlplane.ErrNotFound) {
		return httpx.NotFound(e, "No homelab provisioned yet")
	}
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve homelab", nil)
	}
	pointer := homelab.IdentityAuthority
	if pointer == nil || pointer.StackID == "" || pointer.ServerID == "" || pointer.Departed {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The homelab has no current identity Authority", map[string]any{
			detailsKeyReasonCode: "homelab_authority_missing", detailsKeyRetryable: false,
		})
	}
	joiningID := strings.TrimSpace(e.Request.PathValue("id"))
	joining, err := h.stackStore.GetStack(ctx, tenant, joiningID)
	if err != nil || joining == nil || joining.OwnerSubjectID != owner || joining.HomelabID != homelab.ID {
		return httpx.NotFound(e, "Kit deployment not found in this homelab")
	}
	if joining.ID == pointer.StackID {
		// A Modern Homelab's Authority is its Home server; its Cloud server
		// is the member the person confirms at home (S6a2). Every other
		// Authority does not join itself.
		if _, modern := h.activeFederationLinks(ctx, tenant)[joining.ID]; !modern {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The homelab's Authority does not join itself", nil)
		}
		if strings.TrimSpace(body.AuthorityRoot) != "" || len(body.Hostnames) != 0 {
			return httpx.BadRequest(e, "The Cloud server of a Modern Homelab takes no root fingerprint or hostnames: the home server derives them")
		}
		return h.enqueueHomelabIdentityJoin(e, tenant, owner, joining.ID, pointer.StackID, "", orchestrator.HomelabIdentityJoinInput{
			HomelabID: homelab.ID, AuthorityStackID: pointer.StackID, AuthorityServerID: pointer.ServerID, JoiningStackID: joining.ID,
			OwnerApproved: body.OwnerApproved, Member: true,
		})
	}
	// Confirming the Cloud server above ends the setup of a Modern Homelab;
	// joining a second homelab to the first changes both.
	if refusal := tenantguard.RequireChangePlan(ctx, tenant, owner); refusal != nil {
		return refusal
	}
	if strings.TrimSpace(body.AuthorityRoot) == "" {
		return httpx.BadRequest(e, "The Authority's root fingerprint and explicit Owner approval are required")
	}
	stacks, err := h.stackStore.ListStacksByTenant(ctx, tenant)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve homelab", nil)
	}
	var authorityStack *controlplane.Stack
	others := []string{}
	occupied := []string{}
	for _, stack := range stacks {
		if stack.OwnerSubjectID != owner || stack.HomelabID != homelab.ID {
			continue
		}
		if stack.ID == pointer.StackID {
			copyStack := stack
			authorityStack = &copyStack
			if spec, _ := stack.Config[stackConfigKeySpecV2].(map[string]any); spec != nil {
				occupied = append(occupied, specv2.CollectOccupiedStackHosts(spec)...)
			}
			continue
		}
		if stack.ID == joining.ID {
			continue
		}
		others = append(others, stack.ID)
		if spec, _ := stack.Config[stackConfigKeySpecV2].(map[string]any); spec != nil {
			occupied = append(occupied, specv2.CollectOccupiedStackHosts(spec)...)
		}
	}
	hostnames := body.Hostnames
	childZone := ""
	ownerEmail := ""
	if pointer.Origin.Source == controlplane.HomelabIdentityOriginLocalOnly {
		if authorityStack == nil {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The homelab's identity Authority is no longer active", map[string]any{
				detailsKeyReasonCode: "homelab_authority_stale", detailsKeyRetryable: false,
			})
		}
		if stackAlreadyApplied(joining) {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The joining server already applied independently; a server joins after init and before its first apply", map[string]any{
				detailsKeyReasonCode: "identity_join_already_applied", detailsKeyRetryable: false,
			})
		}
		if len(hostnames) > 0 {
			var zoneErr error
			childZone, hostnames, zoneErr = specv2.ValidateLocalOnlyChildHostnames(pointer.Origin.Name, hostnames)
			if zoneErr != nil {
				return httpx.BadRequest(e, zoneErr.Error())
			}
			for _, host := range hostnames {
				if clash, collides := specv2.HasLocalOnlyZoneCollision(host, occupied); collides {
					return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The requested local-only child zone collides with "+clash, map[string]any{
						detailsKeyReasonCode: "identity_join_hostname_collision", detailsKeyRetryable: false,
					})
				}
			}
		} else {
			currentDomain := committedStackDomainBase(joining.Config)
			if specv2.IsLocalOnlyChildZone(currentDomain) {
				if clash, collides := specv2.HasLocalOnlyZoneCollision(currentDomain, occupied); collides {
					return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "The joining server's child zone collides with "+clash, map[string]any{
						detailsKeyReasonCode: "identity_join_hostname_collision", detailsKeyRetryable: false,
					})
				}
				childZone = specv2.NormalizeLocalOnlyName(currentDomain)
			} else {
				var deriveErr error
				childZone, deriveErr = specv2.DeriveLocalOnlyChildZone(joining.Name, joining.ID, occupied)
				if deriveErr != nil {
					return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, deriveErr.Error(), map[string]any{
						detailsKeyReasonCode: "identity_join_hostname_collision", detailsKeyRetryable: false,
					})
				}
			}
			hostnames = []string{childZone}
		}
		principalEmail := ""
		if principal := identity.FromContext(ctx); principal != nil {
			principalEmail = principal.Email
		}
		ownerEmail = identityJoinOwnerEmail(joining, authorityStack, principalEmail)
	}
	input := orchestrator.HomelabIdentityJoinInput{
		HomelabID: homelab.ID, AuthorityStackID: pointer.StackID, AuthorityServerID: pointer.ServerID, JoiningStackID: joining.ID,
		OtherStackIDs: others, AuthorityRoot: body.AuthorityRoot, AuthorityOrigin: pointer.Origin.Name, ChildZone: childZone,
		OwnerEmail: ownerEmail, Hostnames: hostnames, OwnerApproved: body.OwnerApproved,
	}
	return h.enqueueHomelabIdentityJoin(e, tenant, owner, joining.ID, pointer.StackID, childZone, input)
}

func (h crudRouteHandlers) enqueueHomelabIdentityJoin(e *httpx.Event, tenant, owner, joiningID, authorityID, childZone string, input orchestrator.HomelabIdentityJoinInput) error {
	id, err := h.orch.EnqueueHomelabIdentityJoin(e.Request.Context(), tenant, owner, e.Request.Header.Get("Idempotency-Key"), input)
	switch {
	case errors.Is(err, controlplane.ErrNotFound):
		return httpx.NotFound(e, "Kit deployment not found in this homelab")
	case errors.Is(err, controlplane.ErrConflict):
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Identity join conflicts with an existing operation or server state", map[string]any{detailsKeyReasonCode: "identity_join_conflict", detailsKeyRetryable: false})
	case err != nil:
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Identity join prerequisites are unavailable", map[string]any{detailsKeyReasonCode: "identity_join_unavailable", detailsKeyRetryable: true})
	}
	resp := map[string]any{
		"job_id": id, "kit_deployment_id": joiningID, "authority_kit_deployment_id": authorityID, "operation": "homelab_identity_join",
	}
	if childZone != "" {
		resp["child_zone"] = childZone
	}
	return httpx.Success(e, http.StatusAccepted, resp)
}

func stackAlreadyApplied(stack *controlplane.Stack) bool {
	if stack == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(stack.Status), "running") {
		return true
	}
	if stack.RuntimeSummary != nil && stack.RuntimeSummary[jobs.AppliedReleaseResultField] != nil {
		return true
	}
	return false
}

func identityJoinOwnerEmail(joining, authority *controlplane.Stack, principalEmail string) string {
	if email := strings.TrimSpace(principalEmail); email != "" {
		return email
	}
	for _, stack := range []*controlplane.Stack{authority, joining} {
		if stack == nil {
			continue
		}
		if email, _ := stack.Config["owner_email"].(string); strings.TrimSpace(email) != "" {
			return strings.TrimSpace(email)
		}
	}
	return ""
}
