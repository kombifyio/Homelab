package providercontrol

import (
	"context"
	"database/sql"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

type leaseProfileSelection struct {
	ProviderID     string
	OwnerSubjectID string
	SubjectKind    string
	SubjectID      string
	OfferingID     string
}

func loadLeaseProfileSelection(
	ctx context.Context,
	tx *sql.Tx,
	request ProfileRequest,
) (leaseProfileSelection, error) {
	var selection leaseProfileSelection
	var executionOffering, sku string
	// Profile resolution performs no provider side effect. The operation insert
	// revalidates the exact lease generation, and the claim trigger owns the
	// final row-locked mutation fence; keeping this lookup SELECT-only preserves
	// the dedicated runtime role's least-privilege boundary.
	err := tx.QueryRowContext(ctx, `
SELECT
    lease.provider_id,
	lease.owner_subject_id,
    lease.lease_json->'subject'->>'kind',
    lease.lease_json->'subject'->>'id',
	lease.lease_json->'metadata'->>$6,
	coalesce(lease.lease_json->'metadata'->>$7, ''),
	coalesce(lease.lease_json->'metadata'->>$8, '')
FROM techstack_vm_leases AS lease
WHERE lease.tenant_id = $1
  AND lease.id = $2
  AND lease.lease_revision = $3
  AND lease.server_id = $4
  AND lease.resource_generation_id = $5::uuid`,
		request.TenantID,
		request.LeaseID,
		int64(request.LeaseRevision), // #nosec G115 -- normalizeCatalogProfileRequest bounds the revision to MaxJSONSafeInteger.
		request.RuntimeServerID,
		request.ResourceGenerationID,
		runtimeOfferingMetadataKey,
		monthlyruntime.MetadataKeyProviderExecutionOfferingID,
		monthlyruntime.MetadataKeyProviderPackage,
	).Scan(
		&selection.ProviderID,
		&selection.OwnerSubjectID,
		&selection.SubjectKind,
		&selection.SubjectID,
		&selection.OfferingID,
		&executionOffering,
		&sku,
	)
	if err != nil {
		return leaseProfileSelection{}, unavailableProfile("lease profile selection is unavailable", err)
	}
	selection.ProviderID = strings.TrimSpace(selection.ProviderID)
	selection.OwnerSubjectID = strings.TrimSpace(selection.OwnerSubjectID)
	selection.SubjectKind = strings.TrimSpace(selection.SubjectKind)
	selection.SubjectID = strings.TrimSpace(selection.SubjectID)
	selection.OfferingID = strings.TrimSpace(selection.OfferingID)
	if !validLeaseProfileSelection(selection) {
		return leaseProfileSelection{}, unavailableProfile("lease profile selection is invalid", nil)
	}
	selection.OfferingID, err = catalogExecutionOffering(selection.ProviderID, selection.OfferingID, executionOffering, sku)
	if err != nil {
		return leaseProfileSelection{}, err
	}
	if !consistentLeaseCredentialSubject(selection, request) {
		return leaseProfileSelection{}, unavailableProfile("lease credential subject is inconsistent", nil)
	}
	return selection, nil
}

func catalogExecutionOffering(provider, offering, executionOffering, sku string) (string, error) {
	if executionOffering == "" && offering != monthlyruntime.IONOSStandardMemoryExecutionOfferingID && sku != "Memory Cube S" {
		return offering, nil
	}
	if provider != providercatalog.ProviderIONOS || offering != string(serverruntime.RuntimeOfferingStandard) ||
		executionOffering != monthlyruntime.IONOSStandardMemoryExecutionOfferingID || sku != "Memory Cube S" {
		return "", unavailableProfile("IONOS Memory Cube S requires an exact Standard execution selection", nil)
	}
	return executionOffering, nil
}

func validLeaseProfileSelection(selection leaseProfileSelection) bool {
	if !canonicalProviderID(selection.ProviderID) || !canonicalCatalogIdentifier(selection.OfferingID) {
		return false
	}
	if selection.SubjectKind != "user" && selection.SubjectKind != "org" {
		return false
	}
	return validLeaseSubjectID(selection.OwnerSubjectID) && validLeaseSubjectID(selection.SubjectID)
}

func validLeaseSubjectID(value string) bool {
	return value != "" && len(value) <= 512 && !strings.ContainsAny(value, "\r\n\x00")
}

func consistentLeaseCredentialSubject(selection leaseProfileSelection, request ProfileRequest) bool {
	if selection.SubjectKind == "org" {
		return selection.SubjectID == request.TenantID
	}
	return selection.SubjectID == selection.OwnerSubjectID
}

func loadActiveCatalogVersion(ctx context.Context, tx *sql.Tx) (string, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT catalog_version
FROM provider_catalog_versions
WHERE status = 'active'
ORDER BY catalog_version
LIMIT 2`)
	if err != nil {
		return "", unavailableProfile("active catalog lookup failed", err)
	}
	defer func() { _ = rows.Close() }()

	versions := make([]string, 0, 2)
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return "", unavailableProfile("active catalog scan failed", err)
		}
		versions = append(versions, strings.TrimSpace(version))
	}
	if err := rows.Err(); err != nil {
		return "", unavailableProfile("active catalog read failed", err)
	}
	if len(versions) != 1 || !canonicalCatalogIdentifier(versions[0]) {
		return "", unavailableProfile("exactly one valid active catalog is required", nil)
	}
	return versions[0], nil
}
