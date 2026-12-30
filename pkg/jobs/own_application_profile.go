package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/secrets"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// Bounds of an own application's profile.
const (
	maxOwnApplicationProfileName    = 80
	maxOwnApplicationProfileSummary = 280
	maxOwnApplicationProfileLabel   = 60
	maxOwnApplicationProfileLinks   = 12
)

// Kinds of a profile link.
const (
	OwnApplicationLinkGuide   = "guide"
	OwnApplicationLinkClient  = "client"
	OwnApplicationLinkSource  = "source"
	OwnApplicationLinkSupport = "support"
)

var (
	ownApplicationLinkKinds     = []string{OwnApplicationLinkGuide, OwnApplicationLinkClient, OwnApplicationLinkSource, OwnApplicationLinkSupport}
	ownApplicationLinkPlatforms = []string{"web", "ios", "android", "windows", "macos", "linux"}
)

// OwnApplicationProfile is what the owner says about an application of their
// own: how it is called, what it is for, its icon and where to read on. It is
// text for people. It never changes what the application can do or reach, and
// kombify opens none of its links. An empty field leaves the word to the
// catalog, when it recognizes the application.
type OwnApplicationProfile struct {
	DisplayName string `json:"display_name,omitempty"`
	Summary     string `json:"summary,omitempty"`
	// Icon is the slug of an icon Homelab already serves, never an address.
	Icon  string                 `json:"icon,omitempty"`
	Links []appcatalog.EntryLink `json:"links,omitempty"`
}

// OwnApplicationProfileError is a profile that is not admitted. Field names
// what to correct; the message never repeats a value.
type OwnApplicationProfileError struct {
	Field   string
	Message string
}

func (e *OwnApplicationProfileError) Error() string { return e.Field + " " + e.Message }

// Empty reports a profile that says nothing.
func (p OwnApplicationProfile) Empty() bool {
	return p.DisplayName == "" && p.Summary == "" && p.Icon == "" && len(p.Links) == 0
}

// Normalize returns the profile as Homelab stores it, or an
// *OwnApplicationProfileError naming the first field that is not admitted.
func (p OwnApplicationProfile) Normalize() (OwnApplicationProfile, error) {
	out := OwnApplicationProfile{Icon: strings.TrimSpace(p.Icon)}
	var err error
	if out.DisplayName, err = profileText("display_name", p.DisplayName, maxOwnApplicationProfileName); err != nil {
		return out, err
	}
	if out.Summary, err = profileText("summary", p.Summary, maxOwnApplicationProfileSummary); err != nil {
		return out, err
	}
	if out.Icon != "" {
		if _, _, known := appcatalog.Icon(out.Icon); !known {
			return out, &OwnApplicationProfileError{"icon", "is not the name of an icon Homelab has"}
		}
	}
	if len(p.Links) > maxOwnApplicationProfileLinks {
		return out, &OwnApplicationProfileError{"links", fmt.Sprintf("holds more than %d links", maxOwnApplicationProfileLinks)}
	}
	for i := range p.Links {
		link, err := profileLink(fmt.Sprintf("links[%d]", i), p.Links[i])
		if err != nil {
			return out, err
		}
		// The same address for the same purpose is one link.
		if !slices.ContainsFunc(out.Links, func(known appcatalog.EntryLink) bool {
			return known.Kind == link.Kind && known.Platform == link.Platform && known.URL == link.URL
		}) {
			out.Links = append(out.Links, link)
		}
	}
	return out, nil
}

func profileLink(field string, link appcatalog.EntryLink) (appcatalog.EntryLink, error) {
	out := appcatalog.EntryLink{Kind: strings.TrimSpace(link.Kind), Platform: strings.TrimSpace(link.Platform)}
	if !slices.Contains(ownApplicationLinkKinds, out.Kind) {
		return out, &OwnApplicationProfileError{field + ".kind", "must be one of " + strings.Join(ownApplicationLinkKinds, ", ")}
	}
	switch {
	case out.Kind == OwnApplicationLinkClient && !slices.Contains(ownApplicationLinkPlatforms, out.Platform):
		return out, &OwnApplicationProfileError{field + ".platform", "must be one of " + strings.Join(ownApplicationLinkPlatforms, ", ") + " for a client"}
	case out.Kind != OwnApplicationLinkClient && out.Platform != "":
		return out, &OwnApplicationProfileError{field + ".platform", "belongs to a client link only"}
	}
	var err error
	if out.Label, err = profileText(field+".label", link.Label, maxOwnApplicationProfileLabel); err != nil {
		return out, err
	}
	if out.Label == "" {
		return out, &OwnApplicationProfileError{field + ".label", "is required"}
	}
	if out.URL, err = profileURL(link.URL); err != nil {
		return out, &OwnApplicationProfileError{field + ".url", err.Error()}
	}
	return out, nil
}

// profileURL admits the address of a public website over HTTPS that carries no
// credential. Homelab stores the profile and shows it to everyone who may see
// the application.
func profileURL(raw string) (string, error) {
	safe, err := appcatalog.ValidatePublicHTTPSURL(raw)
	if err != nil {
		return "", fmt.Errorf("must be a public https address without credentials")
	}
	parsed, err := url.Parse(safe)
	if err != nil || (parsed.Port() != "" && parsed.Port() != "443") {
		return "", fmt.Errorf("must be a public https address on the default port")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return "", fmt.Errorf("has a query that cannot be read")
	}
	for key := range query {
		if secrets.NamesPlaintextSecret(key) {
			return "", fmt.Errorf("carries a credential in its query")
		}
	}
	return safe, nil
}

// profileText admits one line of visible text. Control and invisible
// formatting characters could disguise a name or a link's label, so only the
// two joiners that writing systems and emoji need are kept.
func profileText(field, value string, limit int) (string, error) {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) || utf8.RuneCountInString(value) > limit {
		return "", &OwnApplicationProfileError{field, fmt.Sprintf("must be text of at most %d characters", limit)}
	}
	for _, r := range value {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || (unicode.Is(unicode.Cf, r) && r != '\u200c' && r != '\u200d') {
			return "", &OwnApplicationProfileError{field, "must be one line without control characters"}
		}
	}
	return value, nil
}

// ReadOwnApplicationProfile returns the owner's profile of a row.
func ReadOwnApplicationProfile(service *controlplane.ServiceRuntime) (OwnApplicationProfile, bool) {
	var profile OwnApplicationProfile
	if service == nil || service.Metadata[controlplane.ServiceOwnApplicationProfileKey] == nil {
		return profile, false
	}
	raw, _ := json.Marshal(service.Metadata[controlplane.ServiceOwnApplicationProfileKey])
	if json.Unmarshal(raw, &profile) != nil {
		return OwnApplicationProfile{}, false
	}
	return profile, !profile.Empty()
}

// ownApplicationProjectionStore is what writing a projection on a row needs.
type ownApplicationProjectionStore interface {
	controlplane.ServiceEventWriter
	controlplane.ServiceEventReader
}

// OwnApplicationProjectRows are the rows of one server that run exactly the
// given Compose project, so every container of an application says the same.
func OwnApplicationProjectRows(rows []controlplane.ServiceRuntime, serverID, project string) []controlplane.ServiceRuntime {
	var out []controlplane.ServiceRuntime
	for i := range rows {
		if project != "" && rows[i].ServerID == serverID && OwnApplicationProject(rows[i]) == project {
			out = append(out, rows[i])
		}
	}
	return out
}

// WriteOwnApplicationProfile stores a normalized profile on every given row,
// or removes it when it says nothing.
func WriteOwnApplicationProfile(ctx context.Context, services ownApplicationProjectionStore, tenantID string, rows []controlplane.ServiceRuntime, profile OwnApplicationProfile, jobID string) error {
	for i := range rows {
		if err := writeServiceProjections(ctx, services, tenantID, rows[i].ID, map[string]any{
			controlplane.ServiceOwnApplicationProfileKey: storedProfile(profile),
		}, "own_application_profile", jobID); err != nil {
			return err
		}
	}
	return nil
}

func storedProfile(profile OwnApplicationProfile) any {
	if profile.Empty() {
		return nil
	}
	return storedProjection(profile)
}

// ProjectOwnApplicationCreation writes onto one row of a created application
// what its creation states: the signed record as its first status, and the
// profile the owner gave with it. What an earlier application of that name
// left on the row goes.
func ProjectOwnApplicationCreation(ctx context.Context, services ownApplicationProjectionStore, tenantID, serviceID, jobID string, request OwnApplicationRequest, answer stackkitcommand.OwnApplicationResult, at time.Time) error {
	profile := OwnApplicationProfile{}
	if request.Profile != nil {
		profile = *request.Profile
	}
	status := MergeOwnApplicationStatus(OwnApplicationStatus{}, request.Name, request.Step, jobID, answer, at)
	return writeServiceProjections(ctx, services, tenantID, serviceID, map[string]any{
		OwnApplicationStatusKey:                      storedProjection(status),
		controlplane.ServiceOwnApplicationProfileKey: storedProfile(profile),
		controlplane.ServicePackageAssessmentKey:     nil,
	}, "own_application_created", jobID)
}

// OwnApplicationImage is the published image a row's container was made from,
// by the node's signed record: StackKits runs an own application by its local
// image ID, which names no registry, tag or application. A tag update names
// its new image itself, an adopted one keeps the tag it came from apart.
func OwnApplicationImage(service controlplane.ServiceRuntime) string {
	if OwnApplicationProject(service) == "" {
		return ""
	}
	status, known := ReadOwnApplicationStatus(&service)
	if !known {
		return ""
	}
	if len(status.SourceImages) != 0 {
		return strings.TrimSpace(status.SourceImages[OwnApplicationRowService(service)])
	}
	image, source := strings.TrimSpace(status.Image), strings.TrimSpace(status.SourceImage)
	if appcatalog.ParseImage(image).Tag == "" && source != "" {
		return source
	}
	return image
}

// OwnApplicationEntryRow reports whether a row is the container that answers
// for its application: its only one, or the one a project opens.
func OwnApplicationEntryRow(service controlplane.ServiceRuntime) bool {
	status, _ := ReadOwnApplicationStatus(&service)
	return status.EntryService == "" || status.EntryService == OwnApplicationRowService(service)
}

// OwnApplicationRowService is the container of its application a row runs.
func OwnApplicationRowService(service controlplane.ServiceRuntime) string {
	identity, _ := service.Metadata["runtime_identity"].(map[string]any)
	name, _ := identity["service"].(string)
	return name
}
