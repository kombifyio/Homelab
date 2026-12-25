package specv2

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

// GoalAuthoring is the release-owned workload projection for selected wizard
// goals. Workloads and local custody references come from the pinned StackKits
// CLI; Homelab preserves them and honestly persists UnmappedGoals.
// CLI-authored useCases stay off the operational spec: #KitSpecBinding
// rejects value.spec.useCases.
type GoalAuthoring struct {
	PlatformServices map[string]any
	UseCases         []string
	Workloads        map[string]any
	// ModuleProfiles associates each newly authored workload with its
	// release-owned module profile intent. Seed-owned workloads remain intact.
	ModuleProfiles map[string]map[string]any
	// Routes and access policies are authored by the selected release module,
	// not synthesized from an application name by Homelab.
	Routes         map[string]map[string]any
	AccessPolicies map[string]map[string]any
	DataBindings   map[string]map[string]any
	UnmappedGoals  []string
	// GoalWorkloads maps each mapped goal to the workload id the release
	// installs for it (the compatibility manifest's goal binding).
	GoalWorkloads map[string]string
	// TLSMinVersion is the minimum emitted by the release init. It applies
	// only to a new platform installation in a first-run projection.
	TLSMinVersion string
	// Capabilities are the kit capabilities the release enables with the
	// authored routes, for example internal-pki for a route with internal TLS.
	Capabilities []string
}

// GoalAuthor resolves shipped use cases from a published compatibility
// manifest and asks that exact release's CLI to author their workload entries,
// including the installing alternatives and add-ons of the selection.
type GoalAuthor interface {
	AuthorGoals(ctx context.Context, kitSlug, name, domainBase, apiVersion string, selection GoalSelection) (GoalAuthoring, error)
}

// Projector is the single projection path shared by preview and wizard runs.
type Projector interface {
	Project(ctx context.Context, seed map[string]any, intent WizardIntent, homelabID string) (*Projection, error)
}

// ReleaseProjector applies Homelab-owned identity/topology intent around
// workload entries authored by the pinned StackKits release.
type ReleaseProjector struct {
	author GoalAuthor
	// catalog resolves the release use-case catalog that decides which
	// wizard settings install; the handler validates settings against it.
	catalog func() (stackkitrelease.UseCaseCatalog, error)
}

func NewReleaseProjector(author GoalAuthor) *ReleaseProjector {
	return &ReleaseProjector{author: author, catalog: stackkitrelease.ResolveUseCaseCatalog}
}

// Projection is the result of applying wizard intent to a kit seed.
type Projection struct {
	// Spec is the projected document, ready for pinned `stackkit validate`.
	Spec map[string]any
	// NodeID is the node this run onboarded (join) or the seed's primary
	// node (found).
	NodeID string
	// UnmappedGoals are selected goals without a shipped v2 workload; they
	// belong in homelabs.intent_json, never in the spec.
	UnmappedGoals []string
	// UnmappedPurpose is set when the server purpose (e.g. "backup") has no
	// shipped v2 capability yet and was therefore recorded as intent only.
	UnmappedPurpose string
	// DataBindingRefs lists, per newly authored workload, the data binding
	// refs the release authored for it. A workload with at least one keeps
	// data, so a Cloud placement of it needs the person's consent.
	DataBindingRefs map[string][]string
}

// Project applies the wizard intent onto a materialized kit seed. The seed is
// never mutated; the returned spec is a deep copy. Callers must re-validate
// the result with the pinned CLI — this function performs only the closed,
// mechanical projection.
func (p *ReleaseProjector) Project(ctx context.Context, seed map[string]any, intent WizardIntent, homelabID string) (*Projection, error) {
	if err := intent.Validate(); err != nil {
		return nil, err
	}
	if len(intent.PendingUseCaseAccess()) > 0 {
		return nil, blockedUseCaseAccess(intent, intent.PendingUseCaseAccess(), "the pinned release supports only local owner or household access for Photos and Documents")
	}
	if len(intent.Access.Publications) > 0 && (seedKitSlug(seed) != KitSlugModern || !modernPublicationsAdmitted(ctx)) {
		return nil, fmt.Errorf("specv2: explicit public service publication is unavailable in the pinned StackKits release")
	}
	if err := RequireCanonicalV2(seed); err != nil {
		return nil, fmt.Errorf("specv2: projection seed: %w", err)
	}
	spec := deepCopyValue(seed).(map[string]any)
	DropBindingRejectedFields(spec)

	metadata, ok := spec["metadata"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("specv2: seed has no metadata object")
	}
	// metadata.name is a #ContractID (^[a-z][a-z0-9-]*$); the human display
	// name lives on the homelab/identity, never in the spec.
	metadata["name"] = contractID(intent.Name)
	stackID, _ := metadata["stackId"].(string)
	// StackKits owns this identity. Make it explicit for a new deployment so
	// Homelab never has to equate its internal kit-deployment UUID with the
	// public ResolvedPlan stackId. Expansion preserves an already-owned id.
	if intent.KitAssignment.Mode == KitAssignmentFound || strings.TrimSpace(stackID) == "" {
		metadata["stackId"] = metadata["name"]
	}
	if strings.TrimSpace(homelabID) != "" {
		metadata["fleetRef"] = strings.TrimSpace(homelabID)
	}
	if err := projectFoundDomain(spec, intent); err != nil {
		return nil, err
	}

	result := &Projection{Spec: spec}

	switch intent.KitAssignment.Mode {
	case KitAssignmentFound:
		nodeID, err := applyFoundRoles(spec, intent.Server.Roles)
		if err != nil {
			return nil, err
		}
		result.NodeID = nodeID
	case KitAssignmentJoin:
		nodeID, err := appendJoinNode(spec, intent.Server)
		if err != nil {
			return nil, err
		}
		result.NodeID = nodeID
	case KitAssignmentExtend:
		// No node changes; the new workloads land on existing nodes.
		nodes, err := specNodes(spec)
		if err != nil {
			return nil, err
		}
		if primary := primaryNode(nodes); primary != nil {
			result.NodeID, _ = primary["id"].(string)
		}
	}

	if len(intent.Goals) > 0 || len(intent.PlatformServices) > 0 {
		if err := applyJoinOrFoundGoals(ctx, p, spec, intent, result); err != nil {
			return nil, err
		}
	}
	if err := admitModernPublications(spec, intent); err != nil {
		return nil, err
	}
	if err := projectUseCaseAccess(spec, intent); err != nil {
		return nil, err
	}
	DropBindingRejectedFields(spec)
	if err := RequireCanonicalV2(spec); err != nil {
		return nil, fmt.Errorf("specv2: projected spec: %w", err)
	}

	if purpose := strings.ToLower(strings.TrimSpace(intent.Server.Purpose)); purpose != "" {
		// No v2 catalog capability maps a dedicated-purpose server yet
		// (backup topologies are contract-only in StackKits); fail closed
		// into intent instead of inventing spec state.
		result.UnmappedPurpose = purpose
	}

	return result, nil
}

// A build-time template address is not customer intent, so a new deployment
// never inherits the seed's base: the release authors Cloud and Modern seeds
// with a placeholder because their init requires a domain. Resolve the address
// before authoring workloads so their routes use the same domain as the core.
// Joining an existing deployment preserves its already-owned address.
func projectFoundDomain(spec map[string]any, intent WizardIntent) error {
	if intent.KitAssignment.Mode != KitAssignmentFound {
		return nil
	}
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	if domain == nil {
		return fmt.Errorf("specv2: kit seed has no network domain")
	}
	requested := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(intent.DomainBase)), ".")
	if intent.KitAssignment.KitSlug == KitSlugCloud && strings.TrimSpace(intent.Server.Transport) == TransportKombifyCloud {
		if requested != "" && requested != "kombify.me" {
			return fmt.Errorf("specv2: new managed Cloud deployments require platform addressing")
		}
		domain["base"] = "kombify.me"
		return projectFoundDomainConsumers(spec, intent.KitAssignment.KitSlug, "kombify.me")
	}
	if zone := strings.TrimSpace(intent.InstallZone); zone != "" {
		// The registered install zone is the identity origin of a home reached
		// from outside without an own domain; it never replaces a given domain.
		if !RequiresInstallZone(intent) || !IsInstallZone(zone) {
			return fmt.Errorf("specv2: a kombify.me install zone applies only to a home that is reached from outside and has no domain")
		}
		requested = zone
		// The home's own tunnel serves its applications away from home as well.
		if !intent.PlatformHeldZone {
			enableCapability(spec, privateRemoteAccess)
			if intent.KitAssignment.KitSlug == KitSlugModern {
				openSeedRoutesAwayFromHome(spec)
			}
		}
	}
	localAccess := intent.Access.IsLocalOnly()
	if err := ApplySeedDeploymentDomain(spec, intent.KitAssignment.KitSlug, requested, localAccess); err != nil {
		return err
	}
	effectiveBase, _ := domain["base"].(string)
	isLocalDomain := strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(effectiveBase), "."), "lab.home")
	if !localAccess && !isLocalDomain && intent.KitAssignment.KitSlug == KitSlugBasement && spec["dataProfile"] != "full-local" {
		if placement, ok := spec["placement"].(map[string]any); ok && placement["mode"] == "local-only" {
			delete(spec, "placement")
		}
		if access, ok := spec["access"].(map[string]any); ok {
			if homePrivate, ok := access["home-private"].(map[string]any); ok &&
				homePrivate["privilege"] == "user" && homePrivate["exposure"] == "local-only" {
				homePrivate["exposure"] = "remote-private"
				homePrivate["authentication"] = "human+device"
				homePrivate["enrolledDeviceRequired"] = true
			}
		}
	}
	return nil
}

// openSeedRoutesAwayFromHome opens the applications a Modern seed brings along
// (Photos) where their access policy already allows it. The seed keeps them at
// home because it has no tunnel; applications added later follow the same rule.
func openSeedRoutesAwayFromHome(spec map[string]any) {
	routes, _ := spec["routes"].(map[string]any)
	policies, _ := spec["access"].(map[string]any)
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		ref, _ := route["accessPolicyRef"].(string)
		policy, _ := policies[ref].(map[string]any)
		if route["exposure"] == "local" && policy["exposure"] == AccessModeRemotePrivate {
			route["exposure"] = AccessModeRemotePrivate
		}
	}
}

// ApplySeedDeploymentDomain gives a spec materialized from a kit seed its
// deployment address and rewrites the seed endpoints derived from it. It
// never keeps the seed's template address: without a domain only a local
// Basement gets its canonical LAN domain, and every other spec is refused.
func ApplySeedDeploymentDomain(spec map[string]any, kitSlug, domainBase string, localAccess bool) error {
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	if domain == nil {
		return fmt.Errorf("specv2: kit seed has no network domain")
	}
	requested := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(domainBase)), ".")
	if reservedDomain(requested) {
		return fmt.Errorf("specv2: choose a usable domain; .invalid addresses cannot serve an installed StackKit")
	}
	if requested == "" {
		if kitSlug != KitSlugBasement || !localAccess {
			return fmt.Errorf("specv2: remote access is the default and requires a domain or kombify.me install zone before creating this StackKit (choose access.mode=%q explicitly for local-only lab.home)", AccessModeLocal)
		}
		// StackKits Basement's canonical LAN domain (stackfile.cue), the
		// local-only identity origin. Its internal TLS and LAN DNS owners
		// implement this path.
		requested = "lab.home"
	}
	domain["base"] = requested
	return projectFoundDomainConsumers(spec, kitSlug, requested)
}

// These concrete seed endpoints cannot be re-evaluated by CUE after authoring.
// Mirror the pinned release's initial domain projection, only for new stacks.
func projectFoundDomainConsumers(spec map[string]any, kitSlug, domainBase string) error {
	switch kitSlug {
	case KitSlugCloud:
		routes, ok := spec["routes"].(map[string]any)
		if !ok || len(routes) == 0 {
			return fmt.Errorf("specv2: Cloud seed has no service routes")
		}
		for id, raw := range routes {
			route, ok := raw.(map[string]any)
			if !ok || route == nil {
				return fmt.Errorf("specv2: Cloud route %s is not an object", id)
			}
			if route["exposure"] != "public" {
				continue
			}
			service, _ := route["serviceRef"].(string)
			if strings.TrimSpace(service) == "" {
				return fmt.Errorf("specv2: Cloud route %s has no service reference", id)
			}
			route["host"] = service + "." + domainBase
		}
	case KitSlugModern:
		// A seed may carry no publication. Each publication it carries is
		// served under its service name and must be one of its workloads.
		bridge, _ := spec["bridge"].(map[string]any)
		if bridge == nil {
			return fmt.Errorf("specv2: Modern seed has no bridge")
		}
		publications, isList := bridge["publications"].([]any)
		if bridge["publications"] != nil && !isList {
			return fmt.Errorf("specv2: Modern seed bridge publications are not a list")
		}
		workloads, _ := spec["workloads"].(map[string]any)
		for index, raw := range publications {
			publication, _ := raw.(map[string]any)
			if publication == nil {
				return fmt.Errorf("specv2: Modern seed publication %d is not an object", index)
			}
			service, _ := publication["serviceRef"].(string)
			if strings.TrimSpace(service) == "" || workloads[service] == nil {
				return fmt.Errorf("specv2: Modern seed publication %d does not publish a selected workload", index)
			}
			publication["host"] = service + "." + domainBase
		}
		if routes, ok := spec["routes"].(map[string]any); ok {
			for id, raw := range routes {
				route, ok := raw.(map[string]any)
				if !ok || route == nil {
					return fmt.Errorf("specv2: Modern route %s is not an object", id)
				}
				service, _ := route["serviceRef"].(string)
				if strings.TrimSpace(service) == "" {
					return fmt.Errorf("specv2: Modern route %s has no service reference", id)
				}
				route["host"] = service + "." + domainBase
			}
		}
	}
	return nil
}

// installZonePattern is one DNS label directly below kombify.me, the shape of
// an install zone kombify.me registers for a stack's base (D-72).
var installZonePattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.kombify\.me$`)

// InstallZonePreview stands in for the install zone in a side-effect free
// preview: the reserved kombify.me label "sh" that no stack is ever given, so
// a preview never shows an address that someone could hold.
const InstallZonePreview = "sh.kombify.me"

// IsInstallZone reports whether domain is a kombify.me install zone,
// <base>.kombify.me with a single base label.
func IsInstallZone(domain string) bool {
	return installZonePattern.MatchString(domain)
}

func reservedDomain(domain string) bool {
	return domain == "invalid" || strings.HasSuffix(domain, ".invalid")
}

func applyJoinOrFoundGoals(ctx context.Context, p *ReleaseProjector, spec map[string]any, intent WizardIntent, result *Projection) error {
	if p == nil || p.author == nil {
		return fmt.Errorf("specv2: selected goals require pinned release authoring")
	}
	kit, _ := spec["kit"].(map[string]any)
	kitSlug, _ := kit["slug"].(string)
	network, _ := spec["network"].(map[string]any)
	domain, _ := network["domain"].(map[string]any)
	domainBase, _ := domain["base"].(string)
	apiVersion, _ := spec["apiVersion"].(string)
	selection := GoalSelection{Goals: intent.Goals, WorkloadSites: intent.WorkloadSites, CloudDataConsent: intent.CloudDataConsent}
	if p.catalog == nil && len(intent.PlatformServices) > 0 {
		return fmt.Errorf("platform services require a pinned release catalog")
	}
	var releaseCatalog *stackkitrelease.UseCaseCatalog
	if p.catalog != nil {
		catalog, err := p.catalog()
		if err != nil {
			return fmt.Errorf("specv2: read the release use-case catalog for the selected settings: %w", err)
		}
		releaseCatalog = &catalog
		if selection, err = goalSelectionFromIntent(intent, catalog); err != nil {
			return err
		}
		if err := requireNoAlternativeReplacement(spec, selection); err != nil {
			return err
		}
		if dedicated := selection.Dedicated; dedicated != nil {
			if kitSlug != KitSlugCloud || intent.KitAssignment.Mode != KitAssignmentFound {
				return fmt.Errorf("specv2: create a separate Cloud Kit on a dedicated node with a fixed public IPv4 for %s", dedicated.Workload)
			}
			if owned, _ := spec["workloads"].(map[string]any); owned[dedicated.Workload] != nil {
				return fmt.Errorf("specv2: %s already has a node. Use relocation to move it", dedicated.Workload)
			}
		}
		selection.ExistingPlatforms = installedPlatformContext(spec, catalog, result.NodeID)
	}
	selection.PrivateRemoteAccess = enablesCapability(spec, privateRemoteAccess)
	authored, err := p.author.AuthorGoals(
		ctx,
		strings.TrimSpace(kitSlug),
		contractID(intent.Name),
		strings.TrimSpace(domainBase),
		apiVersion,
		selection,
	)
	if err != nil {
		return fmt.Errorf("specv2: the selected installation needs release authoring: %w", err)
	}
	if intent.RunKind == RunKindFirstRun && releaseCatalog != nil {
		if err := projectInitialPlatformTLS(spec, authored, *releaseCatalog); err != nil {
			return err
		}
	}
	if err := proposeSmartHomeSelection(spec, intent, &authored, releaseCatalog); err != nil {
		return err
	}
	if releaseCatalog != nil {
		proposePrivateAISettings(intent, *releaseCatalog, &authored)
	}
	// A new named Basement does not inherit lab.home's local-only placement.
	// Only the release-authorized reach choice can remove that seed default.
	for id, value := range intent.PlatformServices {
		option, _ := releaseCatalog.PlatformOption(kitSlug, id, value)
		if option.WorkloadRef != "" {
			if w, ok := authored.Workloads[option.WorkloadRef].(map[string]any); !ok || w["alternative"] != value {
				return fmt.Errorf("platform workload %q is unavailable in this release", option.WorkloadRef)
			}
			continue
		}
		if authored.PlatformServices[id] != value {
			return fmt.Errorf("pinned CLI omitted platform service %q", id)
		}
		if option.Activation == "reach" && kitSlug == KitSlugBasement && intent.KitAssignment.Mode == KitAssignmentFound && spec["dataProfile"] != "full-local" {
			placement, _ := spec["placement"].(map[string]any)
			if len(placement) == 3 && placement["mode"] == "local-only" && placement["coupling"] == "cloudless" && placement["exposure"] == "private" {
				delete(spec, "placement")
			}
		}
	}
	if len(authored.PlatformServices) > 0 {
		spec["platformServices"] = authored.PlatformServices
	}
	dataRefs, err := applyAuthoredWorkloads(spec, authored, consentedCloudWorkloads(intent))
	if err != nil {
		return err
	}
	if len(dataRefs) > 0 {
		result.DataBindingRefs = dataRefs
	}
	if dedicated := selection.Dedicated; dedicated != nil {
		if err := ApplyLayoutNodeRefs(spec, map[string]string{dedicated.Workload: result.NodeID}); err != nil {
			return err
		}
	}
	if releaseCatalog != nil {
		if err := requireExclusivePlacement(spec, *releaseCatalog); err != nil {
			return err
		}
	}
	if err := projectWorkloadBootstrapLevels(spec, intent, authored); err != nil {
		return err
	}
	result.UnmappedGoals = appendUnmappedGoals(result.UnmappedGoals, authored.UnmappedGoals)
	return nil
}

// projectInitialPlatformTLS retains the new platform init's release-owned TLS
// minimum. Existing installations and application-only additions keep their TLS.
func projectInitialPlatformTLS(spec map[string]any, authored GoalAuthoring, catalog stackkitrelease.UseCaseCatalog) error {
	if authored.TLSMinVersion == "" {
		return nil
	}
	if authored.TLSMinVersion != "TLS1.2" && authored.TLSMinVersion != "TLS1.3" {
		return fmt.Errorf("specv2: release authored an invalid platform TLS minimum")
	}
	owned, _ := spec["workloads"].(map[string]any)
	for _, useCase := range catalog.UseCases {
		if _, exists := owned[useCase.ID]; exists {
			continue
		}
		entry, _ := authored.Workloads[useCase.ID].(map[string]any)
		for _, alternative := range useCase.Alternatives {
			if entry["alternative"] != alternative.ID || alternative.ProvidesRuntimeAdapterRef == "" {
				continue
			}
			network, _ := spec["network"].(map[string]any)
			tls, _ := network["tls"].(map[string]any)
			if tls == nil {
				return fmt.Errorf("specv2: new platform seed has no TLS policy")
			}
			if authored.TLSMinVersion == "TLS1.3" {
				tls["minVersion"] = authored.TLSMinVersion
			}
		}
	}
	return nil
}

func appendUnmappedGoals(existing, extra []string) []string {
	out := append([]string(nil), existing...)
	for _, raw := range extra {
		goal := strings.ToLower(strings.TrimSpace(raw))
		if goal != "" && !slices.Contains(out, goal) {
			out = append(out, goal)
		}
	}
	sort.Strings(out)
	return out
}

// StackKitInstanceID returns the explicit StackKits identity projected into a
// validated v2 spec. Callers must not fall back to a Homelab record id.
func StackKitInstanceID(spec map[string]any) string {
	metadata, _ := spec["metadata"].(map[string]any)
	value, _ := metadata["stackId"].(string)
	return strings.TrimSpace(value)
}

// ResolvedStackKitInstanceID mirrors StackKits' v2 resolution rule for
// existing documents: an explicit metadata.stackId wins, while metadata.name
// remains the compatibility identity for specs authored before stackId.
func ResolvedStackKitInstanceID(spec map[string]any) string {
	if explicit := StackKitInstanceID(spec); explicit != "" {
		return explicit
	}
	metadata, _ := spec["metadata"].(map[string]any)
	value, _ := metadata["name"].(string)
	return strings.TrimSpace(value)
}

// applyFoundRoles extends the seed's primary-node roles. Kit seeds own their
// required baseline roles (Basement needs its controller to remain a worker),
// while the wizard may add a more specific role such as storage.
func applyFoundRoles(spec map[string]any, roles []string) (string, error) {
	nodes, err := specNodes(spec)
	if err != nil {
		return "", err
	}
	primary := primaryNode(nodes)
	if primary == nil {
		return "", fmt.Errorf("specv2: seed has no controller node")
	}
	nodeID, _ := primary["id"].(string)
	if len(roles) == 0 {
		return nodeID, nil
	}
	merged := make([]string, 0, len(roles)+2)
	if seedRoles, ok := primary["roles"].([]any); ok {
		for _, raw := range seedRoles {
			if role, ok := raw.(string); ok && !slices.Contains(merged, role) {
				merged = append(merged, role)
			}
		}
	}
	for _, role := range normalizeRoles(roles) {
		if !slices.Contains(merged, role) {
			merged = append(merged, role)
		}
	}
	if !slices.Contains(merged, RoleController) {
		merged = append([]string{RoleController}, merged...)
	}
	primary["roles"] = toAnySlice(merged)
	return nodeID, nil
}

// appendJoinNode adds the run's server as a new node on the existing kit
// deployment. It lands on the site the intent names (a Modern two-site kit
// declares "home" and "cloud"), otherwise on the controller's site.
func appendJoinNode(spec map[string]any, server ServerIntent) (string, error) {
	nodes, err := specNodes(spec)
	if err != nil {
		return "", err
	}
	primary := primaryNode(nodes)
	if primary == nil {
		return "", fmt.Errorf("specv2: existing spec has no controller node")
	}
	siteRef, _ := primary["siteRef"].(string)
	if requested := strings.TrimSpace(server.SiteRef); requested != "" {
		if !specDeclaresSite(spec, requested) {
			return "", fmt.Errorf("specv2: server.site_ref %q is not a site of this kit deployment", requested)
		}
		siteRef = requested
	}

	roles := normalizeRoles(server.Roles)
	if slices.Contains(roles, RoleController) {
		filtered := make([]string, 0, len(roles))
		for _, role := range roles {
			if role != RoleController {
				filtered = append(filtered, role)
			}
		}
		roles = filtered
	}
	if len(roles) == 0 {
		roles = []string{RoleWorker}
	}

	prefix := roles[0]
	nodeID := nextNodeID(nodes, prefix)
	profile := "standard"
	if slices.Contains(roles, RoleStorage) {
		profile = "storage"
	}

	node := map[string]any{
		"id":            nodeID,
		"siteRef":       siteRef,
		"roles":         toAnySlice(roles),
		"failureDomain": "node-" + nodeID,
		"enabled":       true,
		"hardware": map[string]any{
			"arch":    "amd64",
			"profile": profile,
		},
	}
	spec["nodes"] = append(nodes, node)
	return nodeID, nil
}

// specDeclaresSite reports whether the spec's sites list declares the id.
func specDeclaresSite(spec map[string]any, id string) bool {
	sites, _ := spec["sites"].([]any)
	for _, raw := range sites {
		if site, ok := raw.(map[string]any); ok && site["id"] == id {
			return true
		}
	}
	return false
}

// consentedCloudWorkloads are the workloads placed on a Cloud site whose data
// the person consented to keep there.
func consentedCloudWorkloads(intent WizardIntent) map[string]bool {
	out := map[string]bool{}
	for _, id := range intent.CloudDataConsent {
		if _, placed := intent.WorkloadSites[id]; placed {
			out[id] = true
		}
	}
	return out
}

// applyAuthoredWorkloads adds release-authored workload selections that the
// seed does not already carry (a seed-owned entry wins). Secret references stay
// release-owned so the CLI can establish local owner-bound custody at init.
// It returns the data binding refs of each newly authored workload. An
// existing binding wins, except over a consented Cloud workload's binding
// with another primary site: that is refused, never silently kept home.
//
//nolint:gocyclo // One closed merge of workloads, modules, access, data and capabilities (already above the limit before S11).
func applyAuthoredWorkloads(spec map[string]any, authored GoalAuthoring, consentedCloud map[string]bool) (map[string][]string, error) {
	accessIntent := map[string]any{}
	for _, section := range []string{"routes", "access", "data"} {
		if value, found := spec[section]; found {
			accessIntent[section] = deepCopyValue(value)
		}
	}
	workloads, _ := spec["workloads"].(map[string]any)
	workloads, _ = deepCopyValue(workloads).(map[string]any)
	if workloads == nil {
		workloads = map[string]any{}
	}
	modules, _ := spec["modules"].(map[string]any)
	modules, _ = deepCopyValue(modules).(map[string]any)
	if modules == nil {
		modules = map[string]any{}
	}
	ids := make([]string, 0, len(authored.Workloads))
	for id := range authored.Workloads {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	routed := false
	dataRefs := map[string][]string{}
	for _, id := range ids {
		if existing, exists := workloads[id]; exists {
			entry, ok := existing.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("specv2: release-authored seed contains invalid workload %q", id)
			}
			if err := validateSecretCustodyHandles(entry, id); err != nil {
				return nil, err
			}
			continue
		}
		entry, ok := deepCopyValue(authored.Workloads[id]).(map[string]any)
		if !ok || len(entry) == 0 {
			return nil, fmt.Errorf("specv2: pinned StackKits release authored invalid workload %q", id)
		}
		if err := validateSecretCustodyHandles(entry, id); err != nil {
			return nil, err
		}
		for moduleID, profile := range authored.ModuleProfiles[id] {
			if existing, exists := modules[moduleID]; exists && !reflect.DeepEqual(existing, profile) {
				return nil, fmt.Errorf("specv2: authored workload %q conflicts with existing module profile %q", id, moduleID)
			}
			modules[moduleID] = deepCopyValue(profile)
		}
		if err := mergeAuthoredWorkloadAccess(accessIntent, id, authored); err != nil {
			return nil, err
		}
		routed = routed || len(authored.Routes[id]) > 0
		if len(authored.DataBindings[id]) > 0 {
			refs, err := mergeAuthoredDataBindings(accessIntent, authored.DataBindings[id], consentedCloud[id])
			if err != nil {
				return nil, err
			}
			dataRefs[id] = refs
		}
		workloads[id] = entry
	}
	if len(workloads) > 0 {
		spec["workloads"] = workloads
	}
	if len(modules) > 0 {
		spec["modules"] = modules
	}
	for section, value := range accessIntent {
		spec[section] = value
	}
	// StackKits enables a route's capabilities together with the route; a
	// carried route without them does not compile.
	if routed {
		for _, capability := range authored.Capabilities {
			enableCapability(spec, capability)
		}
	}
	return dataRefs, nil
}

// mergeAuthoredDataBindings adds a workload's authored data bindings the
// spec does not carry yet and returns their refs. Existing placement and
// classification remain customer intent, unless they would keep consented
// Cloud data on another site.
func mergeAuthoredDataBindings(accessIntent map[string]any, authored map[string]any, consentedCloud bool) ([]string, error) {
	data, _ := accessIntent["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
		accessIntent["data"] = data
	}
	bindings, _ := data["bindings"].(map[string]any)
	if bindings == nil {
		bindings = map[string]any{}
		data["bindings"] = bindings
	}
	refs := slices.Sorted(maps.Keys(authored))
	for _, ref := range refs {
		existing, owned := bindings[ref]
		if !owned {
			bindings[ref] = deepCopyValue(authored[ref])
			continue
		}
		if consentedCloud && primarySiteRef(existing) != primarySiteRef(authored[ref]) {
			return nil, &CloudDataBindingConflictError{Binding: ref}
		}
	}
	return refs, nil
}

func primarySiteRef(binding any) string {
	entry, _ := binding.(map[string]any)
	site, _ := entry["primarySiteRef"].(string)
	return strings.TrimSpace(site)
}

func mergeAuthoredWorkloadAccess(spec map[string]any, workload string, authored GoalAuthoring) error {
	// Check access before adding routes: StackKits intentionally retains
	// access policies when a workload is removed, so an unreferenced policy
	// left over from a prior removal can be replaced when the workload is
	// added again without conflicting with any active route.
	if entries := authored.AccessPolicies[workload]; len(entries) > 0 {
		owned, _ := spec["access"].(map[string]any)
		if owned == nil {
			owned = map[string]any{}
			spec["access"] = owned
		}
		existingRoutes, _ := spec["routes"].(map[string]any)
		for ref, value := range entries {
			if existing, found := owned[ref]; found && !reflect.DeepEqual(existing, value) && accessPolicyReferencedByRoutes(existingRoutes, ref) {
				return fmt.Errorf("specv2: authored workload %q conflicts with existing access intent %q", workload, ref)
			}
			owned[ref] = deepCopyValue(value)
		}
	}
	if entries := authored.Routes[workload]; len(entries) > 0 {
		owned, _ := spec["routes"].(map[string]any)
		if owned == nil {
			owned = map[string]any{}
			spec["routes"] = owned
		}
		for ref, value := range entries {
			if existing, found := owned[ref]; found && !reflect.DeepEqual(existing, value) {
				return fmt.Errorf("specv2: authored workload %q conflicts with existing routes intent %q", workload, ref)
			}
			owned[ref] = deepCopyValue(value)
		}
	}
	return nil
}

func accessPolicyReferencedByRoutes(routes map[string]any, policyRef string) bool {
	for _, raw := range routes {
		route, _ := raw.(map[string]any)
		if ref, _ := route["accessPolicyRef"].(string); ref == policyRef {
			return true
		}
	}
	return false
}

func validateSecretCustodyHandles(workload map[string]any, workloadID string) error {
	refs, ok := workload["secretRefs"].(map[string]any)
	if !ok {
		return nil
	}
	for key, raw := range refs {
		value, ok := raw.(string)
		releaseHandle := fmt.Sprintf("secret://workloads/%s/%s", workloadID, key)
		if workloadID == "wiki" && key == "registry-auth" {
			releaseHandle = stackkitrelease.RegistryCustodyRef(workloadID)
		}
		if !ok || value != releaseHandle {
			return fmt.Errorf("specv2: pinned StackKits workload %q secret %q has non-canonical custody ref", workloadID, key)
		}
	}
	return nil
}

func specNodes(spec map[string]any) ([]any, error) {
	nodes, ok := spec["nodes"].([]any)
	if !ok || len(nodes) == 0 {
		return nil, fmt.Errorf("specv2: seed has no nodes")
	}
	return nodes, nil
}

// primaryNode returns the first controller-bearing node.
func primaryNode(nodes []any) map[string]any {
	for _, raw := range nodes {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		roles, _ := node["roles"].([]any)
		for _, role := range roles {
			if role == RoleController {
				return node
			}
		}
	}
	return nil
}

// nextNodeID allocates the lowest free "<prefix>-N" id.
func nextNodeID(nodes []any, prefix string) string {
	used := map[string]bool{}
	for _, raw := range nodes {
		if node, ok := raw.(map[string]any); ok {
			if id, ok := node["id"].(string); ok {
				used[id] = true
			}
		}
	}
	for i := 1; ; i++ {
		candidate := fmt.Sprintf("%s-%d", prefix, i)
		if !used[candidate] {
			return candidate
		}
	}
}

func normalizeRoles(roles []string) []string {
	var out []string
	for _, role := range roles {
		normalized := NormalizeRole(role)
		if normalized != "" && !slices.Contains(out, normalized) {
			out = append(out, normalized)
		}
	}
	return out
}

func toAnySlice(values []string) []any {
	out := make([]any, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}
	return out
}

func slugify(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(value)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == ' ' || r == '_' || r == '.':
			b.WriteRune('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	if slug == "" {
		return "stack"
	}
	return slug
}

// contractID shapes a value into the #ContractID pattern ^[a-z][a-z0-9-]*$.
func contractID(value string) string {
	slug := slugify(value)
	if slug[0] >= '0' && slug[0] <= '9' {
		slug = "s-" + slug
	}
	return slug
}

// deepCopyValue clones JSON-shaped data (maps, slices, scalars).
func deepCopyValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, inner := range typed {
			out[key] = deepCopyValue(inner)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, inner := range typed {
			out[i] = deepCopyValue(inner)
		}
		return out
	default:
		return typed
	}
}

var _ Projector = (*ReleaseProjector)(nil)

// privateRemoteAccess is the kit capability of a Basement that is reached
// through its own tunnel: the applications a person uses are then served to
// that person's enrolled devices away from home, everything else stays home.
const privateRemoteAccess = "private-remote-access"

func enablesCapability(spec map[string]any, capability string) bool {
	capabilities, _ := spec["capabilities"].(map[string]any)
	enabled, _ := capabilities["enable"].([]any)
	return slices.Contains(enabled, any(capability))
}

// enableCapability adds one optional kit capability to capabilities.enable,
// keeping the seed's existing selections. The pinned CLI validates the result.
// The list is a set that StackKits keeps sorted; written in any other order, the
// setup a server holds has a spec hash this homelab does not know, and after
// one failed change no further change reaches that server.
func enableCapability(spec map[string]any, capability string) {
	capabilities, _ := spec["capabilities"].(map[string]any)
	if capabilities == nil {
		capabilities = map[string]any{"enable": []any{}, "disable": []any{}}
		spec["capabilities"] = capabilities
	}
	enabled, _ := capabilities["enable"].([]any)
	if !slices.Contains(enabled, any(capability)) {
		enabled = append(slices.Clone(enabled), capability)
	}
	capabilities["enable"] = sortedCapabilities(enabled)
}

func sortedCapabilities(enabled []any) []any {
	enabled = slices.Clone(enabled)
	slices.SortStableFunc(enabled, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	return enabled
}

// WithSortedCapabilities returns the setup with its capabilities in StackKits'
// order, so that a setup saved in another order equals the same setup.
func WithSortedCapabilities(spec map[string]any) map[string]any {
	capabilities, _ := spec["capabilities"].(map[string]any)
	enabled, _ := capabilities["enable"].([]any)
	if len(enabled) < 2 {
		return spec
	}
	out, sorted := maps.Clone(spec), maps.Clone(capabilities)
	sorted["enable"] = sortedCapabilities(enabled)
	out["capabilities"] = sorted
	return out
}

type modernPublicationsKey struct{}

// WithModernPublications marks a projection the owner's modern_homelab_founding
// flag admits Modern publications for. Without it every explicit publication
// is refused, Modern included, exactly as before the flag existed.
func WithModernPublications(ctx context.Context) context.Context {
	return context.WithValue(ctx, modernPublicationsKey{}, true)
}

func modernPublicationsAdmitted(ctx context.Context) bool {
	admitted, _ := ctx.Value(modernPublicationsKey{}).(bool)
	return admitted
}

// Reason codes of a refused Modern Homelab service publication.
const (
	PublicationRefusedServiceID       = "publication_service_id_invalid"
	PublicationRefusedNotSelected     = "publication_service_not_selected"
	PublicationRefusedContractMissing = "publication_contract_missing"
	PublicationRefusedReadOnlyFlow    = "publication_contract_read_only"
)

// PublicationProjectionError refuses one requested service publication with
// its reason code.
type PublicationProjectionError struct {
	ServiceID string
	Code      string
	Reason    string
}

func (e *PublicationProjectionError) Error() string {
	return fmt.Sprintf("specv2: public publication of %q is refused (%s): %s", e.ServiceID, e.Code, e.Reason)
}

// publicationServiceIDPattern is one DNS label: a service id becomes the
// first label of its public host name.
var publicationServiceIDPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// seedKitSlug is the kit a seed or a stored spec names.
func seedKitSlug(seed map[string]any) string {
	kit, _ := seed["kit"].(map[string]any)
	slug, _ := kit["slug"].(string)
	return strings.TrimSpace(slug)
}

// admitModernPublications admits an explicit public publication only where
// the pinned Modern Homelab contract already defines it: the service is a
// DNS label, a selected workload of this stack, and the release's bridge
// carries both its edge publication and an allowed Cloud-to-Home flow with
// ports and methods. Homelab never authors a publication, port or flow; what
// the contract does not provide is refused with a reason code. The admitted
// publication stays exactly as the contract states it (default closed behind
// the owner-device policy).
func admitModernPublications(spec map[string]any, intent WizardIntent) error {
	if len(intent.Access.Publications) == 0 {
		return nil
	}
	if seedKitSlug(spec) != KitSlugModern {
		return fmt.Errorf("specv2: explicit public service publication is unavailable in the pinned StackKits release")
	}
	workloads, _ := spec["workloads"].(map[string]any)
	bridge, _ := spec["bridge"].(map[string]any)
	publications, _ := bridge["publications"].([]any)
	policy, _ := bridge["policy"].(map[string]any)
	flows, _ := policy["allowedFlows"].([]any)
	for _, request := range intent.Access.Publications {
		id := request.ServiceID
		switch {
		case !publicationServiceIDPattern.MatchString(id):
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedServiceID, Reason: "a service id is one lowercase DNS label"}
		case workloads[id] == nil:
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedNotSelected, Reason: "the service is not a selected workload of this stack"}
		case !bridgeDefinesPublication(publications, id) || bridgeFlowMethods(flows, id) == nil:
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedContractMissing,
				Reason: "the pinned Modern Homelab release defines no edge publication with an allowed flow for this service"}
		case !slices.Contains(bridgeFlowMethods(flows, id), "POST"):
			// A read-only flow cannot carry a sign-in or an upload: publishing
			// it would show a page nobody can use.
			return &PublicationProjectionError{ServiceID: id, Code: PublicationRefusedReadOnlyFlow,
				Reason: "the pinned Modern Homelab release admits only read requests for this service, so it could not sign in or upload"}
		}
	}
	return nil
}

func bridgeDefinesPublication(publications []any, serviceID string) bool {
	for _, raw := range publications {
		if publication, ok := raw.(map[string]any); ok && publication["serviceRef"] == serviceID {
			return true
		}
	}
	return false
}

// bridgeFlowMethods returns the methods the contract admits from the Cloud
// edge to the service, nil when no flow with ports and methods exists.
func bridgeFlowMethods(flows []any, serviceID string) []string {
	var methods []string
	for _, raw := range flows {
		flow, ok := raw.(map[string]any)
		if !ok || flow["serviceRef"] != serviceID {
			continue
		}
		ports, _ := flow["ports"].([]any)
		admitted, _ := flow["methods"].([]any)
		if len(ports) == 0 {
			continue
		}
		for _, method := range admitted {
			if name, ok := method.(string); ok && name != "" {
				methods = append(methods, name)
			}
		}
	}
	return methods
}
