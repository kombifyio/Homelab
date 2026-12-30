package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
	"google.golang.org/protobuf/proto"
)

const (
	adoptionDraftSchema = "homelab.adoption-draft/v1"

	draftObserved = "observed"
	draftUnknown  = "unknown"

	draftSourceInstallation = "installation"
	draftSourceInventory    = "guard_inventory"
	draftSourceLifecycle    = "lifecycle_contract"

	draftKindCollision     = "collision"
	draftKindContradiction = "contradiction"
	draftKindPreserve      = "preserve"
	draftKindUnknown       = "unknown"

	// The three permissions stay apart: reading the configuration, taking over
	// operation, and installing a Guard first. None implies another.
	draftConsentRequired  = "required"
	draftConsentGiven     = "given"
	draftConsentNotNeeded = "not_needed"

	draftSupportedSettings = "supported_settings"

	// draftChoiceDecline leaves the installation as it is; no job is created.
	draftChoiceDecline = "leave_unmanaged"
)

// adoptionDraftValue is one fact of the proposal. Value is absent when the read
// did not prove it, and ReasonCode then says why.
type adoptionDraftValue struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Value  any    `json:"value,omitempty"`
	// ReasonCode also marks an observed value that is known to be incomplete.
	ReasonCode string     `json:"reason_code,omitempty"`
	Source     string     `json:"source"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
	// Validity says how long a read value applies; empty when nothing was read.
	Validity string `json:"validity,omitempty"`
	// Items are the single parts behind the value.
	Items []adoptionDraftItem `json:"items,omitempty"`
}

// adoptionDraftItem is one add-on, integration, package, storage, external
// service or supported setting. Unknown names each field that is not stated and
// why.
type adoptionDraftItem struct {
	Kind     string            `json:"kind"`
	ID       string            `json:"id,omitempty"`
	Name     string            `json:"name,omitempty"`
	Version  string            `json:"version,omitempty"`
	Origin   string            `json:"origin,omitempty"`
	Location string            `json:"location,omitempty"`
	Detail   string            `json:"detail,omitempty"`
	Devices  *int              `json:"devices,omitempty"`
	Unknown  map[string]string `json:"unknown,omitempty"`
	// A setting names what its release accepts, never the configured value.
	Required bool     `json:"required,omitempty"`
	Allowed  []string `json:"allowed,omitempty"`
	Min      *float64 `json:"min,omitempty"`
	Max      *float64 `json:"max,omitempty"`
}

// adoptionDraftDecision is one point only the person can settle. The first
// choice adopts under the described condition, the second declines.
type adoptionDraftDecision struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	ReasonCode string   `json:"reason_code"`
	Subject    []string `json:"subject,omitempty"`
	Choices    []string `json:"choices"`
}

type adoptionDraftConsents struct {
	ReadConfiguration string `json:"read_configuration"`
	Operate           string `json:"operate"`
	InstallGuard      string `json:"install_guard"`
}

// adoptionDraft is the editable proposal for taking over one installation where
// it is. It is derived on every read from the Guard inventory and, once the
// person allowed that read, the retained assessment. It changes nothing.
type adoptionDraft struct {
	Schema string `json:"schema"`
	// Digest covers the source, every value and every decision point, not when
	// they were read: the same installation yields the same draft, and a
	// decision made on another one never applies.
	Digest            string     `json:"digest"`
	State             string     `json:"state"`
	ReasonCode        string     `json:"reason_code,omitempty"`
	SourceBinding     string     `json:"source_binding,omitempty"`
	SourceRevision    string     `json:"source_revision,omitempty"`
	InventoryRevision int64      `json:"inventory_revision"`
	ObservedAt        *time.Time `json:"observed_at,omitempty"`
	// Readable needs a proven installation type, Adoptable a proven container.
	// Being readable never makes an installation operable.
	Readable  bool                    `json:"readable"`
	Adoptable bool                    `json:"adoptable"`
	Consents  adoptionDraftConsents   `json:"consents"`
	Values    []adoptionDraftValue    `json:"values"`
	Decisions []adoptionDraftDecision `json:"decisions"`
}

type adoptionDraftInput struct {
	serviceID, serverID string
	materialRevision    int64
	// evidence is nil until the person asked for the read-only assessment.
	evidence   *stackkitcommand.ApplicationEvidence
	assessedAt *time.Time
	// detected is the inventory entry of this exact installation, nil when the
	// inventory does not name it.
	detected *DetectedExistingApp
	others   []DetectedExistingApp
}

// readOnlyEvidence reports whether the assessment found an installation that a
// Supervisor owns.
func (in adoptionDraftInput) readOnlyEvidence() bool {
	return in.evidence != nil && in.evidence.Mode != adoptionModeInPlace
}

func deriveAdoptionDraft(in adoptionDraftInput) adoptionDraft {
	draft := adoptionDraft{Schema: adoptionDraftSchema, Decisions: []adoptionDraftDecision{}, Consents: adoptionDraftConsents{
		ReadConfiguration: draftConsentRequired, Operate: draftConsentRequired,
		// The inventory comes from the Guard that already runs on this server.
		InstallGuard: draftConsentNotNeeded,
	}}
	if in.evidence != nil {
		draft.Consents.ReadConfiguration = draftConsentGiven
	}
	profile := draft.deriveInventory(in)
	draft.Adoptable = profile == detectedProfileContainer && in.detected != nil && in.detected.AdoptionMode == adoptionModeInPlace
	draft.Readable = draft.Adoptable || profile == detectedProfileHAOS || profile == detectedProfileSupervised || in.readOnlyEvidence()
	if in.evidence == nil {
		reason := "not_analyzed"
		if !draft.Readable {
			reason = "analysis_not_available"
		}
		for _, id := range []string{"data_path", "installation_identity", "network", "devices", "custom_components", "external_recorder", "broker", "integrations", "automations", "addons", "community_packages", "storage", "external_services", draftSupportedSettings} {
			draft.unknown(id, draftSourceInstallation, reason, nil)
		}
	} else {
		draft.deriveAssessment(in)
		if !draft.Adoptable {
			// Nothing the person decides could make it operable.
			draft.Decisions = []adoptionDraftDecision{}
		}
	}
	draft.Digest = adoptionDraftDigest(in, draft)
	return draft
}

func (d *adoptionDraft) observed(id, origin string, value any, at *time.Time) {
	d.Values = append(d.Values, adoptionDraftValue{ID: id, Status: draftObserved, Value: value, Source: origin, ObservedAt: at})
}

func (d *adoptionDraft) unknown(id, origin, reason string, at *time.Time) {
	d.Values = append(d.Values, adoptionDraftValue{ID: id, Status: draftUnknown, ReasonCode: reason, Source: origin, ObservedAt: at})
}

func (d *adoptionDraft) decide(id, kind, reason, accept string, subject ...string) {
	d.Decisions = append(d.Decisions, adoptionDraftDecision{ID: id, Kind: kind, ReasonCode: reason, Subject: subject, Choices: []string{accept, draftChoiceDecline}})
}

// deriveInventory states what the Guard inventory proves. How Home Assistant
// runs is never taken from its name, a preselection or an "existing" setting.
func (d *adoptionDraft) deriveInventory(in adoptionDraftInput) (profile string) {
	profile, version := detectedUnknown, ""
	var at *time.Time
	if in.detected != nil {
		found := in.detected.Source
		profile, version, at = found.Profile, found.Version, found.ObservedAt
		d.SourceBinding = found.Binding
		d.InventoryRevision, d.ObservedAt = found.InventoryRevision, found.ObservedAt
	}
	if profile == detectedProfileContainer && in.readOnlyEvidence() {
		// The inventory missed the Supervisor, so its type is disproven.
		profile = detectedUnknown
	}
	d.observed("server", draftSourceInventory, in.serverID, at)
	if profile == detectedUnknown {
		d.unknown("installation_type", draftSourceInventory, "not_proven", at)
	} else {
		d.observed("installation_type", draftSourceInventory, profile, at)
	}
	if in.evidence == nil {
		if in.detected != nil && in.detected.ContainerID != "" {
			d.observed("container", draftSourceInventory, in.detected.ContainerID, at)
		} else {
			d.unknown("container", draftSourceInventory, "not_proven", at)
		}
		// Before an authorized inspection, the inventory version is shown with
		// guard_inventory provenance. Once inspected, an unverified inventory
		// hint never stands in for an unproven or contradicted version.
		if version != "" {
			d.observed("version", draftSourceInventory, version, at)
		} else {
			d.unknown("version", draftSourceInventory, "not_proven", at)
		}
	}
	return profile
}

// deriveAssessment adds what the read-only assessment of the exact container
// proved, and one decision for every point it leaves to the person.
func (d *adoptionDraft) deriveAssessment(in adoptionDraftInput) {
	source, instance := in.evidence.Source, in.evidence.Source.Instance
	d.SourceRevision, d.ObservedAt = source.Revision, in.assessedAt
	installation := func(id string, value any) { d.observed(id, draftSourceInstallation, value, in.assessedAt) }

	if len(in.others) > 0 {
		subject := make([]string, 0, len(in.others))
		for _, other := range in.others {
			subject = append(subject, firstNonEmptyString(other.ContainerID, other.Source.Ref))
		}
		slices.Sort(subject)
		d.decide("other_installations", draftKindCollision, "several_on_this_server", "use_exact_container", subject...)
	}

	installation("container", source.ContainerID)
	installation("data_path", source.ConfigMount)
	identity, reason := "", "not_reported"
	if instance != nil {
		identity, reason = instance.Identity, "not_readable"
	}
	if identity != "" {
		installation("installation_identity", identity)
	} else {
		d.unknown("installation_identity", draftSourceInstallation, reason, in.assessedAt)
		d.decide("installation_identity", draftKindUnknown, reason, "use_exact_container", source.ContainerID)
	}
	version, versionReason := in.evidence.InspectedVersion()
	if version != "" {
		installation("version", version)
		if in.detected != nil && in.detected.Source.Version != "" && in.detected.Source.Version != version {
			d.decide("version", draftKindContradiction, "sources_disagree", "use_installation_version", version, in.detected.Source.Version)
		}
	} else {
		d.unknown("version", draftSourceInstallation, versionReason, in.assessedAt)
	}
	if source.VersionDrift {
		d.decide("image", draftKindContradiction, "differs_from_catalog", "keep_unchanged", source.ImageDigest)
	}

	if source.NetworkMode != "" {
		installation("network", source.NetworkMode)
	} else {
		d.unknown("network", draftSourceInstallation, "not_reported", in.assessedAt)
	}
	switch reason := source.Unproven["devices"]; {
	case reason != "" && len(source.PreservedDevices) == 0:
		d.unknown("devices", draftSourceInstallation, reason, in.assessedAt)
	default:
		installation("devices", append([]string{}, source.PreservedDevices...))
		d.Values[len(d.Values)-1].ReasonCode = reason
	}
	custom, customGap := draftItems(in.evidence.Contents, "custom_integration")
	hasCustom := source.HasCustomComponents
	if in.evidence.Contents != nil && customGap == "" {
		hasCustom = len(custom) > 0
	}
	if in.evidence.Contents != nil && customGap != "" && !hasCustom {
		d.unknown("custom_components", draftSourceInstallation, customGap, in.assessedAt)
	} else {
		installation("custom_components", hasCustom)
		if hasCustom {
			d.Values[len(d.Values)-1].ReasonCode, d.Values[len(d.Values)-1].Items = customGap, custom
		}
	}
	if hasCustom {
		d.decide("custom_components", draftKindPreserve, "stays_with_installation", "keep_unchanged")
	}
	// No recorder setting is only "none" once the database itself was found.
	if _, databaseGap := draftItems(in.evidence.Contents, "database"); !source.HasExternalRecorder && databaseGap != "" {
		d.unknown("external_recorder", draftSourceInstallation, databaseGap, in.assessedAt)
	} else {
		installation("external_recorder", source.HasExternalRecorder)
	}
	if source.HasExternalRecorder {
		d.decide("external_recorder", draftKindPreserve, "outside_installation", "keep_unchanged")
	}
	parts := in.evidence.Contents
	settingsGap := ""
	switch {
	case versionReason == "version_differs":
		settingsGap = versionReason
	case parts == nil:
		settingsGap = "not_reported"
	case parts.Settings == nil:
		settingsGap = firstNonEmptyString(parts.Unproven["setting"], "not_reported")
	case version == "":
		settingsGap = firstNonEmptyString(parts.Unproven["setting"], "not_conclusive")
	}
	d.deriveContents(source.Configuration, parts, settingsGap, in.assessedAt)
	d.deriveSettings(parts, settingsGap, in.assessedAt)

	d.observed("preserved", draftSourceLifecycle, in.evidence.PreservedFields, in.assessedAt)
	d.observed("requested_rights", draftSourceLifecycle, in.evidence.AdmittedOperations, in.assessedAt)
}

// deriveContents states which broker, integrations and automations the
// installation has. What the summary could not prove stays one named gap: it is
// never read as "none".
func (d *adoptionDraft) deriveContents(contents *stackkitcommand.ApplicationConfiguration, parts *stackkitcommand.ApplicationContents, settingsGap string, at *time.Time) {
	var gaps []string
	gap := func(id, reason string) {
		d.unknown(id, draftSourceInstallation, reason, at)
		gaps = append(gaps, id)
	}
	switch {
	case contents == nil:
		for _, id := range []string{"broker", "integrations", "automations"} {
			gap(id, "not_reported")
		}
	default:
		entriesUnread := slices.Contains(contents.Unreadable, "core.config_entries")
		switch broker := contents.MQTTBroker; {
		case entriesUnread:
			gap("broker", "not_readable")
		case broker == "none" && len(brokerPlaces(parts)) == 0 && (parts == nil || parts.Unproven["external_service"] == ""):
			d.observed("broker", draftSourceInstallation, broker, at)
		case broker == "same_host" || broker == "other_host":
			d.observed("broker", draftSourceInstallation, broker, at)
			d.decide("broker", draftKindPreserve, "outside_installation", "keep_unchanged", broker)
		case len(brokerPlaces(parts)) > 1 && !brokerPlaces(parts)["unknown"]:
			// Each one is listed with its place under the external services.
			d.observed("broker", draftSourceInstallation, "several", at)
			d.decide("broker", draftKindPreserve, "outside_installation", "keep_unchanged", "several")
		default:
			gap("broker", "not_conclusive")
		}
		if entriesUnread {
			gap("integrations", "not_readable")
		} else {
			d.observed("integrations", draftSourceInstallation, append([]string{}, contents.Integrations...), at)
		}
		if contents.Automations == nil || slices.Contains(contents.Unreadable, "automations.yaml") {
			gap("automations", "not_conclusive")
		} else {
			d.observed("automations", draftSourceInstallation, *contents.Automations, at)
		}
	}
	for _, row := range []struct {
		id    string
		kinds []string
	}{{"addons", []string{"addon"}}, {"community_packages", []string{"community_package"}}, {"storage", []string{"database", "network_storage"}}, {"external_services", []string{"external_service"}}} {
		items, reason := draftItems(parts, row.kinds...)
		if len(items) == 0 && reason != "" {
			gap(row.id, reason)
			continue
		}
		d.observed(row.id, draftSourceInstallation, len(items), at)
		d.Values[len(d.Values)-1].ReasonCode, d.Values[len(d.Values)-1].Items = reason, items
		if reason != "" {
			// What is missing from the list is as open as an empty one.
			gaps = append(gaps, row.id)
		}
	}
	d.keepExternalServices()
	for _, id := range []string{"version", "custom_components", "external_recorder"} {
		if slices.ContainsFunc(d.Values, func(v adoptionDraftValue) bool {
			return v.ID == id && (v.Status == draftUnknown || v.ReasonCode != "")
		}) {
			gaps = append(gaps, id)
		}
	}
	if settingsGap != "" || (parts != nil && parts.Unproven["setting"] != "") {
		gaps = append(gaps, draftSupportedSettings)
	}
	if len(gaps) > 0 {
		d.decide("contents", draftKindUnknown, "not_proven", "keep_unchanged", gaps...)
	}
}

// brokerPlaces names each place a listed MQTT broker has.
func brokerPlaces(parts *stackkitcommand.ApplicationContents) map[string]bool {
	places := map[string]bool{}
	if parts == nil {
		return places
	}
	for _, part := range parts.Items {
		if part.Kind == "external_service" && part.ID == "mqtt" {
			places[part.Location] = true
		}
	}
	return places
}

// keepExternalServices leaves every service outside Home Assistant to whoever
// runs it. A broker with its own decision is not asked about twice.
func (d *adoptionDraft) keepExternalServices() {
	brokerDecided := slices.ContainsFunc(d.Decisions, func(p adoptionDraftDecision) bool { return p.ID == "broker" })
	var services []string
	for _, value := range d.Values {
		if value.ID != "external_services" {
			continue
		}
		for _, item := range value.Items {
			if !(brokerDecided && item.ID == "mqtt") {
				services = append(services, item.ID)
			}
		}
	}
	if len(services) > 0 {
		slices.Sort(services)
		d.decide("external_services", draftKindPreserve, "outside_installation", "keep_unchanged", slices.Compact(services)...)
	}
}

// deriveSettings states which basic settings the installed release accepts. A
// release that could not be read or has contradictory version evidence leaves
// them unknown; no other version and no default stands in for it.
func (d *adoptionDraft) deriveSettings(parts *stackkitcommand.ApplicationContents, reason string, at *time.Time) {
	const id = draftSupportedSettings
	if reason != "" {
		d.unknown(id, draftSourceInstallation, reason, at)
		return
	}
	items := make([]adoptionDraftItem, 0, len(parts.Settings.Items))
	for _, setting := range parts.Settings.Items {
		item := adoptionDraftItem{Kind: "setting", ID: setting.Key, Version: parts.Settings.Version, Detail: setting.Type, Required: setting.Required, Allowed: setting.Allowed, Min: setting.Min, Max: setting.Max}
		if setting.Unproven != "" {
			item.Unknown = map[string]string{setting.Unproven: "not_conclusive"}
		}
		items = append(items, item)
	}
	d.observed(id, draftSourceInstallation, len(items), at)
	// Beside a list, the gap is a setting made here that the release does not state.
	d.Values[len(d.Values)-1].ReasonCode, d.Values[len(d.Values)-1].Items = firstNonEmptyString(parts.Unproven["setting"], "basic_settings_only"), items
}

// stateValidity says for each read value how long it applies. The digest leaves
// it out, like the time it follows from.
func (d *adoptionDraft) stateValidity() {
	for i := range d.Values {
		switch value := &d.Values[i]; {
		case value.ObservedAt == nil && value.Status == draftUnknown:
		case d.State != detectedStateCurrent:
			value.Validity = "expired"
		case value.ObservedAt == nil:
			// Without a time nobody can say whether it still applies.
			value.Validity = "unknown"
		case value.Source == draftSourceInventory:
			value.Validity = "until_next_report"
		default:
			value.Validity = "until_source_changes"
		}
	}
}

// draftItems returns the parts of the given kinds and why the list is not
// complete. Without a list every part is unknown.
func draftItems(contents *stackkitcommand.ApplicationContents, kinds ...string) (items []adoptionDraftItem, reason string) {
	if contents == nil {
		return nil, "not_reported"
	}
	for _, part := range contents.Items {
		if !slices.Contains(kinds, part.Kind) {
			continue
		}
		item := adoptionDraftItem{Kind: part.Kind, ID: part.ID, Name: part.Name, Version: part.Version, Origin: part.Origin, Location: part.Location, Detail: part.Detail, Devices: part.Devices, Unknown: map[string]string{}}
		storage := part.Kind == "database" || part.Kind == "network_storage"
		service := part.Kind == "external_service"
		if part.Origin == "local" || part.Kind == "network_storage" {
			item.Unknown["name"] = "name_withheld"
		} else if !storage && !service && part.Name == "" {
			item.Unknown["name"] = "not_conclusive"
		}
		if !storage && !service && part.Version == "" {
			item.Unknown["version"] = "not_conclusive"
		}
		if storage && part.Detail == "" {
			item.Unknown["detail"] = "not_conclusive"
		}
		if part.Origin == "unknown" {
			item.Origin, item.Unknown["origin"] = "", "not_conclusive"
		}
		if part.Location == "unknown" {
			item.Location, item.Unknown["location"] = "", "not_conclusive"
		}
		switch {
		case part.Kind == "addon":
			item.Unknown["devices"] = "addons_not_read"
		case part.Kind == "custom_integration" && part.Devices == nil:
			item.Unknown["devices"] = "not_readable"
		}
		items = append(items, item)
	}
	for _, kind := range kinds {
		if reason == "" {
			reason = contents.Unproven[kind]
		}
	}
	return items, reason
}

func adoptionDraftDigest(in adoptionDraftInput, draft adoptionDraft) string {
	values := slices.Clone(draft.Values)
	for i := range values {
		values[i].ObservedAt = nil
	}
	var binding string
	if in.detected != nil {
		binding = in.detected.Source.Binding
	}
	raw, _ := json.Marshal(struct {
		Schema, ServiceID, ServerID, Binding string
		MaterialRevision                     int64
		Assessment                           *stackkitcommand.ApplicationEvidence
		Values                               []adoptionDraftValue
		Decisions                            []adoptionDraftDecision
	}{draft.Schema, in.serviceID, in.serverID, binding, in.materialRevision, in.evidence, values, draft.Decisions})
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (h *serviceRuntimeHandlers) hasAdoptionReleaseAdmission() bool {
	return h.applicationAdmission != nil || jobs.StageCandidateReleaseConfigured()
}

func (h *serviceRuntimeHandlers) adoptionReleasePinMatches(ctx context.Context, tenant, stack string, pinned *agentpb.StackKitReleasePin) bool {
	if !h.hasAdoptionReleaseAdmission() {
		return true
	}
	if pinned == nil {
		return false
	}
	current, err := h.adoptionReleaseForStack(ctx, tenant, stack)
	return err == nil && proto.Equal(current, pinned)
}

// adoptionDraftFor derives the draft of a completed assessment, or of the
// inventory alone without a plan, and says whether it still describes what the
// server reports.
func (h *serviceRuntimeHandlers) adoptionDraftFor(ctx context.Context, t adoptionTarget, plan *controlplane.Job) (*adoptionDraft, error) {
	in := adoptionDraftInput{serviceID: t.service.ID, serverID: t.service.ServerID, materialRevision: controlplane.ServiceMaterialRevision(t.head)}
	sourceChanged := t.service.ManagementState != "observed"
	if plan != nil {
		if plan.State != "completed" {
			return nil, nil
		}
		var binding jobs.ApplicationLifecycleBinding
		if err := decodeRetained(plan.Result["application_evidence"], &in.evidence); err != nil {
			return nil, err
		}
		if err := decodeRetained(plan.Result["application_binding"], &binding); err != nil {
			return nil, err
		}
		if in.evidence == nil {
			return nil, errors.New("completed adoption plan holds no assessment")
		}
		in.assessedAt = plan.CompletedAt
		sourceChanged = sourceChanged || !jobs.ApplicationSourceRevisionMatches(t.head, &binding) ||
			binding.ServerID != t.service.ServerID || binding.ContainerID != jobs.ApplicationContainerIdentity(t.service) ||
			in.evidence.Source.ContainerID != binding.ContainerID ||
			!h.adoptionReleasePinMatches(ctx, t.tenant, t.stack.ID, binding.ReleasePin)
	}
	found, err := detectExistingServerApps(ctx, h.servers, h.store, t.tenant, t.owner, t.service.ServerID)
	if err != nil {
		return nil, err
	}
	for _, app := range found.Apps {
		switch {
		case app.AppID != homeAssistantAppID:
		case app.ServiceID == t.service.ID:
			in.detected = &app
		default:
			in.others = append(in.others, app)
		}
	}
	// Discovery reads the live projection again. The same service ID may
	// already name a replacement container or another inventory revision.
	if in.detected != nil {
		current := in.detected.Source
		requested := detectedAppSource(*t.server, *t.service, h.now())
		sourceChanged = sourceChanged || !requested.sameCurrentInstallation(current)
	}
	draft := deriveAdoptionDraft(in)
	draft.State = detectedStateCurrent
	switch {
	case in.detected == nil || in.detected.Source.State != detectedStateCurrent:
		draft.State, draft.ReasonCode = detectedStateStale, "server_not_current"
	case in.detected.Source.Binding == "":
		draft.State, draft.ReasonCode = detectedStateStale, "application_source_identity_unavailable"
	case sourceChanged:
		draft.State, draft.ReasonCode = detectedStateStale, "source_changed"
	}
	if draft.State != detectedStateCurrent {
		draft.Readable, draft.Adoptable = false, false
	}
	draft.stateValidity()
	return &draft, nil
}

// readAdoptionDraft shows what the inventory already proves about one existing
// Home Assistant, of any installation type. It asks the server for nothing.
func (h *serviceRuntimeHandlers) readAdoptionDraft(e *httpx.Event) error {
	t, err := h.adoptionTarget(e, false)
	if err != nil {
		return err
	}
	if !inPlaceAdoptionProfile(*t.service) {
		return inPlaceProfileUnsupported(e)
	}
	draft, err := h.adoptionDraftFor(e.Request.Context(), t, nil)
	if err != nil {
		return adoptionUnavailable(e, err)
	}
	// Inventory remains visible before a capable release is available.
	// Preparing a read independently requires a live, matching release.
	if draft.Readable && h.hasAdoptionReleaseAdmission() {
		if pin, err := h.adoptionReleaseForStack(e.Request.Context(), t.tenant, t.stack.ID); err == nil {
			draft.Digest = inspectionDigest(t, draft, pin)
		}
	}
	return httpx.Success(e, http.StatusOK, draft)
}

func decodeRetained(value, into any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, into)
}

// refuseUndecidedDraft admits an adoption only when the person settled every
// point of exactly the draft that still describes the installation.
func refuseUndecidedDraft(e *httpx.Event, draft *adoptionDraft, digest string, decisions map[string]string) error {
	reject := func(message, reason string, points []string) error {
		details := map[string]any{"reason_code": reason}
		if len(points) > 0 {
			details["decisions"] = points
		}
		return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, message, details)
	}
	if draft != nil && !draft.Adoptable {
		return reject("kombify shows this installation type but cannot operate it", "installation_type_not_operable", nil)
	}
	if draft == nil || draft.State != detectedStateCurrent || digest != draft.Digest {
		return reject("The installation or its draft changed; review the current draft", "adoption_draft_changed", nil)
	}
	var open, declined []string
	for _, point := range draft.Decisions {
		switch choice := decisions[point.ID]; {
		case !slices.Contains(point.Choices, choice):
			open = append(open, point.ID)
		case choice == draftChoiceDecline:
			declined = append(declined, point.ID)
		}
	}
	if len(open) > 0 {
		return reject("Every point of the draft needs a decision", "adoption_decision_required", open)
	}
	if len(declined) > 0 {
		return reject("The installation stays as it is because a point was declined", "adoption_declined", declined)
	}
	if len(decisions) != len(draft.Decisions) {
		return reject("The decisions belong to another draft", "adoption_draft_changed", nil)
	}
	return nil
}
