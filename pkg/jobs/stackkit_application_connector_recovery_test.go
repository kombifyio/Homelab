package jobs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
)

// The HTTPS sender can cancel only a queued command. It never changes an
// already delivered command. Check the original job, never the temporary read.
type connectorCommandProbe struct {
	StackKitCommandSender
	t     *testing.T
	state agentcontrol.CommandWithdrawal
	err   error
	calls int
}

func (p *connectorCommandProbe) WithdrawQueuedStackKitCommandForTenant(_ context.Context, tenant, id string) (agentcontrol.CommandWithdrawal, error) {
	p.t.Helper()
	if tenant != "customer" || id != "refresh-2" {
		p.t.Fatalf("looked up the wrong command %s/%s", tenant, id)
	}
	p.calls++
	return p.state, p.err
}

func TestApplicationConnectorRecoveryChannel(t *testing.T) {
	hub := agentcontrol.NewHub()
	plain := struct{ StackKitCommandSender }{hub}
	withdrawOnly := &connectorCommandProbe{StackKitCommandSender: hub}
	if SupportsConnectorRecovery(nil) || SupportsConnectorRecovery(plain) || SupportsConnectorRecovery(withdrawOnly) || !SupportsConnectorRecovery(hub) {
		t.Fatal("connector changes need a sender with tenant delivery and withdrawal on the same channel")
	}
}

func TestApplicationConnectorRecoveryKeepsTheOriginalJob(t *testing.T) {
	job := &Job{ID: "refresh-2", CreatedAt: time.Now().Add(-time.Hour)}
	req := StackKitLifecycleRequest{TenantID: "customer", Operation: StackKitLifecycleApplicationConnectorVerify, DurableJobID: job.ID, Connector: &ApplicationConnectorBinding{OriginalOperationID: "setup-1"}}
	retained := map[string]any{"connector_dispatch_intent": true}
	cause := errors.New("observation failed")
	probe := &connectorCommandProbe{t: t, state: agentcontrol.CommandWithdrawal{InFlight: true}}
	requireWait := func(err error) {
		t.Helper()
		var wait *JobWaitError
		if !errors.As(err, &wait) || wait.Reason != "waiting_application_connector_verification" || wait.ResumeAfter != 30*time.Minute || !errors.Is(err, cause) {
			t.Fatalf("the original job cannot check again: %T %v", err, err)
		}
	}
	requireTerminal := func(err error) {
		t.Helper()
		var failed *JobError
		if !errors.As(err, &failed) || failed.Category != ErrorCategoryPermanent || failed.Retryable {
			t.Fatalf("expected a terminal maintenance failure, got %v", err)
		}
	}
	if connectorNeedsObservation(req, nil) || !connectorNeedsObservation(req, retained) {
		t.Fatal("only a retained dispatch without a receipt needs observation")
	}
	// Loss of the first reply, then failure of the first recovery observation.
	for i := 0; i < 2; i++ {
		requireWait(connectorUnconfirmed(t.Context(), probe, req, job, connectorNeedsObservation(req, retained), cause))
	}
	probe.err = errors.New("command store unavailable")
	probe.state = agentcontrol.CommandWithdrawal{}
	requireWait(connectorUnconfirmed(t.Context(), probe, req, job, true, cause))
	requireWait(connectorUnconfirmed(t.Context(), nil, req, job, true, cause))
	probe.err = nil
	// A terminal command, or one withdrawn before delivery, has no live fence.
	requireTerminal(connectorUnconfirmed(t.Context(), probe, req, job, true, cause))
	probe.state = agentcontrol.CommandWithdrawal{Withdrawn: true}
	requireTerminal(connectorUnconfirmed(t.Context(), probe, req, job, true, cause))
	retained["connector_result_proof"] = map[string]any{"success": true}
	if connectorNeedsObservation(req, retained) {
		t.Fatal("lost proof after a durable result")
	}
	requireTerminal(connectorUnconfirmed(t.Context(), probe, req, job, false, cause))
	// Queue state never proves whether an owner-approved change took effect.
	req.Operation = StackKitLifecycleApplicationConnector
	req.Connector.OriginalOperationID = ""
	requireWait(connectorUnconfirmed(t.Context(), probe, req, job, true, cause))
	if probe.calls != 5 {
		t.Fatalf("unexpected command lookups %d", probe.calls)
	}
}
