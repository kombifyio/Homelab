package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

var (
	ErrRecreateConfirmationRequired = errors.New("monthlyruntime: recreate requires explicit confirmation")
	ErrRecreateNotReady             = errors.New("monthlyruntime: recreate requires terminal cleanup evidence")
	ErrRecreateIntentInvalid        = errors.New("monthlyruntime: recreate intent is incomplete")
	// ErrCustomerOperatedRuntime: the server is a guest on hardware of its owner,
	// so kombify cannot order another one like it.
	ErrCustomerOperatedRuntime = errors.New("monthlyruntime: the server runs on hardware of its owner")
)

// RecreateRequest identifies an old managed-runtime generation. Preparing a
// recreate is read-only: the existing managed-runtime expansion authority owns
// every mutation after this service has proved terminal cleanup.
type RecreateRequest struct {
	TenantID  string
	UserID    string
	LeaseID   vmlease.LeaseID
	Confirmed bool
}

// RecreateIntent is the immutable, provider-neutral intent recovered from the
// released generation. Provider handles and credentials never cross this seam.
type RecreateIntent struct {
	StackID                     string
	RuntimeSlotKey              string
	PreviousGenerationOrdinal   uint64
	NodeRole                    string
	RuntimeOfferingID           string
	ProviderPackage             string
	ProviderExecutionOfferingID string
	ProviderID                  string
	ProviderRegion              string
	StackKit                    string
	Services                    []string
}

// PrepareRecreate proves the old exact generation is terminal and reconstructs
// its immutable creation intent. It never calls a provider, reserves capacity,
// or creates a lease, server, operation, or job.
func (s *Service) PrepareRecreate(ctx context.Context, req RecreateRequest) (*RecreateIntent, error) {
	if !req.Confirmed {
		return nil, ErrRecreateConfirmationRequired
	}
	lease, err := s.recreatableLease(ctx, req)
	if err != nil {
		return nil, err
	}
	tenantID := strings.TrimSpace(req.TenantID)
	cleanup, err := s.cleanupStatusForRecord(ctx, tenantID, *lease)
	if err != nil {
		return nil, err
	}
	if !recreateCleanupComplete(cleanup) {
		return nil, ErrRecreateNotReady
	}
	if err := s.supportFenceAllowsRecreate(ctx, tenantID, req.LeaseID); err != nil {
		return nil, err
	}
	return recreateIntent(*lease)
}

// ReplacementIntent says whether kombify could order the server of this lease
// again once it is gone, and what it would order. It answers while the server
// still exists, so nobody gives up a server without knowing that a new one can
// take its place. Like PrepareRecreate it only reads.
func (s *Service) ReplacementIntent(ctx context.Context, req RecreateRequest) (*RecreateIntent, error) {
	lease, err := s.recreatableLease(ctx, req)
	if err != nil {
		return nil, err
	}
	if s.CleanupReadback == nil || !s.ForceDecommissionReady() {
		// Its removal could neither be ordered nor proven.
		return nil, ErrCleanupReadbackUnavailable
	}
	if err := s.supportFenceAllowsRecreate(ctx, strings.TrimSpace(req.TenantID), req.LeaseID); err != nil {
		return nil, err
	}
	return recreateIntent(*lease)
}

// recreatableLease loads a lease kombify operates and may order again.
func (s *Service) recreatableLease(ctx context.Context, req RecreateRequest) (*vmlease.Lease, error) {
	if s == nil || s.Leases == nil {
		return nil, vmleases.ErrEnrollmentRequired
	}
	tenantID := strings.TrimSpace(req.TenantID)
	userID := strings.TrimSpace(req.UserID)
	if tenantID == "" {
		return nil, vmleases.ErrTenantRequired
	}
	inventory, ok := s.Leases.(LeaseInventoryReader)
	if !ok {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	record, err := inventory.GetInventory(ctx, tenantID, req.LeaseID)
	if err != nil {
		return nil, err
	}
	lease := record.Lease
	if !canAccessLease(lease, userID, tenantID) {
		return nil, ErrForbidden
	}
	if lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
		return nil, ErrCustomerOperatedRuntime
	}
	if !IsMonthlyRuntimeMetadata(lease.Metadata) {
		return nil, ErrInvalidLease
	}
	if !vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) {
		return nil, ErrExecutionAuthorityInactive
	}
	if holdErr := s.billingHoldRefusesStart(ctx, tenantID, string(lease.ID)); holdErr != nil {
		// A new generation would run a suspended account's server again.
		return nil, holdErr
	}
	if lease.RecreatePolicy != vmlease.RecreatePolicyManual {
		return nil, ErrRecreateIntentInvalid
	}
	return &lease, nil
}

func (s *Service) supportFenceAllowsRecreate(ctx context.Context, tenantID string, leaseID vmlease.LeaseID) error {
	if s.SupportReplacementFence == nil {
		return nil
	}
	if fenceErr := s.SupportReplacementFence.CheckSupportReplacementLeaseFence(ctx, tenantID, string(leaseID), serverruntime.RuntimeActionDecommission); fenceErr != nil {
		return fmt.Errorf("%w: %v", ErrRecreateNotReady, fenceErr)
	}
	return nil
}

// recreateIntent recovers what was ordered from the lease that records it.
func recreateIntent(lease vmlease.Lease) (*RecreateIntent, error) {
	providerID, err := providercatalog.CanonicalProviderID(strings.TrimSpace(lease.Resource.ProviderID))
	if err != nil {
		return nil, ErrRecreateIntentInvalid
	}
	generation, err := strconv.ParseUint(strings.TrimSpace(lease.Metadata["runtime_slot_generation"]), 10, 64)
	if err != nil || generation == 0 {
		return nil, ErrRecreateIntentInvalid
	}
	region := strings.TrimSpace(lease.Metadata["provider_region"])
	if region == "" {
		region = strings.TrimSpace(lease.Resource.Region)
	}
	if providerID == providercatalog.ProviderIONOS && region == "" {
		return nil, ErrRecreateIntentInvalid
	}
	// The recorded region can name a place no server was ever built in. The
	// server stood in the default location then, and is ordered there again.
	if providerID == providercatalog.ProviderIONOS {
		region = NormalizeIONOSDatacenter(region)
	} else if _, regionErr := CanonicalOrderRegion(providerID, region); regionErr != nil && providerID == providercatalog.ProviderCentron {
		region = ""
	}
	intent := &RecreateIntent{
		StackID:                     strings.TrimSpace(lease.Metadata["stack_id"]),
		RuntimeSlotKey:              strings.TrimSpace(lease.Metadata["runtime_slot_key"]),
		PreviousGenerationOrdinal:   generation,
		NodeRole:                    firstNonEmptyMetadata(lease.Metadata, "server_node_role", "node_role"),
		RuntimeOfferingID:           strings.TrimSpace(lease.Metadata["runtime_offering_id"]),
		ProviderID:                  providerID,
		ProviderPackage:             strings.TrimSpace(lease.Metadata[MetadataKeyProviderPackage]),
		ProviderExecutionOfferingID: strings.TrimSpace(lease.Metadata[MetadataKeyProviderExecutionOfferingID]),
		ProviderRegion:              region,
		StackKit:                    strings.TrimSpace(lease.Metadata["stackkit"]),
		Services:                    splitRecreateServices(lease.Metadata["requested_services"]),
	}
	if intent.StackID == "" || intent.RuntimeSlotKey == "" || intent.NodeRole == "" ||
		intent.RuntimeOfferingID == "" || intent.StackKit == "" {
		return nil, ErrRecreateIntentInvalid
	}
	if _, ok := OfferingByID(serverruntime.RuntimeOfferingID(intent.RuntimeOfferingID)); !ok {
		return nil, ErrRecreateIntentInvalid
	}
	if _, err := PackageForRecordedSKU(intent.ProviderID, intent.RuntimeOfferingID, intent.ProviderPackage); err != nil {
		return nil, ErrRecreateIntentInvalid
	}
	if intent.ProviderPackage == "Memory Cube S" {
		if intent.ProviderID != ProviderIONOS || intent.RuntimeOfferingID != string(serverruntime.RuntimeOfferingStandard) || intent.ProviderExecutionOfferingID != IONOSStandardMemoryExecutionOfferingID {
			return nil, ErrRecreateIntentInvalid
		}
	} else if intent.ProviderExecutionOfferingID != "" {
		return nil, ErrRecreateIntentInvalid
	}

	return intent, nil
}

func (s *Service) cleanupStatusForRecord(ctx context.Context, tenantID string, lease vmlease.Lease) (*CleanupReadback, error) {
	if s.CleanupReadback == nil {
		return nil, ErrCleanupReadbackUnavailable
	}
	facts, err := s.CleanupReadback.ReadManagedRuntimeCleanup(ctx, tenantID, lease.ID)
	if err != nil {
		return nil, err
	}
	if facts == nil {
		return nil, ErrCleanupReadbackUnavailable
	}
	facts.AbsenceEvidenceRef = strings.TrimSpace(facts.AbsenceEvidenceRef)
	if facts.AbsenceEvidenceRef != "" && !strings.HasPrefix(facts.AbsenceEvidenceRef, "provider-evidence://") {
		return nil, ErrCleanupReadbackUnavailable
	}
	response := &CleanupReadback{LeaseID: string(lease.ID)}
	response.Lease.DesiredTerminal = lease.DesiredState == vmlease.DesiredStateArchived || lease.CancelledAt != nil
	response.Lease.ObservedTerminal = cleanupLeaseObservedTerminal(facts)
	response.Server.Bound = facts.ServerBound
	response.Server.Terminal = facts.ServerTerminal
	response.ProviderOperation.Found = facts.ProviderOperationFound
	response.ProviderOperation.Terminal = facts.ProviderOperationTerminal
	response.ProviderOperation.AbsenceEvidenceRef = facts.AbsenceEvidenceRef
	response.ProviderOperation.CapacityReleased = facts.CapacityReleased
	response.ProviderOperation.FailureReasonCode = strings.TrimSpace(facts.FailureReasonCode)
	if stackID := strings.TrimSpace(lease.Metadata["stack_id"]); s.BackupStores != nil && stackID != "" {
		absent, err := s.BackupStores.BackupStoreAbsent(ctx, tenantID, stackID)
		if err != nil {
			return nil, ErrCleanupReadbackUnavailable
		}
		response.BackupStore.Absent = absent
	}
	if response.Lease.ObservedTerminal && lease.Metadata[vmlease.MetadataRunID] != "" && s.ObserveRunCleanup != nil {
		if err := s.ObserveRunCleanup(ctx, ManagedRunCleanup{TenantID: tenantID, OwnerID: lease.Subject.ID, LeaseID: string(lease.ID), AbsenceEvidenceRef: facts.AbsenceEvidenceRef}); err != nil {
			slog.Warn("managed_run_cleanup_evidence_failed", "error", err)
		} else {
			response.RunEvidenceRetained = true
		}
	}
	return response, nil
}

func recreateCleanupComplete(status *CleanupReadback) bool {
	return status != nil && status.Lease.DesiredTerminal && status.Lease.ObservedTerminal &&
		status.Server.Bound && status.Server.Terminal && status.ProviderOperation.Found &&
		status.ProviderOperation.Terminal && status.ProviderOperation.AbsenceEvidenceRef != "" &&
		status.ProviderOperation.CapacityReleased
}

func firstNonEmptyMetadata(metadata map[string]string, keys ...string) string {
	for _, key := range keys {
		if value := strings.TrimSpace(metadata[key]); value != "" {
			return value
		}
	}
	return ""
}

func splitRecreateServices(value string) []string {
	parts := strings.Split(value, ",")
	services := make([]string, 0, len(parts))
	seen := map[string]struct{}{}
	for _, part := range parts {
		service := strings.TrimSpace(part)
		if service == "" {
			continue
		}
		if _, ok := seen[service]; ok {
			continue
		}
		seen[service] = struct{}{}
		services = append(services, service)
	}
	return services
}
