package httpguard

import (
	"context"
	"encoding/json"
	"math/rand"
	"net/http"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

type deliveryOutcome int

const (
	deliveryRetry deliveryOutcome = iota
	deliveryAcked
	deliveryPermanent
	// deliveryServerFault is a server error that is not an unavailable gateway:
	// retried like deliveryRetry, but at serverFaultRedeliveryCap, so a server
	// that keeps failing a result costs each Guard a few requests and error
	// reports an hour instead of one a minute (kombify-StackKits-ej6j).
	deliveryServerFault
)

func (d *durableOps) deliverEphemeral(ctx context.Context, id string, report guardbinding.ResultReport, result *agentpb.StackKitResult) {
	for attempt := 0; attempt < ephemeralDeliveryRetries && ctx.Err() == nil; attempt++ {
		if attempt > 0 {
			if waitContext(ctx, max(time.Duration(1<<uint(attempt))*500*time.Millisecond, d.c.resultPause())) != nil {
				return
			}
		}
		switch d.c.postReport(ctx, id, report, result, false) {
		case deliveryAcked, deliveryPermanent:
			return
		}
	}
}

// postReport delivers one revision and classifies the answer. Only a 2xx that
// acknowledges exactly this revision and digest is an acknowledgement; client
// errors that cannot change are permanent; everything else is retried.
func (c *Client) postReport(ctx context.Context, id string, report guardbinding.ResultReport, result *agentpb.StackKitResult, legacy bool) deliveryOutcome {
	return c.postReportRequest(ctx, durableRequest{controlRequest: c.durableIdentity(), CommandID: id}, report, result, legacy)
}

func (c *Client) postReportRequest(ctx context.Context, request durableRequest, report guardbinding.ResultReport, result *agentpb.StackKitResult, legacy bool) deliveryOutcome {
	id := request.CommandID
	if legacy {
		request.controlRequest = c.controlIdentity()
		if result == nil {
			result = &agentpb.StackKitResult{CommandId: id, Stderr: report.Reason}
		}
		request.Result = result
	} else {
		request.Report = &report
		if report.State == guardbinding.ReportTerminal {
			request.Result = result
		}
	}
	status, body, retryAfter, err := c.postJSONExchange(ctx, c.cfg.CommandResultURL, request, maxResponseBody)
	if err != nil {
		c.log.Warn("guard_control_result_failed", "command_id", id, "revision", report.Revision, "error", err.Error())
		return deliveryRetry
	}
	// Every result delivery waits out a pause the control plane asked for.
	c.pauseResults(retryAfter)
	if status >= http.StatusOK && status < http.StatusMultipleChoices {
		if legacy {
			return deliveryAcked
		}
		var ack struct {
			Data guardbinding.Acknowledgement `json:"data"`
		}
		if json.Unmarshal(body, &ack) == nil && ack.Data.Acknowledged && ack.Data.Revision == report.Revision && ack.Data.Digest == report.Digest {
			return deliveryAcked
		}
		c.log.Warn("guard_control_result_unacknowledged", "command_id", id, "revision", report.Revision)
		return deliveryRetry
	}
	switch status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusGone, http.StatusUnprocessableEntity:
		c.log.Error("guard_control_result_refused", "command_id", id, "revision", report.Revision, "error", unexpectedStatusError(status, body).Error())
		return deliveryPermanent
	}
	c.log.Warn("guard_control_result_failed", "command_id", id, "revision", report.Revision, "error", unexpectedStatusError(status, body).Error())
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return deliveryRetry
	}
	if status >= http.StatusInternalServerError {
		return deliveryServerFault
	}
	return deliveryRetry
}

// runRedelivery delivers every unacknowledged revision, lowest first, with
// bounded jittered backoff per command until the control plane acknowledges it.
func (d *durableOps) runRedelivery(ctx context.Context) {
	ticker := time.NewTicker(redeliveryTick)
	defer ticker.Stop()
	for {
		d.redeliverDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-d.wake:
		}
	}
}

func (d *durableOps) redeliverDue(ctx context.Context) {
	store := d.readable()
	if store == nil {
		return
	}
	if time.Since(d.lastCompactAt()) > compactEvery {
		_ = store.Compact()
		d.mu.Lock()
		d.lastCompact = time.Now()
		d.mu.Unlock()
	}
	for _, e := range store.Entries(func(e journal.Entry) bool {
		_, ok := e.NextUnacked()
		return ok && (d.c.ownsBinding(e.Intent) || d.predecessorCovers(e.Intent))
	}) {
		if ctx.Err() != nil {
			return
		}
		record, _ := e.NextUnacked()
		id := e.Intent.CommandID
		d.mu.Lock()
		state := d.backoff[id]
		if state == nil {
			state = &deliveryBackoff{}
			d.backoff[id] = state
		}
		due := !time.Now().Before(state.next)
		d.mu.Unlock()
		if !due {
			continue
		}
		outcome := d.deliver(ctx, e, record)
		d.mu.Lock()
		switch outcome {
		case deliveryRetry, deliveryServerFault:
			limit := redeliveryCap
			if outcome == deliveryServerFault {
				limit = serverFaultRedeliveryCap
			}
			state.attempt++
			state.next = time.Now().Add(max(jittered(min(time.Second<<min(state.attempt, 9), limit)), d.c.resultPause()))
		default:
			delete(d.backoff, id)
			if record.Revision >= int64(len(e.Results)) {
				delete(d.sensitive, id)
			}
		}
		d.mu.Unlock()
	}
}

func (d *durableOps) lastCompactAt() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastCompact.IsZero() {
		d.lastCompact = time.Now()
	}
	return d.lastCompact
}

func jittered(delay time.Duration) time.Duration {
	// #nosec G404 -- jitter spreads retries; it is not used for credentials.
	return delay/2 + time.Duration(rand.Int63n(int64(delay/2)+1))
}

func (d *durableOps) deliver(ctx context.Context, e journal.Entry, record journal.ResultRecord) deliveryOutcome {
	store := d.readable()
	id := e.Intent.CommandID
	legacy := e.Intent.ContractVersion == guardbinding.LegacyContractVersion
	report := guardbinding.ResultReport{
		Revision: record.Revision, State: record.State, Digest: record.Digest, PriorDigest: record.PriorDigest,
		Reason: record.Reason, Resolution: record.Resolution, Truncated: record.Truncated,
	}
	var result *agentpb.StackKitResult
	if record.State == journal.ReportTerminal {
		result = &agentpb.StackKitResult{}
		if err := json.Unmarshal(record.Payload, result); err != nil {
			d.c.log.Error("guard_journal_payload_unreadable", "command_id", id, "error", err.Error())
			return deliveryRetry
		}
		d.mu.Lock()
		sensitive := d.sensitive[id]
		d.mu.Unlock()
		if record.Revision == 1 && len(sensitive) != 0 {
			result.SensitiveResultJson = sensitive
		}
	}
	if legacy && record.State != journal.ReportTerminal && record.State != journal.ReportRejected {
		// A control plane without the contract cannot take an uncertainty; it
		// stays in the local journal and in the heartbeat.
		_ = store.Ack(id, record.Revision, false)
		return deliveryAcked
	}
	if !d.c.ownsBinding(e.Intent) {
		return d.deliverPredecessor(ctx, store, e, report, result)
	}
	outcome := d.c.postReport(ctx, id, report, result, legacy)
	switch outcome {
	case deliveryAcked:
		if err := store.Ack(id, record.Revision, false); err != nil {
			d.c.log.Warn("guard_ack_not_recorded", "command_id", id, "error", err.Error())
		}
	case deliveryPermanent:
		if err := store.Ack(id, record.Revision, true); err != nil {
			d.c.log.Warn("guard_ack_not_recorded", "command_id", id, "error", err.Error())
		}
	}
	return outcome
}
