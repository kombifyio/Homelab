package stacks

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// getHomelab resolves the caller's canonical Homelab umbrella (ADR-0036)
// together with its StackKit deployments. A missing Homelab row with existing
// deployments is legal during backfill and yields homelab: null.
func (h crudRouteHandlers) getHomelab(e *httpx.Event) error {
	ownerID, err := requireStackAuth(e)
	if err != nil {
		return err
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.homelab.read")
	if tenantErr != nil {
		return tenantErr
	}
	if h.stackStore == nil || h.homelabStore == nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Homelab authority is temporarily unavailable", map[string]any{
				detailsKeyReasonCode: "homelab_authority_unavailable",
				detailsKeyRetryable:  true,
			})
	}
	items, err := h.ownedStackItems(e.Request.Context(), ownerID, tenantID)
	if err != nil {
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve homelab", nil)
	}

	var homelabPayload map[string]any
	homelab, homelabErr := h.homelabStore.GetHomelabByOwner(e.Request.Context(), tenantID, ownerID)
	switch {
	case homelabErr == nil:
		homelab = h.reconcileProfileExpansions(e.Request.Context(), tenantID, ownerID, homelab)
		homelabPayload = homelabItem(homelab)
	case !errors.Is(homelabErr, controlplane.ErrNotFound):
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to resolve homelab", nil)
	}

	if homelabPayload == nil && len(items) == 0 {
		return httpx.Error(e, http.StatusNotFound, ksapi.ErrCodeNotFound, "No homelab provisioned yet", map[string]any{
			detailsKeyReasonCode: "homelab_not_found",
			detailsKeyRetryable:  false,
			"user_guidance": map[string]any{
				"title":      "Create your homelab",
				"body":       "Run the creation wizard to set up your first server.",
				"next_steps": []string{"Open the creation wizard at /stacks/new."},
			},
		})
	}

	return httpx.Success(e, http.StatusOK, map[string]any{
		"homelab":         homelabPayload,
		"kit_deployments": items,
	})
}

type renameHomelabRequest struct {
	Name string `json:"name"`
}

// renameHomelab lets the owner name their homelab. Every homelab starts with a
// generated name ("homelab" — migration 044's backfill and the wizard default),
// which is a placeholder, not a product name: without this route the dashboard
// title can never become the name the operator actually chose.
func (h crudRouteHandlers) renameHomelab(e *httpx.Event) error {
	ownerID, authErr := requireStackAuth(e)
	if authErr != nil {
		return authErr
	}
	tenantID, tenantErr := tenantguard.TenantScope(tenantIDFromRequest(e), ownerID, "homelab.homelab.rename")
	// A missing tenant and a missing store are different denials: the first is
	// an identity problem the caller can fix by re-authenticating with an
	// organization scope, the second is a deployment shape they cannot. Route
	// them separately so neither is reported as the other - getHomelab uses
	// the same guard.
	if tenantErr != nil {
		return tenantErr
	}
	if h.homelabStore == nil || tenantID == "" {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable,
			"Homelab settings require the Postgres control plane", map[string]any{
				detailsKeyReasonCode: "homelab_store_unavailable",
				detailsKeyRetryable:  false,
				"user_guidance": map[string]any{
					"title": "Not available on this deployment",
					"body":  "Renaming the homelab needs the Postgres control plane; this deployment runs the legacy store.",
					"next_steps": []string{
						"Migrate this deployment to the Postgres control plane to manage homelab settings.",
					},
				},
			})
	}

	var request renameHomelabRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, 4096))
	decoder.DisallowUnknownFields()
	if decodeErr := decoder.Decode(&request); decodeErr != nil {
		return httpx.BadRequest(e, "Invalid JSON")
	}
	renamed, renameErr := controlplane.RenameOwnedHomelab(e.Request.Context(), h.homelabStore, tenantID, ownerID, request.Name)
	switch {
	case errors.Is(renameErr, controlplane.ErrInvalidOwnerChosenName):
		return httpx.Error(e, http.StatusBadRequest, ksapi.ErrCodeValidation,
			"Homelab name must be between 1 and 30 characters", map[string]any{
				detailsKeyReasonCode: "homelab_name_invalid",
				detailsKeyRetryable:  false,
				"user_guidance": map[string]any{
					"title": "Choose a name",
					"body":  "Enter a name of at most 30 characters for your homelab.",
				},
			})
	case errors.Is(renameErr, controlplane.ErrNotFound):
		return httpx.NotFound(e, "No homelab provisioned yet")
	case renameErr != nil:
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to rename homelab", nil)
	}
	return httpx.Success(e, http.StatusOK, map[string]any{"homelab": homelabItem(renamed)})
}

// ownedStackItems returns canonical control-plane deployments for one owner.
func (h crudRouteHandlers) ownedStackItems(ctx context.Context, ownerID, tenantID string) ([]map[string]any, error) {
	result := make([]map[string]any, 0)
	stacks, err := h.stackStore.ListStacksByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	links := h.activeFederationLinks(ctx, tenantID)
	var runtimes []controlplane.ServerRuntime
	runtimesKnown := false
	if len(links) != 0 && h.serverStore != nil {
		// Without the servers' state nothing is shown as connected.
		if loaded, loadErr := h.serverStore.ListServerRuntimesByTenant(ctx, tenantID, ""); loadErr == nil {
			runtimes, runtimesKnown = loaded, true
		}
	}
	now := time.Now().UTC()
	for _, stack := range stacks {
		if stack.OwnerSubjectID == ownerID {
			item := stackListItemFromStore(stack)
			if link, ok := links[stack.ID]; ok {
				linkItem := federationLinkItem(link, runtimes, runtimesKnown, now)
				if member := h.modernMemberItem(ctx, tenantID, link, runtimes, now); member != nil {
					linkItem["member"] = member
				}
				item["federation_link"] = linkItem
			}
			result = append(result, item)
		}
	}
	return result, nil
}

// activeFederationLinks reads the tenant's active Modern Homelab link rows
// (S7). A store without them, or a failed read, shows no link line.
func (h crudRouteHandlers) activeFederationLinks(ctx context.Context, tenantID string) map[string]controlplane.FederationLink {
	store, ok := h.jobStore.(controlplane.FederationLinkStore)
	if !ok || store == nil {
		return nil
	}
	rows, err := store.ListFederationLinks(ctx, tenantID)
	if err != nil {
		return nil
	}
	links := make(map[string]controlplane.FederationLink, len(rows))
	for _, row := range rows {
		if row.State == controlplane.FederationLinkActive {
			links[row.StackID] = row
		}
	}
	return links
}

// modernMemberItem is the Cloud server's confirmation at home (S6a2), shown
// in two stages: "Confirm on your home server" with the code while it is
// open, then connected. Joined comes from the link row; until then the newest
// job of the stack that tried it says how far it got. Nil when the row does
// not know the member's state.
func (h crudRouteHandlers) modernMemberItem(ctx context.Context, tenantID string, link controlplane.FederationLink, runtimes []controlplane.ServerRuntime, now time.Time) map[string]any {
	switch link.MemberIdentity {
	case stackkitcommand.ModernMemberIdentityJoined:
		return map[string]any{"state": jobs.ModernMemberJoined}
	case stackkitcommand.ModernMemberIdentityWaiting:
	default:
		return nil
	}
	item := map[string]any{"state": jobs.ModernMemberWaiting}
	if h.jobStore == nil {
		return item
	}
	recent, err := h.jobStore.ListJobsByStack(ctx, tenantID, link.StackID, 20)
	if err != nil {
		return item
	}
	for _, job := range recent {
		if job.Type != string(jobs.JobTypeHomelabIdentityJoin) && job.Type != string(jobs.JobTypeDeploy) {
			continue
		}
		record, ok := jobs.ParseModernMemberConfirmation(job.Result)
		if !ok || record.FabricRef != link.FabricRef || record.Status == jobs.ModernMemberSkipped {
			continue
		}
		running := job.State == "pending" || job.State == "running" || job.State == "waiting"
		item["job_id"] = job.ID
		switch {
		case record.Status == jobs.ModernMemberAwaitingApproval && running:
			item["state"], item["code"] = jobs.ModernMemberAwaitingApproval, record.Code
		case record.Status == jobs.ModernMemberAwaitingApproval:
			// The job ended during the wait (a restart of Homelab, a
			// cancellation): the request stays on the Cloud, a new start
			// shows the same code.
			item["reason_code"] = jobs.MemberConfirmationInterrupted
		case !running && record.Stalled(now):
			item["reason_code"] = record.ReasonCode
			if record.ReasonCode == "" {
				item["reason_code"] = jobs.MemberConfirmationVerifyFailed
			}
		case record.Status == jobs.ModernMemberInstalled || record.Status == jobs.ModernMemberJoined:
			item["state"] = jobs.ModernMemberInstalled
			if record.ReasonCode != "" {
				item["reason_code"] = record.ReasonCode
			}
		default:
			item["reason_code"] = record.ReasonCode
		}
		if running && record.Status != jobs.ModernMemberAwaitingApproval {
			item["state"] = "confirming"
		}
		for _, runtime := range runtimes {
			if item["reason_code"] != nil && record.ReasonServerID != "" && runtime.ID == record.ReasonServerID {
				item["server_name"] = firstNonEmpty(runtime.DisplayName, runtime.Name)
			}
		}
		return item
	}
	return item
}

// federationLinkItem is what the homelab header shows for a Modern Homelab's
// link: connected, checking, disconnected or needs_person, with the reason
// and the server it names. Online is jobs.ModernLinkServerOnline, the
// sweeper's test. Unreadable server state names no server: the header then
// shows its generic sentence, and only a known server's name is ever shown.
func federationLinkItem(link controlplane.FederationLink, runtimes []controlplane.ServerRuntime, runtimesKnown bool, now time.Time) map[string]any {
	names := map[string]string{}
	for _, rt := range runtimes {
		names[rt.ID] = firstNonEmpty(rt.DisplayName, rt.Name)
	}
	status, reason, serverID := jobs.ModernLinkShown(link,
		jobs.ModernLinkServerOnline(link.HomeServerID, runtimes, now),
		jobs.ModernLinkServerOnline(link.CloudServerID, runtimes, now), now)
	if !runtimesKnown || names[serverID] == "" {
		serverID = ""
	}
	return map[string]any{
		"status":      status,
		"reason_code": reason,
		"server_id":   serverID,
		"server_name": names[serverID],
		"observed_at": formatAPITime(link.ObservedAt),
	}
}

func homelabItem(homelab *controlplane.Homelab) map[string]any {
	if homelab == nil {
		return nil
	}
	intent := homelab.Intent
	if intent != nil && intent[jobs.WizardExtendIntentRollbackKey] != nil {
		cleaned := make(map[string]any, len(intent))
		for key, value := range intent {
			if key != jobs.WizardExtendIntentRollbackKey {
				cleaned[key] = value
			}
		}
		intent = cleaned
	}
	item := map[string]any{
		"id":              homelab.ID,
		creationNameField: homelab.Name,
		// Whether the name was chosen or merely generated is a fact the client
		// cannot derive from the string: renaming to exactly the generated
		// name is legal, and the generated name is not a stable contract.
		"named":   homelab.NamedAt != nil,
		"intent":  intent,
		"created": formatAPITime(homelab.CreatedAt),
		"updated": formatAPITime(homelab.UpdatedAt),
	}
	if homelab.NamedAt != nil {
		item["named_at"] = formatAPITime(*homelab.NamedAt)
	}
	item["identity_authority"] = homelabIdentityAuthorityItem(homelab.IdentityAuthority)
	return item
}

// homelabIdentityAuthorityItem is the authority pointer (ADR-036): the server
// that runs the homelab's Pocket ID, its StackKit deployment and the identity
// origin. Null until an Authority server's Guard reported it; state departed
// once that server left the homelab.
func homelabIdentityAuthorityItem(authority *controlplane.HomelabIdentityAuthority) map[string]any {
	if authority == nil {
		return nil
	}
	state := "current"
	if authority.Departed {
		state = "departed"
	}
	return map[string]any{
		"state":             state,
		"server_id":         authority.ServerID,
		"kit_deployment_id": authority.StackID,
		"identity_origin": map[string]any{
			"name":         authority.Origin.Name,
			"host":         authority.Origin.Host(),
			"source":       authority.Origin.Source,
			"certificates": authority.Origin.Certificates(),
		},
		"observed_at": formatAPITime(authority.ObservedAt),
	}
}
