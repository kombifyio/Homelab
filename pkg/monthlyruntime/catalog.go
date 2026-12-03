// Package monthlyruntime owns Homelab's subscription-backed runtime products.
package monthlyruntime

import (
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
)

var ErrCentronRequiresPremium = errors.New("managed servers on Centron require Premium and the All You Need plan")

const (
	MetadataKeyRuntimeLane                 = "runtime_lane"
	MetadataKeyRuntimeOfferingID           = "runtime_offering_id"
	MetadataKeyProviderPackage             = "provider_package"
	MetadataKeyProviderExecutionOfferingID = "provider_execution_offering_id"
	IONOSStandardMemoryExecutionOfferingID = "ionos-cube-standard-memory"
	MetadataKeyBillingCadence              = "billing_cadence"
	MetadataKeyServerMode                  = "server_mode"
	MetadataKeyBillingMode                 = "billing_mode"
	MetadataKeyProviderID                  = providercatalog.ProviderIDField
	MetadataKeyLeaseProvider               = providercatalog.LegacyLeaseProviderField
	MetadataKeyProviderRegion              = "provider_region"
	MetadataKeyIONOSDatacenter             = "ionos_datacenter"
	MetadataKeySimulateProviderID          = providercatalog.LegacySimulateProviderIDField
	MetadataKeySimulateLifecycle           = "simulate_node_lifecycle"

	ServerModeManagedCloud = "managed-cloud"
	ProviderCentron        = providercatalog.ProviderCentron
	ProviderIONOS          = providercatalog.ProviderIONOS
	DefaultIONOSDatacenter = "de/fra"
	NodeLifecyclePVM       = "pvm"
	BillingSubscription    = "subscription"
)

// Offering is a commercial tier. Its machines are provider-specific packages.
type Offering struct {
	ID               serverruntime.RuntimeOfferingID `json:"id"`
	Name             string                          `json:"name"`
	BillingCadence   serverruntime.BillingCadence    `json:"billing_cadence"`
	Image            string                          `json:"image"`
	ProviderPackages map[string]OfferingPackage      `json:"provider_packages,omitempty"`
}

// OfferingPackage is the actual machine advertised for a chosen provider.
// These fields are resolved from PackageForProvider.
type OfferingPackage struct {
	Template string `json:"template,omitempty"`
	SKU      string `json:"sku,omitempty"`
	VCPUs    int    `json:"vcpus"`
	MemoryMB int    `json:"memory_mb"`
	DiskGB   int    `json:"disk_gb"`
	Region   string `json:"region"`
}

func Catalog() []Offering {
	return []Offering{
		{
			ID:             serverruntime.RuntimeOfferingStandard,
			Name:           "Monthly Runtime Standard",
			BillingCadence: serverruntime.BillingCadenceMonthly,
			Image:          "ubuntu-26.04",
		},
		{
			ID:             serverruntime.RuntimeOfferingPremium,
			Name:           "Monthly Runtime Premium",
			BillingCadence: serverruntime.BillingCadenceMonthly,
			Image:          "ubuntu-26.04",
		},
		{
			ID:             serverruntime.RuntimeOfferingLarge,
			Name:           "Monthly Runtime Large",
			BillingCadence: serverruntime.BillingCadenceMonthly,
			Image:          "ubuntu-26.04",
		},
	}
}

// ProviderPackage is the machine one provider provisions for one offering.
// Template names a fixed provider package the adapter must resolve and verify
// at runtime; an empty Template means the adapter orders the recorded dimensions.
type ProviderPackage struct {
	ProviderID string
	OfferingID serverruntime.RuntimeOfferingID
	Template   string
	// Location pins where the package can be created; empty means the lease's
	// region.
	Location     string
	VCPUs        int
	MemoryMB     int
	DiskGB       int
	Architecture string
	AMD64Level   int
}

// DisplaySKU returns the exact customer-facing SKU label for a provider
// package without altering Template (which provider adapters inspect).
func (p ProviderPackage) DisplaySKU() string {
	if t := strings.TrimSpace(p.Template); t != "" {
		return t
	}
	if p.VCPUs > 0 && p.MemoryMB > 0 && p.DiskGB > 0 {
		providerLabel := strings.TrimSpace(p.ProviderID)
		if providerLabel == ProviderCentron {
			providerLabel = "Centron"
		}
		return fmt.Sprintf("%s %d vCPU / %d GiB / %d GB", providerLabel, p.VCPUs, p.MemoryMB/1024, p.DiskGB)
	}
	return string(p.OfferingID)
}

// IONOSCubeDatacenter is where Basic Cubes are created. IONOS location de/fra
// has no cube feature (create answers 403 "427 Access Denied as the location
// does not support the cube feature"); its Frankfurt sub-location de/fra/2
// (frankfurt-east) lists "cube" in GET /locations (verified 2026-09-24).
const IONOSCubeDatacenter = "de/fra/2"

var providerPackages = map[string]map[serverruntime.RuntimeOfferingID][]ProviderPackage{
	ProviderIONOS: {
		serverruntime.RuntimeOfferingStandard: {
			{Template: "Basic Cube S", Location: IONOSCubeDatacenter, VCPUs: 2, MemoryMB: 4096, DiskGB: 120, Architecture: "amd64", AMD64Level: 2},
			{Template: "Memory Cube S", Location: IONOSCubeDatacenter, VCPUs: 2, MemoryMB: 8192, DiskGB: 120, Architecture: "amd64", AMD64Level: 2},
		},
		serverruntime.RuntimeOfferingPremium: {
			{Template: "Basic Cube M", Location: IONOSCubeDatacenter, VCPUs: 4, MemoryMB: 8192, DiskGB: 240, Architecture: "amd64", AMD64Level: 2},
		},
		serverruntime.RuntimeOfferingLarge: {
			{Template: "Basic Cube L", Location: IONOSCubeDatacenter, VCPUs: 8, MemoryMB: 16384, DiskGB: 480, Architecture: "amd64", AMD64Level: 2},
		},
	},
	ProviderCentron: {
		serverruntime.RuntimeOfferingPremium: {
			{Location: "de-fra", VCPUs: 4, MemoryMB: 8192, DiskGB: 320, Architecture: "amd64", AMD64Level: 2},
		},
	},
}

func ValidateProviderCatalog() error {
	return validateProviderPackages(providerPackages)
}

func validateProviderPackages(catalog map[string]map[serverruntime.RuntimeOfferingID][]ProviderPackage) error {
	for providerID, offerings := range catalog {
		for offeringID, packages := range offerings {
			for _, pkg := range packages {
				if offeringID == serverruntime.RuntimeOfferingStandard && (pkg.VCPUs >= 4 || pkg.MemoryMB > 8192) {
					return fmt.Errorf("monthlyruntime: %s Standard package reaches Premium compute (%d vCPU / %d MiB)", providerID, pkg.VCPUs, pkg.MemoryMB)
				}
			}
		}
	}
	return nil
}

// PackageForRecordedSKU resolves a durable, server-selected package. An empty
// SKU is the historical Basic/default package; an unknown SKU fails closed.
func PackageForRecordedSKU(providerID, offeringID, sku string) (ProviderPackage, error) {
	offering, err := ResolveOffering(offeringID)
	if err != nil {
		return ProviderPackage{}, err
	}
	providerID = strings.TrimSpace(providerID)
	if providerID == ProviderCentron && offering.ID == serverruntime.RuntimeOfferingStandard {
		return ProviderPackage{}, ErrCentronRequiresPremium
	}
	for _, pkg := range providerPackages[providerID][offering.ID] {
		pkg.ProviderID, pkg.OfferingID = providerID, offering.ID
		if sku == "" || sku == pkg.DisplaySKU() {
			return pkg, nil
		}
	}
	return ProviderPackage{}, fmt.Errorf("monthlyruntime: package %q is not admitted for provider %q offering %q", sku, providerID, offeringID)
}

// PackageForProvider resolves the exact machine a provider provisions for an
// ordered offering. An unknown offering or provider fails closed.
func PackageForProvider(providerID, offeringID string) (ProviderPackage, error) {
	return PackageForRecordedSKU(providerID, offeringID, "")
}

func OfferingByID(id serverruntime.RuntimeOfferingID) (Offering, bool) {
	for _, offering := range Catalog() {
		if offering.ID == id {
			return offering, true
		}
	}
	return Offering{}, false
}

// ResolveOffering requires an explicit catalog product for cost-bearing
// provider work. Provider custody defaults are not an order and must never be
// used as a silent replacement for a missing or unknown offering.
func ResolveOffering(id string) (Offering, error) {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return Offering{}, fmt.Errorf("monthlyruntime: runtime offering is required")
	}
	offering, ok := OfferingByID(serverruntime.RuntimeOfferingID(trimmed))
	if !ok {
		return Offering{}, fmt.Errorf("monthlyruntime: unsupported runtime offering %q", trimmed)
	}
	return offering, nil
}

func DefaultOfferingID() serverruntime.RuntimeOfferingID {
	return serverruntime.RuntimeOfferingStandard
}

func OfferingIDFromMetadata(metadata map[string]string) serverruntime.RuntimeOfferingID {
	if metadata == nil {
		return DefaultOfferingID()
	}
	if raw := strings.TrimSpace(metadata[MetadataKeyRuntimeOfferingID]); raw != "" {
		return serverruntime.RuntimeOfferingID(raw)
	}
	return DefaultOfferingID()
}

// NormalizeMetadata formats non-authoritative monthly-runtime metadata. Fresh
// product writes must call NormalizeFreshMetadata so invalid or legacy provider
// identity is returned as an error before persistence.
func NormalizeMetadata(metadata map[string]string, offeringID serverruntime.RuntimeOfferingID) map[string]string {
	out := make(map[string]string, len(metadata))
	for key, value := range metadata {
		out[key] = value
	}
	delete(out, MetadataKeyLeaseProvider)
	delete(out, MetadataKeySimulateProviderID)
	if offeringID == "" {
		offeringID = OfferingIDFromMetadata(metadata)
	}
	if _, ok := OfferingByID(offeringID); !ok {
		offeringID = DefaultOfferingID()
	}
	if out[MetadataKeyServerMode] == ServerModeManagedCloud || strings.TrimSpace(out[MetadataKeyServerMode]) == "" {
		out[MetadataKeyServerMode] = serverruntime.RuntimeLaneMonthly
	}
	out[MetadataKeyRuntimeLane] = serverruntime.RuntimeLaneMonthly
	out[MetadataKeyRuntimeOfferingID] = string(offeringID)
	out[MetadataKeyBillingCadence] = string(serverruntime.BillingCadenceMonthly)
	if strings.TrimSpace(out[MetadataKeyBillingMode]) == "" {
		out[MetadataKeyBillingMode] = BillingSubscription
	}
	if out[MetadataKeyProviderID] == "" {
		out[MetadataKeyProviderID] = ProviderCentron
	}
	if out[MetadataKeyProviderID] == ProviderIONOS {
		datacenter := NormalizeIONOSDatacenter(firstNonEmptyString(
			out[MetadataKeyIONOSDatacenter],
			out[MetadataKeyProviderRegion],
		))
		out[MetadataKeyIONOSDatacenter] = datacenter
		out[MetadataKeyProviderRegion] = datacenter
	}
	if strings.TrimSpace(out[MetadataKeySimulateLifecycle]) == "" {
		out[MetadataKeySimulateLifecycle] = NodeLifecyclePVM
	}
	return out
}

// NormalizeFreshMetadata validates exact provider identity before returning
// metadata suitable for a new managed-runtime write. Composite aliases and the
// legacy provider fields are rejected rather than translated.
func NormalizeFreshMetadata(metadata map[string]string, offeringID serverruntime.RuntimeOfferingID) (map[string]string, error) {
	if err := providercatalog.ValidateNoLegacyProviderFields(
		metadata[MetadataKeyLeaseProvider],
		metadata[MetadataKeySimulateProviderID],
	); err != nil {
		return nil, fmt.Errorf("monthlyruntime: %w", err)
	}
	providerID := metadata[MetadataKeyProviderID]
	if _, err := providercatalog.CanonicalProviderID(providerID); err != nil {
		return nil, fmt.Errorf("monthlyruntime: %w", err)
	}
	out := NormalizeMetadata(metadata, offeringID)
	out[MetadataKeyProviderID] = providerID
	return out, nil
}

func NormalizeIONOSDatacenter(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, "\\", "/")
	normalized = strings.ReplaceAll(normalized, "_", "/")
	switch normalized {
	case "", "default", "de/fra", "de-fra", "fra", "frankfurt":
		return DefaultIONOSDatacenter
	case "de/txl", "de-txl", "txl", "berlin":
		return "de/txl"
	case "us/ewr", "us-ewr", "ewr", "newark":
		return "us/ewr"
	case "us/las", "us-las", "las", "las-vegas":
		return "us/las"
	case "de/fra/2", "de-fra-2", "fra2", "frankfurt-2":
		return "de/fra/2"
	default:
		return DefaultIONOSDatacenter
	}
}

func ProviderFromMetadata(metadata map[string]string) string {
	if metadata == nil {
		return ProviderCentron
	}
	if value := strings.TrimSpace(metadata[MetadataKeyProviderID]); value != "" {
		return value
	}
	return ProviderCentron
}

func firstNonEmptyString(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func IsMonthlyRuntimeMetadata(metadata map[string]string) bool {
	if metadata == nil {
		return false
	}
	return metadata[MetadataKeyRuntimeLane] == serverruntime.RuntimeLaneMonthly ||
		metadata[MetadataKeyServerMode] == serverruntime.RuntimeLaneMonthly ||
		metadata[MetadataKeyServerMode] == ServerModeManagedCloud
}

func cloneMetadata(metadata map[string]string) map[string]string {
	if len(metadata) == 0 {
		return nil
	}
	out := make(map[string]string, len(metadata))
	for key, value := range metadata {
		out[key] = value
	}
	return out
}
