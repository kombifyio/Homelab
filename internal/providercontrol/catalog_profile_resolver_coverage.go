package providercontrol

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// CatalogCoverageRequirement is one provider/offering pair which must resolve
// to exactly one profile pinned to the adapter build registered by this
// process. Startup must reject stale catalog manifests instead of discovering
// the mismatch only after a paid provisioning request has been admitted.
type CatalogCoverageRequirement struct {
	ProviderID            string
	OfferingID            string
	AdapterID             string
	AdapterManifestHash   string
	ProvisionDispatchMode ProvisionDispatchMode
}

// ManagedCatalogCoverageRequirements derives startup coverage from the same
// package authority the adapters use, including provider-specific offerings.
func ManagedCatalogCoverageRequirements(providerID, adapterID, manifestHash string) ([]CatalogCoverageRequirement, error) {
	var requirements []CatalogCoverageRequirement
	for _, offering := range monthlyruntime.Catalog() {
		if _, err := monthlyruntime.PackageForProvider(providerID, string(offering.ID)); err != nil {
			continue
		}
		requirements = append(requirements, CatalogCoverageRequirement{
			ProviderID: providerID, OfferingID: string(offering.ID),
			AdapterID: adapterID, AdapterManifestHash: manifestHash,
			ProvisionDispatchMode: ProvisionDispatchAtMostOnceManualReconcile,
		})
	}
	if len(requirements) == 0 {
		return nil, fmt.Errorf("%w: provider has no admitted managed packages", ErrInvalidRequest)
	}
	return normalizeCatalogCoverageRequirements(requirements)
}

// ValidateActiveCatalogCoverage prevents a runtime from accepting Creation
// Wizard traffic with only a partial product catalog. This is a startup
// contract, independent from tenant credential materialization.
func ValidateActiveCatalogCoverage(
	ctx context.Context,
	db *sql.DB,
	requirements []CatalogCoverageRequirement,
) error {
	if db == nil || len(requirements) == 0 {
		return fmt.Errorf("%w: active catalog coverage requirements are missing", ErrInvalidRequest)
	}
	normalized, err := normalizeCatalogCoverageRequirements(requirements)
	if err != nil {
		return err
	}

	tx, err := db.BeginTx(ctx, &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  true,
	})
	if err != nil {
		return unavailableProfile("begin active catalog coverage transaction", err)
	}
	defer func() { _ = tx.Rollback() }()

	version, err := loadActiveCatalogCoverageVersion(ctx, tx)
	if err != nil {
		return err
	}
	if err := validateCatalogCoverageProfiles(ctx, tx, version, normalized); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return unavailableProfile("commit active catalog coverage transaction", err)
	}
	return nil
}

func normalizeCatalogCoverageRequirements(
	requirements []CatalogCoverageRequirement,
) ([]CatalogCoverageRequirement, error) {
	normalized := make([]CatalogCoverageRequirement, 0, len(requirements))
	seen := make(map[string]struct{}, len(requirements))
	for _, requirement := range requirements {
		requirement.ProviderID = strings.TrimSpace(requirement.ProviderID)
		requirement.OfferingID = strings.TrimSpace(requirement.OfferingID)
		requirement.AdapterID = strings.TrimSpace(requirement.AdapterID)
		requirement.AdapterManifestHash = strings.TrimSpace(requirement.AdapterManifestHash)
		if !canonicalCatalogIdentifier(requirement.ProviderID) ||
			!canonicalCatalogIdentifier(requirement.OfferingID) ||
			!canonicalCatalogIdentifier(requirement.AdapterID) ||
			!executionProfileDigestPattern.MatchString(requirement.AdapterManifestHash) ||
			!admittedProvisionDispatchMode(requirement.ProvisionDispatchMode) {
			return nil, fmt.Errorf("%w: catalog coverage identity is invalid", ErrInvalidRequest)
		}
		key := requirement.ProviderID + "\x00" + requirement.OfferingID
		if _, duplicate := seen[key]; duplicate {
			return nil, fmt.Errorf("%w: catalog coverage requirement is duplicated", ErrInvalidRequest)
		}
		seen[key] = struct{}{}
		normalized = append(normalized, requirement)
	}
	return normalized, nil
}

func loadActiveCatalogCoverageVersion(ctx context.Context, tx *sql.Tx) (string, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT catalog_version
FROM provider_catalog_versions
WHERE status = 'active'
ORDER BY catalog_version
LIMIT 2`)
	if err != nil {
		return "", unavailableProfile("active catalog coverage lookup failed", err)
	}
	versions := make([]string, 0, 2)
	for rows.Next() {
		var version string
		if scanErr := rows.Scan(&version); scanErr != nil {
			_ = rows.Close()
			return "", unavailableProfile("active catalog coverage scan failed", scanErr)
		}
		versions = append(versions, strings.TrimSpace(version))
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		_ = rows.Close()
		return "", unavailableProfile("active catalog coverage read failed", rowsErr)
	}
	_ = rows.Close()
	if len(versions) != 1 || !canonicalCatalogIdentifier(versions[0]) {
		return "", unavailableProfile("exactly one active catalog is required for startup", nil)
	}
	return versions[0], nil
}

func validateCatalogCoverageProfiles(
	ctx context.Context,
	tx *sql.Tx,
	version string,
	requirements []CatalogCoverageRequirement,
) error {
	for _, requirement := range requirements {
		var count, pinnedCount int
		if countErr := tx.QueryRowContext(ctx, `
SELECT
  count(*),
  count(*) FILTER (
      WHERE adapter_id = $4
        AND adapter_manifest_hash = $5
        AND provision_dispatch_mode = $6
  )
FROM provider_catalog_profiles
WHERE catalog_version = $1
  AND provider_id = $2
  AND offering_id = $3`,
			version,
			requirement.ProviderID,
			requirement.OfferingID,
			requirement.AdapterID,
			requirement.AdapterManifestHash,
			requirement.ProvisionDispatchMode,
		).Scan(&count, &pinnedCount); countErr != nil {
			return unavailableProfile("catalog coverage profile lookup failed", countErr)
		}
		if count != 1 || pinnedCount != 1 {
			return unavailableProfile(
				fmt.Sprintf(
					"active catalog requires exactly one adapter-pinned %s/%s profile",
					requirement.ProviderID,
					requirement.OfferingID,
				),
				nil,
			)
		}
	}
	return nil
}
