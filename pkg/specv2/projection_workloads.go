package specv2

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/kombifyio/homelab/internal/stackkitrelease"
)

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
