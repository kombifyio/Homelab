package routes

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
)

// The profile of an own application: the owner's name, summary, icon and links
// for it. It is kept as a control-plane projection on the application's rows,
// beside its status, and laid over the catalog entry every card, list and
// detail page already reads, so an own application is shown by the same parts
// as a catalog application.

// maxOwnApplicationProfileBody bounds the largest admitted profile: twelve
// links of 512 characters with their labels, and JSON escapes.
const maxOwnApplicationProfileBody = 32 << 10

const ownApplicationProfileInvalid = "own_application_profile_invalid"

type ownApplicationProfileRequest struct {
	// Profile replaces the stored one; an empty one removes it.
	Profile *jobs.OwnApplicationProfile `json:"profile"`
}

type ownApplicationProfileResponse struct {
	ServiceID string                      `json:"service_id"`
	Name      string                      `json:"name"`
	Profile   *jobs.OwnApplicationProfile `json:"profile,omitempty"`
	// Defaults are what the catalog fills in for the fields the profile leaves
	// empty, when it recognizes the application.
	Defaults *jobs.OwnApplicationProfile `json:"profile_defaults,omitempty"`
}

// setOwnApplicationProfile replaces the profile of an own application. It
// changes what kombify shows about the application, nothing on the server.
func (h *serviceRuntimeHandlers) setOwnApplicationProfile(e *httpx.Event) error {
	t, err := h.ownApplicationTarget(e)
	if err != nil {
		return err
	}
	var request ownApplicationProfileRequest
	decoder := json.NewDecoder(io.LimitReader(e.Request.Body, maxOwnApplicationProfileBody))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF || request.Profile == nil {
		return httpx.BadRequest(e, "Exactly one profile is required", nil)
	}
	profile, err := request.Profile.Normalize()
	if err != nil {
		return ownApplicationProfileRefusal(e, err)
	}
	ctx := e.Request.Context()
	if !h.ownApplicationCreationEnabled(ctx, t.owner) {
		return httpx.Reject(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "Own application profiles are not available yet", map[string]any{"reason_code": "own_application_creation_disabled"})
	}
	if err := authorizeOwnerServerOperate(ctx, h.policy, h.servers, inventoryScope{tenantID: t.tenant, ownerID: t.owner}, t.service.ServerID); err != nil {
		return writeInventoryHTTPError(e, err)
	}
	if status, ok := jobs.ReadOwnApplicationStatus(t.service); ok && status.State == "removed" {
		return ownApplicationRefusal(e, http.StatusConflict, "The application was removed", "own_application_removed")
	}
	store, ok := h.store.(serviceProjectionStore)
	if !ok {
		return ownApplicationRefusal(e, http.StatusServiceUnavailable, "The profile cannot be stored", "own_application_unavailable")
	}
	rows, err := h.store.ListServiceRuntimes(ctx, t.tenant, t.stack.ID, "")
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service inventory is unavailable", nil)
	}
	project := jobs.OwnApplicationProjectRows(rows, t.service.ServerID, jobs.OwnApplicationProject(*t.service))
	if len(project) == 0 {
		return httpx.NotFound(e, "Service not found")
	}
	if err := jobs.WriteOwnApplicationProfile(ctx, store, t.tenant, project, profile, ""); errors.Is(err, controlplane.ErrConflict) {
		return ownApplicationRefusal(e, http.StatusConflict, "The application changed meanwhile; try again", serviceActionReasonChanged)
	} else if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The profile was not stored", nil)
	}
	response := ownApplicationProfileResponse{ServiceID: t.service.ID, Name: t.name, Defaults: ownApplicationProfileDefaults(*t.service)}
	if !profile.Empty() {
		response.Profile = &profile
	}
	return httpx.Success(e, http.StatusOK, response)
}

func ownApplicationProfileRefusal(e *httpx.Event, err error) error {
	details := map[string]any{"reason_code": ownApplicationProfileInvalid}
	var refused *jobs.OwnApplicationProfileError
	if errors.As(err, &refused) {
		details["field"] = "profile." + refused.Field
	}
	return httpx.BadRequest(e, "The profile is not admitted: "+err.Error(), details)
}

// ownApplicationProfileDefaults is the profile the catalog gives a recognized
// own application, nil for one it does not know.
func ownApplicationProfileDefaults(service controlplane.ServiceRuntime) *jobs.OwnApplicationProfile {
	return catalogProfile(recognizedOwnApplication(service))
}

// recognizedOwnApplication is the catalog entry of an own application as a
// whole: for a project that of the container people open, never the database or
// proxy beside it.
func recognizedOwnApplication(service controlplane.ServiceRuntime) *appcatalog.Entry {
	subject := serviceSubject(service)
	if status, ok := jobs.ReadOwnApplicationStatus(&service); ok && !jobs.OwnApplicationEntryRow(service) {
		subject = appcatalog.Subject{Name: status.Name, Image: status.SourceImages[status.EntryService], Platform: subject.Platform}
	}
	entry := appcatalog.Match(subject)
	if entry != nil && (entry.Infra || entry.Category == "database") {
		return nil
	}
	return entry
}

// speaksForOwnApplication reports whether a container shows its application's
// profile. The node's record names the container people open; before it is
// known, every container but a database or a proxy does.
func speaksForOwnApplication(service controlplane.ServiceRuntime, entry *appcatalog.Entry) bool {
	if status, ok := jobs.ReadOwnApplicationStatus(&service); ok && status.EntryService != "" {
		return jobs.OwnApplicationEntryRow(service)
	}
	return !entry.Infra && entry.Category != "database"
}

// catalogProfile states a catalog entry in the words of a profile.
func catalogProfile(entry *appcatalog.Entry) *jobs.OwnApplicationProfile {
	if entry == nil {
		return nil
	}
	out := &jobs.OwnApplicationProfile{DisplayName: entry.DisplayName, Icon: entry.IconSlug()}
	add := func(kind, platform, label, address string) {
		safe, err := appcatalog.ValidatePublicHTTPSURL(address)
		for _, link := range out.Links {
			if link.Kind == kind && link.URL == safe {
				return
			}
		}
		if err == nil {
			out.Links = append(out.Links, appcatalog.EntryLink{Kind: kind, Platform: platform, Label: label, URL: safe})
		}
	}
	add(jobs.OwnApplicationLinkGuide, "", entry.DisplayName, entry.GuideURL)
	if entry.GuideURL == "" {
		add(jobs.OwnApplicationLinkGuide, "", entry.DisplayName, entry.DocsURL)
	}
	for _, client := range entry.Clients {
		label := entry.DisplayName
		if client.Kind == "store" && client.Platform == "ios" {
			label = "App Store"
		} else if client.Kind == "store" && client.Platform == "android" {
			label = "Google Play"
		}
		add(jobs.OwnApplicationLinkClient, client.Platform, label, client.URL)
	}
	if entry.Vendor != nil {
		for _, support := range entry.Vendor.Support {
			add(jobs.OwnApplicationLinkSupport, "", entry.DisplayName, support.URL)
		}
	}
	return out
}

// ownApplicationEntry lays the owner's profile over the catalog entry of an
// own application. What the profile leaves empty keeps the catalog's word; a
// profile with links names all of them itself. The identity of the entry never
// changes: which application it is stays a question of recognition, not of the
// name somebody gives it.
func ownApplicationEntry(service controlplane.ServiceRuntime, entry *appcatalog.Entry) *appcatalog.Entry {
	if entry == nil || jobs.OwnApplicationProject(service) == "" || !speaksForOwnApplication(service, entry) {
		return entry
	}
	profile, ok := jobs.ReadOwnApplicationProfile(&service)
	if !ok {
		return entry
	}
	shown := *entry
	shown.Summary = profile.Summary
	if profile.DisplayName != "" {
		shown.DisplayName = profile.DisplayName
	}
	if logo, iconURL, known := appcatalog.Icon(profile.Icon); known {
		shown.Logo, shown.IconURL, shown.LogoRemoved = logo, iconURL, false
	}
	if len(profile.Links) != 0 {
		shown.Links = profile.Links
		shown.GuideURL, shown.DocsURL, shown.HomepageURL, shown.Clients, shown.Vendor, shown.VendorName = "", "", "", nil, nil, ""
	}
	return &shown
}

// ownApplicationGrouping makes every own application one application of its
// own: all containers of its Compose project, and never a catalog application
// of the same server or another own application with an equal container name.
func ownApplicationGrouping(service controlplane.ServiceRuntime, project string) appcatalog.Grouping {
	grouping := appcatalog.Grouping{Key: ownApplicationKeyPrefix + project[len(ownApplicationProjectPrefix):], Entry: appcatalog.Match(serviceSubject(service))}
	profile, _ := jobs.ReadOwnApplicationProfile(&service)
	status, _ := jobs.ReadOwnApplicationStatus(&service)
	recognized := ""
	if entry := recognizedOwnApplication(service); entry != nil {
		recognized = entry.DisplayName
	}
	grouping.DisplayName = firstNonEmptyString(profile.DisplayName, recognized, status.Name, project[len(ownApplicationProjectPrefix):])
	return grouping
}
