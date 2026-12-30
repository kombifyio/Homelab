// Package features provides feature flag management for kombifyHomelab.
// Signed Gateway decisions are authoritative; offline editions use shipped defaults.
// Consent is enforced separately from flag decisions.
package features

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/internal/gocommon/edgeauth"
	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/logger"
)

// RiskLevel indicates the security risk level of a feature
type RiskLevel string

const (
	RiskLevelLow    RiskLevel = "low"
	RiskLevelMedium RiskLevel = "medium"
	RiskLevelHigh   RiskLevel = "high"
)

// Category classifies features by their type
type Category string

const ManagedWikiInstall = "homelab.wiki.install"
const PilotLogSeed = "homelab.pilot.log.seed"

// SecurityAdvisories gates the customer security advisory page (default off).
const SecurityAdvisories = "homelab.security.advisories"

// ModernHomelabFounding gates founding Modern Homelab (a Home server and a
// Cloud server joined by the WireGuard inter-site link) in the creation
// wizard, its two-server founding route and its recommendation. Default off
// in every edition until a two-host run with the pinned StackKits release
// passes; off behaves exactly as before the flag existed.
const ModernHomelabFounding = "modern_homelab_founding"

// GuardTerminalRelay gates the application terminal through the Guard's
// privileged executor (docs/APPLICATION-TERMINAL-GUARD-EXECUTOR.md): opening
// a container terminal over the Guard relay, and anything that shows it.
// Default off in every edition until the real session of the design's
// section 13.4 has been shown; off behaves as if no Guard could relay a
// terminal.
const GuardTerminalRelay = "guard_terminal_relay"

// HomeRestore gates bringing a home back whose managed server is lost: the
// preview, the start and the page that shows them. Default off in every
// edition. It may be switched on only once every replica runs a version that
// knows an open restore and the Owner can choose to keep the key alone; off
// means that nobody starts one. A restore that is open already is still carried
// out by the next deploy, because an empty home would be the alternative.
const HomeRestore = "home_restore"

// MemoryUpgrade gates accepting the free move of a managed server to more
// memory (D-2026-12-27-05). Default off in every edition until the live
// provider run of the move has passed; offers stay readable and declinable.
const MemoryUpgrade = "homelab_memory_upgrade"

// OwnApplicationCreation gates creating an application no use case offers from
// its own document. Default off in every edition until one creation on a real
// server has been shown; off refuses the review and the creation. Applications
// that already run are operated as before.
const OwnApplicationCreation = "own_application_creation"

const (
	CategorySecurity Category = "security"
	CategoryBeta     Category = "beta"
	CategoryUX       Category = "ux"
)

// FeatureDefinition describes a feature flag with its metadata
type FeatureDefinition struct {
	Key             string    `json:"key"`
	Name            string    `json:"name"`
	DefaultValue    bool      `json:"default_value"`
	RequiresConsent bool      `json:"requires_consent"`
	RequiresAdmin   bool      `json:"requires_admin"`
	RiskLevel       RiskLevel `json:"risk_level"`
	Description     string    `json:"description"`
	Category        Category  `json:"category"`
}

// FlagState represents the current state of a feature flag for a user
type FlagState struct {
	Key             string    `json:"key"`
	Name            string    `json:"name"`
	Enabled         bool      `json:"enabled"`
	Locked          bool      `json:"locked"` // true if the feature needs the self-hosted instance owner and the caller is not that owner
	RequiresConsent bool      `json:"requires_consent"`
	HasConsent      bool      `json:"has_consent"`
	RiskLevel       RiskLevel `json:"risk_level"`
	Description     string    `json:"description"`
	Category        Category  `json:"category"`
}

// securityFeatures defines all security-critical features (Default: OFF - must be explicitly enabled).
var securityFeatures = map[string]FeatureDefinition{
	"network_discovery": {
		Key:             "network_discovery_enabled",
		Name:            "Network Discovery",
		DefaultValue:    false,
		RequiresConsent: true,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelHigh,
		Description:     "Scans local network for devices and open ports. May trigger security alerts on corporate networks.",
		Category:        CategorySecurity,
	},
	"raw_commands": {
		Key:             "raw_command_execution",
		Name:            "Raw Command Execution",
		DefaultValue:    false,
		RequiresConsent: true,
		RequiresAdmin:   true,
		RiskLevel:       RiskLevelHigh,
		Description:     "Execute arbitrary shell commands on connected nodes. Use with extreme caution.",
		Category:        CategorySecurity,
	},
	"ssh_tunnel": {
		Key:             "ssh_tunnel_creation",
		Name:            "SSH Tunnel Creation",
		DefaultValue:    false,
		RequiresConsent: true,
		RequiresAdmin:   true,
		RiskLevel:       RiskLevelHigh,
		Description:     "Create SSH tunnels to nodes for remote access. Opens network connections.",
		Category:        CategorySecurity,
	},
	"cloud_backup": {
		Key:             "cloud_backup_enabled",
		Name:            "Cloud Backup",
		DefaultValue:    false,
		RequiresConsent: true,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelMedium,
		Description:     "Backup data to external S3-compatible storage. Data leaves local network.",
		Category:        CategorySecurity,
	},
}

// betaFeatures defines experimental features. Each definition owns its default.
var betaFeatures = map[string]FeatureDefinition{
	ManagedWikiInstall: {
		Key: ManagedWikiInstall, Name: "Managed Wiki installation", DefaultValue: false,
		RiskLevel: RiskLevelLow, Category: CategoryBeta,
		Description: "Install Wiki on a connected server managed by Homelab.",
	},
	PilotLogSeed: {
		Key: PilotLogSeed, Name: "Pilot fixture log seeding", DefaultValue: false,
		RiskLevel: RiskLevelHigh, Category: CategoryBeta,
		Description: "Seed and clear the source-defined pilot test log line on a managed service of a test fixture.",
	},
	"paperwork_move": {
		Key: "paperwork_move", Name: "Paperwork move", DefaultValue: false,
		RiskLevel: RiskLevelHigh, Category: CategoryBeta,
		Description: "Dispatch an admitted sealed Paperwork move to its bound Guard node.",
	},
	"homelab.managed.apps.ionos.pool": {
		Key: "homelab.managed.apps.ionos.pool", Name: "IONOS Managed Apps", DefaultValue: false,
		RiskLevel: RiskLevelHigh, Category: CategoryBeta,
		Description: "Run curated tenant-isolated Managed Apps on an admitted IONOS worker.",
	},
	"homelab.managed.apps.fly.machines": {
		Key: "homelab.managed.apps.fly.machines", Name: "Fly.io Managed Apps", DefaultValue: false,
		RiskLevel: RiskLevelHigh, Category: CategoryBeta,
		Description: "Run curated tenant-isolated Managed Apps on Fly.io Firecracker microVMs in Frankfurt (fra).",
	},
	"ionos_standard_photo_memory": {
		Key: "ionos_standard_photo_memory", Name: "IONOS Standard photo memory", DefaultValue: false,
		RiskLevel: RiskLevelLow, Category: CategoryBeta,
		Description: "Select the IONOS Memory Cube S for full Immich in the Standard slot.",
	},
	"placement_board_classes": {
		Key:             edgeFlagPlacementBoardClasses,
		Name:            "Placement classes",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelLow,
		Description:     "Show the three placement classes on the Services placement board.",
		Category:        CategoryBeta,
	},
	// The customer security advisory page and the security-update policy
	// control (platform-d298i3). Off until released; advisories themselves
	// keep reaching the owner through notices and the service pages.
	SecurityAdvisories: {
		Key: SecurityAdvisories, Name: "Security advisories", DefaultValue: false,
		RiskLevel: RiskLevelLow, Category: CategoryBeta,
		Description: "Show the Security page: known advisories across the homelab's applications and the security-update authorization.",
	},
	GuardTerminalRelay: {
		Key: GuardTerminalRelay, Name: "Application terminal through kombify Guard", DefaultValue: false,
		RiskLevel: RiskLevelHigh, Category: CategoryBeta,
		Description: "Open terminals into managed application containers on local, BYO and NAT servers through kombify Guard.",
	},
	HomeRestore: {
		Key: HomeRestore, Name: "Bring a lost homelab back", DefaultValue: false,
		RiskLevel: RiskLevelHigh, Category: CategoryBeta,
		Description: "Bring a homelab back onto a new server from its remote copy when the server kombify operated is gone.",
	},
	MemoryUpgrade: {
		Key: MemoryUpgrade, Name: "Free memory upgrade", DefaultValue: false,
		RiskLevel: RiskLevelHigh, Category: CategoryBeta,
		Description: "Accept the free move of a managed server from 4 to 8 GB of memory that support offered.",
	},
	OwnApplicationCreation: {
		Key: OwnApplicationCreation, Name: "Create your own applications", DefaultValue: false,
		RiskLevel: RiskLevelMedium, Category: CategoryBeta,
		Description: "Create a self-hosted application no use case offers on a server, behind the homelab's sign-in.",
	},
	ModernHomelabFounding: {
		Key: ModernHomelabFounding, Name: "Modern Homelab founding", DefaultValue: false,
		RiskLevel: RiskLevelMedium, Category: CategoryBeta,
		Description: "Offer Modern Homelab in the creation wizard: one server at home and one Cloud server joined by an inter-site link.",
	},
	"server_hardware_fit": {
		Key: "server_hardware_fit", Name: "Server hardware fit", DefaultValue: false,
		RiskLevel: RiskLevelLow, Category: CategoryBeta,
		Description: "Show selected workload capacity evidence at server choice.",
	},
	// Settings › AI providers in the Windows client: the device-wide local AI runtimes
	// (workspace platform/standards/local-ai-runtimes.v1.md). Off until released.
	"local_ai_providers": {
		Key: "local_ai_providers", Name: "Local AI providers", DefaultValue: false,
		RiskLevel: RiskLevelLow, Category: CategoryBeta,
		Description: "Show Settings › AI providers with the local AI runtimes this PC shares with the other kombify apps, and let the Companion answer on the runtime the person chooses (this PC's Ollama or their homelab server's).",
	},
	"cloudflare_tunnel": {
		Key:             "cloudflare_tunnel_enabled",
		Name:            "Cloudflare Tunnel",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelMedium,
		Description:     "Quick Tunnel for worker registration without port forwarding. Beta feature.",
		Category:        CategoryBeta,
	},
	"self_healing": {
		Key:             "self_healing_enabled",
		Name:            "Automatic Remediation",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   true,
		RiskLevel:       RiskLevelMedium,
		Description:     "Rule-based problem detection and remediation workflows. Experimental and off by default.",
		Category:        CategoryBeta,
	},
	"ha_stackkit": {
		Key:             "stackkit_ha_enabled",
		Name:            "HA Homelab StackKit",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelLow,
		Description:     "Kubernetes-based high-availability StackKit. Beta feature.",
		Category:        CategoryBeta,
	},
	"custom_domains": {
		Key:             "custom_domains_enabled",
		Name:            "Custom Domains",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelLow,
		Description:     "Custom domain mapping for deployed stacks. Requires PRO tier or above.",
		Category:        CategoryBeta,
	},
	"auto_scaling": {
		Key:             "auto_scaling_enabled",
		Name:            "Auto Scaling",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelMedium,
		Description:     "Automatic resource scaling for stacks. Requires ENTERPRISE tier.",
		Category:        CategoryBeta,
	},
	"monthly_runtime": {
		Key:             serverruntime.FeatureHomelabMonthlyRuntime,
		Name:            "Monthly Runtime",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelMedium,
		Description:     "Enables subscription-based monthly server runtime orchestration.",
		Category:        CategoryBeta,
	},
	"monthly_runtime_cloudkit": {
		Key:             edgeFlagHomelabManagedRuntimeCloudKit,
		Name:            "Monthly Runtime: Cloud Kit",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelMedium,
		Description:     "Enables Cloud Kit deployments on Homelab Runtime Monthly Runtime.",
		Category:        CategoryBeta,
	},
	// Backup entitlements ride the signed edge chain like the monthly runtime
	// keys (pkg/monthlyruntime/backup.go). Without a definition every check
	// errored before reading that chain, so entitled accounts were denied.
	"backup_config": {
		Key:             edgeFlagHomelabBackupConfig,
		Name:            "Backups: Configuration",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelMedium,
		Description:     "Enables configuration backups for managed stacks.",
		Category:        CategoryBeta,
	},
	"backup_content": {
		Key:             edgeFlagHomelabBackupContent,
		Name:            "Backups: Content",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelMedium,
		Description:     "Enables content backups (photos and app data) for managed stacks.",
		Category:        CategoryBeta,
	},
	// The pinned release enforces local Photos/Documents audiences. Other
	// explicit choices retain the structured use-case-access refusal.
	"use_case_access": {
		Key:             edgeFlagHomelabUseCaseAccess,
		Name:            "Access per use case",
		DefaultValue:    true,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelLow,
		Description:     "Lets the creation flow ask where one use case is reachable and who gets it.",
		Category:        CategoryBeta,
	},
	// A restore over live data and an Advanced change-set apply run only on
	// the platform's signed decision receipt instead of a self-asserted
	// owner_approved (platform-8f0n2.20). Off until the Gateway part and the
	// confirmation cards are live; off behaves exactly as before.
	"stackkit_decision_receipt": {
		Key:             edgeFlagHomelabDecisionReceipt,
		Name:            "Signed confirmation for destructive operations",
		DefaultValue:    false,
		RequiresConsent: false,
		RequiresAdmin:   false,
		RiskLevel:       RiskLevelLow,
		Description:     "Runs a restore over live data or an Advanced change set only after the Owner's signed confirmation.",
		Category:        CategoryBeta,
	},
}

// Service resolves the shipped feature catalog and enforces consent.
type Service struct {
	store       Store
	definitions map[string]FeatureDefinition
	edition     config.Edition
	log         *logger.Logger
	unanswered  sync.Map
}

type ServiceConfig struct {
	Edition config.Edition
}

const (
	edgeFlagHomelabManagedRuntime         = "homelab.managed.runtime"
	edgeFlagHomelabManagedRuntimeCloudKit = "homelab.managed.runtime.cloudkit"
	edgeFlagHomelabManagedRuntimeBaseKit  = "homelab.managed.runtime.basekit"
	edgeFlagHomelabBackupConfig           = "homelab.backup.config"
	edgeFlagHomelabBackupContent          = "homelab.backup.content"
	edgeFlagHomelabUseCaseAccess          = "homelab.use-case-access"
	edgeFlagHomelabDecisionReceipt        = "homelab.stackkit-decision-receipt"
	edgeFlagPlacementBoardClasses         = "placement.board.classes"
)

var featureDefinitionAliases = map[string]string{
	edgeFlagHomelabManagedRuntime:                     "monthly_runtime",
	"homelab.monthly.runtime":                         "monthly_runtime",
	edgeFlagHomelabManagedRuntimeCloudKit:             "monthly_runtime_cloudkit",
	"homelab.monthly.runtime.cloudkit":                "monthly_runtime_cloudkit",
	edgeFlagHomelabManagedRuntimeBaseKit:              "monthly_runtime_cloudkit",
	"homelab.monthly.runtime.basekit":                 "monthly_runtime_cloudkit",
	serverruntime.FeatureHomelabMonthlyRuntimeBaseKit: "monthly_runtime_cloudkit",
	"monthly_runtime_basekit":                         "monthly_runtime_cloudkit",
}

// NewService creates a new feature flag service
func NewService(store Store, cfg ServiceConfig) (*Service, error) {
	log := logger.Get().WithComponent("features")

	// Merge all feature definitions
	definitions := make(map[string]FeatureDefinition)
	for k, v := range securityFeatures {
		definitions[k] = v
	}
	for k, v := range betaFeatures {
		definitions[k] = v
	}

	svc := &Service{
		store:       store,
		definitions: definitions,
		edition:     cfg.Edition,
		log:         log,
	}

	log.Info("feature flag service initialized",
		"definitions", len(definitions),
		"security_features", len(securityFeatures),
		"beta_features", len(betaFeatures),
		"edge_flags", "enabled",
	)

	return svc, nil
}

// IsEnabled checks if a feature is enabled for a user
func (s *Service) IsEnabled(ctx context.Context, featureKey string, userID string) (bool, error) {
	localKey, def, exists := s.resolveFeature(featureKey)
	if !exists {
		return false, fmt.Errorf("unknown feature: %s", featureKey)
	}
	if def.Key != ManagedWikiInstall && def.Key != PilotLogSeed { // these two name themselves
		warnUnansweredFlag(ctx, &s.unanswered, signedFlagKey(def.Key))
	}
	value, _ := s.flagDecision(ctx, def)
	if !value || !def.RequiresConsent || def.DefaultValue {
		return value, nil
	}
	if s.store == nil {
		return false, nil
	}
	consent, err := s.store.HasUserConsent(ctx, userID, localKey)
	if err != nil {
		return false, fmt.Errorf("read feature consent: %w", err)
	}
	return consent, nil
}

// unansweredOwnFlags notes the two flags read without a Service; a Service,
// one per process, notes its own.
var unansweredOwnFlags sync.Map

// warnUnansweredFlag logs, once per flag and process, that Homelab decides on a
// flag the Gateway's signed decision holds no answer for. The decision stays
// what it is, off. The usual cause is a flag the Gateway does not ask for on
// this route (docs/API.md "Feature flags behind the Gateway"); a rollout flag
// without a rule at the provider looks the same. The line names the flag and
// the evaluation state only: no person, tenant or path.
func warnUnansweredFlag(ctx context.Context, noted *sync.Map, signedKey string) {
	flags, present := edgeauth.FlagsFromContext(ctx)
	if !present || flags.EvaluationState() == edgeauth.FlagEvaluationUnstated || flags.Decision(signedKey) != edgeauth.FlagUnanswered {
		return
	}
	if _, asked := flags.Flags[signedKey]; asked {
		return
	}
	if _, before := noted.LoadOrStore(signedKey, true); before {
		return
	}
	slog.Warn("feature_flag_not_answered", "flag", signedKey, "evaluation", string(flags.EvaluationState()))
}

// flagDecision returns whether the feature is enabled and centrally controlled.
func (s *Service) flagDecision(ctx context.Context, def FeatureDefinition) (bool, bool) {
	if def.Key == ManagedWikiInstall {
		id := identity.FromContext(ctx)
		return id != nil && ManagedWikiInstallEnabled(ctx, id.UserID, id.OrgID), true
	}
	if def.Key == PilotLogSeed {
		id := identity.FromContext(ctx)
		return id != nil && PilotLogSeedEnabled(ctx, id.UserID, id.OrgID), true
	}
	if flags, present := edgeauth.FlagsFromContext(ctx); present {
		return flags.Flags[signedFlagKey(def.Key)], true
	}
	if s.edition != "" && s.edition.IsSaaS() {
		return false, true
	}
	switch def.Key {
	case "ionos_standard_photo_memory", edgeFlagPlacementBoardClasses, edgeFlagHomelabDecisionReceipt, SecurityAdvisories, ModernHomelabFounding, GuardTerminalRelay, HomeRestore, MemoryUpgrade, OwnApplicationCreation:
		return false, false
	}
	if s.edition == config.EditionSelfHostOSS {
		return true, false
	}
	return def.DefaultValue, false
}

func ManagedWikiInstallEnabled(ctx context.Context, ownerID, tenantID string) bool {
	flags, present := edgeauth.FlagsFromContext(ctx)
	if !present || ownerID == "" || tenantID == "" {
		return false
	}
	binding, verified := flags.VerifiedDecisionBinding()
	warnUnansweredFlag(ctx, &unansweredOwnFlags, ManagedWikiInstall)
	return verified && binding.SubjectID == ownerID && binding.TenantID == tenantID &&
		binding.Audience == "homelab" && binding.PublicPrefix == "/v1/homelab" && flags.Decision(ManagedWikiInstall) == edgeauth.FlagGranted
}

// PilotLogSeedEnabled reports whether the caller holds a request-bound,
// Gateway-signed positive decision for homelab.pilot.log.seed (platform-txr5og).
// No staff or admin role grants this; only a targeted flag decision does.
func PilotLogSeedEnabled(ctx context.Context, ownerID, tenantID string) bool {
	flags, present := edgeauth.FlagsFromContext(ctx)
	if !present || ownerID == "" || tenantID == "" {
		return false
	}
	binding, verified := flags.VerifiedDecisionBinding()
	warnUnansweredFlag(ctx, &unansweredOwnFlags, PilotLogSeed)
	return verified && binding.SubjectID == ownerID && binding.TenantID == tenantID &&
		binding.Audience == "homelab" && binding.PublicPrefix == "/v1/homelab" && flags.Decision(PilotLogSeed) == edgeauth.FlagGranted
}

// Gateway normalizes underscores to dots and signs monthly-runtime aliases
// under the canonical managed-runtime key (flagship.ts FLAG_KEY_ALIASES).
func signedFlagKey(key string) string {
	switch key {
	case serverruntime.FeatureHomelabMonthlyRuntime:
		return edgeFlagHomelabManagedRuntime
	default:
		return strings.ReplaceAll(key, "_", ".")
	}
}

// GetDefinition returns the definition for a feature
func (s *Service) GetDefinition(featureKey string) (*FeatureDefinition, bool) {
	_, def, exists := s.resolveFeature(featureKey)
	if !exists {
		return nil, false
	}
	return &def, true
}

func (s *Service) resolveFeature(featureKey string) (string, FeatureDefinition, bool) {
	key := strings.TrimSpace(featureKey)
	if def, exists := s.definitions[key]; exists {
		return key, def, true
	}
	if localKey, exists := featureDefinitionAliases[key]; exists {
		if def, ok := s.definitions[localKey]; ok {
			return localKey, def, true
		}
	}
	for localKey, def := range s.definitions {
		if strings.TrimSpace(def.Key) == key {
			return localKey, def, true
		}
	}
	return key, FeatureDefinition{}, false
}

// GetAllFlags lists effective decisions with a single batch consent read.
func (s *Service) GetAllFlags(ctx context.Context, userID string, isInstanceOwner bool) (map[string]FlagState, error) {
	result := make(map[string]FlagState)

	// Collect all feature keys that need consent checking
	var consentRequiredKeys []string
	for key, def := range s.definitions {
		if def.RequiresConsent {
			consentRequiredKeys = append(consentRequiredKeys, key)
		}
	}

	// Batch fetch consent independently of the flag source.
	var userConsents map[string]bool

	if s.store != nil {
		var err error
		if len(consentRequiredKeys) > 0 {
			userConsents, err = s.store.GetUserConsentsMap(ctx, userID, consentRequiredKeys)
			if err != nil {
				return nil, fmt.Errorf("read feature consents: %w", err)
			}
		} else {
			userConsents = make(map[string]bool)
		}
	}

	// Build flag states using prefetched data
	for key, def := range s.definitions {
		enabled, lockedByEdge := s.flagDecision(ctx, def)
		hasConsent := userConsents[key]
		if def.RequiresConsent && enabled && !def.DefaultValue && !hasConsent {
			enabled = false
		}

		result[key] = FlagState{
			Key:             key,
			Name:            def.Name,
			Enabled:         enabled,
			Locked:          lockedByEdge || (def.RequiresAdmin && !isInstanceOwner),
			RequiresConsent: def.RequiresConsent,
			HasConsent:      hasConsent,
			RiskLevel:       def.RiskLevel,
			Description:     def.Description,
			Category:        def.Category,
		}
	}

	return result, nil
}

// GetFlagsByCategory returns flags grouped by category
func (s *Service) GetFlagsByCategory(ctx context.Context, userID string, isInstanceOwner bool) (map[Category][]FlagState, error) {
	allFlags, err := s.GetAllFlags(ctx, userID, isInstanceOwner)
	if err != nil {
		return nil, err
	}

	result := map[Category][]FlagState{
		CategorySecurity: {},
		CategoryBeta:     {},
		CategoryUX:       {},
	}

	for _, state := range allFlags {
		result[state.Category] = append(result[state.Category], state)
	}

	return result, nil
}
