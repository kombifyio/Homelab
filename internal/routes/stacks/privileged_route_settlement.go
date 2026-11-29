package stacks

import (
	"net/http"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/middleware"
	"github.com/kombifyio/homelab/pkg/specv2"
)

// privilegedRouteSettlementMFAMaxAge bounds the second factor that approves
// keeping an administration surface reachable from outside.
const privilegedRouteSettlementMFAMaxAge = 5 * time.Minute

const (
	reasonPrivilegedRoutePersonOnly = "privileged_route_owner_decision_person_only"
	reasonPrivilegedRouteStepUp     = "privileged_route_owner_step_up_required"
	// A self-hosted control plane has no signed second factor to verify.
	reasonPrivilegedRouteStepUpUnavailable = "privileged_route_owner_step_up_unavailable"
)

// admitPrivilegedRouteDecision lets a candidate StackSpec through only when
// the person who owns the stack asks for it, whenever the candidate decides
// how a privileged access policy is reached: it settles a policy the stored
// intent keeps reachable without the owner opt-in, or it adds an opt-in.
// Narrowing to local-only needs the owner's own request; keeping or opening
// remote reach also needs a fresh multi-factor sign-in signed by the Gateway.
// An agent may prepare the candidate and read the notice; it never decides.
// A self-hosted control plane has no Gateway envelope and so no signed proof
// of a person or a second factor: its owner scope may narrow administration,
// and remote reach stays a decision taken on the server itself.
func (h crudRouteHandlers) admitPrivilegedRouteDecision(e *httpx.Event, committed, candidate map[string]any) error {
	choices := specv2.ClassifyPrivilegedRouteSettlement(committed, candidate)
	if len(choices) == 0 {
		return nil
	}
	return h.requireOwnerPrivilegedRouteDecision(e, specv2.PrivilegedRouteNotices(committed, choices), choices)
}

// admitApprovedPrivilegedRouteSettlementReplay asks the owner again before a
// retry replays the settlement already approved for this stack (after a
// failure before dispatch, or from the failed settlement rollout). The
// committed spec is that settlement by then, so the candidate no longer
// differs from it; the replay is still the owner's decision, with a fresh
// second factor when it keeps a privileged route reachable from outside.
func (h crudRouteHandlers) admitApprovedPrivilegedRouteSettlementReplay(e *httpx.Event, settled map[string]any) error {
	choices := specv2.SettledPrivilegedRouteChoices(settled)
	return h.requireOwnerPrivilegedRouteDecision(e, specv2.PrivilegedRouteNotices(settled, choices), choices)
}

func (h crudRouteHandlers) requireOwnerPrivilegedRouteDecision(e *httpx.Event, notices []specv2.PrivilegedRouteNotice, choices map[string]string) error {
	if h.deploymentMode.IsSelfHosted() {
		for _, choice := range choices {
			if choice == specv2.PrivilegedRouteKeepRemote {
				return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
					"Keeping administration reachable from outside needs a confirmation this control plane cannot verify", map[string]any{
						"reason_code": reasonPrivilegedRouteStepUpUnavailable, "retryable": false, "notices": notices,
						"guidance": "Choose local-only administration here, or set the opt-in on the server with the StackKits CLI.",
					})
			}
		}
		return nil
	}
	claims, verified := middleware.VerifiedStepUpFromContext(e.Request.Context())
	if !verified || claims.PrincipalType != middleware.PrincipalTypeUser {
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
			"How administration is reached is the owner's decision", map[string]any{
				"reason_code": reasonPrivilegedRoutePersonOnly, "retryable": false, "notices": notices,
				"guidance": "Show the owner these notices; the owner confirms the choice in Homelab.",
			})
	}
	for _, choice := range choices {
		if choice != specv2.PrivilegedRouteKeepRemote {
			continue
		}
		if !claims.FreshMultiFactor(time.Now().UTC(), privilegedRouteSettlementMFAMaxAge) {
			return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden,
				"A fresh multi-factor sign-in is required to keep administration reachable from outside", map[string]any{
					"reason_code": reasonPrivilegedRouteStepUp, "retryable": true, "notices": notices,
					"guidance": "Confirm with your second factor, then repeat the request within five minutes.",
				})
		}
		break
	}
	return nil
}
