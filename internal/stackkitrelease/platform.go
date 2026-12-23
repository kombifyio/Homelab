package stackkitrelease

import (
	"maps"
	"slices"
)

const PlatformSchema = "stackkits-platform-catalog/v1"

type PlatformCatalog struct {
	APIVersion string                   `json:"apiVersion"`
	Entries    map[string]PlatformEntry `json:"entries"`
}

type PlatformEntry struct {
	ID               string           `json:"id"`
	DisplayName      string           `json:"displayName"`
	Description      string           `json:"description"`
	Layer            string           `json:"layer"`
	Required         bool             `json:"required"`
	EnabledByDefault bool             `json:"enabledByDefault"`
	Kits             []string         `json:"kits"`
	Default          PlatformOption   `json:"default"`
	Alternatives     []PlatformOption `json:"alternatives"`
	Docs             string           `json:"docs,omitempty"`
}

type PlatformOption struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Note        string `json:"note,omitempty"`
	Realization string `json:"realization"`
	Pending     string `json:"pending,omitempty"`
	WorkloadRef string `json:"workloadRef,omitempty"`
	ModuleRef   string `json:"moduleRef,omitempty"`
	AddonRef    string `json:"addonRef,omitempty"`
	Activation  string `json:"activation,omitempty"`
}

// OfferedPlatformCatalog follows the same workload admission as the release
// view (including per-owner Wiki admission). Never mutate the pinned cache.
func (catalog UseCaseCatalog) OfferedPlatformCatalog() *PlatformCatalog {
	if catalog.PlatformCatalog == nil {
		return nil
	}
	result := *catalog.PlatformCatalog
	result.Entries = maps.Clone(result.Entries)
	for id, entry := range result.Entries {
		if ref := entry.Default.WorkloadRef; ref != "" {
			if workload, ok := catalog.FindUseCase(ref); !ok || workload.Layer != "platform" {
				delete(result.Entries, id)
			}
		}
	}
	return &result
}

func (catalog UseCaseCatalog) PlatformOption(kit, id, value string) (PlatformOption, bool) {
	if catalog.PlatformCatalog == nil {
		return PlatformOption{}, false
	}
	entry, ok := catalog.PlatformCatalog.Entries[id]
	if !ok || !slices.Contains(entry.Kits, kit) {
		return PlatformOption{}, false
	}
	for _, option := range append([]PlatformOption{entry.Default}, entry.Alternatives...) {
		if option.ID == value && option.Realization == "install" {
			return option, true
		}
	}
	return PlatformOption{}, false
}

// RegistryCustodyRef names the fixed node slot shared by release authoring
// and registry renewal. Only the handle belongs in the StackSpec.
func RegistryCustodyRef(product string) string {
	return "secret://stackkits/" + product + "/registry-auth"
}
