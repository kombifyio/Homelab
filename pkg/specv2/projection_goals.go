package specv2

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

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
	intent, open := withoutOpenSmartHome(spec, intent)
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
	authored.UnmappedGoals = append(authored.UnmappedGoals, open...)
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
		proposeApplicationSettings(intent, *releaseCatalog, &authored)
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

var _ Projector = (*ReleaseProjector)(nil)
