package monthlyruntime

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// Billing suspension and the terms 17.2 export window (D-2026-12-03-04,
// beta COGS and abuse guardrails section 6.5).
//
// Cloud owns the billing facts: a lost dunning run, an open or lost chargeback
// dispute and the contract end of a canceled subscription
// (subscriptions.dispute_hold_ids, ended_at, export_window_ends_at). It tells
// Homelab over the service-authenticated internal route, and Homelab
//
//  1. records a durable billing hold on the canonical server BEFORE any
//     provider effect, so a server that cannot be stopped right now still
//     cannot be started again by its owner;
//  2. stops the managed server in place through the ledgered power reconcile.
//     A stop never deletes: the server, its data disk and its off-site backups
//     stay for the whole export window;
//  3. keeps the window open for 30 days after the contract end; a dispute on a
//     contract that has not ended keeps it open without a date. The owner reads
//     the window and requests the export bundle; bundle bytes are delivered
//     only from object storage, never through this control plane.
//
// A won dispute or a settled payment reinstates the server: the hold is
// lifted and the owner may start it again. Deleting the server and retiring
// its backups after the window is the day-30 sweep
// (billing_export_sweep.go).

const (
	// BillingHoldMetadataKey holds the record on the canonical RuntimeServer.
	BillingHoldMetadataKey = "billing_hold"

	BillingHoldStateSuspended  = "suspended"
	BillingHoldStateReinstated = "reinstated"

	// Billing suspension reasons. payment_failed is the end of dunning (Cloud
	// ended_cause payment_failed); during the dunning retries the server keeps
	// running and this route is not called. chargeback_dispute is an open or
	// lost dispute. contract_ended is any other contract end.
	BillingReasonPaymentFailed     = "payment_failed"
	BillingReasonChargebackDispute = "chargeback_dispute"
	BillingReasonContractEnded     = "contract_ended"

	// ExportWindowDuration is the terms 17.2 export window after the contract end.
	ExportWindowDuration = 30 * 24 * time.Hour

	// Export window states reported to the owner.
	ExportWindowStateNone   = "none"
	ExportWindowStateOpen   = "open"
	ExportWindowStateClosed = "closed"

	OperationStatusBillingSuspendRequested   = "billing_suspend_requested"
	OperationStatusBillingSuspended          = "billing_suspended"
	OperationStatusBillingSuspendFailed      = "billing_suspend_failed"
	OperationStatusBillingReinstateRequested = "billing_reinstate_requested"
	OperationStatusBillingReinstated         = "billing_reinstated"
	OperationStatusBillingReinstateFailed    = "billing_reinstate_failed"
	OperationStatusExportRequested           = "export_requested"

	// ExportDeliveryDirectObjectStorage names the only delivery of bundle
	// bytes: object storage, never a response of this control plane (Render
	// download prohibition, CI-CD-PLATFORM-STANDARD.md).
	ExportDeliveryDirectObjectStorage = "direct_object_storage"

	// BillingReinstateRefusedExportWindowExpired is the per-server outcome of
	// a reinstatement that names a server the day-30 export cleanup already
	// took over (billingExportTerminal): the hold is left untouched.
	BillingReinstateRefusedExportWindowExpired = "export_window_expired"

	billingReferenceMax = 128
	// billingEndedAtSkew bounds how far in the future a supplied contract end
	// may lie: Cloud dates it from Stripe's own clock.
	billingEndedAtSkew = 10 * time.Minute
)

// billingEndedAtFloor is the earliest plausible supplied contract end; no
// managed contract predates it.
var billingEndedAtFloor = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

var (
	// ErrBillingHoldUnavailable is returned before any change when the hold
	// store, the power controller or the operation journal is not composed.
	ErrBillingHoldUnavailable = errors.New("monthlyruntime: billing suspension is not available")
	// ErrBillingHoldInvalid rejects a request with a missing or ambiguous
	// scope, tenant, operator or reason.
	ErrBillingHoldInvalid = errors.New("monthlyruntime: billing suspension request is invalid")
	// ErrBillingHoldUnreadable: the durable hold could not be read. Owner
	// starts and export requests fail closed on it.
	ErrBillingHoldUnreadable = fmt.Errorf("%w: hold record unavailable", ErrBillingHoldUnavailable)
	// ErrBillingAuditUnavailable: the journal did not accept the request, so
	// nothing changed.
	ErrBillingAuditUnavailable = fmt.Errorf("%w: operation journal unavailable", ErrBillingHoldUnavailable)
	// ErrBillingSuspended refuses an owner start of a server under a billing
	// hold.
	ErrBillingSuspended = errors.New("monthlyruntime: server is suspended for billing")
	// ErrExportWindowNotOpen refuses an export request for a server without a
	// billing hold: a running contract exports through the ordinary backups.
	ErrExportWindowNotOpen = errors.New("monthlyruntime: no export window is open for this server")
	// ErrExportWindowClosed refuses an export request after the window ended.
	ErrExportWindowClosed = errors.New("monthlyruntime: the export window has ended")
)

// BillingHoldReasonCode returns the stable reason code of a billing
// suspension error; it carries no store, provider or node text.
func BillingHoldReasonCode(err error) string {
	switch {
	case errors.Is(err, ErrBillingAuditUnavailable):
		return "audit_unavailable"
	case errors.Is(err, ErrBillingHoldUnreadable):
		return "hold_unreadable"
	case errors.Is(err, ErrBillingHoldUnavailable):
		return "billing_suspension_unavailable"
	case errors.Is(err, ErrBillingHoldInvalid):
		return "invalid_request"
	default:
		return "billing_suspension_failed"
	}
}

// BillingHoldRecord is the durable billing hold on the canonical server. It
// carries no payment data: Reference is Cloud's opaque reference (a Stripe
// subscription or dispute id) for the operator.
type BillingHoldRecord struct {
	State                string `json:"state"`
	Reason               string `json:"reason,omitempty"`
	Reference            string `json:"reference,omitempty"`
	ResourceGenerationID string `json:"resource_generation_id,omitempty"`
	SuspendedAt          string `json:"suspended_at,omitempty"`
	EndedAt              string `json:"ended_at,omitempty"`
	ExportWindowEndsAt   string `json:"export_window_ends_at,omitempty"`
	// ContractEnded reports that Cloud supplied EndedAt as the contract end.
	// Holds written before this field existed do not have it.
	ContractEnded     bool   `json:"contract_ended,omitempty"`
	ChangedAt         string `json:"changed_at,omitempty"`
	ChangedBy         string `json:"changed_by,omitempty"`
	ExportRequestedAt string `json:"export_requested_at,omitempty"`
	ExportRequestedBy string `json:"export_requested_by,omitempty"`
}

// Held reports whether the record forbids an owner start.
func (r BillingHoldRecord) Held() bool { return r.State == BillingHoldStateSuspended }

// awaitsContractEnd reports a payment dispute without a confirmed contract end.
// The bank may take months to decide and the contract may go on, so such a hold
// has no deadline: a date it carries from before ContractEnded existed may be
// the start of the dispute or of the hold and never ends the window.
func (r BillingHoldRecord) awaitsContractEnd() bool {
	return r.Held() && r.Reason == BillingReasonChargebackDispute && !r.ContractEnded
}

// exportOpen reports whether the owner may still export at now.
func (r BillingHoldRecord) exportOpen(now time.Time) bool {
	if r.awaitsContractEnd() {
		return true
	}
	end, ok := r.windowEnd()
	return r.Held() && ok && now.Before(end)
}

// billingExportTerminal reports whether the day-30 export cleanup has taken
// the lease over: the cleanup completed (its idempotency marker) or the
// governed decommission of an ended export window was admitted. From then on
// the export window is closed whatever the clock says, and a billing
// reinstatement can no longer lift the hold: the server is with provider
// teardown, and a cleanup still in flight must be able to finish retiring the
// stack's backups on its next sweep.
func billingExportTerminal(lease vmlease.Lease) bool {
	return strings.TrimSpace(lease.Metadata[MetadataKeyBillingExportCleanedUpAt]) != "" ||
		strings.TrimSpace(lease.Metadata[MetadataKeyGovernedReason]) == string(GovernedReasonBillingExportWindowExpired)
}

// windowEnd parses ExportWindowEndsAt; a held record without a readable end
// is treated as closed-at-zero by callers that need a time.
func (r BillingHoldRecord) windowEnd() (time.Time, bool) {
	end, err := time.Parse(time.RFC3339, strings.TrimSpace(r.ExportWindowEndsAt))
	return end, err == nil
}

// BillingHoldStore owns the durable hold on the canonical server. A store
// that holds no record for a server returns the zero record.
type BillingHoldStore interface {
	RecordBillingHold(ctx context.Context, tenantID, leaseID string, record BillingHoldRecord) error
	ReadBillingHold(ctx context.Context, tenantID, leaseID string) (BillingHoldRecord, error)
}

// BillingSuspendRequest names exactly one scope: a LeaseID (server) or an
// OwnerSubjectID (every managed server of that account in the tenant).
type BillingSuspendRequest struct {
	TenantID       string
	LeaseID        vmlease.LeaseID
	OwnerSubjectID string
	Reason         string
	// EndedAt is the contract end from Cloud. The export window ends
	// ExportWindowDuration after it. Zero means no known end: a dispute then
	// waits for one, any other reason counts from now.
	EndedAt   time.Time
	Reference string
	// Operator is the authenticated caller recorded in the journal.
	Operator string
}

// BillingReinstateRequest lifts the hold of one server or one account.
type BillingReinstateRequest struct {
	TenantID       string
	LeaseID        vmlease.LeaseID
	OwnerSubjectID string
	Reference      string
	Operator       string
}

// BillingServerResult is the outcome of one server.
type BillingServerResult struct {
	LeaseID string `json:"lease_id"`
	// Hold is true while the durable billing hold is recorded.
	Hold               bool   `json:"hold"`
	ExportWindowEndsAt string `json:"export_window_ends_at,omitempty"`
	// Stop is the ledgered power reconcile of a suspension (nil when it could
	// not be requested, and always nil on reinstatement).
	Stop *PowerOperation `json:"stop,omitempty"`
	// Error is the stable reason code of the first failed step, if any.
	Error string `json:"error,omitempty"`
}

// BillingResult is the outcome of one suspension or reinstatement call.
type BillingResult struct {
	Scope   string                `json:"scope"`
	Servers []BillingServerResult `json:"servers"`
}

// OK reports that every server was fully handled. An account without managed
// servers is handled: there is nothing to hold.
func (r BillingResult) OK() bool {
	for _, server := range r.Servers {
		if server.Error != "" {
			return false
		}
	}
	return true
}

func (s *Service) billingHoldReady() error {
	if s == nil || s.BillingHolds == nil || s.Leases == nil {
		return ErrBillingHoldUnavailable
	}
	if _, ok := s.Leases.(StrictOperationRecorder); !ok {
		return ErrBillingAuditUnavailable
	}
	return nil
}

func normalizeBillingReason(reason string) (string, bool) {
	switch reason = strings.TrimSpace(reason); reason {
	case BillingReasonPaymentFailed, BillingReasonChargebackDispute, BillingReasonContractEnded:
		return reason, true
	default:
		return "", false
	}
}

// SuspendForBilling records the billing hold and stops every targeted server
// in place. It returns a per-server result and a nil error whenever it ran;
// the caller reads BillingResult.OK. A request that cannot start (missing
// dependency, invalid scope, unknown lease) returns an error and changes
// nothing.
func (s *Service) SuspendForBilling(ctx context.Context, req BillingSuspendRequest) (BillingResult, error) {
	if err := s.billingHoldReady(); err != nil {
		return BillingResult{}, err
	}
	if s.Power == nil {
		return BillingResult{}, fmt.Errorf("%w: power controller unavailable", ErrBillingHoldUnavailable)
	}
	tenantID, operator := strings.TrimSpace(req.TenantID), strings.TrimSpace(req.Operator)
	reason, reasonOK := normalizeBillingReason(req.Reason)
	reference := panicStopText(req.Reference, billingReferenceMax)
	now := time.Now().UTC()
	endedAtSupplied := !req.EndedAt.IsZero()
	endedAt := req.EndedAt.UTC()
	if !endedAtSupplied {
		endedAt = now
	}
	if tenantID == "" || operator == "" || !reasonOK || endedAt.After(now.Add(billingEndedAtSkew)) {
		return BillingResult{}, ErrBillingHoldInvalid
	}
	if endedAtSupplied && endedAt.Before(billingEndedAtFloor) {
		// A Unix-zero or otherwise implausible contract end would close the
		// customer's export window at once.
		return BillingResult{}, ErrBillingHoldInvalid
	}
	leases, scope, err := s.billingTargets(ctx, tenantID, strings.TrimSpace(string(req.LeaseID)), strings.TrimSpace(req.OwnerSubjectID))
	if err != nil {
		return BillingResult{}, err
	}
	result := BillingResult{Scope: scope, Servers: make([]BillingServerResult, 0, len(leases))}
	for _, lease := range leases {
		result.Servers = append(result.Servers, s.suspendLease(ctx, tenantID, lease, operator, reason, reference, endedAt, endedAtSupplied, now))
	}
	return result, nil
}

// billingTargets resolves the scope. An account scope may hold no managed
// server; that is not an error for billing, unlike for a panic stop.
func (s *Service) billingTargets(ctx context.Context, tenantID, leaseID, owner string) ([]vmlease.Lease, string, error) {
	if (leaseID == "") == (owner == "") {
		return nil, "", ErrBillingHoldInvalid
	}
	if leaseID != "" {
		lease, err := s.Leases.Get(ctx, tenantID, vmlease.LeaseID(leaseID))
		if err != nil || lease == nil {
			return nil, "", fmt.Errorf("%w: lease not found", ErrBillingHoldInvalid)
		}
		if !panicStoppable(*lease) {
			return nil, "", fmt.Errorf("%w: lease is not an active managed runtime", ErrBillingHoldInvalid)
		}
		return []vmlease.Lease{*lease}, PanicStopScopeServer, nil
	}
	lister, ok := s.Leases.(LeaseLister)
	if !ok {
		return nil, "", fmt.Errorf("%w: lease listing unavailable", ErrBillingHoldUnavailable)
	}
	all, err := lister.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, "", fmt.Errorf("%w: lease listing failed", ErrBillingHoldUnavailable)
	}
	var targets []vmlease.Lease
	for _, lease := range all {
		if lease.Subject.ID == owner && panicStoppable(lease) {
			targets = append(targets, lease)
		}
	}
	return targets, PanicStopScopeAccount, nil
}

func (s *Service) billingJournal(ctx context.Context, tenantID string, leaseID vmlease.LeaseID, operator string) func(status, detail string) error {
	strict := s.Leases.(StrictOperationRecorder)
	return func(status, detail string) error {
		return strict.RecordOperationStrict(ctx, vmleases.OperationEvent{
			TenantID: tenantID, LeaseID: leaseID, EventType: vmleases.OperationEventRuntimeAction,
			Status: status, Actor: operator, Error: detail,
		})
	}
}

func (s *Service) suspendLease(ctx context.Context, tenantID string, lease vmlease.Lease, operator, reason, reference string, endedAt time.Time, endedAtSupplied bool, now time.Time) BillingServerResult {
	out := BillingServerResult{LeaseID: string(lease.ID)}
	journal := s.billingJournal(ctx, tenantID, lease.ID, operator)
	if err := journal(OperationStatusBillingSuspendRequested, reason); err != nil {
		out.Error = "audit_unavailable"
		return out
	}
	// 1. Durable hold first. A hold that cannot be read is never overwritten:
	// that could shorten the window of an earlier contract end.
	previous, err := s.BillingHolds.ReadBillingHold(ctx, tenantID, string(lease.ID))
	if err != nil {
		out.Error = "hold_unreadable"
		_ = journal(OperationStatusBillingSuspendFailed, out.Error)
		return out
	}
	windowEnd := endedAt.Add(ExportWindowDuration)
	record := BillingHoldRecord{
		State: BillingHoldStateSuspended, Reason: reason, Reference: reference,
		ResourceGenerationID: vmleases.ResourceGenerationID(lease),
		SuspendedAt:          now.Format(time.RFC3339), EndedAt: endedAt.Format(time.RFC3339),
		ExportWindowEndsAt: windowEnd.Format(time.RFC3339), ContractEnded: endedAtSupplied,
		ChangedAt: now.Format(time.RFC3339), ChangedBy: operator,
	}
	if previous.Held() {
		// Replay or a later cause (a dispute followed by the contract end):
		// keep the first suspension and never shorten the export window.
		if previous.SuspendedAt != "" {
			record.SuspendedAt = previous.SuspendedAt
		}
		record.ExportRequestedAt, record.ExportRequestedBy = previous.ExportRequestedAt, previous.ExportRequestedBy
		// A repeat without a contract end is a replay: "now" is not a new end,
		// so the recorded window stays. Only an explicit, later end extends it.
		if earlier, ok := previous.windowEnd(); ok && (!endedAtSupplied || earlier.After(windowEnd)) {
			record.EndedAt, record.ExportWindowEndsAt = previous.EndedAt, previous.ExportWindowEndsAt
		}
	}
	if record.awaitsContractEnd() {
		record.EndedAt, record.ExportWindowEndsAt = "", ""
	}
	if err := s.BillingHolds.RecordBillingHold(ctx, tenantID, string(lease.ID), record); err != nil {
		out.Error = "hold_not_recorded"
		_ = journal(OperationStatusBillingSuspendFailed, out.Error)
		return out
	}
	out.Hold = true
	out.ExportWindowEndsAt = record.ExportWindowEndsAt
	// 2. Stop in place. The provider stop keeps the server and its disk; only
	// a later, separate deletion after the window removes them.
	operation, stopErr := s.Power.RequestPower(ctx, PowerRequest{
		TenantID: tenantID, OwnerID: strings.TrimSpace(lease.Subject.ID), LeaseID: string(lease.ID), State: PowerStateStopped,
	})
	switch {
	case stopErr != nil:
		out.Error = "stop_not_admitted"
	case operation.Failed():
		out.Stop = &operation
		out.Error = "stop_failed"
	default:
		out.Stop = &operation
	}
	status, detail := OperationStatusBillingSuspended, reason
	if out.Error != "" {
		status, detail = OperationStatusBillingSuspendFailed, out.Error
	}
	if err := journal(status, detail); err != nil {
		slog.Warn("managed_billing_suspend_journal_failed", "tenant_id", tenantID, "lease_id", lease.ID)
	}
	slog.Info("managed_billing_suspend", "tenant_id", tenantID, "lease_id", lease.ID, "reason", reason, "result", status)
	return out
}

// ReinstateBilling lifts the billing hold after a won dispute or a settled
// payment. It does not start the server; the owner does. Reinstating a server
// without a hold is a no-op. A server the day-30 export cleanup has taken over
// (billingExportTerminal) is never reinstated: an account scope skips it and a
// server scope reports export_window_expired without touching the hold.
func (s *Service) ReinstateBilling(ctx context.Context, req BillingReinstateRequest) (BillingResult, error) {
	if err := s.billingHoldReady(); err != nil {
		return BillingResult{}, err
	}
	tenantID, operator := strings.TrimSpace(req.TenantID), strings.TrimSpace(req.Operator)
	if tenantID == "" || operator == "" {
		return BillingResult{}, ErrBillingHoldInvalid
	}
	leases, scope, err := s.reinstateTargets(ctx, tenantID, strings.TrimSpace(string(req.LeaseID)), strings.TrimSpace(req.OwnerSubjectID))
	if err != nil {
		return BillingResult{}, err
	}
	reference := panicStopText(req.Reference, billingReferenceMax)
	result := BillingResult{Scope: scope, Servers: make([]BillingServerResult, 0, len(leases))}
	for _, lease := range leases {
		result.Servers = append(result.Servers, s.reinstateLease(ctx, tenantID, lease, operator, reference))
	}
	return result, nil
}

// reinstateTargets resolves a reinstatement scope. Unlike a suspension it is
// not limited to active leases: a lease suspended and archived since must be
// reinstated too, or its hold would block PrepareRecreate forever. A
// customer-substrate lease is never a managed server and is never targeted.
func (s *Service) reinstateTargets(ctx context.Context, tenantID, leaseID, owner string) ([]vmlease.Lease, string, error) {
	if (leaseID == "") == (owner == "") {
		return nil, "", ErrBillingHoldInvalid
	}
	if leaseID != "" {
		lease, err := s.Leases.Get(ctx, tenantID, vmlease.LeaseID(leaseID))
		if err != nil || lease == nil {
			return nil, "", fmt.Errorf("%w: lease not found", ErrBillingHoldInvalid)
		}
		if lease.CustodyClass == vmlease.CustodyCustomerSubstrate {
			return nil, "", fmt.Errorf("%w: lease is not a managed runtime", ErrBillingHoldInvalid)
		}
		return []vmlease.Lease{*lease}, PanicStopScopeServer, nil
	}
	lister, ok := s.Leases.(LeaseLister)
	if !ok {
		return nil, "", fmt.Errorf("%w: lease listing unavailable", ErrBillingHoldUnavailable)
	}
	all, err := lister.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, "", fmt.Errorf("%w: lease listing failed", ErrBillingHoldUnavailable)
	}
	var targets []vmlease.Lease
	for _, lease := range all {
		if lease.Subject.ID != owner || lease.CustodyClass == vmlease.CustodyCustomerSubstrate ||
			billingExportTerminal(lease) {
			// A server the day-30 cleanup took over keeps its hold.
			continue
		}
		if !LeaseActive(lease) {
			// Historical archived leases without a hold are skipped. A hold
			// that cannot be read keeps the lease targeted, so reinstateLease
			// reports hold_unreadable and the call is not reported as success.
			record, readErr := s.BillingHolds.ReadBillingHold(ctx, tenantID, string(lease.ID))
			if readErr == nil && !record.Held() {
				continue
			}
		}
		targets = append(targets, lease)
	}
	return targets, PanicStopScopeAccount, nil
}

func (s *Service) reinstateLease(ctx context.Context, tenantID string, lease vmlease.Lease, operator, reference string) BillingServerResult {
	out := BillingServerResult{LeaseID: string(lease.ID), Hold: true}
	journal := s.billingJournal(ctx, tenantID, lease.ID, operator)
	if err := journal(OperationStatusBillingReinstateRequested, reference); err != nil {
		out.Error = "audit_unavailable"
		return out
	}
	if billingExportTerminal(lease) {
		// Terminal: the hold is never rewritten, so a cleanup in flight still
		// finds it held and finishes; the server itself is already with
		// provider teardown.
		out.Error = BillingReinstateRefusedExportWindowExpired
		_ = journal(OperationStatusBillingReinstateFailed, out.Error)
		slog.Warn("managed_billing_reinstate_refused", "tenant_id", tenantID, "lease_id", lease.ID, "reason", out.Error)
		return out
	}
	record, err := s.BillingHolds.ReadBillingHold(ctx, tenantID, string(lease.ID))
	if err != nil {
		out.Error = "hold_unreadable"
		_ = journal(OperationStatusBillingReinstateFailed, out.Error)
		return out
	}
	if !record.Held() {
		out.Hold = false
		return out
	}
	now := time.Now().UTC().Format(time.RFC3339)
	record.State = BillingHoldStateReinstated
	record.ChangedAt, record.ChangedBy = now, operator
	if reference != "" {
		record.Reference = reference
	}
	if err := s.BillingHolds.RecordBillingHold(ctx, tenantID, string(lease.ID), record); err != nil {
		out.Error = "hold_not_updated"
		_ = journal(OperationStatusBillingReinstateFailed, out.Error)
		return out
	}
	out.Hold = false
	if err := journal(OperationStatusBillingReinstated, reference); err != nil {
		slog.Warn("managed_billing_reinstate_journal_failed", "tenant_id", tenantID, "lease_id", lease.ID)
	}
	slog.Info("managed_billing_reinstate", "tenant_id", tenantID, "lease_id", lease.ID)
	return out
}

// billingHoldRefusesStart refuses an owner start while a billing hold stands.
// A store that is not composed means no hold can exist; a hold that cannot be
// read fails closed.
func (s *Service) billingHoldRefusesStart(ctx context.Context, tenantID, leaseID string) error {
	if s == nil || s.BillingHolds == nil {
		return nil
	}
	record, err := s.BillingHolds.ReadBillingHold(ctx, tenantID, leaseID)
	if err != nil {
		return ErrBillingHoldUnreadable
	}
	if record.Held() {
		return ErrBillingSuspended
	}
	return nil
}

// ExportComponent is one part of the Managed-to-self-hosted export bundle.
type ExportComponent struct {
	// Kind is stack_spec, server_disk or backup_snapshots.
	Kind string `json:"kind"`
	// Available reports whether the part exists now; unknown parts are false.
	Available bool `json:"available"`
	// Delivery is api_read for the small stack specification, which the
	// owner reads through its existing route; direct_object_storage for
	// backup bytes and provider_retained for the stopped server's disk. Bytes
	// never pass through this control plane.
	Delivery string `json:"delivery"`
	// Location is an owner-scoped route or an opaque storage reference; it
	// never carries a credential or a signed URL.
	Location      string `json:"location,omitempty"`
	RetainedUntil string `json:"retained_until,omitempty"`
}

// ExportWindowStatus is the owner's view of the terms 17.2 export window.
type ExportWindowStatus struct {
	LeaseID            string            `json:"lease_id"`
	State              string            `json:"state"`
	Reason             string            `json:"reason,omitempty"`
	EndedAt            string            `json:"ended_at,omitempty"`
	ExportWindowEndsAt string            `json:"export_window_ends_at,omitempty"`
	ExportRequestedAt  string            `json:"export_requested_at,omitempty"`
	Components         []ExportComponent `json:"components,omitempty"`
}

// loadOwnerExportLease authorizes the owner without the managed-runtime
// entitlement: a suspended or ended account has lost that entitlement but
// keeps its export right.
func (s *Service) loadOwnerExportLease(ctx context.Context, tenantID, userID string, leaseID vmlease.LeaseID) (*vmlease.Lease, error) {
	if s == nil || s.Leases == nil {
		return nil, vmleases.ErrEnrollmentRequired
	}
	tenantID = strings.TrimSpace(tenantID)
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
	if !LeaseVisibleToOwner(record.Lease, tenantID, strings.TrimSpace(userID)) ||
		record.Lease.CustodyClass == vmlease.CustodyCustomerSubstrate ||
		!IsMonthlyRuntimeMetadata(record.Lease.Metadata) {
		return nil, ErrForbidden
	}
	return &record.Lease, nil
}

// ExportWindow returns the owner's export window. A server without a billing
// hold reports state none; a closed window is reported, not refused.
func (s *Service) ExportWindow(ctx context.Context, tenantID, userID string, leaseID vmlease.LeaseID) (*ExportWindowStatus, error) {
	lease, err := s.loadOwnerExportLease(ctx, tenantID, userID, leaseID)
	if err != nil {
		return nil, err
	}
	out := &ExportWindowStatus{LeaseID: string(lease.ID), State: ExportWindowStateNone}
	if s.BillingHolds == nil {
		return out, nil
	}
	record, err := s.BillingHolds.ReadBillingHold(ctx, strings.TrimSpace(tenantID), string(lease.ID))
	if err != nil {
		return nil, ErrBillingHoldUnreadable
	}
	if !record.Held() && !billingExportTerminal(*lease) {
		return out, nil
	}
	s.fillExportWindow(ctx, strings.TrimSpace(tenantID), *lease, record, out)
	return out, nil
}

func (s *Service) fillExportWindow(ctx context.Context, tenantID string, lease vmlease.Lease, record BillingHoldRecord, out *ExportWindowStatus) {
	if record.awaitsContractEnd() {
		record.EndedAt, record.ExportWindowEndsAt = "", ""
	}
	out.Reason, out.EndedAt = record.Reason, record.EndedAt
	out.ExportWindowEndsAt, out.ExportRequestedAt = record.ExportWindowEndsAt, record.ExportRequestedAt
	out.State = ExportWindowStateClosed
	// A lease the day-30 cleanup took over is closed even when a skewed clock
	// still reads inside the window: its server and backups are being retired.
	if record.exportOpen(time.Now()) && !billingExportTerminal(lease) {
		out.State = ExportWindowStateOpen
	}
	if out.State != ExportWindowStateOpen {
		return
	}
	out.Components = s.exportComponents(ctx, tenantID, lease, record.ExportWindowEndsAt)
}

// exportComponents lists the bundle parts. Bytes stay where they are: the
// stopped server keeps its disk at the provider and the backups stay in the
// stack's managed object store, both until the window ends.
func (s *Service) exportComponents(ctx context.Context, tenantID string, lease vmlease.Lease, retainedUntil string) []ExportComponent {
	stackID := strings.TrimSpace(lease.Metadata["stack_id"])
	components := []ExportComponent{
		{Kind: "server_disk", Available: true, Delivery: "provider_retained", RetainedUntil: retainedUntil},
	}
	if stackID != "" {
		components = append(components, ExportComponent{
			Kind: "stack_spec", Available: true, Delivery: "api_read",
			Location: "/api/v1/stacks/" + stackID + "/export",
		})
		backups := ExportComponent{Kind: "backup_snapshots", Delivery: ExportDeliveryDirectObjectStorage, RetainedUntil: retainedUntil}
		if s.BackupStores != nil {
			absent, err := s.BackupStores.BackupStoreAbsent(ctx, tenantID, stackID)
			backups.Available = err == nil && !absent
		}
		if backups.Available {
			backups.Location = "managed-backup-store:" + stackID
		}
		components = append(components, backups)
	}
	return components
}

// RequestExport records the owner's export request inside an open window and
// returns the bundle manifest with one page of direct object-storage download
// links for the stack's backups (billing_export.go). The request is journaled
// strictly before the hold changes; repeating it keeps the first request time.
// It never returns archive bytes: the bundle parts are delivered from object
// storage.
func (s *Service) RequestExport(ctx context.Context, tenantID, userID string, leaseID vmlease.LeaseID, page ExportPageRequest) (*ExportRequestStatus, error) {
	page, err := page.Normalize()
	if err != nil {
		return nil, err
	}
	lease, err := s.loadOwnerExportLease(ctx, tenantID, userID, leaseID)
	if err != nil {
		return nil, err
	}
	if err := s.billingHoldReady(); err != nil {
		return nil, err
	}
	tenantID, userID = strings.TrimSpace(tenantID), strings.TrimSpace(userID)
	record, err := s.BillingHolds.ReadBillingHold(ctx, tenantID, string(lease.ID))
	if err != nil {
		return nil, ErrBillingHoldUnreadable
	}
	if billingExportTerminal(*lease) {
		// The day-30 cleanup took the lease over: closed whatever the clock
		// says, so no link is minted for a store being retired.
		return nil, ErrExportWindowClosed
	}
	if !record.Held() {
		return nil, ErrExportWindowNotOpen
	}
	if !record.exportOpen(time.Now()) {
		return nil, ErrExportWindowClosed
	}
	journal := s.billingJournal(ctx, tenantID, lease.ID, userID)
	if err := journal(OperationStatusExportRequested, record.ExportWindowEndsAt); err != nil {
		return nil, ErrBillingAuditUnavailable
	}
	if record.ExportRequestedAt == "" {
		record.ExportRequestedAt = time.Now().UTC().Format(time.RFC3339)
		record.ExportRequestedBy = userID
		if err := s.BillingHolds.RecordBillingHold(ctx, tenantID, string(lease.ID), record); err != nil {
			return nil, fmt.Errorf("%w: export request not recorded", ErrBillingHoldUnavailable)
		}
	}
	out := &ExportRequestStatus{ExportWindowStatus: ExportWindowStatus{LeaseID: string(lease.ID)}}
	s.fillExportWindow(ctx, tenantID, *lease, record, &out.ExportWindowStatus)
	slog.Info("managed_export_requested", "tenant_id", tenantID, "lease_id", lease.ID)
	// Links are minted only after every owner, hold and window check passed
	// and the request is journaled.
	if err := s.issueBackupDownloads(ctx, tenantID, userID, *lease, page, out); err != nil {
		return nil, err
	}
	return out, nil
}
