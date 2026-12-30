package specv2

import (
	"context"
	"fmt"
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
	applyHomeRegion(spec, intent)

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
