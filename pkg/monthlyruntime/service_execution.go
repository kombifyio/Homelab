package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/providercatalog"
	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

func (s *Service) executeRuntimeAction(ctx context.Context, req ActionRequest, prepared *preparedRuntimeAction) (*RuntimeResponse, error) {
	if s.Runtime == nil {
		return nil, ErrRuntimeClient
	}
	lease, err := s.patchRuntimeDesiredState(ctx, prepared.tenantID, req.LeaseID, prepared.lease, req.Action, prepared.confirmedDecommissionDigest)
	if err != nil {
		return nil, err
	}
	actionCtx, cancel := context.WithTimeout(ctx, runtimeActionTimeoutFor(req.Action))
	defer cancel()
	runtimeReq := serverruntime.LeaseRuntimeActionRequest{
		TenantID:   prepared.tenantID,
		OwnerID:    strings.TrimSpace(lease.Subject.ID),
		LeaseID:    string(lease.ID),
		Action:     req.Action,
		OfferingID: prepared.offeringID,
		Metadata:   cloneMetadata(lease.Metadata),
	}
	resp, runtimeErr := s.runtimeActionWithRetry(actionCtx, runtimeReq)
	actor := strings.TrimSpace(req.UserID)
	logRuntimeAction(prepared.tenantID, req.LeaseID, actor, req.Action, resp, runtimeErr)
	if recordErr := s.recordRuntimeActionResult(ctx, prepared.tenantID, req, actor, prepared.confirmedDecommissionDigest, runtimeErr); recordErr != nil {
		return nil, recordErr
	}
	if runtimeErr != nil {
		return nil, decommissionResultError(req.Action, runtimeErr)
	}
	return s.finishRuntimeAction(ctx, prepared.tenantID, req, lease, resp, prepared.confirmedDecommissionDigest)
}

func (s *Service) recordRuntimeActionResult(ctx context.Context, tenantID string, req ActionRequest, actor, confirmedDecommissionDigest string, runtimeErr error) error {
	if runtimeErr == nil && req.Action == serverruntime.RuntimeActionDecommission {
		// This distinct event is the durable proof that the normal provider
		// decommission path returned successfully. Persist it before canceling
		// the lease so a journal failure cannot hide an unproven teardown behind
		// a canceled lease. Force and already-canceled short circuits keep their
		// runtime_action events and never reach this branch.
		return s.recordConfirmedDecommission(ctx, tenantID, req.LeaseID, actor, confirmedDecommissionDigest)
	}
	recordErr := s.recordRuntimeAction(ctx, tenantID, req.LeaseID, actor, req.Action, runtimeErr)
	if runtimeErr == nil {
		return recordErr
	}
	return nil
}

func (s *Service) finishRuntimeAction(ctx context.Context, tenantID string, req ActionRequest, lease *vmlease.Lease, resp *serverruntime.LeaseRuntimeActionResponse, confirmedDecommissionDigest string) (*RuntimeResponse, error) {
	var err error
	if req.Action == serverruntime.RuntimeActionDecommission {
		lease, err = s.Leases.Patch(ctx, tenantID, req.LeaseID, vmleases.PatchRequest{
			Cancel:                           true,
			ExpectedResourceGenerationDigest: confirmedDecommissionDigest,
		})
		if err != nil {
			return nil, err
		}
	}
	metadata := runtimeActionMetadata(resp, req.Action)
	canonical := s.canonicalEnrollment()
	if canonical {
		// After native cutover the database rejects any change to legacy
		// executor/enrollment metadata; enrollment is read from the canonical
		// server aggregate instead of being written back onto the lease.
		dropLegacyEnrollmentMetadata(metadata)
	}
	if len(metadata) > 0 {
		lease, err = s.Leases.Patch(ctx, tenantID, req.LeaseID, vmleases.PatchRequest{
			Metadata:                         metadata,
			ExpectedResourceGenerationDigest: confirmedDecommissionDigest,
		})
		if err != nil {
			return nil, err
		}
	}
	out := publicRuntimeResponse(resp, *lease)
	if canonical && req.Action == serverruntime.RuntimeActionStatus && reconnectProvesEnrollment(resp) {
		out.EnrollmentStatus = enrollmentStatusEnrolled
	}
	return out, nil
}

// canonicalEnrollment reports whether enrollment is owned by the native
// server aggregate rather than lease metadata.
func (s *Service) canonicalEnrollment() bool {
	authority, ok := s.Runtime.(canonicalRuntimeActionAuthority)
	return ok && authority.enrollmentAuthoritative()
}

func dropLegacyEnrollmentMetadata(metadata map[string]string) {
	for key := range metadata {
		if strings.HasPrefix(key, "runtime_enrollment_") || strings.HasPrefix(key, "executor_") ||
			key == "runtime_execution_authority_provenance" {
			delete(metadata, key)
		}
	}
}

func runtimeActionTimeoutFor(action serverruntime.RuntimeAction) time.Duration {
	if action == serverruntime.RuntimeActionDecommission {
		return decommissionRuntimeActionTimeout
	}
	return runtimeActionTimeout
}

func (s *Service) patchRuntimeDesiredState(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, lease *vmlease.Lease, action serverruntime.RuntimeAction, expectedResourceGenerationDigest string) (*vmlease.Lease, error) {
	desired, ok := desiredStateForRuntimeAction(action)
	if !ok {
		return lease, nil
	}
	return s.Leases.Patch(ctx, tenantID, leaseID, vmleases.PatchRequest{
		DesiredState:                     &desired,
		ExpectedResourceGenerationDigest: expectedResourceGenerationDigest,
	})
}

func desiredStateForRuntimeAction(action serverruntime.RuntimeAction) (vmlease.DesiredState, bool) {
	switch action {
	case serverruntime.RuntimeActionStart:
		return vmlease.DesiredStateRunning, true
	case serverruntime.RuntimeActionStop:
		return vmlease.DesiredStateStopped, true
	default:
		return "", false
	}
}

func (s *Service) runtimeActionWithRetry(ctx context.Context, req serverruntime.LeaseRuntimeActionRequest) (*serverruntime.LeaseRuntimeActionResponse, error) {
	resp, err := s.Runtime.RuntimeAction(ctx, req)
	if err == nil || req.Action != serverruntime.RuntimeActionDecommission || !isTransientRuntimeActionError(err) {
		return resp, err
	}
	lastErr := err
	for _, delay := range decommissionRuntimeRetryDelays {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		resp, err = s.Runtime.RuntimeAction(ctx, req)
		if err == nil || !isTransientRuntimeActionError(err) {
			return resp, err
		}
		lastErr = err
	}
	return nil, lastErr
}

func isTransientRuntimeActionError(err error) bool {
	if err == nil {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, pattern := range []string{
		"returned 502",
		"returned 503",
		"returned 504",
		"bad gateway",
		"service unavailable",
		"gateway timeout",
		"connection refused",
		"connection reset",
		"server closed idle connection",
		"context deadline exceeded",
		"i/o timeout",
		"timeout awaiting response headers",
		"eof",
	} {
		if strings.Contains(text, pattern) {
			return true
		}
	}
	return false
}

func cancelledDecommissionResponse(tenantID string, lease vmlease.Lease, offeringID serverruntime.RuntimeOfferingID, action serverruntime.RuntimeAction) *serverruntime.LeaseRuntimeActionResponse {
	state := firstNonEmpty(lease.Metadata["runtime_observed_state"], runtimeObservedStateNotFound)
	leaseState := leaseStateCancelled
	if state == runtimeObservedStateReconciliationPending {
		leaseState = state
	}
	return &serverruntime.LeaseRuntimeActionResponse{
		TenantID:      tenantID,
		LeaseID:       string(lease.ID),
		Action:        action,
		OfferingID:    offeringID,
		DesiredState:  string(lease.DesiredState),
		ObservedState: state,
		LeaseState:    leaseState,
		Status:        &serverruntime.NodeStatus{ID: strings.TrimSpace(lease.Resource.EngineVMID), State: state},
	}
}

func normalizedOperationLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 100 {
		return 100
	}
	return limit
}

func logRuntimeAction(tenantID string, leaseID vmlease.LeaseID, actor string, action serverruntime.RuntimeAction, resp *serverruntime.LeaseRuntimeActionResponse, cause error) {
	args := []any{
		"tenant_id", strings.TrimSpace(tenantID),
		"lease_id", string(leaseID),
		"actor", strings.TrimSpace(actor),
		"action", string(action),
	}
	if cause != nil {
		slog.Error("monthly_runtime_action_failed", append(args, "error", cause.Error())...)
		return
	}
	if resp != nil {
		args = append(args,
			"desired_state", strings.TrimSpace(resp.DesiredState),
			"observed_state", strings.TrimSpace(resp.ObservedState),
			"lease_state", strings.TrimSpace(resp.LeaseState),
			"ssh_enabled", resp.SSHEnabled,
		)
	}
	slog.Info("monthly_runtime_action_completed", args...)
}

func validateMonthlyRuntimeLease(lease vmlease.Lease, action serverruntime.RuntimeAction, requireEnrollment bool) (serverruntime.RuntimeOfferingID, error) {
	if !IsMonthlyRuntimeMetadata(lease.Metadata) {
		return "", ErrInvalidLease
	}
	offeringID := OfferingIDFromMetadata(lease.Metadata)
	if _, ok := OfferingByID(offeringID); !ok {
		return "", ErrInvalidLease
	}
	if err := providercatalog.ValidateNoLegacyProviderFields(
		lease.Metadata[MetadataKeyLeaseProvider],
		lease.Metadata[MetadataKeySimulateProviderID],
	); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidLease, err)
	}
	if _, err := providercatalog.ResolveCanonicalProviderID(
		strings.TrimSpace(lease.Resource.ProviderID),
		strings.TrimSpace(lease.Metadata[MetadataKeyProviderID]),
	); err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidLease, err)
	}
	if action == serverruntime.RuntimeActionDecommission {
		return offeringID, nil
	}
	if requireEnrollment && strings.TrimSpace(lease.Metadata["runtime_enrollment_status"]) != enrollmentStatusEnrolled {
		return "", ErrEnrollmentPending
	}
	return offeringID, nil
}

func (s *Service) ensureFeatures(ctx context.Context, userID string, lease vmlease.Lease) error {
	// The test-only gate that admits a managed runtime's creation
	// (EvaluateManagedRuntimeEntitlement) also admits its owner's Day-2 actions;
	// every other environment keeps the signed feature check.
	if s.Features == nil || LocalManagedRuntimeE2EAllowed() {
		return nil
	}
	providerID := strings.TrimSpace(lease.Resource.ProviderID)
	if providerID == "" {
		providerID = ProviderFromMetadata(lease.Metadata)
	}
	featureCtx := monthlyRuntimeFeatureContext(ctx, userID, lease)
	for _, featureKey := range RequiredFeatureKeys() {
		enabled, err := s.Features.IsEnabled(featureCtx, featureKey, userID)
		if err != nil {
			return err
		}
		if !enabled {
			return &FeatureDisabledError{FeatureKey: featureKey, ProviderID: providerID}
		}
	}
	return nil
}

func monthlyRuntimeFeatureContext(ctx context.Context, userID string, lease vmlease.Lease) context.Context {
	if strings.TrimSpace(lease.Subject.OrgID) == "" {
		return ctx
	}
	if id := identity.FromContext(ctx); id != nil && strings.TrimSpace(id.OrgID) != "" {
		return ctx
	}
	return identity.NewContext(ctx, &identity.Identity{
		UserID: strings.TrimSpace(userID),
		OrgID:  strings.TrimSpace(lease.Subject.OrgID),
	})
}

func canAccessLease(lease vmlease.Lease, userID, tenantID string) bool {
	if strings.TrimSpace(lease.Subject.OrgID) != tenantID {
		return false
	}
	if userID == "" {
		return false
	}
	if strings.TrimSpace(lease.Subject.ID) == userID {
		return true
	}
	return lease.Subject.Kind == vmlease.SubjectOrg
}

func (s *Service) recordRuntimeAction(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, actor string, action serverruntime.RuntimeAction, cause error) error {
	recorder, ok := s.Leases.(OperationRecorder)
	if !ok {
		return nil
	}
	status := operationStatusForAction(action)
	errorText := ""
	if cause != nil {
		status = vmleases.OperationStatusFailed
		errorText = cause.Error()
	}
	return recorder.RecordOperation(ctx, vmleases.OperationEvent{
		TenantID:  tenantID,
		LeaseID:   leaseID,
		EventType: vmleases.OperationEventRuntimeAction,
		Status:    status,
		Actor:     actor,
		Error:     errorText,
	})
}

func (s *Service) recordReconciliationPending(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, actor, resourceGenerationDigest string) error {
	recorder, ok := s.Leases.(OperationRecorder)
	if !ok {
		return nil
	}
	return recorder.RecordOperation(ctx, vmleases.OperationEvent{
		TenantID:                 tenantID,
		LeaseID:                  leaseID,
		EventType:                vmleases.OperationEventDecommission,
		Status:                   vmleases.OperationStatusPending,
		Actor:                    actor,
		ResourceGenerationDigest: resourceGenerationDigest,
	})
}

func (s *Service) recordConfirmedDecommission(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, actor, resourceGenerationDigest string) error {
	recorder, ok := s.Leases.(StrictOperationRecorder)
	if !ok {
		return ErrDecommissionJournalUnavailable
	}
	err := recorder.RecordOperationStrict(ctx, vmleases.OperationEvent{
		TenantID:                 tenantID,
		LeaseID:                  leaseID,
		EventType:                vmleases.OperationEventDecommission,
		Status:                   vmleases.OperationStatusDecommissioned,
		Actor:                    actor,
		ResourceGenerationDigest: resourceGenerationDigest,
	})
	if errors.Is(err, vmleases.ErrOperationJournalUnavailable) {
		return fmt.Errorf("%w: %v", ErrDecommissionJournalUnavailable, err)
	}
	return err
}

func operationStatusForAction(action serverruntime.RuntimeAction) string {
	switch action {
	case serverruntime.RuntimeActionStart:
		return vmleases.OperationStatusStarted
	case serverruntime.RuntimeActionStop:
		return vmleases.OperationStatusStopped
	case serverruntime.RuntimeActionEnableSSH:
		return vmleases.OperationStatusSSHEnabled
	case serverruntime.RuntimeActionDisableSSH:
		return vmleases.OperationStatusSSHDisabled
	case serverruntime.RuntimeActionSSHInfo:
		return vmleases.OperationStatusSSHInfoRequested
	case serverruntime.RuntimeActionDecommission:
		return vmleases.OperationStatusDecommissioned
	default:
		return vmleases.OperationStatusStatusRequested
	}
}
