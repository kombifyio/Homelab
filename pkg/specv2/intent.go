// Package specv2 projects wizard intent onto pinned StackKits Architecture v2
// kit seeds. The kit-authoring contract (#KitAuthoringOverrideV2) only permits
// metadata.name and network.domain.base at init time, so every other wizard
// decision is applied Homelab-side on the materialized seed and re-validated
// by the pinned `stackkit validate` — the CLI stays the acceptance authority.
package specv2

import (
	"fmt"
	"net/mail"
	"slices"
	"strings"
)

// WizardIntentSchema is the wire schema identifier for WizardIntent payloads.
const WizardIntentSchema = "homelab.wizard-intent/v1"

// Run kinds: the first run founds the homelab; every later run expands it
// (ADR-0036, one flow with dynamic questions).
const (
	RunKindFirstRun  = "first-run"
	RunKindExpansion = "expansion"
)

// Kit assignment modes for the server being onboarded.
const (
	KitAssignmentFound = "found" // found a new kit deployment (new spec)
	KitAssignmentJoin  = "join"  // join an existing kit deployment (append node)
	// KitAssignmentExtend adds use cases to an existing kit deployment
	// without a new node.
	KitAssignmentExtend = "extend"
)

// Architecture v2 node roles (#NodeRoleV2). The legacy wizard vocabulary
// (foundation/standalone/main) is normalized by NormalizeRole.
const (
	RoleController = "controller"
	RoleWorker     = "worker"
	RoleStorage    = "storage"
	RoleEdge       = "edge"
)

// Installable Architecture v2 kit slugs.
const (
	KitSlugBasement = "basement-kit"
	KitSlugCloud    = "cloud-kit"
	KitSlugModern   = "modern-homelab"
)

// Server transports: how the run's server is provisioned and reached. The
// vocabulary matches the stack config's server_provisioning_mode values.
const (
	TransportInstallCommand = "install-command"
	TransportConnectRemote  = "connect-remote"
	TransportHypervisor     = "hypervisor"
	TransportKombifyCloud   = "kombify-cloud"
)

const (
	environmentClassLocal = "local"
	environmentClassCloud = "cloud"
)

// Access modes describe the default reachability of the Homelab. Public
// publication remains an explicit per-service decision.
const (
	AccessModeLocal         = "local"
	AccessModeRemotePrivate = "remote-private"
	AccessExposurePublic    = "public"
)

// Household profiles are planning intent. They never create identities or
// send invitations during the creation run.
const (
	HouseholdProfileSolo   = "solo"
	HouseholdProfileShared = "shared"

	maxPlannedHouseholdPeople = 50
)

// Dashboard surfaces name where the owner manages the homelab day to day
// (D-2026-12-02-03). Tool-native keeps each app's own UI, self-hosted-homepage
// deploys the IaC-managed Homepage start page on the node, and kombify-native
// manages Household, Media and Monitoring through kombify Cloud. Only
// kombify-native needs kombify Cloud; native app URLs stay reachable in all
// three. An empty value is the backwards-compatible default for older clients.
//
// The intent records the choice only: projecting dashboard_surface onto the
// Homepage #AppModuleV3 StackSpec follows once kombify-StackKits#4298 lands.
const (
	DashboardSurfaceToolNative         = "tool-native"
	DashboardSurfaceSelfHostedHomepage = "self-hosted-homepage"
	DashboardSurfaceKombifyNative      = "kombify-native"
)

// maxUseCaseFirstSteps mirrors the StackKits catalog limit of first steps
// per use case.
const maxUseCaseFirstSteps = 4

// knownKitSlugs are the installable Architecture v2 kits.
var knownKitSlugs = map[string]bool{
	KitSlugBasement: true,
	KitSlugCloud:    true,
	KitSlugModern:   true,
}

// IsKnownKitSlug reports whether slug identifies an installable Architecture v2 kit.
func IsKnownKitSlug(slug string) bool {
	return knownKitSlugs[slug]
}

// WizardIntent is the compact request the wizard client sends; the backend
// owns the projection onto the kit seed. Owner identity deliberately never
// travels here — it is a separate custody handoff.
type WizardIntent struct {
	Schema     string   `json:"schema"`
	RunKind    string   `json:"run_kind"`
	HomelabID  string   `json:"homelab_id,omitempty"`
	Name       string   `json:"name"`
	DomainBase string   `json:"domain_base,omitempty"`
	Goals      []string `json:"goals,omitempty"`
	// ProfileExpansions records deferred wishes separately from executable goals.
	ProfileExpansions []ProfileExpansion `json:"profile_expansions,omitempty"`
	Server            ServerIntent       `json:"server"`
	KitAssignment     KitAssignment      `json:"kit_assignment"`
	// Access preserves the operator's reachability and explicit publication
	// decisions. Runtime activation is reported separately from this intent.
	Access AccessIntent `json:"access,omitempty"`
	// Household records optional invitation drafts. Drafts are not accounts
	// and never authorize invitation delivery during creation.
	Household HouseholdIntent `json:"household,omitempty"`
	// UseCaseSettings carries the operator's decisions per selected use case,
	// keyed by use-case slug then setting id, exactly as the StackKits catalog
	// declares them (#UseCaseSetting). Validated against that catalog by the
	// handler, because the contract is closed and the catalog is its authority.
	// Recorded against the homelab beside the goals; a setting whose
	// realization is "recorded" waits for a release that honours it.
	UseCaseSettings map[string]map[string]any `json:"use_case_settings,omitempty"`
	// UseCaseCapabilities selects capability modules per selected use case,
	// keyed by use-case slug then capability id. The value is an option id the
	// catalog declares or "off". Validated against the catalog by the handler.
	UseCaseCapabilities map[string]map[string]string `json:"use_case_capabilities,omitempty"`
	// Desired setup answers preserve explicit, pending and off decisions.
	// They are non-executable intent; release-admitted settings/capabilities
	// remain the only input to goal authoring.
	UseCaseSetupAnswers map[string]map[string][]string `json:"use_case_setup_answers,omitempty"`
	// UseCaseFirstSteps names, per selected use case, the first steps the
	// owner wants offered after the rollout (StackKits catalog firstSteps).
	// An empty list is an explicit "none"; an absent use case takes the
	// catalog's preselection. Non-executable: it installs nothing and only
	// travels to the "use case ready" event. Validated against the catalog by
	// the handler.
	UseCaseFirstSteps map[string][]string `json:"use_case_first_steps,omitempty"`
	// UseCaseAccess preserves desired private reach and audience per selected goal.
	// It never grants permissions without a release-supported node projection.
	UseCaseAccess map[string]UseCaseAccessIntent `json:"use_case_access,omitempty"`
	// Backup records the owner's explicit backup choices for a new deployment.
	Backup BackupIntent `json:"backup,omitempty"`
	// DashboardSurface records where the owner manages the homelab day to
	// day: tool-native, self-hosted-homepage or kombify-native. Empty keeps
	// the recorded choice (or none for older clients).
	DashboardSurface string `json:"dashboard_surface,omitempty"`
	// WorkloadBootstrapLevels overrides the stack's setup depth for the
	// workload of a selected use case (ADR-0055 §2-§3): clean, identity or
	// tailored. A use case without an entry inherits install.bootstrapLevel.
	// The projection writes workloads.<id>.bootstrapLevel; a bare install
	// clamps every override to clean.
	WorkloadBootstrapLevels map[string]string `json:"workload_bootstrap_levels,omitempty"`
	// LayoutRecommendation accepts the recommended distribution the owner
	// was shown. The run revalidates it against a fresh snapshot before it
	// writes any node binding (owner decision D2).
	LayoutRecommendation *LayoutRecommendationAcceptance `json:"layout_recommendation,omitempty"`
	// InstallZone is the kombify.me install zone (<base>.kombify.me) that the
	// run handler registered for this run's stack binding before projection
	// (RequiresInstallZone). It is never client input: the wire shape omits
	// it, and the projection takes it only where no own domain was given.
	InstallZone string `json:"-"`
}

// RequiresInstallZone reports whether a found run needs a kombify.me install
// zone as its identity origin: a Basement on the person's own server with
// remote access and no domain of the person's own. Local access keeps the
// LAN origin lab.home, and an own domain is never replaced.
func RequiresInstallZone(intent WizardIntent) bool {
	return intent.KitAssignment.Mode == KitAssignmentFound &&
		intent.KitAssignment.KitSlug == KitSlugBasement &&
		strings.TrimSuffix(strings.TrimSpace(intent.DomainBase), ".") == "" &&
		intent.Access.Mode == AccessModeRemotePrivate &&
		strings.TrimSpace(intent.Server.Transport) != TransportKombifyCloud
}

// ProfileExpansion is a saved wish, never an instruction to install or order.
type ProfileExpansion struct {
	Profile       string   `json:"profile"`
	DeferredGoals []string `json:"deferred_goals"`
}

// LayoutRecommendationAcceptance names the shown recommendation and the
// exact proposal digest the owner accepted.
type LayoutRecommendationAcceptance struct {
	ID             string `json:"id"`
	ProposalDigest string `json:"proposal_digest"`
}

// OffsiteBackupCapability is the Cloud Kit capability that binds a
// kombify-custodied off-site object repository for scheduled backups.
const OffsiteBackupCapability = "offsite-object-backup"

// BackupIntent carries the owner's backup choices. Offsite selects the Cloud
// Kit off-site object backup; it is never enabled implicitly.
type BackupIntent struct {
	Offsite bool `json:"offsite,omitempty"`
}

// AccessIntent captures the default private reachability and explicit public
// service publications. An empty mode is the backwards-compatible local
// default for older clients.
type AccessIntent struct {
	Mode         string                     `json:"mode,omitempty"`
	Publications []ServicePublicationIntent `json:"publications,omitempty"`
}

// ServicePublicationIntent is an explicit request to publish one service.
// The backend retains the request even when no runtime adapter can activate it.
type ServicePublicationIntent struct {
	ServiceID string `json:"service_id"`
	Exposure  string `json:"exposure"`
}

// HouseholdIntent describes who the operator plans to invite after the owner
// becomes active. PlannedPeople never contain activation credentials.
type HouseholdIntent struct {
	Profile       string                `json:"profile,omitempty"`
	PlannedPeople []PlannedPersonIntent `json:"planned_people,omitempty"`
}

// PlannedPersonIntent is a browser-stable invitation draft. ClientRef is
// opaque to the backend and lets the client reconcile rows without using an
// email address as identity.
type PlannedPersonIntent struct {
	ClientRef string `json:"client_ref"`
	Name      string `json:"name,omitempty"`
	Email     string `json:"email,omitempty"`
}

// ServerIntent describes the server being onboarded by this run.
type ServerIntent struct {
	// ExistingServerID selects an already enrolled, unassigned canonical Guard
	// server: the first installation of a found run, or the new node of a join
	// run. It is Homelab orchestration intent, never a field in the StackKits
	// specification.
	ExistingServerID string `json:"existing_server_id,omitempty"`
	// Roles uses Architecture v2 vocabulary; empty defaults to the seed's
	// own first node on "found" and to a worker on "join".
	Roles []string `json:"roles,omitempty"`
	// Purpose is the user-facing special-purpose marker (e.g. "backup");
	// recorded as intent only until the matching StackKits capability ships.
	Purpose string `json:"purpose,omitempty"`
	// Transport selects the provisioning lane; empty defaults to
	// install-command (self-host agent one-liner).
	Transport string `json:"transport,omitempty"`
	// EnvironmentClass is explicit placement evidence for self-owned targets.
	// Empty remains unclassified; managed provider custody supplies its own
	// cloud evidence independently of this declaration.
	EnvironmentClass string `json:"environment_class,omitempty"`
	// SiteRef places a joined server on one of the kit deployment's sites
	// (a Modern two-site target has "home" and "cloud"). Empty keeps the
	// controller's site. It must name a site the spec already declares;
	// Homelab never creates sites, the kit seed owns them.
	SiteRef string `json:"site_ref,omitempty"`
}

// KitAssignment selects between founding a new kit deployment and joining an
// existing one.
type KitAssignment struct {
	Mode            string `json:"mode"`
	KitSlug         string `json:"kit_slug,omitempty"`
	KitDeploymentID string `json:"kit_deployment_id,omitempty"`
}

// Validate enforces the closed intent contract before any projection work.
func (intent WizardIntent) Validate() error {
	if intent.Schema != WizardIntentSchema {
		return fmt.Errorf("specv2: schema must be %q", WizardIntentSchema)
	}
	if !slices.Contains([]string{RunKindFirstRun, RunKindExpansion}, intent.RunKind) {
		return fmt.Errorf("specv2: run_kind must be %q or %q", RunKindFirstRun, RunKindExpansion)
	}
	if strings.TrimSpace(intent.Name) == "" {
		return fmt.Errorf("specv2: name required")
	}
	switch intent.KitAssignment.Mode {
	case KitAssignmentFound:
		if !IsKnownKitSlug(intent.KitAssignment.KitSlug) {
			return fmt.Errorf("specv2: kit_slug %q is not an installable kit", intent.KitAssignment.KitSlug)
		}
	case KitAssignmentJoin:
		if strings.TrimSpace(intent.KitAssignment.KitDeploymentID) == "" {
			return fmt.Errorf("specv2: kit_deployment_id required for join")
		}
	case KitAssignmentExtend:
		if strings.TrimSpace(intent.KitAssignment.KitDeploymentID) == "" {
			return fmt.Errorf("specv2: kit_deployment_id required for extend")
		}
		if intent.RunKind != RunKindExpansion || len(intent.Goals) == 0 {
			return fmt.Errorf("specv2: extend is an expansion that adds at least one use case")
		}
	default:
		return fmt.Errorf("specv2: kit_assignment.mode must be %q, %q or %q", KitAssignmentFound, KitAssignmentJoin, KitAssignmentExtend)
	}
	profiles := map[string][]string{
		"infinity":        {"photos", "media", "smart-home", "ai", "game", "network", "automation", "marketplace"},
		"self-employed":   {"automation", "ai"},
		"family":          {"smart-home", "photos", "media"},
		"documents-media": {"photos", "media"},
	}
	seenProfiles := map[string]bool{}
	for _, expansion := range intent.ProfileExpansions {
		allowed, ok := profiles[expansion.Profile]
		if !ok || seenProfiles[expansion.Profile] {
			return fmt.Errorf("specv2: invalid or repeated expansion profile %q", expansion.Profile)
		}
		seenProfiles[expansion.Profile] = true
		seenGoals := map[string]bool{}
		for _, goal := range expansion.DeferredGoals {
			if !slices.Contains(allowed, goal) || seenGoals[goal] || slices.Contains(intent.Goals, goal) {
				return fmt.Errorf("specv2: invalid deferred goal %q for %s", goal, expansion.Profile)
			}
			seenGoals[goal] = true
		}
	}
	if layout := intent.LayoutRecommendation; layout != nil {
		if intent.KitAssignment.Mode != KitAssignmentJoin && intent.KitAssignment.Mode != KitAssignmentExtend {
			return fmt.Errorf("specv2: layout_recommendation applies only to join and extend runs")
		}
		if strings.TrimSpace(layout.ID) == "" || !strings.HasPrefix(layout.ProposalDigest, "sha256:") {
			return fmt.Errorf("specv2: layout_recommendation needs an id and its sha256 proposal digest")
		}
	}
	for _, role := range intent.Server.Roles {
		if NormalizeRole(role) == "" {
			return fmt.Errorf("specv2: unknown server role %q", role)
		}
	}
	if strings.TrimSpace(intent.Server.ExistingServerID) != "" {
		if intent.KitAssignment.Mode != KitAssignmentFound && intent.KitAssignment.Mode != KitAssignmentJoin {
			return fmt.Errorf("specv2: existing_server_id requires a found or join run")
		}
		if transport := strings.TrimSpace(intent.Server.Transport); transport != "" && transport != TransportInstallCommand {
			return fmt.Errorf("specv2: existing_server_id cannot request provisioning or reconnection")
		}
	}
	for slug, settings := range intent.UseCaseSettings {
		if strings.TrimSpace(slug) == "" || len(settings) == 0 {
			return fmt.Errorf("specv2: use_case_settings entries must name a use case and at least one setting")
		}
		if !slices.Contains(intent.Goals, slug) {
			return fmt.Errorf("specv2: use_case_settings for %q without that goal", slug)
		}
		for id := range settings {
			if strings.TrimSpace(id) == "" {
				return fmt.Errorf("specv2: use_case_settings.%s names an empty setting", slug)
			}
		}
	}
	for slug, capabilities := range intent.UseCaseCapabilities {
		if strings.TrimSpace(slug) == "" || len(capabilities) == 0 {
			return fmt.Errorf("specv2: use_case_capabilities entries must name a use case and at least one capability")
		}
		if !slices.Contains(intent.Goals, slug) {
			return fmt.Errorf("specv2: use_case_capabilities for %q without that goal", slug)
		}
		for id, value := range capabilities {
			if strings.TrimSpace(id) == "" || strings.TrimSpace(value) == "" {
				return fmt.Errorf("specv2: use_case_capabilities.%s names an empty capability or value", slug)
			}
		}
	}
	for slug, answers := range intent.UseCaseSetupAnswers {
		if !slices.Contains(intent.Goals, slug) || len(answers) == 0 || len(answers) > 128 {
			return fmt.Errorf("specv2: setup answers must name a selected goal and bounded decisions")
		}
		for id, choices := range answers {
			if strings.TrimSpace(id) == "" || len(id) > 128 || len(choices) > 128 {
				return fmt.Errorf("specv2: setup answers contain an invalid decision")
			}
			for _, choice := range choices {
				if strings.TrimSpace(choice) == "" || len(choice) > 128 {
					return fmt.Errorf("specv2: setup answers contain an invalid choice")
				}
			}
		}
	}
	for slug, steps := range intent.UseCaseFirstSteps {
		if !slices.Contains(intent.Goals, slug) || len(steps) > maxUseCaseFirstSteps {
			return fmt.Errorf("specv2: use_case_first_steps must name a selected goal and at most %d steps", maxUseCaseFirstSteps)
		}
		seen := map[string]bool{}
		for _, step := range steps {
			if step == "" || step != strings.TrimSpace(step) || len(step) > 64 || seen[step] {
				return fmt.Errorf("specv2: use_case_first_steps.%s contains an empty, padded, long or repeated step", slug)
			}
			seen[step] = true
		}
	}
	if !slices.Contains([]string{"", TransportInstallCommand, TransportConnectRemote, TransportKombifyCloud, TransportHypervisor}, strings.TrimSpace(intent.Server.Transport)) {
		return fmt.Errorf("specv2: unsupported server transport")
	}
	if !slices.Contains([]string{"", environmentClassLocal, environmentClassCloud}, strings.ToLower(strings.TrimSpace(intent.Server.EnvironmentClass))) {
		return fmt.Errorf("specv2: server environment_class must be %q or %q", environmentClassLocal, environmentClassCloud)
	}
	if err := intent.validateUseCaseAccess(); err != nil {
		return err
	}
	if err := intent.Access.validate(); err != nil {
		return err
	}
	if err := intent.Household.validate(); err != nil {
		return err
	}
	if !slices.Contains([]string{"", DashboardSurfaceToolNative, DashboardSurfaceSelfHostedHomepage, DashboardSurfaceKombifyNative}, intent.DashboardSurface) {
		return fmt.Errorf("specv2: dashboard_surface must be %q, %q or %q", DashboardSurfaceToolNative, DashboardSurfaceSelfHostedHomepage, DashboardSurfaceKombifyNative)
	}
	if err := validateWorkloadBootstrapLevels(intent.WorkloadBootstrapLevels, intent.Goals); err != nil {
		return err
	}
	if intent.Backup.Offsite && (intent.KitAssignment.Mode != KitAssignmentFound || intent.KitAssignment.KitSlug != KitSlugCloud) {
		return fmt.Errorf("specv2: backup.offsite is available only when founding a %s deployment", KitSlugCloud)
	}
	return nil
}

func (intent AccessIntent) validate() error {
	mode := strings.ToLower(strings.TrimSpace(intent.Mode))
	if !slices.Contains([]string{"", AccessModeLocal, AccessModeRemotePrivate}, mode) {
		return fmt.Errorf("specv2: access.mode must be %q or %q", AccessModeLocal, AccessModeRemotePrivate)
	}
	seen := make(map[string]struct{}, len(intent.Publications))
	for _, publication := range intent.Publications {
		serviceID := strings.TrimSpace(publication.ServiceID)
		if serviceID == "" {
			return fmt.Errorf("specv2: access publication service_id required")
		}
		if _, exists := seen[serviceID]; exists {
			return fmt.Errorf("specv2: access publication service_id %q is duplicated", serviceID)
		}
		seen[serviceID] = struct{}{}
		if strings.ToLower(strings.TrimSpace(publication.Exposure)) != AccessExposurePublic {
			return fmt.Errorf("specv2: access publication exposure must be %q", AccessExposurePublic)
		}
	}
	return nil
}

func (intent HouseholdIntent) validate() error {
	profile := strings.ToLower(strings.TrimSpace(intent.Profile))
	if !slices.Contains([]string{"", HouseholdProfileSolo, HouseholdProfileShared}, profile) {
		return fmt.Errorf("specv2: household.profile is unsupported")
	}
	if len(intent.PlannedPeople) > maxPlannedHouseholdPeople {
		return fmt.Errorf("specv2: household planned_people exceeds %d", maxPlannedHouseholdPeople)
	}
	if profile == HouseholdProfileSolo && len(intent.PlannedPeople) > 0 {
		return fmt.Errorf("specv2: solo household cannot carry planned people")
	}
	seen := make(map[string]struct{}, len(intent.PlannedPeople))
	for _, person := range intent.PlannedPeople {
		clientRef := strings.TrimSpace(person.ClientRef)
		if clientRef == "" {
			return fmt.Errorf("specv2: household planned person client_ref required")
		}
		if _, exists := seen[clientRef]; exists {
			return fmt.Errorf("specv2: household planned person client_ref %q is duplicated", clientRef)
		}
		seen[clientRef] = struct{}{}
		name := strings.TrimSpace(person.Name)
		email := strings.TrimSpace(person.Email)
		if name == "" && email == "" {
			return fmt.Errorf("specv2: household planned person requires a name or email")
		}
		if len(name) > 200 || len(email) > 320 {
			return fmt.Errorf("specv2: household planned person exceeds field limits")
		}
		if email != "" {
			address, err := mail.ParseAddress(email)
			if err != nil || !strings.EqualFold(strings.TrimSpace(address.Address), email) {
				return fmt.Errorf("specv2: household planned person email is invalid")
			}
		}
	}
	return nil
}

// NormalizeRole maps wizard and legacy wire vocabulary onto #NodeRoleV2.
// Unknown values return "".
func NormalizeRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case RoleController, "foundation", "standalone", "main", "control-plane":
		return RoleController
	case RoleWorker:
		return RoleWorker
	case RoleStorage:
		return RoleStorage
	case RoleEdge:
		return RoleEdge
	default:
		return ""
	}
}
