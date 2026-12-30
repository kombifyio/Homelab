package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func (s *Service) Action(ctx context.Context, req ActionRequest) (*RuntimeResponse, error) {
	prepared, err := s.prepareAction(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.governed != nil {
		if err = s.recordGovernedAdmission(ctx, prepared.tenantID, req.LeaseID, req.governed, prepared.confirmedDecommissionDigest); err != nil {
			return nil, err
		}
	}
	if resp, handled, day2Err := s.day2Action(ctx, req, prepared); handled {
		return resp, day2Err
	}
	if resp, handled, replayErr := s.confirmedDecommissionReplayShortCircuit(ctx, req, prepared); handled {
		return resp, replayErr
	}
	if resp, handled, shortCircuitErr := s.decommissionShortCircuit(ctx, prepared.tenantID, prepared.lease, prepared.offeringID, req); handled {
		return resp, leaseDecommissionError(prepared.lease, shortCircuitErr)
	}
	if resp, handled, shortCircuitErr := s.persistedSSHInfoShortCircuit(ctx, req, prepared); handled {
		return resp, shortCircuitErr
	}
	resp, err := s.executeRuntimeAction(ctx, req, prepared)
	if err == nil && req.Action == serverruntime.RuntimeActionStatus {
		s.attachLatestPower(ctx, prepared.tenantID, resp)
	}
	return resp, leaseDecommissionError(prepared.lease, err)
}

type preparedRuntimeAction struct {
	tenantID                     string
	lease                        *vmlease.Lease
	offeringID                   serverruntime.RuntimeOfferingID
	confirmedDecommissionDigest  string
	decommissionClaimPreexisting bool
}

func (s *Service) prepareAction(ctx context.Context, req ActionRequest) (*preparedRuntimeAction, error) {
	if err := s.validateActionDependencies(req); err != nil {
		return nil, err
	}
	tenantID, lease, offeringID, err := s.loadAuthorizedActionLease(ctx, req)
	if err != nil {
		return nil, err
	}
	if req.Action == serverruntime.RuntimeActionStart {
		// A billing hold refuses every start, internal ones included, until
		// Cloud reinstates the account. It is checked before the entitlement
		// so the owner learns the real cause.
		if holdErr := s.billingHoldRefusesStart(ctx, tenantID, string(lease.ID)); holdErr != nil {
			s.recordDay2Operation(ctx, tenantID, lease.ID, strings.TrimSpace(req.UserID), vmleases.OperationStatusFailed, holdErr.Error())
			return nil, holdErr
		}
	}
	if err = s.validateForceReconciliation(req); err != nil {
		return nil, err
	}
	if err = s.ensureActionFeatures(ctx, req, *lease); err != nil {
		return nil, err
	}
	if !s.day2ActionConfigured(req.Action) {
		if err = validateRuntimeActionSupport(s.Runtime, req.Action); err != nil {
			return nil, err
		}
	}
	lease, confirmedDigest, claimPreexisting, err := s.prepareDecommissionGeneration(ctx, tenantID, lease, req)
	if err != nil {
		return nil, err
	}
	return &preparedRuntimeAction{
		tenantID:                     tenantID,
		lease:                        lease,
		offeringID:                   offeringID,
		confirmedDecommissionDigest:  confirmedDigest,
		decommissionClaimPreexisting: claimPreexisting,
	}, nil
}

// validateActionDependencies refuses an action whose execution path needs a
// dependency this service was not given.
//
// Runtime may be the native Runtime Inventory projection in production or a
// bounded legacy client in tests/self-hosted compatibility paths. Provider
// mutations never depend on that client: Homelab provider control remains the
// sole executable authority.
//
// Native ordinary and forced decommission enqueue generation-bound provider
// reconciliation before canceling the lease. When that durable path is absent,
// the legacy ordinary path still requires Runtime while force reaches the
// reconciliation-specific error instead of reporting a misleading client 503.
func (s *Service) validateActionDependencies(req ActionRequest) error {
	if s == nil || s.Leases == nil {
		return vmleases.ErrEnrollmentRequired
	}
	if s.Runtime != nil || actionRunsWithoutRuntimeClient(req) ||
		(req.Action == serverruntime.RuntimeActionDecommission && s.ForceDecommissionReady()) {
		return nil
	}
	return ErrRuntimeClient
}

// actionRunsWithoutRuntimeClient reports whether this request is served by a
// path that never calls the runtime client.
func actionRunsWithoutRuntimeClient(req ActionRequest) bool {
	if req.Action == serverruntime.RuntimeActionSSHInfo {
		return true
	}
	return req.Action == serverruntime.RuntimeActionDecommission && req.Force
}

func validateRuntimeActionSupport(client RuntimeClient, action serverruntime.RuntimeAction) error {
	if action == serverruntime.RuntimeActionDecommission || action == serverruntime.RuntimeActionSSHInfo {
		return nil
	}
	authority, ok := client.(canonicalRuntimeActionAuthority)
	if !ok {
		return nil
	}
	return authority.validateRuntimeAction(action)
}

func (s *Service) loadAuthorizedActionLease(ctx context.Context, req ActionRequest) (string, *vmlease.Lease, serverruntime.RuntimeOfferingID, error) {
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" {
		return "", nil, "", vmleases.ErrTenantRequired
	}
	inventory, ok := s.Leases.(LeaseInventoryReader)
	if !ok {
		return "", nil, "", vmleases.ErrLeaseInventoryUnavailable
	}
	record, err := inventory.GetInventory(ctx, tenantID, req.LeaseID)
	if err != nil {
		return "", nil, "", err
	}
	lease := &record.Lease
	if req.governed != nil {
		if err = req.governed.authorize(*lease, req, tenantID); err != nil {
			return "", nil, "", err
		}
	} else if !canAccessLease(*lease, strings.TrimSpace(req.UserID), tenantID) {
		return "", nil, "", ErrForbidden
	}
	nativeStop := vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) && s.ownerNativeStop(req, *lease)
	if !record.NativeActive() && !nativeStop && !ownerProviderControlDecommission(*record, req) {
		return "", nil, "", ErrExecutionAuthorityInactive
	}
	requireEnrollment := !(nativeStop && !record.NativeActive())
	if authority, ok := s.Runtime.(canonicalRuntimeActionAuthority); ok && authority.enrollmentAuthoritative() && record.NativeActive() {
		requireEnrollment = false
	}
	offeringID, err := validateMonthlyRuntimeLease(*lease, req.Action, requireEnrollment)
	if err != nil {
		return "", nil, "", err
	}
	if guardErr := demoGuardForAction(*lease, req); guardErr != nil {
		return "", nil, "", leaseDecommissionError(lease, guardErr)
	}
	if s.SupportReplacementFence != nil &&
		(req.Action == serverruntime.RuntimeActionDecommission || req.Action == serverruntime.RuntimeActionStart) {
		if fenceErr := s.SupportReplacementFence.CheckSupportReplacementLeaseFence(ctx, tenantID, string(req.LeaseID), req.Action); fenceErr != nil {
			return "", nil, "", leaseDecommissionError(lease, fmt.Errorf("%w: %v", ErrDecommissionBlockedProtected, fenceErr))
		}
	}
	return tenantID, lease, offeringID, nil
}

func (s *Service) ownerNativeStop(req ActionRequest, lease vmlease.Lease) bool {
	return s.Power != nil && req.Action == serverruntime.RuntimeActionStop &&
		lease.CancelledAt == nil && lease.DesiredState == vmlease.DesiredStateRunning &&
		strings.TrimSpace(lease.Subject.ID) == strings.TrimSpace(req.UserID)
}

func ownerProviderControlDecommission(record vmleases.LeaseInventoryRecord, req ActionRequest) bool {
	return vmleases.IsHomelabProviderControlExecutionAuthority(record.ExecutionAuthority) &&
		req.Action == serverruntime.RuntimeActionDecommission
}

func (s *Service) validateForceReconciliation(req ActionRequest) error {
	if req.Action != serverruntime.RuntimeActionDecommission || !req.Force {
		return nil
	}
	if !s.ForceDecommissionReady() {
		// Check this before claiming the resource generation. A 503 response
		// from the fail-closed production path must not mutate even metadata.
		return ErrReconciliationUnavailable
	}
	return nil
}

func (s *Service) ensureActionFeatures(ctx context.Context, req ActionRequest, lease vmlease.Lease) error {
	if req.Action == serverruntime.RuntimeActionDecommission || req.Internal || s.ownerNativeStop(req, lease) {
		return nil
	}
	return s.ensureFeatures(ctx, strings.TrimSpace(req.UserID), lease)
}

func (s *Service) prepareDecommissionGeneration(ctx context.Context, tenantID string, lease *vmlease.Lease, req ActionRequest) (*vmlease.Lease, string, bool, error) {
	if req.Action != serverruntime.RuntimeActionDecommission {
		return lease, "", false, nil
	}
	confirmedDigest, err := vmleases.ResourceGenerationDigest(tenantID, *lease)
	if err != nil {
		return nil, "", false, fmt.Errorf("%w: %v", ErrDecommissionGenerationUnavailable, err)
	}
	if err = validateDecommissionGenerationRequest(req, *lease, confirmedDigest); err != nil {
		return nil, "", false, err
	}
	claimPreexisting := strings.TrimSpace(lease.Metadata[vmleases.MetadataKeyDecommissionClaimDigest]) != ""
	if lease.CancelledAt != nil {
		return lease, confirmedDigest, claimPreexisting, nil
	}
	lease, err = s.Leases.Patch(ctx, tenantID, req.LeaseID, vmleases.PatchRequest{
		ExpectedResourceGenerationDigest: confirmedDigest,
		ClaimDecommission:                true,
	})
	if err != nil {
		return nil, "", false, err
	}
	return lease, confirmedDigest, claimPreexisting, nil
}

// confirmedDecommissionReplayShortCircuit closes the crash window between a
// durable provider-success journal write and lease finalization. The exact
// generation proof is checked after the generation claim and before any
// runtime/provider call. A replay only performs the generation-CAS authority
// update; it never asks the provider to decommission the same resource again.
func (s *Service) confirmedDecommissionReplayShortCircuit(ctx context.Context, req ActionRequest, prepared *preparedRuntimeAction) (*RuntimeResponse, bool, error) {
	if req.Action != serverruntime.RuntimeActionDecommission || prepared.lease.CancelledAt != nil {
		return nil, false, nil
	}
	reader, ok := s.Leases.(ConfirmedDecommissionReader)
	if !ok {
		if prepared.decommissionClaimPreexisting {
			return nil, true, ErrDecommissionJournalUnavailable
		}
		return nil, false, nil
	}
	confirmed, err := reader.HasConfirmedDecommission(ctx, prepared.tenantID, req.LeaseID, prepared.confirmedDecommissionDigest)
	if err != nil {
		if errors.Is(err, vmleases.ErrOperationJournalUnavailable) && !prepared.decommissionClaimPreexisting {
			return nil, false, nil
		}
		if errors.Is(err, vmleases.ErrOperationJournalUnavailable) {
			return nil, true, fmt.Errorf("%w: %v", ErrDecommissionJournalUnavailable, err)
		}
		return nil, true, err
	}
	if !confirmed {
		return nil, false, nil
	}
	metadata := map[string]string{
		"runtime_last_action":    string(serverruntime.RuntimeActionDecommission),
		"runtime_lease_state":    leaseStateCancelled,
		"runtime_observed_state": runtimeObservedStateNotFound,
	}
	if req.governed != nil {
		for key, value := range req.governed.metadata(prepared.lease.Metadata) {
			metadata[key] = value
		}
	}
	lease, err := s.Leases.Patch(ctx, prepared.tenantID, req.LeaseID, vmleases.PatchRequest{
		Cancel:                           true,
		ExpectedResourceGenerationDigest: prepared.confirmedDecommissionDigest,
		Metadata:                         metadata,
	})
	if err != nil {
		return nil, true, err
	}
	resp := cancelledDecommissionResponse(prepared.tenantID, *lease, prepared.offeringID, req.Action)
	logRuntimeAction(prepared.tenantID, req.LeaseID, strings.TrimSpace(req.UserID), req.Action, resp, nil)
	return publicRuntimeResponse(resp, *lease), true, nil
}

func validateDecommissionGenerationRequest(req ActionRequest, lease vmlease.Lease, confirmedDigest string) error {
	expectedDigest := strings.TrimSpace(req.ExpectedResourceGenerationDigest)
	if expectedDigest != "" && expectedDigest != confirmedDigest {
		return vmleases.ErrResourceGenerationSuperseded
	}
	if !req.ReconcileClaimedDecommission {
		return nil
	}
	if !req.Internal || expectedDigest == "" {
		return ErrForbidden
	}
	if strings.TrimSpace(lease.Metadata[vmleases.MetadataKeyDecommissionClaimDigest]) != expectedDigest {
		return vmleases.ErrResourceGenerationSuperseded
	}
	return nil
}

func (s *Service) persistedSSHInfoShortCircuit(ctx context.Context, req ActionRequest, prepared *preparedRuntimeAction) (*RuntimeResponse, bool, error) {
	if req.Action != serverruntime.RuntimeActionSSHInfo || req.Internal {
		return nil, false, nil
	}
	resp := persistedSSHInfoResponse(prepared.tenantID, *prepared.lease, prepared.offeringID, req.Action)
	if resp == nil {
		return nil, false, nil
	}
	resp.SSHEnabled = s.ownerSSHAccessEnabled(ctx, prepared.tenantID, string(prepared.lease.ID))
	actor := strings.TrimSpace(req.UserID)
	logRuntimeAction(prepared.tenantID, req.LeaseID, actor, req.Action, resp, nil)
	if err := s.recordRuntimeAction(ctx, prepared.tenantID, req.LeaseID, actor, req.Action, nil); err != nil {
		return nil, true, err
	}
	return publicRuntimeResponse(resp, *prepared.lease), true, nil
}
