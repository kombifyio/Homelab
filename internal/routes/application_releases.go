package routes

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/appcatalog"
	"github.com/kombifyio/homelab/pkg/appreleases"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// Application updates of StackKits-managed applications (owner decision
// D-2026-11-12-06). An application can change independently of a StackKits
// release; the node's one update setting decides how a newer version is
// offered:
//
//   - ask and automatic: the best version is the update
//     (`application_update`), run by the `update` action with
//     {version, digest} (application_update_action.go). It carries kombify's
//     recommendation with its reason: a checked version, else the newest one
//     that has settled, else the newest one to wait for
//     (appreleases.Evaluation.BestOffer). A version kombify has not checked
//     needs the owner's acknowledgement when a person starts it. With
//     automatic Homelab installs the newest stable version of the installed
//     major line by itself, without a kombify check (applyUpdateState).
//   - with_stackkits_releases: a newer version arrives with a StackKits
//     release (`bundled`).
//
// A StackKits part that has no update of its own, such as a Core tool, is
// `bundled` with every setting.
//
// A high advisory (CVSS >= 7) affecting the installed version with an
// in-track fix is offered as `application_update` in every setting. A feed
// that is absent, unreadable, unmatched by its receipt or older than 48 hours
// makes the facts `not_verified`, never "up to date" or "no known
// vulnerabilities".
const (
	updateModeApplicationUpdate = "application_update"
	updateModeBundled           = "bundled"
)

// applicationReleaseFacts are the additive version fields of a managed
// application. Every field is omitted when the feed watches no application
// with the service's image.
type applicationReleaseFacts struct {
	// EvidenceStatus is `verified` or `not_verified`; EvidenceReasonCode says
	// why not (advisory_feed_unverified, upstream_unverified,
	// installed_version_unknown).
	EvidenceStatus     string     `json:"evidence_status,omitempty"`
	EvidenceReasonCode string     `json:"evidence_reason_code,omitempty"`
	ObservedAt         *time.Time `json:"observed_at,omitempty"`
	// UpdateSetting is the node's update setting the offer follows.
	UpdateSetting string `json:"update_setting,omitempty"`
	// UpdateState is `updating` while the application is updated to
	// UpdatingTo, and `automatic` when Homelab installs `latest` by itself.
	// Otherwise the update waits for the person.
	UpdateState     string `json:"update_state,omitempty"`
	UpdatingTo      string `json:"updating_to,omitempty"`
	LatestDigest    string `json:"latest_digest,omitempty"`
	Tested          *bool  `json:"tested,omitempty"`
	ReleaseNotesURL string `json:"release_notes_url,omitempty"`
	// Recommendation is kombify's opinion on the offered version.
	Recommendation *appreleases.Recommendation `json:"recommendation,omitempty"`
	// NewerVersions lists every newer version, newest first, each with its
	// recommendation. A major version of an application is announced without a
	// digest; one of a database carries it when its data can move there.
	NewerVersions []appreleases.Offer        `json:"newer_versions,omitempty"`
	Advisories    []appreleases.AdvisoryFact `json:"advisories,omitempty"`
	SecurityFix   *appreleases.SecurityFix   `json:"security_fix,omitempty"`
	// Database is set for a container that runs an official database image: how
	// long its release line is maintained and which newer version kombify
	// recommends. A managed one whose data StackKits can move offers that move
	// as its update (`database_upgrade`, see database_move.go).
	Database *appreleases.DatabaseFact `json:"database,omitempty"`
}

var (
	applicationReleasesMu     sync.RWMutex
	applicationReleasesReader *appreleases.Reader
)

func ConfigureApplicationReleases(database *sql.DB) *appreleases.Reader {
	if database == nil {
		return nil
	}
	applicationReleasesMu.Lock()
	defer applicationReleasesMu.Unlock()
	applicationReleasesReader = appreleases.NewReader(appreleases.PostgresFeedWatermarkStore{DB: database})
	return applicationReleasesReader
}

// applicationReleases is the process-wide feed reader, created on first use
// so the edition (Full Local reads no public feed) is already resolved.
func applicationReleases() appreleases.Status {
	applicationReleasesMu.RLock()
	reader := applicationReleasesReader
	applicationReleasesMu.RUnlock()
	if reader == nil {
		applicationReleasesMu.Lock()
		if applicationReleasesReader == nil {
			applicationReleasesReader = appreleases.NewReader()
		}
		reader = applicationReleasesReader
		applicationReleasesMu.Unlock()
	}
	return reader.Status()
}

// ApplicationChange is what the feed states about one finished update.
func ApplicationChange(image, from, to string) appreleases.Change {
	return applicationReleases().Change(image, from, to)
}

// applyApplicationReleases adds the feed facts to a managed service's version.
// A pending StackKits release stays the update (`stackkit_upgrade`); the
// application's measured version and its source stay separate. A verified
// digest resolves a moving tag even if a base image supplied a label.
// A home whose installed StackKits release cannot carry out an application
// update (homeRunsUpdates) is told the newer version and the reason, and is
// offered nothing it could start, a security fix included.
func applyApplicationReleases(ctx context.Context, version *serviceVersion, service controlplane.ServiceRuntime, server *controlplane.ServerRuntime, image, label string, homeRunsUpdates bool) {
	if version == nil || strings.TrimSpace(image) == "" {
		return
	}
	qualification := appreleases.QualificationContext{}
	if server != nil {
		qualification.Arch = stringFromAnyMap(server.Metadata, "arch")
		qualification.Kit = stringFromAnyMap(server.Metadata, "kit")
		qualification.OSPin = stringFromAnyMap(server.Metadata, "os_pin")
		qualification.GuardVersion = stringFromAnyMap(server.Metadata, "guard_version")
		qualification.Mode = stringFromAnyMap(server.Metadata, "qualification_mode")
		if host, ok := server.Metadata["host"].(map[string]any); ok {
			qualification.Arch = firstNonEmptyString(stringFromAnyMap(host, "arch"), qualification.Arch)
		}
	}
	// Some inventory rows carry the measured digest separately.
	if version.ImageDigest != "" && !strings.Contains(image, "@") {
		image += "@" + version.ImageDigest
	}
	snapshot := applicationReleases()
	evaluation := snapshot.EvaluateWithQualification(image, label, qualification)
	if !evaluation.Matched {
		return
	}
	facts := &version.applicationReleaseFacts
	facts.EvidenceStatus, facts.EvidenceReasonCode, facts.ObservedAt = evaluation.EvidenceStatus, evaluation.ReasonCode, evaluation.ObservedAt
	if evaluation.EvidenceStatus != appreleases.EvidenceVerified {
		if version.UpdateMode != updateModeStackKitUpgrade {
			version.ReasonCode = evaluation.ReasonCode
			if evaluation.SharedRepository {
				version.ReasonCode = reasonApplicationUseCaseUnresolved
			}
		}
		return
	}
	facts.UpdateSetting = nodeUpdateSetting(ctx, service.TenantID, server)
	facts.Advisories = evaluation.Advisories
	// Core components and independent watches retain advisories and the
	// latest observed version. Both selectable versions and security fixes
	// require a single resolved app in the pinned catalog. Stacked apps
	// use their own update mechanism.
	addressable := true
	if len(evaluation.Newer) > 0 && ownApplicationNameOf(service) == "" {
		slugs, _ := applicationCatalogNamesIn(snapshot, image)
		addressable = len(slugs) == 1
	}
	if homeRunsUpdates && addressable {
		facts.NewerVersions, facts.SecurityFix = evaluation.Newer, evaluation.SecurityFix
	}
	// Keep the measurement's original source unless only the feed digest
	// identifies it or resolves a moving tag.
	source := versionSourceImageDigest
	if measured, original, _ := appcatalog.CurrentVersion(image, label); measured == evaluation.Installed && !appcatalog.ParseImage(image).MajorAlias() {
		source = original
	}
	if version.UpdateMode == updateModeStackKitUpgrade {
		version.applicationCurrent, version.applicationSource = evaluation.Installed, source
		return
	}
	version.Current, version.Source = evaluation.Installed, source
	if evaluation.SharedRepository {
		version.Latest, version.UpdateAvailable, version.UpdateMode = "", false, updateModeUnavailable
		version.ReasonCode = reasonApplicationUseCaseUnresolved
		return
	}
	offer := evaluation.BestOffer()
	switch {
	case offer == nil:
		// Verified and nothing newer is worth offering: compared, with the
		// installed version as the latest one.
		version.Latest, version.UpdateAvailable, version.UpdateMode = version.Current, false, updateModeUnavailable
		version.ReasonCode = ""
	case !addressable && installedByStackKits(service):
		// StackKits installed it, for example as a Core tool, and brings its
		// newer version along.
		version.Latest, version.UpdateAvailable, version.UpdateMode, version.ReasonCode = offer.Version, true, updateModeBundled, ""
		version.offerVersion(offer)
		return
	case !addressable:
		version.Latest, version.UpdateAvailable, version.UpdateMode = offer.Version, false, updateModeUnavailable
		version.ReasonCode = reasonApplicationUseCaseUnresolved
		return
	case !homeRunsUpdates:
		version.Latest, version.UpdateAvailable, version.UpdateMode = offer.Version, false, updateModeUnavailable
		version.ReasonCode = reasonApplicationUpdateReleaseTooOld
		return
	case evaluation.SecurityFix == nil && facts.UpdateSetting == controlplane.StackKitsUpdateWithStackKitsReleases:
		version.Latest, version.UpdateAvailable, version.UpdateMode, version.ReasonCode = offer.Version, true, updateModeBundled, ""
	default:
		version.Latest, version.UpdateAvailable, version.UpdateMode, version.ReasonCode = offer.Version, true, updateModeApplicationUpdate, ""
	}
	version.automaticOffer, version.automaticModule = evaluation.Automatic, evaluation.Module
	if offer != nil {
		version.offerVersion(offer)
	}
}

func installedByStackKits(service controlplane.ServiceRuntime) bool {
	switch serviceregistry.CanonicalSource(service.Source) {
	case serviceregistry.SourceStackKitsInventory, serviceregistry.SourceStackKitOutputs:
		return !adoptedApplication(&service)
	}
	return false
}

// nodeUpdateSetting reads the update setting of the service's node for
// nodeStackKitsUpdateTTL; an unreadable node asks.
func nodeUpdateSetting(ctx context.Context, tenantID string, server *controlplane.ServerRuntime) string {
	if server == nil || strings.TrimSpace(server.WorkerID) == "" {
		return controlplane.StackKitsUpdateAsk
	}
	key := tenantID + "\x00" + strings.TrimSpace(server.WorkerID)
	now := time.Now()
	nodeUpdateSettings.Lock()
	entry, found := nodeUpdateSettings.entries[key]
	nodeUpdateSettings.Unlock()
	if found && now.Before(entry.expires) {
		return entry.setting
	}
	if ctx == nil {
		ctx = context.Background()
	}
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	setting, ok := jobs.ReadNodeUpdateSetting(readCtx, tenantID, strings.TrimSpace(server.WorkerID))
	if !ok {
		setting = controlplane.StackKitsUpdateAsk
	}
	nodeUpdateSettings.Lock()
	if len(nodeUpdateSettings.entries) >= 4096 {
		nodeUpdateSettings.entries = map[string]nodeUpdateSettingEntry{}
	}
	nodeUpdateSettings.entries[key] = nodeUpdateSettingEntry{setting: setting, expires: now.Add(nodeStackKitsUpdateTTL)}
	nodeUpdateSettings.Unlock()
	return setting
}

type nodeUpdateSettingEntry struct {
	setting string
	expires time.Time
}

var nodeUpdateSettings = struct {
	sync.Mutex
	entries map[string]nodeUpdateSettingEntry
}{entries: map[string]nodeUpdateSettingEntry{}}
