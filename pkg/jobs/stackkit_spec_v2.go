package jobs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/pkg/specv2"
	"github.com/kombifyio/homelab/pkg/stackrouting"
	"github.com/kombifyio/homelab/pkg/unifier"
	"gopkg.in/yaml.v3"
)

const (
	// stackKitSpecTemplateEnv points at the canonical v2 StackSpec documents the
	// image authored at build time, one directory per kit.
	stackKitSpecTemplateEnv = "HOMELAB_STACKKIT_SPEC_TEMPLATES"

	// canonicalStackSpecFilename is derived state. It is written next to the
	// persisted handoff rather than over it: the routing overlay, the
	// managed-runtime hydration, and the v1 repair all own stack-spec.yaml and
	// write shapes a canonical document rejects -- a bare network.domain string
	// where v2 has a network.domain.base mapping, legacy top-level ssh and
	// nodes[].ip, and routing_* metadata keys. Deriving a fresh document each
	// rollout also means a later domain change reaches the CLI.
	canonicalStackSpecFilename = "stack-spec.v2.json"

	// payloadKeyStackSpecV2 is the provision-payload / config_json key carrying
	// the wizard-run projection (a full canonical v2 StackSpec). The literal is
	// mirrored by internal/routes/stacks (stackConfigKeySpecV2) — the payload
	// contract between the facade and this handler.
	payloadKeyStackSpecV2 = "stack_spec_v2"

	// projectedStackSpecFilename is the wizard-run projection persisted at
	// provision time beside the v1 handoff. canonicalStackSpecFor prefers it
	// over the build-time template: the projection carries deltas (role
	// overrides, joined nodes, workloads, fleetRef) a template derivation
	// would silently drop.
	projectedStackSpecFilename = "stack-spec.projected.v2.json"
)

// canonicalStackSpecFor returns the path of the canonical v2 StackSpec the
// pinned CLI should execute, deriving it from the persisted handoff when needed.
//
// Homelab hand-authors the handoff in the v1 shape. StackKits 0.8 reads v1
// only through the migration adapter, so every rollout died at generate:
//
//	Error: architecturev2 migration_required: StackSpec v1 is readable only
//	through the migration adapter and cannot enter validate
//
// The migration adapter is not the way out: it still requires a complete
// explicit v2 draft as its input, so it only adds lineage. The canonical
// document is produced by "stackkit init <kit>", which the image runs at build
// time -- init resolves and verifies the published release over the network, so
// running it per rollout would put GitHub in the path of every deploy.
//
// Only the two fields init itself overrides are applied here, metadata.name and
// network.domain.base; everything else stays exactly as StackKits authored it,
// and the pinned CLI's own validate remains the authority.
//
// canonicalStackSpec is the document the pinned CLI executes plus the two facts
// the caller needs about it.
type canonicalStackSpec struct {
	// Path is the document to pass as --spec.
	Path string
	// Derived reports whether it was projected from a legacy handoff rather
	// than already canonical.
	Derived bool
	// OutputRoot is the directory the resolved plan governs. The CLI refuses
	// any other destination -- "architecture v2 --output must resolve to
	// governed ResolvedPlan outputRoot deploy" -- so the caller must generate
	// into this and not into a directory of its own choosing.
	OutputRoot string
	// AdditionalDomains are the custom domains served beside the homelab's
	// primary address (D-2026-12-16-07), carried through address bind so
	// routes.*.addresses are authored against the bound route hosts.
	AdditionalDomains []string
	// RemovedAdditionalDomains are additional domains explicitly detached so
	// rollouts strip their routes.*.addresses entries while preserving
	// unrelated node-local entries (platform-xm4nlw).
	RemovedAdditionalDomains []string
}

// It reports whether the document was derived rather than already canonical.
func canonicalStackSpecFor(stackSpecPath, stackKit, stackName string) (canonicalStackSpec, error) {
	current, err := os.ReadFile(stackSpecPath) // #nosec G304 -- path is validated against the work directory by the caller.
	if err != nil {
		return canonicalStackSpec{}, fmt.Errorf("read StackKits handoff spec: %w", err)
	}
	handoff, err := decodeStackSpecDocument(current)
	if err != nil {
		return canonicalStackSpec{}, err
	}
	additionalDomains := handoffAdditionalDomains(handoff)
	removedAdditionalDomains := handoffRemovedAdditionalDomains(handoff)
	if specv2.RequireCanonicalV2(handoff) == nil {
		outputRoot, rootErr := stackSpecOutputRoot(handoff)
		if rootErr != nil {
			return canonicalStackSpec{}, rootErr
		}
		// A canonical handoff that already names the external roots is the
		// document the CLI runs. Apply them and drop the transport keys, which
		// #StackSpecV2 metadata does not allow. A handoff without the full set
		// stays byte for byte.
		if applyHandoffStoragePlacement(handoff, handoff) {
			derived, writeErr := writeDerivedStackSpec(stackSpecPath, handoff, outputRoot)
			derived.AdditionalDomains = additionalDomains
			derived.RemovedAdditionalDomains = removedAdditionalDomains
			return derived, writeErr
		}
		return canonicalStackSpec{Path: stackSpecPath, OutputRoot: outputRoot, AdditionalDomains: additionalDomains, RemovedAdditionalDomains: removedAdditionalDomains}, nil
	}
	if canonical, ok, projErr := canonicalFromProjected(stackSpecPath, handoff); projErr != nil {
		return canonicalStackSpec{}, projErr
	} else if ok {
		canonical.AdditionalDomains = additionalDomains
		canonical.RemovedAdditionalDomains = removedAdditionalDomains
		return canonical, nil
	}
	if specv2.DeclaresArchitectureV2(handoff) {
		return canonicalStackSpec{}, fmt.Errorf("canonical StackSpec %s is not executable Architecture v2: %w", stackSpecPath, specv2.RequireCanonicalV2(handoff))
	}

	kit := strings.TrimSpace(stackKit)
	if kit == "" {
		return canonicalStackSpec{}, fmt.Errorf("canonical StackSpec authoring requires the target StackKit")
	}
	name := firstNonEmpty(
		strings.TrimSpace(stringFromInterface(mapFromInterface(handoff["metadata"])["name"])),
		strings.TrimSpace(stringFromInterface(handoff["name"])),
		strings.TrimSpace(stackName),
	)
	if name == "" {
		return canonicalStackSpec{}, fmt.Errorf("canonical StackSpec authoring requires the stack name")
	}
	domain, err := stackSpecDomainBase(handoff)
	if err != nil {
		return canonicalStackSpec{}, err
	}

	template, err := readStackKitSpecTemplate(kit)
	if err != nil {
		return canonicalStackSpec{}, err
	}
	template["metadata"] = map[string]interface{}{"name": name}
	network := mapFromInterface(template["network"])
	if len(network) == 0 {
		return canonicalStackSpec{}, fmt.Errorf("canonical %s StackSpec template has no network intent", kit)
	}
	networkDomain := mapFromInterface(network["domain"])
	if len(networkDomain) == 0 {
		return canonicalStackSpec{}, fmt.Errorf("canonical %s StackSpec template has no network domain", kit)
	}
	networkDomain["base"] = domain
	network["domain"] = networkDomain
	template["network"] = network

	// The canonical document is deterministic JSON, and the CLI reads it as
	// YAML. Encoding it as JSON keeps the bytes closest to what init wrote.
	stackrouting.ReconcileAdditionalDomainsInCanonicalV2(template, additionalDomains, removedAdditionalDomains)
	applyFirstPartyTelemetryToStackSpec(template)
	applyHandoffStoragePlacement(template, handoff)

	outputRoot, err := stackSpecOutputRoot(template)
	if err != nil {
		return canonicalStackSpec{}, err
	}

	next, err := json.Marshal(template)
	if err != nil {
		return canonicalStackSpec{}, fmt.Errorf("serialize canonical StackSpec: %w", err)
	}
	canonicalPath := filepath.Join(filepath.Dir(stackSpecPath), canonicalStackSpecFilename)
	if err := os.WriteFile(canonicalPath, next, 0o600); err != nil {
		return canonicalStackSpec{}, fmt.Errorf("persist canonical StackSpec: %w", err)
	}
	return canonicalStackSpec{Path: canonicalPath, Derived: true, OutputRoot: outputRoot, AdditionalDomains: additionalDomains, RemovedAdditionalDomains: removedAdditionalDomains}, nil
}

// applyHandoffStoragePlacement copies a recorded external placement onto the
// StackSpec the pinned CLI executes. A handoff without the full safe set of
// roots leaves the document untouched. Transport keys are removed from the
// document metadata so they are not submitted as #StackSpecV2 metadata.
func applyHandoffStoragePlacement(document, handoff map[string]interface{}) bool {
	if document == nil || handoff == nil {
		return false
	}
	metadata := map[string]string{}
	for key, value := range mapFromInterface(handoff["metadata"]) {
		if text := stringFromInterface(value); text != "" {
			metadata[key] = text
		}
	}
	if unifier.StoragePlacementFromMetadata(metadata) == nil {
		return false
	}
	unifier.ApplyStackSpecStorage(document, unifier.StoragePlacementFromMetadata(metadata))
	stripStoragePlacementMetadata(document)
	return true
}

func stripStoragePlacementMetadata(document map[string]interface{}) {
	metadata := mapFromInterface(document["metadata"])
	if len(metadata) == 0 {
		return
	}
	for _, key := range []string{
		"storage_external_mount",
		"storage_data_root",
		"storage_backup_root",
		"storage_stacks_root",
		"storage_media_root",
		"storage_container_data_root",
	} {
		delete(metadata, key)
	}
	document["metadata"] = metadata
}

func writeDerivedStackSpec(stackSpecPath string, document map[string]interface{}, outputRoot string) (canonicalStackSpec, error) {
	next, err := json.Marshal(document)
	if err != nil {
		return canonicalStackSpec{}, fmt.Errorf("serialize canonical StackSpec: %w", err)
	}
	canonicalPath := filepath.Join(filepath.Dir(stackSpecPath), canonicalStackSpecFilename)
	if err := os.WriteFile(canonicalPath, next, 0o600); err != nil {
		return canonicalStackSpec{}, fmt.Errorf("persist canonical StackSpec: %w", err)
	}
	return canonicalStackSpec{Path: canonicalPath, Derived: true, OutputRoot: outputRoot}, nil
}

// documentWithPayloadStorage applies external roots from the provision payload
// onto a copy of the Architecture v2 document. The caller's document stays
// unchanged. Without the full safe set, the original document is returned.
func documentWithPayloadStorage(document, payload map[string]interface{}) (map[string]interface{}, error) {
	if document == nil || payload == nil || unifier.StoragePlacementFromMetadata(storageMetadata(payload)) == nil {
		return document, nil
	}
	raw, err := json.Marshal(document)
	if err != nil {
		return nil, fmt.Errorf("copy StackSpec before external placement: %w", err)
	}
	var clone map[string]interface{}
	if err := json.Unmarshal(raw, &clone); err != nil {
		return nil, fmt.Errorf("copy StackSpec before external placement: %w", err)
	}
	applyHandoffStoragePlacement(clone, payload)
	return clone, nil
}

func storageMetadata(payload map[string]interface{}) map[string]string {
	metadata := map[string]string{}
	for key, value := range mapFromInterface(payload["metadata"]) {
		if text := stringFromInterface(value); text != "" {
			metadata[key] = text
		}
	}
	return metadata
}

// canonicalFromProjected derives the canonical document from the wizard-run
// projection persisted at provision time, when one exists. Only the routing
// domain is refreshed from the live handoff chain (same rule as the template
// derivation, so a later domain change reaches the CLI); every projection
// delta — role overrides, joined nodes, workloads, fleetRef — stays exactly
// as the facade validated it. A missing projection falls back to the
// template path; a corrupt one fails the rollout instead of silently losing
// the projection.
func canonicalFromProjected(stackSpecPath string, handoff map[string]interface{}) (canonicalStackSpec, bool, error) {
	projectedPath := filepath.Join(filepath.Dir(stackSpecPath), projectedStackSpecFilename)
	data, err := os.ReadFile(projectedPath) // #nosec G304 -- sibling of the caller-validated handoff path.
	if err != nil {
		if os.IsNotExist(err) {
			return canonicalStackSpec{}, false, nil
		}
		return canonicalStackSpec{}, false, fmt.Errorf("read projected StackSpec: %w", err)
	}
	projected, err := decodeStackSpecDocument(data)
	if err != nil {
		return canonicalStackSpec{}, false, fmt.Errorf("projected StackSpec: %w", err)
	}
	if err := specv2.RequireCanonicalV2(projected); err != nil {
		return canonicalStackSpec{}, false, fmt.Errorf("projected StackSpec: %w", err)
	}
	// Best effort: the wizard handoff usually resolves no domain of its own;
	// the projection then keeps the domain it was validated with.
	if domain, domainErr := stackSpecDomainBase(handoff); domainErr == nil && strings.TrimSpace(domain) != "" {
		network := mapFromInterface(projected["network"])
		networkDomain := mapFromInterface(network["domain"])
		// A canonical repair retains its already registered installation zone.
		// The legacy cloud handoff's generic kombify.me default is not a request
		// to replace that binding; generation verifies exact registry custody.
		boundZone := strings.HasSuffix(stringFromInterface(networkDomain["base"]), "."+addressModeKombifyMeDomain) && domain == addressModeKombifyMeDomain
		if len(network) > 0 && len(networkDomain) > 0 && !boundZone {
			networkDomain["base"] = domain
			network["domain"] = networkDomain
			projected["network"] = network
		}
	}
	stackrouting.ReconcileAdditionalDomainsInCanonicalV2(projected, handoffAdditionalDomains(handoff), handoffRemovedAdditionalDomains(handoff))
	applyFirstPartyTelemetryToStackSpec(projected)
	applyHandoffStoragePlacement(projected, handoff)

	outputRoot, err := stackSpecOutputRoot(projected)
	if err != nil {
		return canonicalStackSpec{}, false, err
	}
	next, err := json.Marshal(projected)
	if err != nil {
		return canonicalStackSpec{}, false, fmt.Errorf("serialize canonical StackSpec: %w", err)
	}
	canonicalPath := filepath.Join(filepath.Dir(stackSpecPath), canonicalStackSpecFilename)
	if err := os.WriteFile(canonicalPath, next, 0o600); err != nil {
		return canonicalStackSpec{}, false, fmt.Errorf("persist canonical StackSpec: %w", err)
	}
	return canonicalStackSpec{Path: canonicalPath, Derived: true, OutputRoot: outputRoot}, true, nil
}

func handoffAdditionalDomains(handoff map[string]interface{}) []string {
	if handoff == nil {
		return nil
	}
	metadata := mapFromInterface(handoff["metadata"])
	return splitMetadataList(stringFromInterface(metadata[stackrouting.MetadataKeyAdditionalDomains]))
}

func handoffRemovedAdditionalDomains(handoff map[string]interface{}) []string {
	if handoff == nil {
		return nil
	}
	metadata := mapFromInterface(handoff["metadata"])
	return splitMetadataList(stringFromInterface(metadata[stackrouting.MetadataKeyRemovedAdditionalDomains]))
}

// persistProjectedStackSpec persists the wizard-run projection carried in the
// provision payload (spec[stack_spec_v2]) beside the v1 handoff. It is the
// disk copy canonicalFromProjected executes; the durable authority stays in
// the control plane's config_json, re-materialized by every provision run.
func persistProjectedStackSpec(persister *unifier.SpecPersister, specData interface{}) (string, error) {
	dataMap, ok := specData.(map[string]interface{})
	if !ok {
		return "", nil
	}
	path := filepath.Join(filepath.Dir(persister.GetStackSpecPath()), projectedStackSpecFilename)
	projected := mapFromInterface(dataMap[payloadKeyStackSpecV2])
	if len(projected) == 0 {
		// A provision without a projection (e.g. an explicit body spec)
		// retires any stale sibling — the projection must always mirror the
		// LATEST provision payload, never override a newer explicit spec.
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return "", fmt.Errorf("remove stale projected StackSpec: %w", err)
		}
		return "", nil
	}
	document, err := documentWithPayloadStorage(projected, dataMap)
	if err != nil {
		return "", err
	}
	if err := specv2.RequireCanonicalV2(document); err != nil {
		return "", fmt.Errorf("payload %s: %w", payloadKeyStackSpecV2, err)
	}
	next, err := json.Marshal(document)
	if err != nil {
		return "", fmt.Errorf("serialize projected StackSpec: %w", err)
	}
	if err := os.WriteFile(path, next, 0o600); err != nil {
		return "", fmt.Errorf("persist projected StackSpec: %w", err)
	}
	return path, nil
}

// stackSpecOutputRoot reads the destination the resolved plan governs.
//
// Homelab used to generate into its own tofu/ directory, and the CLI refused
// it outright: "architecture v2 --output must resolve to governed ResolvedPlan
// outputRoot deploy". The destination is the plan's to decide, so it is read
// rather than assumed, and a value that is not a single relative segment is
// rejected instead of being turned into a path traversal.
func stackSpecOutputRoot(document map[string]interface{}) (string, error) {
	root := strings.TrimSpace(stringFromInterface(mapFromInterface(document["generation"])["outputRoot"]))
	if root == "" {
		return "", fmt.Errorf("canonical StackSpec has no generation.outputRoot")
	}
	if root != filepath.Base(filepath.Clean(root)) || root == "." || root == ".." || filepath.IsAbs(root) {
		return "", fmt.Errorf("canonical StackSpec generation.outputRoot %q is not a single relative directory", root)
	}
	return root, nil
}

// stackSpecDomainBase resolves the routing domain for the handoff.
//
// This mirrors stackKitNetworkToKombinationNetwork, which is how the rest of
// Homelab already reads a domain out of the same document: an explicit
// domain, then network.domain, then a network mode that is really a domain,
// then kombify.me for a cloud-context stack in that address mode. metadata
// .domain is checked too because the routing overlay writes a custom domain
// there. Guessing outside that chain would silently generate routes for the
// wrong host, so an unresolvable domain fails closed and names what it saw.
func stackSpecDomainBase(handoff map[string]interface{}) (string, error) {
	network := mapFromInterface(handoff["network"])
	metadata := mapFromInterface(handoff["metadata"])
	for _, candidate := range []string{
		stringFromInterface(handoff["domain"]),
		stringFromInterface(network["domain"]),
		stringFromInterface(mapFromInterface(network["domain"])["base"]),
		stringFromInterface(metadata["domain"]),
	} {
		if trimmed := strings.TrimSpace(candidate); trimmed != "" {
			return trimmed, nil
		}
	}
	if mode := strings.TrimSpace(stringFromInterface(network["mode"])); networkModeAsLegacyDomain(mode) {
		return mode, nil
	}
	addressMode := strings.TrimSpace(firstNonEmpty(
		stringFromInterface(metadata[metadataKeyAddressMode]),
		stringFromInterface(metadata[metadataKeyRequestedAddressMode]),
	))
	if strings.EqualFold(addressMode, addressModeKombifyMe) &&
		strings.EqualFold(strings.TrimSpace(stringFromInterface(handoff["context"])), "cloud") {
		return addressModeKombifyMeDomain, nil
	}
	// A managed cloud runtime has no operator-chosen domain: the platform
	// assigns the address. The live demo stack's handoff carries no network
	// block at all -- "document keys: metadata,mode,name,nodes,services,ssh,
	// stackkit" -- so nothing above can resolve, yet the rollout is exactly the
	// class the UI already renders under kombify.me. stackKitSpecUsesManagedRuntime
	// is the product's own predicate for that class, so it decides here too
	// rather than a second, divergent rule.
	if stackKitSpecUsesManagedRuntime(handoff) {
		return addressModeKombifyMeDomain, nil
	}
	return "", fmt.Errorf(
		"canonical StackSpec authoring requires a routing domain; the handoff resolves none from domain, network.domain, network.mode, metadata.domain, or a cloud-context %s address mode (document keys: %s; metadata keys: %s)",
		addressModeKombifyMe,
		strings.Join(sortedKeys(handoff), ","),
		strings.Join(sortedKeys(metadata), ","),
	)
}

// sortedKeys names what a rejected handoff actually carried. Only key names are
// reported: the values can hold operator identity and routing provenance.
func sortedKeys(document map[string]interface{}) []string {
	names := make([]string, 0, len(document))
	for name := range document {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// stackKitTemplateSlugPattern is the shape of a kit slug used as a template
// directory name: lower-case alphanumerics and hyphens, no dot, no separator.
// The kit can arrive from the request spec, so it is checked before it is a
// path element.
var stackKitTemplateSlugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func readStackKitSpecTemplate(kit string) (map[string]interface{}, error) {
	if !stackKitTemplateSlugPattern.MatchString(kit) {
		return nil, fmt.Errorf("canonical StackSpec authoring requires a kit slug of lower-case letters, digits and hyphens")
	}
	root := strings.TrimSpace(os.Getenv(stackKitSpecTemplateEnv))
	if root == "" {
		return nil, fmt.Errorf("canonical StackSpec authoring requires %s", stackKitSpecTemplateEnv)
	}
	path := filepath.Join(filepath.Clean(root), kit, "stack-spec.yaml")
	data, err := os.ReadFile(path) // #nosec G304 G703 -- root comes from the image environment and kit passed stackKitTemplateSlugPattern above (no dot, no separator), so the join stays one directory below root.
	if err != nil {
		return nil, fmt.Errorf("read canonical %s StackSpec template: %w", kit, err)
	}
	template, err := decodeStackSpecDocument(data)
	if err != nil {
		return nil, fmt.Errorf("canonical %s StackSpec template: %w", kit, err)
	}
	if err := specv2.RequireCanonicalV2(template); err != nil {
		return nil, fmt.Errorf("canonical %s StackSpec template: %w", kit, err)
	}
	if got := strings.TrimSpace(stringFromInterface(mapFromInterface(template["kit"])["slug"])); got != kit {
		return nil, fmt.Errorf("canonical StackSpec template under %s declares kit %q", kit, got)
	}
	specv2.DropTemplateSignInKey(template)
	return template, nil
}

func decodeStackSpecDocument(data []byte) (map[string]interface{}, error) {
	var document map[string]interface{}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return nil, fmt.Errorf("parse StackSpec document: %w", err)
	}
	if document == nil {
		return nil, fmt.Errorf("StackSpec document is empty")
	}
	return document, nil
}
