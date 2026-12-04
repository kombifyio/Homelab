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

// Operator panic stop (D-2026-12-03-04 section 6.1, "Panic stop").
//
// One call per server or per account quarantines the node's outbound network
// and then stops the server in place. The management channel (the execution
// channel's inbound SSH and Guard's link to the control plane) survives the
// quarantine, so the operator can still collect evidence and lift it.
//
// The durable hold is recorded on the canonical server BEFORE any node or
// provider effect, so a node that is unreachable still cannot be started again
// by its owner until an operator releases the hold. Every step is idempotent:
// a repeated panic stop re-applies the same node rules, replays the same
// ledgered power reconcile and keeps the original hold timestamps and the
// 30-day evidence retention window of the first call.

const (
	// EgressQuarantineMetadataKey holds the hold record on the canonical
	// RuntimeServer aggregate.
	EgressQuarantineMetadataKey = "egress_quarantine"

	EgressQuarantineStateQuarantined = "quarantined"
	EgressQuarantineStateReleased    = "released"

	// EgressEvidenceRetention is how long the evidence summary of a panic stop
	// is retained on the server record.
	EgressEvidenceRetention = 30 * 24 * time.Hour

	// PanicStopScopeServer and PanicStopScopeAccount name the two operator
	// scopes.
	PanicStopScopeServer  = "server"
	PanicStopScopeAccount = "account"

	// Per-server panic stop outcomes.
	PanicStopQuarantineApplied     = "applied"
	PanicStopQuarantineUnreachable = "node_unreachable"
	PanicStopQuarantineFailed      = "failed"

	OperationStatusPanicStopRequested = "panic_stop_requested"
	OperationStatusPanicStopped       = "panic_stopped"
	OperationStatusPanicStopFailed    = "panic_stop_failed"
	OperationStatusQuarantineReleased = "quarantine_released"
	// OperationStatusQuarantineReleaseRequested is journaled strictly before a
	// release changes the node or the hold.
	OperationStatusQuarantineReleaseRequested = "quarantine_release_requested"
	OperationStatusQuarantineReleaseFailed    = "quarantine_release_failed"

	panicStopReasonMax   = 256
	panicStopEvidenceMax = 1024
)

var (
	// ErrPanicStopUnavailable is returned before any change when the power
	// controller, the egress quarantine controller or the operation journal is
	// not composed. A panic stop never half-runs on a missing dependency.
	ErrPanicStopUnavailable = errors.New("monthlyruntime: panic stop is not available")
	// ErrPanicStopInvalid rejects a request with a missing or ambiguous scope,
	// tenant, operator or reason.
	ErrPanicStopInvalid = errors.New("monthlyruntime: panic stop request is invalid")
	// ErrEgressQuarantineHeld refuses an owner start of a server whose operator
	// panic stop has not been released.
	ErrEgressQuarantineHeld = errors.New("monthlyruntime: server is held by an operator panic stop")
	// ErrEgressQuarantineNodeFailed is returned by an EgressQuarantineController
	// when the node was reached but its quarantine script failed or did not
	// confirm the expected state. It is deliberately not
	// ErrNodeChannelUnavailable: a reachable node that refused the change is a
	// failure, never "unreachable".
	ErrEgressQuarantineNodeFailed = errors.New("monthlyruntime: node egress quarantine script failed")

	// The release refusals below all wrap ErrPanicStopUnavailable (HTTP 503)
	// and leave the hold in force; the operator repeats the release.

	// ErrPanicAuditUnavailable: the operation journal did not accept the
	// release request, so nothing was changed.
	ErrPanicAuditUnavailable = fmt.Errorf("%w: operation journal unavailable", ErrPanicStopUnavailable)
	// ErrPanicHoldUnreadable: the durable hold could not be read.
	ErrPanicHoldUnreadable = fmt.Errorf("%w: hold record unavailable", ErrPanicStopUnavailable)
	// ErrPanicNodeRulesNotRemoved: the reachable node failed to remove its
	// quarantine rules, so the hold was not lifted.
	ErrPanicNodeRulesNotRemoved = fmt.Errorf("%w: node quarantine removal failed", ErrPanicStopUnavailable)
	// ErrPanicHoldNotUpdated: the node rules may already be removed but the
	// hold was not lifted; a repeated release converges.
	ErrPanicHoldNotUpdated = fmt.Errorf("%w: hold record not updated", ErrPanicStopUnavailable)
)

// PanicStopReasonCode returns the stable reason code of a panic stop or
// release error for the operator response; it carries no node or store text.
func PanicStopReasonCode(err error) string {
	switch {
	case errors.Is(err, ErrPanicAuditUnavailable):
		return "audit_unavailable"
	case errors.Is(err, ErrPanicHoldUnreadable):
		return "hold_unreadable"
	case errors.Is(err, ErrPanicNodeRulesNotRemoved):
		return "node_rules_not_removed"
	case errors.Is(err, ErrPanicHoldNotUpdated):
		return "hold_not_updated"
	case errors.Is(err, ErrPanicStopUnavailable):
		return "panic_stop_unavailable"
	case errors.Is(err, ErrPanicStopInvalid):
		return "invalid_request"
	default:
		return "panic_stop_failed"
	}
}

// EgressQuarantineRecord is the durable hold on the canonical server. It
// carries no secret, address or key.
type EgressQuarantineRecord struct {
	State                string `json:"state"`
	Scope                string `json:"scope,omitempty"`
	ResourceGenerationID string `json:"resource_generation_id,omitempty"`
	ChangedAt            string `json:"changed_at,omitempty"`
	ChangedBy            string `json:"changed_by,omitempty"`
	Reason               string `json:"reason,omitempty"`
	// NodeRulesActive is true while the node's outbound quarantine rules are
	// confirmed present; false once they are confirmed removed.
	NodeRulesActive bool `json:"node_rules_active"`
	// EvidenceSummary is the bounded node observation taken just before the
	// quarantine (connection counts and the top CPU process names).
	EvidenceSummary     string `json:"evidence_summary,omitempty"`
	EvidenceRetainUntil string `json:"evidence_retain_until,omitempty"`
}

// Held reports whether the record forbids an owner start.
func (r EgressQuarantineRecord) Held() bool { return r.State == EgressQuarantineStateQuarantined }

// EgressQuarantineNodeRequest asks the node to enforce or remove the outbound
// quarantine over the execution channel.
type EgressQuarantineNodeRequest struct {
	TenantID string
	OwnerID  string
	LeaseID  string
	Actor    string
	// Enforce true installs the quarantine; false removes it.
	Enforce bool
}

// EgressQuarantineNodeResult is the node-verified outcome.
type EgressQuarantineNodeResult struct {
	NodeRulesActive bool
	// Evidence is the bounded node observation of an enforce call.
	Evidence string
	// ManagementEgress is the number of control-plane addresses kept reachable.
	ManagementEgress int
}

// EgressQuarantineController owns the durable hold and the node rules. The
// execution channel implements it; without one a panic stop fails closed.
type EgressQuarantineController interface {
	ApplyEgressQuarantine(context.Context, EgressQuarantineNodeRequest) (EgressQuarantineNodeResult, error)
	RecordEgressQuarantine(ctx context.Context, tenantID, leaseID string, record EgressQuarantineRecord) error
	ReadEgressQuarantine(ctx context.Context, tenantID, leaseID string) (EgressQuarantineRecord, error)
}

// PanicStopRequest names exactly one scope: a LeaseID (server) or an
// OwnerSubjectID (every managed server of that account in the tenant).
type PanicStopRequest struct {
	TenantID       string
	LeaseID        vmlease.LeaseID
	OwnerSubjectID string
	// Operator is the authenticated staff identity recorded in the journal.
	Operator string
	Reason   string
}

// PanicStopServerResult is the outcome of one server.
type PanicStopServerResult struct {
	LeaseID string `json:"lease_id"`
	// Hold is true once the durable hold is recorded.
	Hold bool `json:"hold"`
	// Quarantine is applied, node_unreachable or failed.
	Quarantine string `json:"quarantine"`
	// Stop is the ledgered power reconcile (nil when it could not be requested).
	Stop *PowerOperation `json:"stop,omitempty"`
	// Error is the stable reason code of the first failed step, if any.
	Error string `json:"error,omitempty"`
}

// OK reports a held server whose quarantine was applied and whose stop was
// admitted without failure.
func (r PanicStopServerResult) OK() bool {
	return r.Hold && r.Quarantine == PanicStopQuarantineApplied && r.Error == "" && r.Stop != nil && !r.Stop.Failed()
}

// PanicStopResult is the outcome of one operator call.
type PanicStopResult struct {
	Scope   string                  `json:"scope"`
	Servers []PanicStopServerResult `json:"servers"`
}

// OK reports that every server was fully handled.
func (r PanicStopResult) OK() bool {
	for _, server := range r.Servers {
		if !server.OK() {
			return false
		}
	}
	return len(r.Servers) > 0
}

// ReleaseQuarantineRequest releases one server's hold.
type ReleaseQuarantineRequest struct {
	TenantID string
	LeaseID  vmlease.LeaseID
	Operator string
	Reason   string
}

// ReleaseQuarantineResult reports the release. NodeRulesRemoved is false while
// the node is stopped or unreachable; the operator repeats the release after
// the owner starts the server.
type ReleaseQuarantineResult struct {
	LeaseID          string `json:"lease_id"`
	Released         bool   `json:"released"`
	NodeRulesRemoved bool   `json:"node_rules_removed"`
}

func (s *Service) panicStopReady() error {
	if s == nil || s.Power == nil || s.Quarantine == nil || s.Leases == nil {
		return ErrPanicStopUnavailable
	}
	if _, ok := s.Leases.(StrictOperationRecorder); !ok {
		return fmt.Errorf("%w: operation journal unavailable", ErrPanicStopUnavailable)
	}
	return nil
}

func panicStopText(value string, limit int) string {
	value = strings.Join(strings.Fields(value), " ")
	if len(value) > limit {
		value = value[:limit]
	}
	return value
}

// PanicStop quarantines and stops one server or every managed server of one
// account. It returns a per-server result and a nil error whenever it ran; the
// caller reads PanicStopResult.OK for full success. A request that cannot start
// (missing dependency, invalid scope, unknown lease) returns an error and
// changes nothing.
func (s *Service) PanicStop(ctx context.Context, req PanicStopRequest) (PanicStopResult, error) {
	if err := s.panicStopReady(); err != nil {
		return PanicStopResult{}, err
	}
	tenantID := strings.TrimSpace(req.TenantID)
	operator := strings.TrimSpace(req.Operator)
	reason := panicStopText(req.Reason, panicStopReasonMax)
	leaseID := strings.TrimSpace(string(req.LeaseID))
	owner := strings.TrimSpace(req.OwnerSubjectID)
	if tenantID == "" || operator == "" || reason == "" || (leaseID == "") == (owner == "") {
		return PanicStopResult{}, ErrPanicStopInvalid
	}
	leases, scope, err := s.panicStopTargets(ctx, tenantID, leaseID, owner)
	if err != nil {
		return PanicStopResult{}, err
	}
	result := PanicStopResult{Scope: scope, Servers: make([]PanicStopServerResult, 0, len(leases))}
	for _, lease := range leases {
		result.Servers = append(result.Servers, s.panicStopLease(ctx, tenantID, lease, scope, operator, reason))
	}
	return result, nil
}

func (s *Service) panicStopTargets(ctx context.Context, tenantID, leaseID, owner string) ([]vmlease.Lease, string, error) {
	if leaseID != "" {
		lease, err := s.Leases.Get(ctx, tenantID, vmlease.LeaseID(leaseID))
		if err != nil || lease == nil {
			return nil, "", fmt.Errorf("%w: lease not found", ErrPanicStopInvalid)
		}
		if !panicStoppable(*lease) {
			return nil, "", fmt.Errorf("%w: lease is not an active managed runtime", ErrPanicStopInvalid)
		}
		return []vmlease.Lease{*lease}, PanicStopScopeServer, nil
	}
	lister, ok := s.Leases.(LeaseLister)
	if !ok {
		return nil, "", fmt.Errorf("%w: lease listing unavailable", ErrPanicStopUnavailable)
	}
	all, err := lister.ListByTenant(ctx, tenantID)
	if err != nil {
		return nil, "", fmt.Errorf("%w: lease listing failed", ErrPanicStopUnavailable)
	}
	var targets []vmlease.Lease
	for _, lease := range all {
		if lease.Subject.ID == owner && panicStoppable(lease) {
			targets = append(targets, lease)
		}
	}
	if len(targets) == 0 {
		return nil, "", fmt.Errorf("%w: account holds no active managed runtime", ErrPanicStopInvalid)
	}
	return targets, PanicStopScopeAccount, nil
}

// panicStoppable admits only live provider-managed leases; a cancelled,
// archived or customer-substrate lease has no managed VPS to quarantine.
func panicStoppable(lease vmlease.Lease) bool {
	return LeaseActive(lease) && lease.CustodyClass != vmlease.CustodyCustomerSubstrate
}

func (s *Service) panicStopLease(ctx context.Context, tenantID string, lease vmlease.Lease, scope, operator, reason string) PanicStopServerResult {
	out := PanicStopServerResult{LeaseID: string(lease.ID), Quarantine: PanicStopQuarantineFailed}
	strict := s.Leases.(StrictOperationRecorder)
	journal := func(status, detail string) error {
		return strict.RecordOperationStrict(ctx, vmleases.OperationEvent{
			TenantID: tenantID, LeaseID: lease.ID, EventType: vmleases.OperationEventRuntimeAction,
			Status: status, Actor: operator, Error: detail,
		})
	}
	if err := journal(OperationStatusPanicStopRequested, reason); err != nil {
		out.Error = "audit_unavailable"
		return out
	}
	// 1. Durable hold first: it must exist even when the node cannot be reached.
	// A hold that cannot be read is never overwritten: that would reset the
	// first hold's actor, timestamps and evidence retention. Nothing else runs
	// until the operator repeats the call against a readable store.
	previous, err := s.Quarantine.ReadEgressQuarantine(ctx, tenantID, string(lease.ID))
	if err != nil {
		out.Error = "hold_unreadable"
		_ = journal(OperationStatusPanicStopFailed, out.Error)
		return out
	}
	now := time.Now().UTC()
	record := EgressQuarantineRecord{
		State: EgressQuarantineStateQuarantined, Scope: scope, ResourceGenerationID: vmleases.ResourceGenerationID(lease),
		ChangedAt: now.Format(time.RFC3339), ChangedBy: operator, Reason: reason,
		EvidenceRetainUntil: now.Add(EgressEvidenceRetention).Format(time.RFC3339),
	}
	if previous.Held() {
		// Idempotent replay: keep the first hold, its actor and its retention.
		record = previous
	}
	if err := s.Quarantine.RecordEgressQuarantine(ctx, tenantID, string(lease.ID), record); err != nil {
		out.Error = "hold_not_recorded"
		_ = journal(OperationStatusPanicStopFailed, out.Error)
		return out
	}
	out.Hold = true
	// 2. Node network quarantine over the management channel.
	node, nodeErr := s.Quarantine.ApplyEgressQuarantine(ctx, EgressQuarantineNodeRequest{
		TenantID: tenantID, OwnerID: strings.TrimSpace(lease.Subject.ID), LeaseID: string(lease.ID), Actor: operator, Enforce: true,
	})
	switch {
	case nodeErr == nil:
		out.Quarantine = PanicStopQuarantineApplied
		record.NodeRulesActive = true
		if evidence := panicStopText(node.Evidence, panicStopEvidenceMax); evidence != "" && record.EvidenceSummary == "" {
			record.EvidenceSummary = evidence
		}
		if err := s.Quarantine.RecordEgressQuarantine(ctx, tenantID, string(lease.ID), record); err != nil {
			// The hold stands, but NodeRulesActive and the evidence are not
			// durable: a partial result, so the operator repeats the call and a
			// later release cannot claim the rules were never active.
			out.Error = "record_update_failed"
			slog.Warn("managed_panic_stop_record_update_failed", "tenant_id", tenantID, "lease_id", lease.ID)
		}
	case errors.Is(nodeErr, ErrNodeChannelUnavailable):
		out.Quarantine = PanicStopQuarantineUnreachable
		out.Error = "node_unreachable"
	default:
		out.Error = "quarantine_failed"
	}
	// 3. Stop, even when the quarantine could not be applied: the stop is the
	// stronger control and the hold already forbids a restart.
	operation, stopErr := s.Power.RequestPower(ctx, PowerRequest{
		TenantID: tenantID, OwnerID: strings.TrimSpace(lease.Subject.ID), LeaseID: string(lease.ID), State: PowerStateStopped,
	})
	if stopErr != nil {
		if out.Error == "" {
			out.Error = "stop_not_admitted"
		}
	} else {
		out.Stop = &operation
		if operation.Failed() && out.Error == "" {
			out.Error = "stop_failed"
		}
	}
	status, detail := OperationStatusPanicStopped, string(scope)
	if !out.OK() {
		status, detail = OperationStatusPanicStopFailed, out.Error
	}
	if err := journal(status, detail); err != nil {
		slog.Warn("managed_panic_stop_journal_failed", "tenant_id", tenantID, "lease_id", lease.ID)
	}
	slog.Info("managed_panic_stop", "tenant_id", tenantID, "lease_id", lease.ID, "scope", scope,
		"quarantine", out.Quarantine, "result", status)
	return out
}

// ReleaseQuarantine lifts the hold so the owner may start the server and, when
// the node is reachable, removes the node's outbound rules. A stopped node
// keeps its rules until the release is repeated after the start; the hold is
// released either way. Releasing a server that holds no quarantine is a no-op.
//
// Order and failure semantics, all fail closed (the hold stays in force):
//  1. the release request is journaled strictly; without the journal nothing
//     changes (ErrPanicAuditUnavailable);
//  2. a reachable node removes its rules; a node that answers but fails keeps
//     the hold (ErrPanicNodeRulesNotRemoved);
//  3. the hold is updated; if that fails after the node rules were removed the
//     server is still held and a repeated release converges
//     (ErrPanicHoldNotUpdated).
func (s *Service) ReleaseQuarantine(ctx context.Context, req ReleaseQuarantineRequest) (ReleaseQuarantineResult, error) {
	if err := s.panicStopReady(); err != nil {
		return ReleaseQuarantineResult{}, err
	}
	tenantID, operator := strings.TrimSpace(req.TenantID), strings.TrimSpace(req.Operator)
	leaseID := vmlease.LeaseID(strings.TrimSpace(string(req.LeaseID)))
	reason := panicStopText(req.Reason, panicStopReasonMax)
	if tenantID == "" || operator == "" || reason == "" || leaseID == "" {
		return ReleaseQuarantineResult{}, ErrPanicStopInvalid
	}
	lease, err := s.Leases.Get(ctx, tenantID, leaseID)
	if err != nil || lease == nil {
		return ReleaseQuarantineResult{}, fmt.Errorf("%w: lease not found", ErrPanicStopInvalid)
	}
	strict := s.Leases.(StrictOperationRecorder)
	journal := func(status, detail string) error {
		return strict.RecordOperationStrict(ctx, vmleases.OperationEvent{
			TenantID: tenantID, LeaseID: lease.ID, EventType: vmleases.OperationEventRuntimeAction,
			Status: status, Actor: operator, Error: detail,
		})
	}
	if err := journal(OperationStatusQuarantineReleaseRequested, reason); err != nil {
		return ReleaseQuarantineResult{}, ErrPanicAuditUnavailable
	}
	record, err := s.Quarantine.ReadEgressQuarantine(ctx, tenantID, string(lease.ID))
	if err != nil {
		_ = journal(OperationStatusQuarantineReleaseFailed, "hold_unreadable")
		return ReleaseQuarantineResult{}, ErrPanicHoldUnreadable
	}
	out := ReleaseQuarantineResult{LeaseID: string(lease.ID), NodeRulesRemoved: !record.NodeRulesActive}
	if record.State == "" {
		out.Released = true
		return out, nil
	}
	_, nodeErr := s.Quarantine.ApplyEgressQuarantine(ctx, EgressQuarantineNodeRequest{
		TenantID: tenantID, OwnerID: strings.TrimSpace(lease.Subject.ID), LeaseID: string(lease.ID), Actor: operator, Enforce: false,
	})
	switch {
	case nodeErr == nil:
		record.NodeRulesActive = false
	case errors.Is(nodeErr, ErrNodeChannelUnavailable):
		// Stopped or unreachable: the rules stay on the node (reinstalled at
		// boot) and NodeRulesActive keeps its last confirmed value.
	default:
		_ = journal(OperationStatusQuarantineReleaseFailed, "node_rules_not_removed")
		return out, ErrPanicNodeRulesNotRemoved
	}
	nodeRulesActive := record.NodeRulesActive
	record.State = EgressQuarantineStateReleased
	record.ChangedAt = time.Now().UTC().Format(time.RFC3339)
	record.ChangedBy = operator
	record.Reason = reason
	if err := s.Quarantine.RecordEgressQuarantine(ctx, tenantID, string(lease.ID), record); err != nil {
		detail := "hold_not_updated"
		if !nodeRulesActive {
			detail = "hold_not_updated_node_rules_removed"
		}
		_ = journal(OperationStatusQuarantineReleaseFailed, detail)
		return ReleaseQuarantineResult{LeaseID: string(lease.ID), NodeRulesRemoved: !nodeRulesActive}, ErrPanicHoldNotUpdated
	}
	out.Released = true
	out.NodeRulesRemoved = !nodeRulesActive
	if err := journal(OperationStatusQuarantineReleased, reason); err != nil {
		// The request entry above already holds the operator and reason.
		slog.Warn("managed_panic_release_journal_failed", "tenant_id", tenantID, "lease_id", lease.ID)
	}
	return out, nil
}

// panicStopHoldsStart refuses an owner start while an operator hold stands. A
// controller that is not composed means no panic stop can exist, so the start
// is unaffected; a hold that cannot be read fails closed.
func (s *Service) panicStopHoldsStart(ctx context.Context, tenantID, leaseID string) error {
	if s == nil || s.Quarantine == nil {
		return nil
	}
	record, err := s.Quarantine.ReadEgressQuarantine(ctx, tenantID, leaseID)
	if err != nil {
		return ErrPanicHoldUnreadable
	}
	if record.Held() {
		return ErrEgressQuarantineHeld
	}
	return nil
}
