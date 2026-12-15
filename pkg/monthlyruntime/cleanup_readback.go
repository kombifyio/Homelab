package monthlyruntime

import (
	"context"
	"errors"
	"strings"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// ErrCleanupReadbackUnavailable means the native provider-control ledger is
// not available to prove cleanup state. Callers must not infer provider
// absence, server terminality, or capacity release from a lease alone.
var ErrCleanupReadbackUnavailable = errors.New("monthlyruntime: cleanup readback is unavailable")

// CleanupReadbackSource is the narrow, read-only provider-control seam used
// after monthly-runtime authorization has completed. It deliberately exposes
// neither provider resource identifiers nor provider credentials.
// BackupStoreReadback answers whether a stack's off-site backup bucket is gone.
type BackupStoreReadback interface {
	BackupStoreAbsent(ctx context.Context, tenantID, stackID string) (bool, error)
}

type CleanupReadbackSource interface {
	ReadManagedRuntimeCleanup(context.Context, string, vmlease.LeaseID) (*CleanupReadbackFacts, error)
}

// CleanupReadbackFacts are provider-control facts for the lease's exact live
// resource generation. EvidenceRef is an opaque provider-evidence reference,
// never the evidence document or a provider-native resource reference.
type CleanupReadbackFacts struct {
	ServerBound               bool
	ServerTerminal            bool
	ProviderOperationFound    bool
	ProviderOperationTerminal bool
	AbsenceEvidenceRef        string
	CapacityReleased          bool
	// FailureReasonCode is the provider-execution reason code of a
	// terminally failed operation, e.g. provider.conflict. Empty otherwise.
	FailureReasonCode string
}

// CleanupReadback is the owner-visible, redacted cleanup projection. It
// contains only terminality predicates and an opaque absence-evidence
// reference so E2E and the UI can prove lifecycle completion without exposing
// a provider handle, endpoint, command, or credential.
type CleanupReadback struct {
	RunEvidenceRetained bool   `json:"run_evidence_retained,omitempty"`
	LeaseID             string `json:"lease_id"`
	Lease               struct {
		DesiredTerminal  bool `json:"desired_terminal"`
		ObservedTerminal bool `json:"observed_terminal"`
	} `json:"lease"`
	Server struct {
		Bound    bool `json:"bound"`
		Terminal bool `json:"terminal"`
	} `json:"server"`
	// BackupStore is true once the stack's off-site bucket is wiped (or never
	// existed). Inside the retention window it is false.
	BackupStore struct {
		Absent bool `json:"absent"`
	} `json:"backup_store"`
	ProviderOperation struct {
		Found              bool   `json:"found"`
		Terminal           bool   `json:"terminal"`
		AbsenceEvidenceRef string `json:"absence_evidence_ref,omitempty"`
		CapacityReleased   bool   `json:"capacity_released"`
		// FailureReasonCode names why a terminal operation failed without
		// proving absence, so a stuck cleanup is never just terminal=true.
		FailureReasonCode string `json:"failure_reason_code,omitempty"`
	} `json:"provider_operation"`
}

// CleanupStatus returns the exact owner/tenant-scoped cleanup projection for a
// provider-control-owned managed runtime. It performs database reads only; it
// never calls a provider or a runtime agent.
func (s *Service) CleanupStatus(ctx context.Context, tenantID, userID string, leaseID vmlease.LeaseID) (*CleanupReadback, error) {
	if s == nil || s.Leases == nil {
		return nil, vmleases.ErrEnrollmentRequired
	}
	tenantID = strings.TrimSpace(tenantID)
	userID = strings.TrimSpace(userID)
	if tenantID == "" {
		return nil, vmleases.ErrTenantRequired
	}
	inventory, ok := s.Leases.(LeaseInventoryReader)
	if !ok {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	record, err := inventory.GetInventory(ctx, tenantID, leaseID)
	if err != nil {
		return nil, err
	}
	lease := record.Lease
	if !canAccessLease(lease, userID, tenantID) {
		return nil, ErrForbidden
	}
	if !IsMonthlyRuntimeMetadata(lease.Metadata) {
		return nil, ErrInvalidLease
	}
	// A canceled native lease is intentionally native-inactive, but its
	// provider-control custody remains the only valid cleanup authority. Only
	// a different or absent authority is rejected here.
	if !vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) {
		return nil, ErrExecutionAuthorityInactive
	}
	return s.cleanupStatusForRecord(ctx, tenantID, lease)
}

func cleanupLeaseObservedTerminal(facts *CleanupReadbackFacts) bool {
	// Native cleanup is observed through the exact generation's provider facts,
	// not the legacy action-response metadata stored on the lease.
	return facts.ServerBound && facts.ServerTerminal && facts.ProviderOperationFound &&
		facts.ProviderOperationTerminal && facts.AbsenceEvidenceRef != "" && facts.CapacityReleased
}
