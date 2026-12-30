package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/serverruntime"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// A governed decommission tears down a managed lease as system work, without
// its owner. It is the owner decommission with a different admission: the
// same generation claim, kombify.me address removal, native provider-control
// teardown and cleanup readback. No human request reaches it. Its callers each
// carry their own reason:
//
//   - account_erasure: the Cloud data-subject coordinator delivers a confirmed
//     account erasure, service authenticated; it reaches only leases owned by
//     the erased user (subject kind user).
//   - product_reset: the Cloud data-subject coordinator delivers a Homelab
//     product reset, service authenticated; it reaches only leases owned by
//     that user (subject kind user) and never writes an account_erasure proof.
//   - billing_export_window_expired: the day-30 sweep (billing_export_sweep.go)
//     removes a billing-suspended server whose terms 17.2 export window ended;
//     it reaches user- and organization-owned managed leases alike.

// GovernedReason names why a lease is decommissioned without its owner.
type GovernedReason string

const (
	// GovernedReasonAccountErasure: the owner's confirmed account erasure
	// reached Homelab, which removes provider resources before erasing.
	GovernedReasonAccountErasure GovernedReason = "account_erasure"
	// GovernedReasonProductReset: the owner's Homelab product reset reached
	// Homelab. A reset is never confirmed account erasure and carries its own
	// journal reason and request evidence.
	GovernedReasonProductReset GovernedReason = "product_reset"
	GovernedReasonRunExpired   GovernedReason = "managed_run_expired"
	// GovernedReasonBillingExportWindowExpired: the terms 17.2 export window
	// of a billing-suspended server ended, so the day-30 cleanup sweep removes
	// the stopped server (billing_export_sweep.go).
	GovernedReasonBillingExportWindowExpired GovernedReason = "billing_export_window_expired"
)

const (
	// Lease metadata that records a governed admission next to the lease.
	MetadataKeyGovernedReason   = "provider_decommission_governed_reason"
	MetadataKeyGovernedActor    = "provider_decommission_governed_by"
	MetadataKeyGovernedEvidence = "provider_decommission_governed_evidence"
	MetadataKeyGovernedAt       = "provider_decommission_governed_at"

	// OperationEventGovernedDecommission is the durable journal record of a
	// governed admission: actor is the service actor, status the governed
	// reason. It is written before provider teardown is admitted.
	OperationEventGovernedDecommission = "governed_decommission"

	governedEvidenceErasurePrefix = "datasubject_erase_request:"
	governedEvidenceResetPrefix   = "datasubject_reset_request:"
	governedEvidenceBillingPrefix = "billing_export_window_ends_at:"
)

var (
	// ErrGovernedOwnerMismatch refuses a request whose named owner, tenant or
	// owner kind does not match the lease.
	ErrGovernedOwnerMismatch = errors.New("monthlyruntime: lease owner does not match the governed request")
	// ErrGovernedRequestInvalid refuses a malformed governed request.
	ErrGovernedRequestInvalid = errors.New("monthlyruntime: governed decommission request is invalid")
)

// LeaseInventoryLister lists every lease of one tenant with its execution
// authority. The account-erasure cascade uses it to find the erased subject's
// managed leases.
type LeaseInventoryLister interface {
	ListInventoryByTenant(ctx context.Context, tenantID string) ([]vmleases.LeaseInventoryRecord, error)
}

// governedDecommissionRequest asks for the governed decommission of one lease.
// TenantID, LeaseID and OwnerSubjectID must all name the same lease: the
// caller states whose lease it means and the service refuses any mismatch.
type governedDecommissionRequest struct {
	TenantID       string
	LeaseID        vmlease.LeaseID
	OwnerSubjectID string
	// Actor names who decommissions: "service:<name>".
	Actor  string
	Reason GovernedReason
	// ErasureRequestID is the data-subject request id (account erasure).
	ErasureRequestID string
	// ResetRequestID is the data-subject request id (Homelab product reset).
	ResetRequestID string
	// ExportWindowEndsAt is the ended export window of the billing hold
	// (billing export window expiry).
	ExportWindowEndsAt time.Time
	RunExpiresAt       time.Time
}

// governedAdmission travels inside ActionRequest. It is unexported, so only
// the governed callers in this package (the account-erasure cascade and the
// day-30 billing export sweep) can replace the owner-visibility check with it.
type governedAdmission struct {
	ownerSubjectID string
	actor          string
	reason         GovernedReason
	evidence       string
	admittedAt     time.Time
}

// metadata returns the governed record for the lease. The first governed
// admission of a generation stays recorded; a repeat call only adds its own
// journal event.
func (g *governedAdmission) metadata(current map[string]string) map[string]string {
	if strings.TrimSpace(current[MetadataKeyGovernedReason]) != "" {
		return nil
	}
	return map[string]string{
		MetadataKeyGovernedReason:   string(g.reason),
		MetadataKeyGovernedActor:    g.actor,
		MetadataKeyGovernedEvidence: g.evidence,
		MetadataKeyGovernedAt:       g.admittedAt.UTC().Format(time.RFC3339),
	}
}

// authorize replaces canAccessLease for a governed request: the lease must be
// the named owner's lease in the named tenant, and the request must be a plain
// decommission (no internal continuation, no force). An account_erasure or
// product_reset admission additionally requires a user-owned lease; a
// billing_export_window_expired admission accepts a user- or organization-owned
// lease.
func (g *governedAdmission) authorize(lease vmlease.Lease, req ActionRequest, tenantID string) error {
	if req.Action != serverruntime.RuntimeActionDecommission || req.Internal ||
		req.ReconcileClaimedDecommission || req.Force {
		return ErrForbidden
	}
	if strings.TrimSpace(lease.Subject.OrgID) != tenantID || strings.TrimSpace(lease.Subject.ID) != g.ownerSubjectID {
		return ErrGovernedOwnerMismatch
	}
	if g.reason == GovernedReasonRunExpired && (lease.Metadata[vmlease.MetadataRunID] == "" || lease.ValidUntil.IsZero() || g.admittedAt.Before(lease.ValidUntil) || g.evidence != "managed_run_expires_at:"+lease.ValidUntil.UTC().Format(time.RFC3339)) {
		return ErrGovernedRequestInvalid
	}
	// An account erasure or product reset names a user; a billing hold may stand
	// on any managed server of the account, including an organization's.
	if (g.reason == GovernedReasonAccountErasure || g.reason == GovernedReasonProductReset) && lease.Subject.Kind != vmlease.SubjectUser {
		return ErrGovernedOwnerMismatch
	}
	return nil
}

var (
	governedActorPattern     = regexp.MustCompile(`^service:[^\s]{1,256}$`)
	governedRequestIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// governedDecommission admits one lease of a governed caller (the erasure
// cascade or the day-30 billing export sweep) and runs it through the owner
// decommission path. Repeating it for the same generation
// is idempotent: provider control keys its teardown on the exact resource
// generation.
func (s *Service) governedDecommission(ctx context.Context, req governedDecommissionRequest) error {
	admission, err := s.admitGoverned(req)
	if err != nil {
		return err
	}
	_, err = s.Action(ctx, ActionRequest{
		TenantID: strings.TrimSpace(req.TenantID),
		UserID:   admission.actor,
		LeaseID:  req.LeaseID,
		Action:   serverruntime.RuntimeActionDecommission,
		governed: admission,
	})
	return err
}

func (s *Service) admitGoverned(req governedDecommissionRequest) (*governedAdmission, error) {
	if s == nil || s.Leases == nil {
		return nil, vmleases.ErrEnrollmentRequired
	}
	admission := &governedAdmission{
		ownerSubjectID: strings.TrimSpace(req.OwnerSubjectID),
		actor:          strings.TrimSpace(req.Actor),
		reason:         req.Reason,
		admittedAt:     time.Now().UTC(),
	}
	if strings.TrimSpace(req.TenantID) == "" || strings.TrimSpace(string(req.LeaseID)) == "" ||
		admission.ownerSubjectID == "" || len(admission.ownerSubjectID) > 256 ||
		!governedActorPattern.MatchString(admission.actor) {
		return nil, ErrGovernedRequestInvalid
	}
	switch req.Reason {
	case GovernedReasonAccountErasure:
		erasureRequestID := strings.ToLower(strings.TrimSpace(req.ErasureRequestID))
		if !governedRequestIDPattern.MatchString(erasureRequestID) {
			return nil, ErrGovernedRequestInvalid
		}
		admission.evidence = governedEvidenceErasurePrefix + erasureRequestID
	case GovernedReasonProductReset:
		resetRequestID := strings.ToLower(strings.TrimSpace(req.ResetRequestID))
		if !governedRequestIDPattern.MatchString(resetRequestID) {
			return nil, ErrGovernedRequestInvalid
		}
		admission.evidence = governedEvidenceResetPrefix + resetRequestID
	case GovernedReasonRunExpired:
		if req.RunExpiresAt.IsZero() || admission.admittedAt.Before(req.RunExpiresAt) {
			return nil, ErrGovernedRequestInvalid
		}
		admission.evidence = "managed_run_expires_at:" + req.RunExpiresAt.UTC().Format(time.RFC3339)
	case GovernedReasonBillingExportWindowExpired:
		// Only an export window that has already ended admits the teardown.
		if req.ExportWindowEndsAt.IsZero() || admission.admittedAt.Before(req.ExportWindowEndsAt) {
			return nil, ErrGovernedRequestInvalid
		}
		admission.evidence = governedEvidenceBillingPrefix + req.ExportWindowEndsAt.UTC().Format(time.RFC3339)
	default:
		return nil, ErrGovernedRequestInvalid
	}
	// Governed teardown is only ever the native, durable provider-control
	// reconciliation; the legacy node-side path cannot prove provider absence.
	if !s.ForceDecommissionReady() {
		return nil, ErrReconciliationUnavailable
	}
	return admission, nil
}

// recordGovernedAdmission writes the governed audit event strictly, right
// after the generation claim and before any address removal, replay
// finalization or provider teardown: no governed effect happens without a
// durable record naming its actor and reason. Every governed call is recorded.
func (s *Service) recordGovernedAdmission(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, admission *governedAdmission, resourceGenerationDigest string) error {
	recorder, ok := s.Leases.(StrictOperationRecorder)
	if !ok {
		return ErrDecommissionJournalUnavailable
	}
	err := recorder.RecordOperationStrict(ctx, vmleases.OperationEvent{
		TenantID:                 tenantID,
		LeaseID:                  leaseID,
		EventType:                OperationEventGovernedDecommission,
		Status:                   string(admission.reason),
		Actor:                    admission.actor,
		ResourceGenerationDigest: resourceGenerationDigest,
	})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDecommissionJournalUnavailable, err)
	}
	slog.Info("governed_decommission_admitted",
		"tenant_id", tenantID, "lease_id", string(leaseID), "actor", admission.actor,
		"reason", string(admission.reason), "owner_evidence", admission.evidence)
	return nil
}

// ErasureLeaseRefusal is one lease the account-erasure cascade could not hand
// to provider control. Error names the lease and is for the caller only;
// RefusalReason is a fixed code without identifiers, safe to log.
type ErasureLeaseRefusal struct {
	LeaseID vmlease.LeaseID
	reason  string
	err     error
}

func (r *ErasureLeaseRefusal) Error() string         { return fmt.Sprintf("lease %s: %v", r.LeaseID, r.err) }
func (r *ErasureLeaseRefusal) Unwrap() error         { return r.err }
func (r *ErasureLeaseRefusal) RefusalReason() string { return r.reason }

// erasureRefusalReason is the closed list of refusal codes.
//
// execution_authority_unbound and execution_authority_legacy are correct
// refusals: the lease predates provider control, so no provider ledger exists
// that a teardown could run on or prove absence with. Such a lease stops
// blocking an erasure through its capacity retirement (migration 055, never
// dispatched) or the owner's custody resolution (ResolveCustody).
func erasureRefusalReason(state vmleases.LeaseAuthorityState, err error) string {
	switch {
	case errors.Is(err, ErrExecutionAuthorityInactive) && state == vmleases.LeaseAuthorityStateUnbound:
		return "execution_authority_unbound"
	case errors.Is(err, ErrExecutionAuthorityInactive) && state == vmleases.LeaseAuthorityStateLegacyQuarantined:
		return "execution_authority_legacy"
	case errors.Is(err, ErrExecutionAuthorityInactive):
		return "execution_authority_inactive"
	case errors.Is(err, ErrReconciliationUnavailable):
		return "reconciliation_unavailable"
	case errors.Is(err, ErrGovernedOwnerMismatch):
		return "owner_mismatch"
	case errors.Is(err, ErrGovernedRequestInvalid), errors.Is(err, ErrForbidden):
		return "request_invalid"
	case errors.Is(err, ErrInvalidLease):
		return "lease_metadata_invalid"
	case errors.Is(err, ErrDecommissionBlockedProtected):
		return "lease_protected"
	case errors.Is(err, ErrDecommissionGenerationUnavailable), errors.Is(err, vmleases.ErrResourceGenerationUnavailable),
		errors.Is(err, vmleases.ErrResourceGenerationDigest):
		return "generation_unavailable"
	case errors.Is(err, vmleases.ErrResourceGenerationSuperseded), errors.Is(err, vmleases.ErrResourceGenerationImmutable),
		errors.Is(err, vmleases.ErrDecommissionClaimImmutable):
		return "generation_superseded"
	case errors.Is(err, vmleases.ErrLeaseCancelled):
		return "lease_cancelled"
	case errors.Is(err, vmleases.ErrNotFound):
		return "lease_not_found"
	case errors.Is(err, ErrDecommissionJournalUnavailable):
		return "journal_unavailable"
	case errors.Is(err, ErrAddressDeregistrationFailed):
		return "address_removal_failed"
	case errors.Is(err, ErrDecommissionBlockedUnreachable):
		return "runtime_unreachable"
	case errors.Is(err, ErrDecommissionRefused):
		return "provider_absence_unproven"
	default:
		return "decommission_failed"
	}
}

// DecommissionErasedSubjectLeases is the account-erasure cascade: it admits
// the governed decommission of every managed lease the erased subject still
// owns in one tenant whose decommission is not yet admitted. Leases already
// handed to provider control (desired absent) are left to its reconciler. It
// returns the admitted lease ids and every per-lease refusal joined, so one
// failing lease never hides the others.
func (s *Service) DecommissionErasedSubjectLeases(ctx context.Context, tenantID, subjectID, actor, erasureRequestID string) ([]string, error) {
	return s.decommissionSubjectLeases(ctx, tenantID, subjectID, actor, GovernedReasonAccountErasure, erasureRequestID)
}

// DecommissionResetSubjectLeases is the Homelab product-reset cascade: it
// admits the governed decommission of every managed lease the subject still
// owns in one tenant with GovernedReasonProductReset so a product reset never
// records an account_erasure journal proof.
func (s *Service) DecommissionResetSubjectLeases(ctx context.Context, tenantID, subjectID, actor, resetRequestID string) ([]string, error) {
	return s.decommissionSubjectLeases(ctx, tenantID, subjectID, actor, GovernedReasonProductReset, resetRequestID)
}

func (s *Service) decommissionSubjectLeases(ctx context.Context, tenantID, subjectID, actor string, reason GovernedReason, requestID string) ([]string, error) {
	if s == nil || s.Leases == nil {
		return nil, vmleases.ErrEnrollmentRequired
	}
	tenantID, subjectID = strings.TrimSpace(tenantID), strings.TrimSpace(subjectID)
	if tenantID == "" || subjectID == "" {
		return nil, ErrGovernedRequestInvalid
	}
	lister, ok := s.Leases.(LeaseInventoryLister)
	if !ok {
		return nil, vmleases.ErrLeaseInventoryUnavailable
	}
	records, err := lister.ListInventoryByTenant(ctx, tenantID)
	if err != nil {
		return nil, err
	}
	var admitted []string
	var refusals []error
	for _, record := range records {
		lease := record.Lease
		if lease.Subject.Kind != vmlease.SubjectUser || strings.TrimSpace(lease.Subject.ID) != subjectID ||
			strings.TrimSpace(lease.Subject.OrgID) != tenantID || !IsMonthlyRuntimeMetadata(lease.Metadata) ||
			lease.DesiredState == vmlease.DesiredStateArchived {
			continue
		}
		req := governedDecommissionRequest{
			TenantID: tenantID, LeaseID: lease.ID, OwnerSubjectID: subjectID,
			Actor: actor, Reason: reason,
		}
		switch reason {
		case GovernedReasonAccountErasure:
			req.ErasureRequestID = requestID
		case GovernedReasonProductReset:
			req.ResetRequestID = requestID
		default:
			return nil, ErrGovernedRequestInvalid
		}
		if err := s.governedDecommission(ctx, req); err != nil {
			refusals = append(refusals, &ErasureLeaseRefusal{
				LeaseID: lease.ID, reason: erasureRefusalReason(record.AuthorityState, err), err: err,
			})
			continue
		}
		admitted = append(admitted, string(lease.ID))
	}
	return admitted, errors.Join(refusals...)
}
