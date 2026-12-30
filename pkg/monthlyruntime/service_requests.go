package monthlyruntime

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

type ActionRequest struct {
	TenantID                         string
	UserID                           string
	LeaseID                          vmlease.LeaseID
	Action                           serverruntime.RuntimeAction
	ExpectedResourceGenerationDigest string
	// ReconcileClaimedDecommission allows a durable internal reconciliation job
	// to finish provider teardown after the exact claimed generation was
	// force-cancelled. It is rejected for user-facing calls.
	ReconcileClaimedDecommission bool
	// Internal marks a control-plane call where managed-runtime entitlement was
	// already enforced upstream (e.g. at stack/lease creation). It skips the
	// per-request feature re-check, which cannot see SaaS edge entitlement
	// headers in background jobs. User-facing routes must leave this false.
	Internal bool
	// Force, on a Decommission action, cancels the lease and reconciles the
	// provider resource out-of-band without contacting an unreachable runtime.
	Force bool
	// governed replaces the owner-visibility check for the decommission of an
	// erased or reset subject's lease or of a server whose billing export window
	// ended. Only DecommissionErasedSubjectLeases, DecommissionResetSubjectLeases
	// and SweepExpiredBillingHolds set it, after their admission.
	governed *governedAdmission
}

type OperationsRequest struct {
	TenantID string
	UserID   string
	LeaseID  vmlease.LeaseID
	Limit    int
}

type CustodyResolutionRequest struct {
	TenantID                 string
	UserID                   string
	LeaseID                  vmlease.LeaseID
	ProviderCleanupConfirmed bool
}

type RunLifetimeResponse struct {
	RunID     string    `json:"run_id"`
	ExpiresAt time.Time `json:"expires_at"`
}

type RuntimeResponse struct {
	RunLifetime       *RunLifetimeResponse            `json:"run_lifetime,omitempty"`
	TenantID          string                          `json:"tenant_id,omitempty"`
	LeaseID           string                          `json:"lease_id"`
	Action            serverruntime.RuntimeAction     `json:"action"`
	RuntimeOfferingID serverruntime.RuntimeOfferingID `json:"runtime_offering_id,omitempty"`
	DesiredState      string                          `json:"desired_state,omitempty"`
	ObservedState     string                          `json:"observed_state,omitempty"`
	LeaseState        string                          `json:"lease_state,omitempty"`
	LeaseReason       string                          `json:"lease_reason,omitempty"`
	EnrollmentStatus  string                          `json:"enrollment_status,omitempty"`
	SSHEnabled        bool                            `json:"ssh_enabled"`
	Status            *serverruntime.NodeStatus       `json:"status,omitempty"`
	SSH               *serverruntime.SSHInfo          `json:"ssh,omitempty"`
	// Power is the ledger view of the latest start/stop of this generation.
	Power *PowerOperation `json:"power,omitempty"`
	// SSHAccess is the node-verified outcome of an SSH enable/disable.
	SSHAccess *SSHAccessResult `json:"ssh_access,omitempty"`
	// Reconnect reports what a reconnect did to recover the Guard session.
	Reconnect *ReconnectOutcome `json:"reconnect,omitempty"`
}

func (s *Service) Offerings() []Offering {
	offerings := Catalog()
	for i := range offerings {
		offering := &offerings[i]
		offering.ProviderOrder = DefaultProviderOrder(string(offering.ID))
		offering.Locations = Locations(false)
		offering.ProviderPackages = map[string]OfferingPackage{}
		for provider := range providerPackages {
			pkg, err := PackageForProvider(provider, string(offering.ID))
			if err != nil {
				continue // An unqualified provider/offering pair is not advertised.
			}
			offering.ProviderPackages[provider] = OfferingPackage{
				Template: pkg.Template,
				SKU:      pkg.DisplaySKU(),
				VCPUs:    pkg.VCPUs,
				MemoryMB: pkg.MemoryMB,
				DiskGB:   pkg.DiskGB,
				Region:   pkg.Location,
			}
		}
	}
	return offerings
}

func (s *Service) Operations(ctx context.Context, req OperationsRequest) ([]vmleases.OperationEvent, error) {
	if s == nil || s.Leases == nil {
		return nil, vmleases.ErrEnrollmentRequired
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" {
		return nil, vmleases.ErrTenantRequired
	}
	lease, err := s.Leases.Get(ctx, tenantID, req.LeaseID)
	if err != nil {
		return nil, err
	}
	if !canAccessLease(*lease, strings.TrimSpace(req.UserID), tenantID) {
		return nil, ErrForbidden
	}
	reader, ok := s.Leases.(OperationReader)
	if !ok {
		return []vmleases.OperationEvent{}, nil
	}
	return reader.ListOperations(ctx, tenantID, req.LeaseID, normalizedOperationLimit(req.Limit))
}

// ResolveCustody archives a legacy or unbound lease after the owner explicitly
// confirms that no provider resource remains. It never contacts a provider and
// is therefore forbidden for provider-control-owned generations; those must use
// the normal generation-bound decommission lifecycle.
func (s *Service) ResolveCustody(ctx context.Context, req CustodyResolutionRequest) (*RuntimeResponse, error) {
	if s == nil || s.Leases == nil {
		return nil, vmleases.ErrEnrollmentRequired
	}
	if !req.ProviderCleanupConfirmed {
		return nil, ErrCustodyResolutionConfirmation
	}
	tenantID := strings.TrimSpace(req.TenantID)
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
	lease := &record.Lease
	actor := strings.TrimSpace(req.UserID)
	if !canAccessLease(*lease, actor, tenantID) {
		return nil, ErrForbidden
	}
	if strings.TrimSpace(lease.Metadata["custody_resolution_status"]) == "resolved" {
		return custodyResolutionResponse(tenantID, *lease), nil
	}
	if vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) {
		return nil, ErrCustodyResolutionProviderManaged
	}
	legacyCustody := record.AuthorityState == vmleases.LeaseAuthorityStateUnbound ||
		record.AuthorityState == vmleases.LeaseAuthorityStateLegacyQuarantined
	digest, err := vmleases.ResourceGenerationDigest(tenantID, *lease)
	if err != nil && !(legacyCustody && errors.Is(err, vmleases.ErrResourceGenerationUnavailable)) {
		return nil, err
	}
	// Pre-generation legacy custody records intentionally have no
	// resource_generation_id. Once the authority-aware inventory has proved
	// that such a record is not provider-control-owned, resolving it is a local
	// archival operation and must not be blocked by a provider-generation guard
	// that cannot exist for this historical row. Newer records retain the exact
	// digest check below.
	if legacyCustody && errors.Is(err, vmleases.ErrResourceGenerationUnavailable) {
		digest = ""
	}
	archived := vmlease.DesiredStateArchived
	resolvedAt := time.Now().UTC().Format(time.RFC3339)
	patched, err := s.Leases.Patch(ctx, tenantID, req.LeaseID, vmleases.PatchRequest{
		DesiredState:                     &archived,
		Cancel:                           true,
		ExpectedResourceGenerationDigest: digest,
		Metadata: map[string]string{
			"custody_resolution_status": "resolved",
			"custody_resolution_reason": "owner_confirmed_provider_cleanup",
			"custody_resolved_at":       resolvedAt,
			"custody_resolved_by":       actor,
		},
	})
	if err != nil {
		return nil, err
	}
	if recorder, ok := s.Leases.(OperationRecorder); ok {
		_ = recorder.RecordOperation(ctx, vmleases.OperationEvent{
			TenantID: tenantID, LeaseID: req.LeaseID, EventType: vmleases.OperationEventDecommission,
			Status: vmleases.OperationStatusCustodyResolved, Actor: actor,
			ResourceGenerationDigest: digest,
		})
	}
	return custodyResolutionResponse(tenantID, *patched), nil
}

func custodyResolutionResponse(tenantID string, lease vmlease.Lease) *RuntimeResponse {
	return &RuntimeResponse{
		TenantID: tenantID, LeaseID: string(lease.ID), Action: serverruntime.RuntimeActionDecommission,
		DesiredState: string(lease.DesiredState), ObservedState: "custody_resolved", LeaseState: "resolved",
	}
}
