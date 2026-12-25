package specv2

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

const (
	v2Alpha2MigrationAPIVersion     = "stackkit.v2alpha2-migration/v1"
	v2Alpha2MigrationKind           = "StackSpecV2Alpha2Migration"
	v2Alpha2MigrationMigrated       = "migrated"
	v2Alpha2MigrationAlreadyCurrent = "already-current"

	sharedWorkloadRuntimeContractProvider = "stackkits-workload-runtime-contract"
	federationControlAgentModule          = "stackkits-federation-control-agent-runtime"
	bridgePublicationModule               = "stackkits-bridge-publication-runtime"
)

// allowedV2TopLevelFields is the closed set of top-level keys admitted by
// foundation/architecture_v2.cue #StackSpecV2 (plus embedded #DataProfileRecordV1).
// Any field outside this set fails closed during migration.
var allowedV2TopLevelFields = map[string]struct{}{
	"access":           {},
	"addons":           {},
	"apiVersion":       {},
	"availability":     {},
	"backupPolicy":     {},
	"brandProjection":  {},
	"bridge":           {},
	"capabilities":     {},
	"container":        {},
	"controlPlane":     {},
	"data":             {},
	"dataProfile":      {},
	"deviceEnrollment": {},
	"driftPolicy":      {},
	"edition":          {},
	"generation":       {},
	"identity":         {},
	"install":          {},
	"kind":             {},
	"kit":              {},
	"lanDiscovery":     {},
	"loc":              {},
	"metadata":         {},
	"modules":          {},
	"network":          {},
	"nodes":            {},
	"notifications":    {},
	"observability":    {},
	"offlineBundle":    {},
	"partitionPolicy":  {},
	"placement":        {},
	"platformServices": {},
	"routes":           {},
	"sites":            {},
	"source":           {},
	"storage":          {},
	"system":           {},
	"workloads":        {},
}

// standaloneRequiredModules are the governed modules whose compute profiles
// declare platformManagement: "standalone" in Architecture v2.
var standaloneRequiredModules = map[string]struct{}{
	"stackkits-basement-core-lite-runtime":    {},
	"stackkits-cloud-core-standalone-runtime": {},
	"stackkits-marketplace-coolify-runtime":   {},
}

type workloadAlternativeIndex struct {
	moduleID        string
	computeProfiles []string
}

type workloadCatalogIndex struct {
	defaultAlternative string
	alternatives       map[string]workloadAlternativeIndex
}

// NeedsV2Alpha2Migration reports whether stored is a stackkit/v2alpha1
// document that has not yet been converted to stackkit/v2alpha2.
func NeedsV2Alpha2Migration(stored map[string]any) bool {
	if len(stored) == 0 {
		return false
	}
	apiVersion, _ := stored["apiVersion"].(string)
	return strings.TrimSpace(apiVersion) == SpecAPIVersion
}

// MigrateV2Alpha1ToV2Alpha2 is a pure, deterministic, fail-closed converter
// from a stored stackkit/v2alpha1 StackSpec to canonical stackkit/v2alpha2.
//
// It never mutates the caller's map and covers:
//   - single-server Basement Kit and Cloud Kit homes (including bare/no-add-app
//     specs whose core workload was implicit in v2alpha1),
//   - multi-server & Modern Homelab homes (preserving every site, node,
//     per-workload placement, HA/bridge policy, and Modern platform module
//     computeProfile),
//   - homes with the managed Wiki (wiki / dokuwiki),
//   - homes with an own provider (install.platform.providerRef and
//     capabilities.config.*.providerRef), custom domains (network.domain,
//     routes.*.addresses, identity.signInOrigin), and BYO servers.
//
// Existing stackkit/v2alpha1 reading in RequireCanonicalV2 remains untouched.
// Any corrupt structure, unknown top-level field, unknown workload/alternative,
// incompatible computeTier, or plaintext secretRef fails closed with an
// actionable error.
func MigrateV2Alpha1ToV2Alpha2(spec map[string]any) (map[string]any, error) {
	if err := RequireCanonicalV2(spec); err != nil {
		return nil, err
	}
	if err := rejectUnknownV2TopLevelFields(spec); err != nil {
		return nil, err
	}
	if err := validateMigrationSecretRefs(spec, "spec"); err != nil {
		return nil, err
	}

	_, siteIDsByKind, err := validateMigrationSitesAndNodes(spec)
	if err != nil {
		return nil, err
	}

	apiVersion, _ := spec["apiVersion"].(string)
	apiVersion = strings.TrimSpace(apiVersion)
	installRaw, ok := spec["install"].(map[string]any)
	if !ok || installRaw == nil {
		return nil, fmt.Errorf("specv2: StackSpec install section is required")
	}

	if apiVersion == NativeSpecAPIVersion {
		if _, hasTier := installRaw["computeTier"]; hasTier {
			return nil, fmt.Errorf("specv2: %s StackSpec must not carry legacy install.computeTier", NativeSpecAPIVersion)
		}
		return deepCopyValue(spec).(map[string]any), nil
	}
	if apiVersion != SpecAPIVersion {
		return nil, fmt.Errorf("specv2: unsupported StackSpec apiVersion %q for v2alpha2 migration", apiVersion)
	}

	kit, _ := spec["kit"].(map[string]any)
	kitSlug := strings.TrimSpace(stringFromAny(kit["slug"]))

	tier, err := parseMigrationComputeTier(kitSlug, installRaw)
	if err != nil {
		return nil, err
	}

	catalogIndex, err := buildMigrationWorkloadCatalogIndex()
	if err != nil {
		return nil, err
	}

	migrated := deepCopyValue(spec).(map[string]any)
	migrated["apiVersion"] = NativeSpecAPIVersion

	install := migrated["install"].(map[string]any)
	delete(install, "computeTier")

	workloads, err := ensureSpecObject(migrated, "workloads")
	if err != nil {
		return nil, err
	}
	modules, err := ensureSpecObject(migrated, "modules")
	if err != nil {
		return nil, err
	}

	// Materialize the kit-mandated core workload when omitted in v2alpha1.
	if err := materializeRequiredKitCoreWorkload(kitSlug, workloads, siteIDsByKind); err != nil {
		return nil, err
	}

	// Validate and materialize explicit alternatives + per-module computeProfile
	// for every workload, preserving placement, settings, secretRefs, and
	// runtime adapters verbatim.
	workloadIDs := make([]string, 0, len(workloads))
	for id := range workloads {
		workloadIDs = append(workloadIDs, id)
	}
	sort.Strings(workloadIDs)

	requiresStandalonePlatform := false
	for _, workloadID := range workloadIDs {
		entry, ok := workloads[workloadID].(map[string]any)
		if !ok || entry == nil {
			return nil, fmt.Errorf("specv2: workloads.%s must be an object", workloadID)
		}
		contract, known := catalogIndex[workloadID]
		if !known {
			return nil, fmt.Errorf("specv2: workload %q is not governed by the pinned StackKits catalog", workloadID)
		}
		altID := strings.TrimSpace(stringFromAny(entry["alternative"]))
		if altID == "" {
			return nil, fmt.Errorf("specv2: workloads.%s.alternative is required", workloadID)
		}
		// Basement Kit low computeTier substituted immich -> immich-lite in v2alpha1.
		if kitSlug == KitSlugBasement && tier == "low" && workloadID == "photos" && altID == "immich" {
			altID = "immich-lite"
			entry["alternative"] = altID
		}
		alt, ok := contract.alternatives[altID]
		if !ok {
			return nil, fmt.Errorf("specv2: workloads.%s.alternative %q is not governed by the pinned StackKits catalog", workloadID, altID)
		}
		if len(alt.computeProfiles) > 0 {
			if !slices.Contains(alt.computeProfiles, tier) {
				return nil, fmt.Errorf(
					"specv2: module %q (workload %q alternative %q) does not declare computeProfile %q (declared: %s)",
					alt.moduleID, workloadID, altID, tier, strings.Join(alt.computeProfiles, ", "),
				)
			}
			if err := setModuleComputeProfile(modules, alt.moduleID, tier); err != nil {
				return nil, err
			}
		}
		if _, needsStandalone := standaloneRequiredModules[alt.moduleID]; needsStandalone {
			requiresStandalonePlatform = true
		}
	}

	// Materialize Modern Homelab platform modules that declare computeProfiles.
	if kitSlug == KitSlugModern {
		if err := materializeModernPlatformModuleProfiles(migrated, modules, tier); err != nil {
			return nil, err
		}
	}

	// Validate any existing explicit module entries are objects and free of
	// unsupported computeProfile conflicts.
	for moduleID, raw := range modules {
		if _, ok := raw.(map[string]any); !ok {
			return nil, fmt.Errorf("specv2: modules.%s must be an object", moduleID)
		}
	}

	// Reconcile install.platform.management without rejecting or deleting an
	// explicit own providerRef.
	if err := reconcileMigrationPlatformManagement(install, requiresStandalonePlatform); err != nil {
		return nil, err
	}

	// Validate route references stay structurally sound.
	if err := validateMigrationRoutes(migrated); err != nil {
		return nil, err
	}

	return migrated, nil
}

func rejectUnknownV2TopLevelFields(spec map[string]any) error {
	var unknown []string
	for key := range spec {
		if _, allowed := allowedV2TopLevelFields[key]; !allowed {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return fmt.Errorf("specv2: StackSpec contains unsupported top-level fields %s", strings.Join(unknown, ", "))
	}
	return nil
}

func validateMigrationSecretRefs(value any, path string) error {
	switch typed := value.(type) {
	case map[string]any:
		for key, inner := range typed {
			if key == "secretRefs" {
				refs, ok := inner.(map[string]any)
				if !ok {
					return fmt.Errorf("specv2: %s.secretRefs must be an object", path)
				}
				for refKey, refVal := range refs {
					refStr, ok := refVal.(string)
					if !ok || !isValidMigrationSecretReference(refStr) {
						return fmt.Errorf("specv2: %s.secretRefs.%s must be a secret://, vault://, or homelab:// reference", path, refKey)
					}
				}
				continue
			}
			if err := validateMigrationSecretRefs(inner, path+"."+key); err != nil {
				return err
			}
		}
	case []any:
		for i, inner := range typed {
			if err := validateMigrationSecretRefs(inner, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func isValidMigrationSecretReference(raw string) bool {
	if raw == "" || strings.ContainsAny(raw, " \t\r\n") {
		return false
	}
	for _, prefix := range []string{"secret://", "vault://", "homelab://"} {
		if strings.HasPrefix(raw, prefix) {
			return len(raw) > len(prefix)
		}
	}
	return false
}

func validateMigrationSitesAndNodes(spec map[string]any) (map[string]string, map[string][]string, error) {
	rawSites, ok := spec["sites"].([]any)
	if !ok || len(rawSites) == 0 {
		return nil, nil, fmt.Errorf("specv2: StackSpec must declare at least one site")
	}
	sitesByID := make(map[string]string, len(rawSites))
	siteIDsByKind := map[string][]string{}
	for i, raw := range rawSites {
		site, ok := raw.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("specv2: sites[%d] must be an object", i)
		}
		id := strings.TrimSpace(stringFromAny(site["id"]))
		kind := strings.TrimSpace(stringFromAny(site["kind"]))
		if id == "" {
			return nil, nil, fmt.Errorf("specv2: sites[%d].id is required", i)
		}
		if kind != "home" && kind != "cloud" {
			return nil, nil, fmt.Errorf("specv2: sites[%d].kind %q must be home or cloud", i, kind)
		}
		if _, dup := sitesByID[id]; dup {
			return nil, nil, fmt.Errorf("specv2: duplicate site id %q", id)
		}
		sitesByID[id] = kind
		siteIDsByKind[kind] = append(siteIDsByKind[kind], id)
	}
	for kind := range siteIDsByKind {
		sort.Strings(siteIDsByKind[kind])
	}

	rawNodes, ok := spec["nodes"].([]any)
	if !ok || len(rawNodes) == 0 {
		return nil, nil, fmt.Errorf("specv2: StackSpec must declare at least one node")
	}
	seenNodes := make(map[string]struct{}, len(rawNodes))
	for i, raw := range rawNodes {
		node, ok := raw.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("specv2: nodes[%d] must be an object", i)
		}
		id := strings.TrimSpace(stringFromAny(node["id"]))
		siteRef := strings.TrimSpace(stringFromAny(node["siteRef"]))
		if id == "" {
			return nil, nil, fmt.Errorf("specv2: nodes[%d].id is required", i)
		}
		if _, dup := seenNodes[id]; dup {
			return nil, nil, fmt.Errorf("specv2: duplicate node id %q", id)
		}
		if _, exists := sitesByID[siteRef]; !exists {
			return nil, nil, fmt.Errorf("specv2: nodes[%d].siteRef %q does not match any declared site", i, siteRef)
		}
		seenNodes[id] = struct{}{}
	}
	return sitesByID, siteIDsByKind, nil
}

func parseMigrationComputeTier(kitSlug string, install map[string]any) (string, error) {
	rawTier, exists := install["computeTier"]
	tier := "standard"
	if exists {
		tierStr, ok := rawTier.(string)
		if !ok || strings.TrimSpace(tierStr) == "" {
			return "", fmt.Errorf("specv2: install.computeTier must be a non-empty string")
		}
		tier = strings.TrimSpace(tierStr)
	}
	switch tier {
	case "standard", "high":
		return tier, nil
	case "low":
		if kitSlug != KitSlugBasement {
			return "", fmt.Errorf("specv2: kit %q does not declare computeTier %q", kitSlug, tier)
		}
		return tier, nil
	default:
		return "", fmt.Errorf("specv2: unsupported install.computeTier %q", tier)
	}
}

func materializeRequiredKitCoreWorkload(kitSlug string, workloads map[string]any, siteIDsByKind map[string][]string) error {
	var coreID, defaultAlt, siteKind string
	switch kitSlug {
	case KitSlugBasement, KitSlugModern:
		coreID = "basement-core"
		defaultAlt = "standalone-compose"
		siteKind = "home"
	case KitSlugCloud:
		coreID = "cloud-core"
		defaultAlt = "standalone-compose"
		siteKind = "cloud"
	default:
		return fmt.Errorf("specv2: kit %q is not an installable kit", kitSlug)
	}
	if _, exists := workloads[coreID]; exists {
		return nil
	}
	siteRefs := siteIDsByKind[siteKind]
	if len(siteRefs) == 0 {
		return fmt.Errorf("specv2: kit %q requires a %s site for core workload %q", kitSlug, siteKind, coreID)
	}
	siteRefsAny := make([]any, len(siteRefs))
	for i, ref := range siteRefs {
		siteRefsAny[i] = ref
	}
	workloads[coreID] = map[string]any{
		"alternative": defaultAlt,
		"placement": map[string]any{
			"siteRefs":      siteRefsAny,
			"nodeRefs":      []any{},
			"requiresRoles": []any{},
		},
	}
	return nil
}

func materializeModernPlatformModuleProfiles(spec, modules map[string]any, tier string) error {
	// Modern Homelab always requires outbound-control-agent ->
	// stackkits-federation-control-agent-runtime (computeProfiles: standard).
	if tier != "standard" {
		return fmt.Errorf("specv2: module %q does not declare computeProfile %q (declared: standard)", federationControlAgentModule, tier)
	}
	if err := setModuleComputeProfile(modules, federationControlAgentModule, tier); err != nil {
		return err
	}
	if modernSpecSelectsServicePublication(spec) {
		if err := setModuleComputeProfile(modules, bridgePublicationModule, tier); err != nil {
			return err
		}
	}
	return nil
}

func modernSpecSelectsServicePublication(spec map[string]any) bool {
	if bridge, ok := spec["bridge"].(map[string]any); ok {
		if pubs, ok := bridge["publications"].([]any); ok && len(pubs) > 0 {
			return true
		}
	}
	if caps, ok := spec["capabilities"].(map[string]any); ok {
		if enable, ok := caps["enable"].([]any); ok {
			for _, raw := range enable {
				if strings.TrimSpace(stringFromAny(raw)) == "service-publication" {
					return true
				}
			}
		}
	}
	return false
}

func setModuleComputeProfile(modules map[string]any, moduleID, profile string) error {
	entry, err := ensureSpecObject(modules, moduleID)
	if err != nil {
		return fmt.Errorf("specv2: modules.%s: %w", moduleID, err)
	}
	if existing, ok := entry["computeProfile"].(string); ok && strings.TrimSpace(existing) != "" && strings.TrimSpace(existing) != profile {
		return fmt.Errorf("specv2: modules.%s.computeProfile %q conflicts with legacy computeTier %q", moduleID, existing, profile)
	}
	entry["computeProfile"] = profile
	return nil
}

func reconcileMigrationPlatformManagement(install map[string]any, requiresStandalone bool) error {
	platform, err := ensureSpecObject(install, "platform")
	if err != nil {
		return fmt.Errorf("specv2: install.platform: %w", err)
	}
	management := strings.TrimSpace(stringFromAny(platform["management"]))
	if management != "" && management != "selected-provider" && management != "standalone" && management != "native" {
		return fmt.Errorf("specv2: unsupported install.platform.management %q", management)
	}
	if !requiresStandalone {
		return nil
	}
	if management == "native" {
		return fmt.Errorf("specv2: selected core module requires standalone platform management, which conflicts with install.platform.management %q", management)
	}
	if management == "" || management == "selected-provider" {
		if providerRef := strings.TrimSpace(stringFromAny(platform["providerRef"])); providerRef != "" && providerRef != sharedWorkloadRuntimeContractProvider {
			return fmt.Errorf("specv2: install.platform.management %q with explicit providerRef %q conflicts with standalone core module requirements", management, providerRef)
		}
		platform["management"] = "standalone"
		delete(platform, "providerRef")
	}
	return nil
}

func validateMigrationRoutes(spec map[string]any) error {
	rawRoutes, exists := spec["routes"]
	if !exists || rawRoutes == nil {
		return nil
	}
	routes, ok := rawRoutes.(map[string]any)
	if !ok {
		return fmt.Errorf("specv2: routes must be an object")
	}
	access, _ := spec["access"].(map[string]any)
	for routeID, rawRoute := range routes {
		route, ok := rawRoute.(map[string]any)
		if !ok || route == nil {
			return fmt.Errorf("specv2: routes.%s must be an object", routeID)
		}
		if policyRef := strings.TrimSpace(stringFromAny(route["accessPolicyRef"])); policyRef != "" && access != nil {
			if _, ok := access[policyRef]; !ok {
				return fmt.Errorf("specv2: routes.%s references unknown access policy %q", routeID, policyRef)
			}
		}
	}
	return nil
}

func ensureSpecObject(parent map[string]any, key string) (map[string]any, error) {
	raw, exists := parent[key]
	if !exists || raw == nil {
		created := map[string]any{}
		parent[key] = created
		return created, nil
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("specv2: %s must be an object", key)
	}
	return obj, nil
}

func stringFromAny(raw any) string {
	text, _ := raw.(string)
	return text
}

func buildMigrationWorkloadCatalogIndex() (map[string]workloadCatalogIndex, error) {
	catalog, err := stackkitrelease.PinnedUseCaseCatalog()
	if err != nil {
		return nil, fmt.Errorf("specv2: load pinned StackKits catalog for migration: %w", err)
	}
	index := map[string]workloadCatalogIndex{
		"basement-core": {
			defaultAlternative: "standalone-compose",
			alternatives: map[string]workloadAlternativeIndex{
				"standalone-compose": {
					moduleID:        "stackkits-basement-core-lite-runtime",
					computeProfiles: []string{"low", "standard", "high"},
				},
				"standalone-lite": {
					moduleID:        "stackkits-basement-core-lite-runtime",
					computeProfiles: []string{"low", "standard", "high"},
				},
			},
		},
		"cloud-core": {
			defaultAlternative: "standalone-compose",
			alternatives: map[string]workloadAlternativeIndex{
				"standalone-compose": {
					moduleID:        "stackkits-cloud-core-standalone-runtime",
					computeProfiles: []string{"standard", "high"},
				},
				"joined": {
					moduleID:        "stackkits-cloud-core-joined-runtime",
					computeProfiles: []string{"standard"},
				},
			},
		},
		"automation": {
			defaultAlternative: "workpaths",
			alternatives: map[string]workloadAlternativeIndex{
				"workpaths": {
					moduleID:        "stackkits-workpaths-runtime",
					computeProfiles: []string{"low", "standard", "high"},
				},
			},
		},
	}

	registerAlternatives := func(workloadID, defaultAlt string, alts []stackkitrelease.UseCaseAlternative) {
		if workloadID == "" || len(alts) == 0 {
			return
		}
		entry, exists := index[workloadID]
		if !exists {
			entry = workloadCatalogIndex{
				defaultAlternative: defaultAlt,
				alternatives:       map[string]workloadAlternativeIndex{},
			}
		}
		if entry.defaultAlternative == "" {
			entry.defaultAlternative = defaultAlt
		}
		for _, alt := range alts {
			if alt.ID == "" || len(alt.Modules) == 0 {
				continue
			}
			mod := alt.Modules[0]
			profiles := append([]string(nil), mod.ComputeProfiles...)
			sort.Strings(profiles)
			entry.alternatives[alt.ID] = workloadAlternativeIndex{
				moduleID:        mod.ID,
				computeProfiles: profiles,
			}
		}
		index[workloadID] = entry
	}

	for _, uc := range catalog.UseCases {
		workloadID := strings.TrimSpace(uc.WorkloadRef)
		if workloadID != "" {
			registerAlternatives(workloadID, uc.DefaultAlternative, uc.Alternatives)
		}
		for _, addOn := range uc.AddOns {
			registerAlternatives(strings.TrimSpace(addOn.ID), addOn.DefaultAlternative, addOn.Alternatives)
		}
	}
	return index, nil
}

// V2Alpha2Migrator is the governed CLI authority boundary for migrating a
// stored stackkit/v2alpha1 StackSpec to stackkit/v2alpha2 through the pinned
// StackKits release (`stackkit migrate --to-v2alpha2`).
type V2Alpha2Migrator interface {
	MigrateToV2Alpha2(ctx context.Context, stored map[string]any) (*V2Alpha2MigrationResult, error)
}

// V2Alpha2MigrationResult is the validated outcome of migrating one stored
// spec through the pinned StackKits CLI.
type V2Alpha2MigrationResult struct {
	// Status is "migrated" or "already-current".
	Status                     string
	PreviousComputeTier        string
	PlatformManagementChanged  bool
	PreviousPlatformManagement string
	PlatformManagement         string
	MaterializedWorkloads      []string
	SubstitutedWorkloads       map[string]string
	MaterializedModuleProfiles map[string]string
	SourcePlanHash             string
	MigratedPlanHash           string
	CanonicalSpec              map[string]any
}

// Migrated reports whether the stored spec changed and must be persisted.
func (r *V2Alpha2MigrationResult) Migrated() bool {
	return r != nil && r.Status == v2Alpha2MigrationMigrated
}

type v2Alpha2MigrationEnvelope struct {
	APIVersion                 string            `json:"apiVersion"`
	Kind                       string            `json:"kind"`
	Status                     string            `json:"status"`
	Source                     json.RawMessage   `json:"source"`
	KitProfile                 string            `json:"kitProfile"`
	SourceAPIVersion           string            `json:"sourceAPIVersion"`
	TargetAPIVersion           string            `json:"targetAPIVersion"`
	PreviousComputeTier        string            `json:"previousComputeTier,omitempty"`
	PlatformManagementChanged  bool              `json:"platformManagementChanged,omitempty"`
	PreviousPlatformManagement string            `json:"previousPlatformManagement,omitempty"`
	PlatformManagement         string            `json:"platformManagement,omitempty"`
	MaterializedWorkloads      []string          `json:"materializedWorkloads"`
	SubstitutedWorkloads       map[string]string `json:"substitutedWorkloads,omitempty"`
	MaterializedModuleProfiles map[string]string `json:"materializedModuleProfiles"`
	SourcePlanHash             string            `json:"sourcePlanHash,omitempty"`
	MigratedPlanHash           string            `json:"migratedPlanHash,omitempty"`
	CanonicalStackSpec         map[string]any    `json:"canonicalStackSpec"`
	CanonicalStackSpecSHA256   string            `json:"canonicalStackSpecSHA256"`
	ReissuedExternalBindings   json.RawMessage   `json:"reissuedExternalBindings,omitempty"`
	ReissuedInventory          map[string]any    `json:"reissuedInventory,omitempty"`
	InventoryUpdated           bool              `json:"inventoryUpdated,omitempty"`
	InventoryPath              string            `json:"inventoryPath,omitempty"`
	InventoryBackup            string            `json:"inventoryBackup,omitempty"`
	DryRun                     bool              `json:"dryRun"`
	InPlace                    bool              `json:"inPlace"`
	Backup                     string            `json:"backup,omitempty"`
	NextSteps                  []string          `json:"nextSteps"`
}

// MigrateToV2Alpha2 invokes the pinned StackKits CLI (`stackkit migrate
// --to-v2alpha2`) on a private copy of the stored spec, verifies both governed
// outputs agree and carry apiVersion stackkit/v2alpha2 without computeTier,
// and validates the canonical spec once more through the same CLI.
func (v *CLIValidator) MigrateToV2Alpha2(ctx context.Context, stored map[string]any) (*V2Alpha2MigrationResult, error) {
	if v == nil || strings.TrimSpace(v.Binary) == "" {
		return nil, fmt.Errorf("specv2: StackKits v2alpha2 migration authority is not configured")
	}
	if err := RequireCanonicalV2(stored); err != nil {
		return nil, err
	}
	workDir, err := os.MkdirTemp("", "specv2-to-v2alpha2-")
	if err != nil {
		return nil, fmt.Errorf("specv2: create v2alpha2 migration workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	handoff := deepCopyValue(stored).(map[string]any)
	DropBindingRejectedFields(handoff)

	const sourceName, resultName, specName = "stored-stack-spec.json", "v2alpha2-migration-result.json", "migrated-stack-spec-v2alpha2.json"
	if err := writeMigrationDocument(filepath.Join(workDir, sourceName), handoff); err != nil {
		return nil, fmt.Errorf("specv2: write stored spec for v2alpha2 migration: %w", err)
	}

	timeout := v.Timeout
	if timeout <= 0 {
		timeout = defaultValidateTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, commandErr := v.runCLI(runCtx, []string{
		"--no-log", "--chdir", workDir,
		"migrate", sourceName,
		"--to-v2alpha2",
		"--format", "json",
		"--output", resultName,
		"--spec-output", specName,
	}, workDir)
	if runCtx.Err() != nil {
		return nil, fmt.Errorf("specv2: StackKits v2alpha2 migration timed out after %s: %w", timeout, runCtx.Err())
	}
	if commandErr != nil {
		return nil, fmt.Errorf("specv2: StackKits v2alpha2 migration failed: %w: %s", commandErr, tailText(output, validateOutputTail))
	}

	resultData, err := readBoundedMigrationFile(filepath.Join(workDir, resultName))
	if err != nil {
		return nil, fmt.Errorf("specv2: read StackKits v2alpha2 migration decision: %w", err)
	}
	var envelope v2Alpha2MigrationEnvelope
	decoder := json.NewDecoder(bytes.NewReader(resultData))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&envelope); err != nil {
		return nil, fmt.Errorf("specv2: decode StackKits v2alpha2 migration decision: %w", err)
	}
	if err := requireJSONEOF(decoder); err != nil {
		return nil, fmt.Errorf("specv2: decode StackKits v2alpha2 migration decision: %w", err)
	}
	if envelope.APIVersion != v2Alpha2MigrationAPIVersion || envelope.Kind != v2Alpha2MigrationKind {
		return nil, fmt.Errorf("specv2: unsupported StackKits v2alpha2 migration contract")
	}
	if envelope.Status != v2Alpha2MigrationMigrated && envelope.Status != v2Alpha2MigrationAlreadyCurrent {
		return nil, fmt.Errorf("specv2: unsupported StackKits v2alpha2 migration status %q", envelope.Status)
	}
	if envelope.DryRun || envelope.InPlace || envelope.Backup != "" {
		return nil, fmt.Errorf("specv2: StackKits v2alpha2 migration must not rewrite its input in place")
	}

	specData, err := readBoundedMigrationFile(filepath.Join(workDir, specName))
	if err != nil {
		return nil, fmt.Errorf("specv2: read migrated StackSpec v2alpha2: %w", err)
	}
	canonical, err := decodeMigrationSpec(specData)
	if err != nil {
		return nil, fmt.Errorf("specv2: decode migrated StackSpec v2alpha2: %w", err)
	}
	envelopeJSON, _ := json.Marshal(envelope.CanonicalStackSpec)
	canonicalJSON, _ := json.Marshal(canonical)
	if !bytes.Equal(envelopeJSON, canonicalJSON) {
		return nil, fmt.Errorf("specv2: StackKits v2alpha2 migration outputs disagree on the canonical spec")
	}
	if gotVersion, _ := canonical["apiVersion"].(string); gotVersion != NativeSpecAPIVersion {
		return nil, fmt.Errorf("specv2: migrated StackSpec apiVersion %q is not %s", gotVersion, NativeSpecAPIVersion)
	}
	if install, _ := canonical["install"].(map[string]any); install != nil {
		if _, hasTier := install["computeTier"]; hasTier {
			return nil, fmt.Errorf("specv2: migrated %s StackSpec still carries legacy install.computeTier", NativeSpecAPIVersion)
		}
	}
	if err := v.ValidateSpec(runCtx, canonical); err != nil {
		return nil, fmt.Errorf("specv2: validate migrated StackSpec v2alpha2: %w", err)
	}
	profiles := make(map[string]string, len(envelope.MaterializedModuleProfiles))
	for k, val := range envelope.MaterializedModuleProfiles {
		profiles[k] = val
	}
	substituted := make(map[string]string, len(envelope.SubstitutedWorkloads))
	for k, val := range envelope.SubstitutedWorkloads {
		substituted[k] = val
	}
	return &V2Alpha2MigrationResult{
		Status:                     envelope.Status,
		PreviousComputeTier:        envelope.PreviousComputeTier,
		PlatformManagementChanged:  envelope.PlatformManagementChanged,
		PreviousPlatformManagement: envelope.PreviousPlatformManagement,
		PlatformManagement:         envelope.PlatformManagement,
		MaterializedWorkloads:      append([]string(nil), envelope.MaterializedWorkloads...),
		SubstitutedWorkloads:       substituted,
		MaterializedModuleProfiles: profiles,
		SourcePlanHash:             envelope.SourcePlanHash,
		MigratedPlanHash:           envelope.MigratedPlanHash,
		CanonicalSpec:              canonical,
	}, nil
}

var _ V2Alpha2Migrator = (*CLIValidator)(nil)
