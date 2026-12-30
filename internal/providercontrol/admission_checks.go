package providercontrol

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
	"github.com/kombifyio/stackkits/contracts/providerexecutor/v1beta1"
)

// PreflightProvision checks a fresh request's native availability before a
// caller persists or queues product workflow state. It performs only reads:
// request normalization, mutation-activation, request-bound product policy,
// and the current authoritative reservation count. A successful preflight is
// never an allow token; AdmitProvision repeats these mutable checks inside the
// transaction that creates the reservation and provider-control operation.
func (a *NativeAdmission) PreflightProvision(
	ctx context.Context,
	request NativeProvisionAdmissionRequest,
) error {
	ctx = SystemAuthorityContext(ctx)
	if !a.configured() {
		return fmt.Errorf("%w: native admission is not configured", ErrInvalidRequest)
	}
	normalized, digest, digestText, normalizeErr := normalizeNativeProvisionAdmission(request)
	if normalizeErr != nil {
		return normalizeErr
	}
	if normalized.Lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		return a.preflightSubstrate(ctx, normalized)
	}
	tx, beginErr := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if beginErr != nil {
		return fmt.Errorf("providercontrol: begin native admission preflight: %w", beginErr)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, setTenantErr := tx.ExecContext(ctx, `SELECT set_config($1, $2, true)`, tenantContextKey, normalized.TenantID); setTenantErr != nil {
		return fmt.Errorf("providercontrol: set native admission preflight tenant context: %w", setTenantErr)
	}
	if _, found, err := a.loadNativeAdmissionReplayTx(ctx, tx, normalized, digest, digestText); err != nil {
		return err
	} else if found {
		if err := tx.Commit(); err != nil {
			return err
		}
		committed = true
		return nil
	}
	if normalized.ReplayOnly {
		return unavailableProfile("new managed runtime admission is disabled", nil)
	}
	if err := requireManagedProviderPackage(normalized.Lease); err != nil {
		return err
	}
	if createErr := a.providerCreates.RequireProviderCreate(ctx, normalized.Lease.Resource.ProviderID); createErr != nil {
		return createErr
	}
	if err := a.requireNativeExecutionOfferingTx(ctx, tx, normalized.Lease); err != nil {
		return err
	}
	capacity, capacityErr := resolveNativeAdmissionCapacity(ctx, a.capacity, normalized)
	if capacityErr != nil {
		return capacityErr
	}
	if activationErr := a.activation.Require(ctx); activationErr != nil {
		return activationErr
	}
	if custodyErr := requireNoUnclassifiedManagedRuntimeCustodyTx(ctx, tx, normalized); custodyErr != nil {
		return custodyErr
	}
	region, regionErr := a.coordinator.registry.CanonicalCreateRegion(normalized.Lease.Resource.ProviderID, normalized.Lease.Metadata[runtimeOfferingMetadataKey], normalized.Lease.Resource.Region)
	if regionErr != nil {
		return regionErr
	}
	protection, protectionErr := readCreateProtectionTx(ctx, tx, normalized.TenantID, normalized.Lease.Resource.ProviderID, region)
	if protectionErr != nil {
		return protectionErr
	}
	if protection.State != "ready" {
		return CreateProtectionError{protection}
	}
	if capacityErr := requireManagedRuntimeCapacityTx(ctx, tx, normalized.TenantID, strings.TrimSpace(normalized.Replaces), capacity, a.guardrails); capacityErr != nil {
		return capacityErr
	}
	if commitErr := tx.Commit(); commitErr != nil {
		return fmt.Errorf("providercontrol: commit native admission preflight: %w", commitErr)
	}
	committed = true
	if a.needsLocationReserve(normalized) {
		return a.requireLocationReserve(ctx, normalized)
	}
	return nil
}

// needsLocationReserve reports whether the order is for the first server of a
// slot outside the default location. A later generation takes the place of one
// the home already had there: the order moved to another provider, or a lost
// server is replaced. One provider is enough for that.
func (a *NativeAdmission) needsLocationReserve(request NativeProvisionAdmissionRequest) bool {
	if a.locationReserve == nil || request.RuntimeSlotGeneration > 1 ||
		request.Lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		return false
	}
	region, err := monthlyruntime.CanonicalOrderRegion(request.Lease.Resource.ProviderID, request.Lease.Resource.Region)
	return err != nil || region != ""
}

// requireLocationReserve asks the providers, which can take seconds. Never call
// it while a transaction is open.
func (a *NativeAdmission) requireLocationReserve(ctx context.Context, request NativeProvisionAdmissionRequest) error {
	resource := request.Lease.Resource
	return a.locationReserve(ctx, resource.ProviderID, resource.Region, request.Lease.Metadata[runtimeOfferingMetadataKey])
}

func (a *NativeAdmission) requireNativeAdmissionCreateTx(
	ctx context.Context,
	tx *sql.Tx,
	request NativeProvisionAdmissionRequest,
) (normalizedCapacityGrant, error) {
	if request.Lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		if err := a.activation.Require(ctx); err != nil {
			return normalizedCapacityGrant{}, err
		}
		_, err := requireSubstrateBindingTx(ctx, tx, request.TenantID, request.OwnerSubjectID, request.Lease)
		return normalizedCapacityGrant{}, err
	}
	if err := requireManagedProviderPackage(request.Lease); err != nil {
		return normalizedCapacityGrant{}, err
	}
	if err := a.providerCreates.RequireProviderCreate(ctx, request.Lease.Resource.ProviderID); err != nil {
		return normalizedCapacityGrant{}, err
	}
	if err := a.activation.Require(ctx); err != nil {
		return normalizedCapacityGrant{}, err
	}
	if err := a.requireNativeExecutionOfferingTx(ctx, tx, request.Lease); err != nil {
		return normalizedCapacityGrant{}, err
	}
	region, regionErr := a.coordinator.registry.CanonicalCreateRegion(request.Lease.Resource.ProviderID, request.Lease.Metadata[runtimeOfferingMetadataKey], request.Lease.Resource.Region)
	if regionErr != nil {
		return normalizedCapacityGrant{}, regionErr
	}
	if err := requireCreateProtectionTx(ctx, tx, request.TenantID, request.Lease.Resource.ProviderID, region); err != nil {
		return normalizedCapacityGrant{}, err
	}
	capacity, err := resolveNativeAdmissionCapacity(ctx, a.capacity, request)
	if err != nil {
		return normalizedCapacityGrant{}, err
	}
	if err := requireNoUnclassifiedManagedRuntimeCustodyTx(ctx, tx, request); err != nil {
		return normalizedCapacityGrant{}, err
	}
	if err := lockManagedRuntimeCapacityTx(ctx, tx, request.TenantID, capacity); err != nil {
		return normalizedCapacityGrant{}, err
	}
	if err := requireManagedRuntimeCapacityTx(ctx, tx, request.TenantID, "", capacity, a.guardrails); err != nil {
		return normalizedCapacityGrant{}, err
	}
	return capacity, nil
}

func requireManagedProviderPackage(lease vmlease.Lease) error {
	_, err := monthlyruntime.PackageForRecordedSKU(lease.Resource.ProviderID, lease.Metadata[runtimeOfferingMetadataKey], lease.Metadata[monthlyruntime.MetadataKeyProviderPackage])
	return err
}

// IONOSStandardMemoryAvailable checks only execution support. Account, region
// protection and capacity admission still run in the normal provision flow.
func (a *NativeAdmission) IONOSStandardMemoryAvailable(ctx context.Context) error {
	if !a.configured() {
		return unavailableProfile("IONOS Memory Cube S admission is unavailable", nil)
	}
	if err := a.providerCreates.RequireProviderCreate(ctx, providercatalog.ProviderIONOS); err != nil {
		return err
	}
	tx, err := a.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return unavailableProfile("begin IONOS Memory Cube S catalog check", err)
	}
	defer tx.Rollback() //nolint:errcheck // Done after a successful Commit.
	if err := a.requireIONOSStandardMemoryProfileTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (a *NativeAdmission) requireNativeExecutionOfferingTx(ctx context.Context, tx *sql.Tx, lease vmlease.Lease) error {
	executionOffering, err := catalogExecutionOffering(lease.Resource.ProviderID,
		lease.Metadata[runtimeOfferingMetadataKey], lease.Metadata[monthlyruntime.MetadataKeyProviderExecutionOfferingID],
		lease.Metadata[monthlyruntime.MetadataKeyProviderPackage])
	if err != nil || executionOffering != monthlyruntime.IONOSStandardMemoryExecutionOfferingID {
		return err
	}
	return a.requireIONOSStandardMemoryProfileTx(ctx, tx)
}

func (a *NativeAdmission) requireIONOSStandardMemoryProfileTx(ctx context.Context, tx *sql.Tx) error {
	version, err := loadActiveCatalogVersion(ctx, tx)
	if err != nil {
		return err
	}
	profile, err := loadCatalogProfile(ctx, tx, version, leaseProfileSelection{
		ProviderID: providercatalog.ProviderIONOS,
		OfferingID: monthlyruntime.IONOSStandardMemoryExecutionOfferingID,
	})
	if err != nil {
		return err
	}
	adapter, err := a.coordinator.registry.resolveAdapter(profile.AdapterID)
	if err != nil {
		return err
	}
	return adapter.validateProvisionDispatchPin(providerexecutor.OperationProvision, profile.ProvisionDispatchMode, profile.AdapterManifestHash)
}
