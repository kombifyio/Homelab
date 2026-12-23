package specv2

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

// workloadContractID is the StackSpec #ContractID shape of a workload or site.
var workloadContractID = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

const siteKindCloud = "cloud"

var (
	// ErrCloudPlacementReleaseRequired refuses a Cloud placement or a cloud
	// data consent while the pinned StackKits release has no
	// --workload-site/--cloud-data (below MinCloudPlacementRelease).
	ErrCloudPlacementReleaseRequired = errors.New("modern_cloud_placement_release_required")
	// ErrLayoutInapplicable reports an accepted layout that names a node or a
	// site the spec does not declare.
	ErrLayoutInapplicable = errors.New("layout_recommendation_inapplicable")
	// ErrLayoutSitesChanged reports an authored workload whose site differs
	// from the site of the node the accepted layout places it on.
	ErrLayoutSitesChanged = errors.New("layout_recommendation_sites_changed")
)

// CloudDataConsentRequiredError is StackKits authoring's refusal of a
// data-holding workload on a Cloud site without the person's consent.
type CloudDataConsentRequiredError struct{ Workload string }

func (e *CloudDataConsentRequiredError) Error() string {
	return "cloud_data_consent_required: " + e.Workload
}

// CloudDataBindingConflictError refuses a consented Cloud workload whose
// authored data binding already exists with another primary site: keeping the
// existing binding would leave the data where the person was told it moves.
type CloudDataBindingConflictError struct{ Binding string }

func (e *CloudDataBindingConflictError) Error() string {
	return "cloud_data_binding_conflict: " + e.Binding
}

var cloudDataConsentRequired = regexp.MustCompile(`cloud_data_consent_required: ([a-z][a-z0-9-]*)`)

// cloudDataConsentRefusal recognizes StackKits' consent refusal in the
// authoring output.
func cloudDataConsentRefusal(output []byte) error {
	if match := cloudDataConsentRequired.FindSubmatch(output); match != nil {
		return &CloudDataConsentRequiredError{Workload: string(match[1])}
	}
	return nil
}

// cloudPlacementArgs renders the selection's Cloud sites and consent as
// `--workload-site id=site` (sorted by workload) and `--cloud-data id`
// (sorted). Both need a release that has the flags; every value is a closed
// contract ID.
func (selection GoalSelection) cloudPlacementArgs(releaseVersion string) ([]string, error) {
	if len(selection.WorkloadSites) == 0 && len(selection.CloudDataConsent) == 0 {
		return nil, nil
	}
	if !stackkitcommand.ReleaseAtLeast(releaseVersion, stackkitcommand.MinCloudPlacementRelease) {
		return nil, ErrCloudPlacementReleaseRequired
	}
	var args []string
	for _, id := range slices.Sorted(maps.Keys(selection.WorkloadSites)) {
		site := selection.WorkloadSites[id]
		if !workloadContractID.MatchString(id) || !workloadContractID.MatchString(site) {
			return nil, fmt.Errorf("specv2: invalid workload site %q=%q", id, site)
		}
		args = append(args, "--workload-site", id+"="+site)
	}
	for _, id := range slices.Sorted(slices.Values(selection.CloudDataConsent)) {
		if !workloadContractID.MatchString(id) {
			return nil, fmt.Errorf("specv2: invalid cloud data consent %q", id)
		}
		if selection.WorkloadSites[id] == "" {
			// Consent is only ever for a workload this run places on a site.
			return nil, fmt.Errorf("specv2: cloud data consent %q has no workload site", id)
		}
		args = append(args, "--cloud-data", id)
	}
	return args, nil
}

// LayoutWorkloadSites returns the Cloud site of every assigned workload
// (workload -> spec node ref) that a Modern Homelab layout places on a Cloud
// site. Home placements are not listed: StackKits defaults them to Home's
// site. Basement Kit and Cloud Kit place nothing explicitly (Cloud Kit's only
// site is its data authority), so their layouts never carry a site. Any other
// kit with an assignment on a Cloud site is refused.
func LayoutWorkloadSites(spec map[string]any, assignments map[string]string) (map[string]string, error) {
	kinds, nodeSites, err := layoutSiteFacts(spec)
	if err != nil {
		return nil, err
	}
	kit := seedKitSlug(spec)
	sites := map[string]string{}
	for _, workload := range slices.Sorted(maps.Keys(assignments)) {
		site, kind, err := assignedSite(kinds, nodeSites, workload, assignments[workload])
		if err != nil {
			return nil, err
		}
		if kind != siteKindCloud {
			continue
		}
		switch kit {
		case KitSlugModern:
			sites[workload] = site
		case KitSlugCloud:
			// The Cloud Kit's single site is its default data authority.
		default:
			return nil, fmt.Errorf("specv2: %s cannot place %s on Cloud site %q", kit, workload, site)
		}
	}
	return sites, nil
}

// LayoutSpec is the spec a run's accepted layout is checked against before
// authoring: the seed, and for a join run the seed with the node the run
// adds, declared on its site exactly as the projection declares it.
func LayoutSpec(seed map[string]any, intent WizardIntent) (map[string]any, error) {
	if intent.KitAssignment.Mode != KitAssignmentJoin {
		return seed, nil
	}
	spec, ok := deepCopyValue(seed).(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: the deployment has no spec", ErrLayoutInapplicable)
	}
	if _, err := appendJoinNode(spec, intent.Server); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrLayoutInapplicable, err)
	}
	return spec, nil
}

// ModernCloudNode reports a Modern Homelab spec with a node on a Cloud site:
// a deployment where a placement can keep data on the Cloud, so adding use
// cases needs a verified layout recommendation.
func ModernCloudNode(spec map[string]any) bool {
	if seedKitSlug(spec) != KitSlugModern {
		return false
	}
	for _, kind := range NodeSiteKinds(spec) {
		if kind == siteKindCloud {
			return true
		}
	}
	return false
}

// RequireLayoutSites checks what authoring wrote against the accepted layout:
// each assigned workload's authored site is the site of its node. A workload
// without an authored site is accepted only off a Modern Cloud site, as
// before Cloud placement existed.
func RequireLayoutSites(spec map[string]any, assignments map[string]string) error {
	kinds, nodeSites, err := layoutSiteFacts(spec)
	if err != nil {
		return err
	}
	workloads, _ := spec["workloads"].(map[string]any)
	for _, workload := range slices.Sorted(maps.Keys(assignments)) {
		site, kind, err := assignedSite(kinds, nodeSites, workload, assignments[workload])
		if err != nil {
			return err
		}
		entry, ok := workloads[workload].(map[string]any)
		if !ok {
			return fmt.Errorf("%w: the proposal does not select %s", ErrLayoutInapplicable, workload)
		}
		placement, _ := entry["placement"].(map[string]any)
		authored, _ := placement["siteRefs"].([]any)
		if site == "" {
			continue
		}
		if len(authored) == 0 {
			if kind == siteKindCloud && seedKitSlug(spec) == KitSlugModern {
				return fmt.Errorf("%w: %s has no authored site for Cloud site %q", ErrLayoutSitesChanged, workload, site)
			}
			continue
		}
		if len(authored) != 1 || authored[0] != site {
			return fmt.Errorf("%w: %s is authored for %v, its node is on %q", ErrLayoutSitesChanged, workload, authored, site)
		}
	}
	return nil
}

// layoutSiteFacts reads site kinds by site id and site refs by node id.
func layoutSiteFacts(spec map[string]any) (map[string]string, map[string]string, error) {
	nodes, err := specNodes(spec)
	if err != nil {
		return nil, nil, err
	}
	kinds := map[string]string{}
	rawSites, _ := spec["sites"].([]any)
	for _, raw := range rawSites {
		site, _ := raw.(map[string]any)
		id, _ := site["id"].(string)
		kind, _ := site["kind"].(string)
		if id = strings.TrimSpace(id); id != "" {
			kinds[id] = strings.TrimSpace(kind)
		}
	}
	nodeSites := map[string]string{}
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		id, _ := node["id"].(string)
		site, _ := node["siteRef"].(string)
		if id = strings.TrimSpace(id); id != "" {
			nodeSites[id] = strings.TrimSpace(site)
		}
	}
	return kinds, nodeSites, nil
}

func assignedSite(kinds, nodeSites map[string]string, workload, nodeRef string) (string, string, error) {
	site, declared := nodeSites[nodeRef]
	if !declared {
		return "", "", fmt.Errorf("%w: %s is assigned to node %q that the spec does not declare", ErrLayoutInapplicable, workload, nodeRef)
	}
	if site == "" {
		return "", "", nil // a node without a site (older single-site seeds)
	}
	kind, declared := kinds[site]
	if !declared {
		return "", "", fmt.Errorf("%w: node %q names site %q that the spec does not declare", ErrLayoutInapplicable, nodeRef, site)
	}
	return site, kind, nil
}

// NodeSiteKinds maps each spec node to the kind of its site ("home",
// "cloud"); a node whose site is not declared is absent.
func NodeSiteKinds(spec map[string]any) map[string]string {
	kinds, nodeSites, err := layoutSiteFacts(spec)
	if err != nil {
		return nil
	}
	out := map[string]string{}
	for node, site := range nodeSites {
		if kind, ok := kinds[site]; ok {
			out[node] = kind
		}
	}
	return out
}
