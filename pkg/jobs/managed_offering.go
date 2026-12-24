package jobs

import (
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// projectManagedOrder preserves what the customer ordered, the size and the
// location, before the legacy metadata normalizer can supply its defaults.
func projectManagedOrder(config map[string]any, provider string, metadata map[string]string) error {
	if err := projectManagedOffering(config, metadata); err != nil {
		return err
	}
	return projectManagedRegion(config, provider, metadata)
}

// projectManagedRegion keeps a region outside the default location; without it
// the server would be created in the default one. The supported input shapes may
// repeat the region, but never name two locations.
func projectManagedRegion(config map[string]any, provider string, metadata map[string]string) error {
	selected, named := "", false
	for _, input := range []any{config, config["metadata"], config["options"]} {
		section := managedOrderSection(input)
		region := strings.TrimSpace(rawStringExact(section, metadataKeyProviderRegion))
		datacenter := strings.TrimSpace(rawStringExact(section, metadataKeyIONOSDatacenter))
		if provider != monthlyruntime.ProviderIONOS {
			datacenter = ""
		}
		if region == "" && datacenter == "" {
			continue
		}
		admitted, err := monthlyruntime.AdmitOrder(provider, region, datacenter, false)
		if err != nil {
			return err
		}
		if named && admitted != selected {
			return fmt.Errorf("managed server location selections conflict")
		}
		selected, named = admitted, true
	}
	if selected != "" {
		metadata[metadataKeyProviderRegion] = selected
	}
	return nil
}

func managedOrderSection(input any) map[string]any {
	values, ok := input.(map[string]string)
	if !ok {
		return mapFromInterface(input)
	}
	section := make(map[string]any, len(values))
	for key, value := range values {
		section[key] = value
	}
	return section
}

// projectManagedOffering reads the ordered size. Multiple supported input
// shapes may agree, but must never silently select different billable packages.
func projectManagedOffering(config map[string]any, metadata map[string]string) error {
	selected := ""
	for _, input := range []any{config, config["metadata"], config["options"]} {
		raw, exists := managedOrderSection(input)[metadataKeyRuntimeOfferingID]
		if !exists {
			continue
		}
		value, ok := raw.(string)
		if !ok {
			return fmt.Errorf("managed runtime offering must be a string")
		}
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, err := monthlyruntime.ResolveOffering(value); err != nil {
			return err
		}
		if selected != "" && selected != value {
			return fmt.Errorf("managed runtime offering selections conflict")
		}
		selected = value
	}
	if selected != "" {
		metadata[metadataKeyRuntimeOfferingID] = selected
	}
	return nil
}
