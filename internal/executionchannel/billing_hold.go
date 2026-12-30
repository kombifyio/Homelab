package executionchannel

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/monthlyruntime"
)

// Billing hold (D-2026-12-03-04 section 6.5): the durable record lives on the
// canonical server next to the operator egress quarantine. It needs no node
// access, so it is composed wherever the canonical server store is, including
// installations whose node channel is held by remote execution custody.

const billingHoldSource = "billing-hold"

// RecordBillingHold writes the billing hold on the canonical server. A lease
// without a canonical server cannot be held and the write fails.
func (c *Channel) RecordBillingHold(ctx context.Context, tenantID, leaseID string, record monthlyruntime.BillingHoldRecord) error {
	server, err := c.leaseServer(ctx, tenantID, leaseID)
	if err != nil {
		return err
	}
	return c.recordMetadata(ctx, *server, monthlyruntime.BillingHoldMetadataKey, billingHoldSource, record)
}

// ReadBillingHold returns the billing hold on the canonical server. A server
// with no record, or no canonical server at all, holds nothing.
func (c *Channel) ReadBillingHold(ctx context.Context, tenantID, leaseID string) (monthlyruntime.BillingHoldRecord, error) {
	if c == nil || c.Servers == nil {
		return monthlyruntime.BillingHoldRecord{}, monthlyruntime.ErrBillingHoldUnavailable
	}
	server, err := c.leaseServerRecord(ctx, tenantID, leaseID)
	if err != nil {
		if errors.Is(err, controlplane.ErrNotFound) {
			return monthlyruntime.BillingHoldRecord{}, nil
		}
		return monthlyruntime.BillingHoldRecord{}, err
	}
	return billingHoldFromMetadata(server.Metadata), nil
}

func billingHoldFromMetadata(metadata map[string]any) monthlyruntime.BillingHoldRecord {
	raw, ok := metadata[monthlyruntime.BillingHoldMetadataKey]
	if !ok || raw == nil {
		return monthlyruntime.BillingHoldRecord{}
	}
	fields, ok := jsonMap(raw)
	if !ok {
		if encoded, err := json.Marshal(raw); err == nil {
			fields, ok = jsonMap(encoded)
		}
	}
	if !ok {
		// A corrupt hold stays a hold with a closed window: it must neither
		// let the owner start the server nor open an export it cannot date.
		return monthlyruntime.BillingHoldRecord{State: monthlyruntime.BillingHoldStateSuspended}
	}
	text := func(key string) string {
		value, _ := fields[key].(string)
		return value
	}
	state := text("state")
	if state != monthlyruntime.BillingHoldStateSuspended && state != monthlyruntime.BillingHoldStateReinstated {
		// A record whose state is missing, mistyped or unknown is as corrupt as
		// an unparseable one and fails closed the same way.
		return monthlyruntime.BillingHoldRecord{State: monthlyruntime.BillingHoldStateSuspended}
	}
	contractEnded, _ := fields["contract_ended"].(bool)
	return monthlyruntime.BillingHoldRecord{
		State: state, Reason: text("reason"), Reference: text("reference"),
		ResourceGenerationID: text("resource_generation_id"),
		SuspendedAt:          text("suspended_at"), EndedAt: text("ended_at"),
		ExportWindowEndsAt: text("export_window_ends_at"), ContractEnded: contractEnded,
		ChangedAt: text("changed_at"), ChangedBy: text("changed_by"),
		ExportRequestedAt: text("export_requested_at"), ExportRequestedBy: text("export_requested_by"),
	}
}

var _ monthlyruntime.BillingHoldStore = (*Channel)(nil)
