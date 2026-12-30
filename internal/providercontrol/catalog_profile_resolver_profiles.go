package providercontrol

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"

	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

type catalogProfileRow struct {
	CatalogVersion        string
	ProviderID            string
	AdapterID             string
	CredentialMode        CredentialMode
	RuntimeProfileID      string
	OfferingID            string
	CanPause              bool
	StopEffect            string
	CanRecreate           bool
	AdapterManifestHash   string
	ProvisionDispatchMode ProvisionDispatchMode
	CapabilitySnapshot    json.RawMessage
}

func loadCatalogProfile(
	ctx context.Context,
	tx *sql.Tx,
	catalogVersion string,
	selection leaseProfileSelection,
) (catalogProfileRow, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT
    catalog_version,
    provider_id,
    adapter_id,
    credential_mode,
    runtime_profile_id,
    offering_id,
    can_pause,
    stop_effect,
    can_recreate,
	adapter_manifest_hash,
	provision_dispatch_mode,
    capability_snapshot::text
FROM provider_catalog_profiles
WHERE catalog_version = $1
  AND provider_id = $2
  AND offering_id = $3
ORDER BY runtime_profile_id
LIMIT 2`, catalogVersion, selection.ProviderID, selection.OfferingID)
	if err != nil {
		return catalogProfileRow{}, unavailableProfile("catalog profile lookup failed", err)
	}
	defer func() { _ = rows.Close() }()

	profiles := make([]catalogProfileRow, 0, 2)
	for rows.Next() {
		var row catalogProfileRow
		var credentialMode string
		var provisionDispatchMode string
		var capabilitySnapshot string
		if scanErr := rows.Scan(
			&row.CatalogVersion,
			&row.ProviderID,
			&row.AdapterID,
			&credentialMode,
			&row.RuntimeProfileID,
			&row.OfferingID,
			&row.CanPause,
			&row.StopEffect,
			&row.CanRecreate,
			&row.AdapterManifestHash,
			&provisionDispatchMode,
			&capabilitySnapshot,
		); scanErr != nil {
			return catalogProfileRow{}, unavailableProfile("catalog profile scan failed", scanErr)
		}
		row.CredentialMode = CredentialMode(strings.TrimSpace(credentialMode))
		row.ProvisionDispatchMode = ProvisionDispatchMode(strings.TrimSpace(provisionDispatchMode))
		row.CapabilitySnapshot = json.RawMessage(capabilitySnapshot)
		profiles = append(profiles, row)
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return catalogProfileRow{}, unavailableProfile("catalog profile read failed", rowsErr)
	}
	if len(profiles) != 1 {
		return catalogProfileRow{}, unavailableProfile("exactly one catalog profile is required", nil)
	}
	row := profiles[0]
	row.CatalogVersion = strings.TrimSpace(row.CatalogVersion)
	row.ProviderID = strings.TrimSpace(row.ProviderID)
	row.AdapterID = strings.TrimSpace(row.AdapterID)
	row.RuntimeProfileID = strings.TrimSpace(row.RuntimeProfileID)
	row.OfferingID = strings.TrimSpace(row.OfferingID)
	row.StopEffect = strings.TrimSpace(row.StopEffect)
	row.AdapterManifestHash = strings.ToLower(strings.TrimSpace(row.AdapterManifestHash))
	if !validCatalogProfileRow(row, catalogVersion, selection) {
		return catalogProfileRow{}, unavailableProfile("catalog profile is invalid", nil)
	}
	if selection.OfferingID == monthlyruntime.IONOSStandardMemoryExecutionOfferingID {
		if !validIONOSStandardMemoryProfile(row) {
			return catalogProfileRow{}, unavailableProfile("IONOS Memory Cube S catalog profile is invalid", nil)
		}
	}
	canonicalCapabilities, err := canonicalCatalogCapabilities(row.CapabilitySnapshot)
	if err != nil {
		return catalogProfileRow{}, err
	}
	if err := validateManagedBootstrapNetworkAdapter(row.ProviderID, row.AdapterID, canonicalCapabilities); err != nil {
		return catalogProfileRow{}, unavailableProfile("managed bootstrap network contract is invalid", err)
	}
	row.CapabilitySnapshot = canonicalCapabilities
	return row, nil
}

func validIONOSStandardMemoryProfile(row catalogProfileRow) bool {
	descriptor, ok := AdapterDescriptorFor(row.ProviderID, row.AdapterID)
	if !ok || descriptor.ExecutionOfferingID != row.OfferingID || row.RuntimeProfileID != ionosMemoryRuntimeProfile ||
		row.CredentialMode != CredentialModeManaged || row.ProvisionDispatchMode != ProvisionDispatchAtMostOnceManualReconcile ||
		!row.CanPause || row.StopEffect != "pause" || !row.CanRecreate {
		return false
	}
	var shape struct {
		Regions       []string `json:"regions"`
		InstanceTypes []string `json:"instance_types"`
	}
	return json.Unmarshal(row.CapabilitySnapshot, &shape) == nil &&
		slices.Equal(shape.Regions, []string{"de-fra-2"}) &&
		slices.Equal(shape.InstanceTypes, []string{"memory-cube-s"})
}

func validCatalogProfileRow(
	row catalogProfileRow,
	catalogVersion string,
	selection leaseProfileSelection,
) bool {
	if row.CatalogVersion != catalogVersion || row.ProviderID != selection.ProviderID ||
		row.OfferingID != selection.OfferingID {
		return false
	}
	if !canonicalCatalogIdentifier(row.AdapterID) || !canonicalCatalogIdentifier(row.RuntimeProfileID) {
		return false
	}
	if row.CredentialMode != CredentialModeManaged && row.CredentialMode != CredentialModeBYOK {
		return false
	}
	if row.StopEffect != "pause" && row.StopEffect != "destroy" {
		return false
	}
	if !admittedProvisionDispatchMode(row.ProvisionDispatchMode) {
		return false
	}
	if !executionProfileDigestPattern.MatchString(row.AdapterManifestHash) {
		return false
	}
	return row.StopEffect != "pause" || row.CanPause
}
