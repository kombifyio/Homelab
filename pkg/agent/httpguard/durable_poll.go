package httpguard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/agent/journal"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	"github.com/kombifyio/homelab/pkg/guardbinding"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func (c *Client) heartbeat(ctx context.Context, snapshot Snapshot) Heartbeat {
	heartbeat := heartbeatFromSnapshot(snapshot)
	if c.cfg.InstalledUpdateSupport != nil &&
		slices.Contains(heartbeat.StackKitCapabilities, stackkitcommand.UpdateInspectionCapability) &&
		slices.Contains(heartbeat.StackKitCapabilities, stackkitcommand.AutomaticApplicationUpdateCapability) {
		if proof, err := c.cfg.InstalledUpdateSupport(ctx); err == nil && proof.Valid() {
			heartbeat.InstalledUpdateSupport = proof
		}
	}
	if c.durable != nil {
		heartbeat.GuardJournal = c.durable.health()
	}
	if c.cfg.Posture != nil {
		heartbeat.GuardPosture = c.cfg.Posture()
	}
	if c.cfg.StackKitHome != nil {
		heartbeat.StackKitHome = c.cfg.StackKitHome(ctx)
	}
	return heartbeat
}

func (c *Client) durableIdentity() controlRequest {
	identity := c.controlIdentity()
	identity.Capabilities = append(identity.Capabilities, guardbinding.Capability)
	return identity
}

func (c *Client) runDurableControlLoop(ctx context.Context) {
	d := c.durable
	redeliveryDone := make(chan struct{})
	go func() {
		defer close(redeliveryDone)
		d.runRedelivery(ctx)
	}()
	defer func() {
		<-redeliveryDone
		d.close()
	}()
	backoff := newRetryBackoff(time.Second, 30*time.Second)
	for {
		select {
		case <-ctx.Done():
			return
		case c.commandGate <- struct{}{}:
		}
		pause := d.runControlCycle(ctx, backoff)
		<-c.commandGate
		if pause > 0 && waitContext(ctx, pause) != nil {
			return
		}
	}
}

// HoldCommands waits until no typed command runs and claims no further one until
// release is called: a waiting command stays with the control plane. A Guard
// that is about to restart holds the commands first, because the restart ends
// whatever its executor runs.
func (c *Client) HoldCommands(ctx context.Context) (release func(), err error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case c.commandGate <- struct{}{}:
		return func() { <-c.commandGate }, nil
	}
}

// runControlCycle settles what was interrupted, claims at most one command and
// runs it to its durable result. It returns how long to wait before the next.
func (d *durableOps) runControlCycle(ctx context.Context, backoff *retryBackoff) time.Duration {
	c := d.c
	d.recoverInterrupted()
	known, readable := d.knownCommands()
	offered, err := c.pollDurable(ctx, known, !readable, d.heldPredecessorCommands())
	if err != nil {
		delay := max(backoff.Next(), retryAfterOf(err))
		c.log.Warn("guard_control_poll_failed", "error", err.Error(), "retry_in", delay.String())
		return delay
	}
	backoff.Reset()
	if offered == nil {
		return emptyCommandPollDelay
	}
	if offered.command == nil {
		d.applyOperatorResolutions(offered.resolutions)
		d.acceptPredecessorRecovery(offered.predecessor)
		return 0
	}
	d.handleOffered(ctx, offered)
	return 0
}

// knownCommands is false when the journal could not be read: then the list says
// nothing about what this Guard started.
func (d *durableOps) knownCommands() ([]string, bool) {
	store := d.readable()
	if store == nil {
		return nil, false
	}
	entries := store.Entries(func(e journal.Entry) bool {
		// An intent alone started nothing: the command is offered again and
		// continues from its intent.
		return e.State != journal.StateAcked && e.State != journal.StateIntent && d.c.ownsBinding(e.Intent)
	})
	known := make([]string, 0, len(entries))
	for i := len(entries) - 1; i >= 0 && len(known) < guardbinding.MaxKnownCommands; i-- {
		known = append(known, entries[i].Intent.CommandID)
	}
	return known, true
}

func (c *Client) pollDurable(ctx context.Context, known []string, journalUnreadable bool, held []guardbinding.PredecessorCommand) (*offeredCommand, error) {
	request := durableRequest{controlRequest: c.durableIdentity(), KnownCommands: known, JournalUnreadable: journalUnreadable, HeldPredecessorCommands: held}
	status, body, retryAfter, err := c.postJSONExchange(ctx, c.cfg.CommandURL, request, maxCommandResponseBody)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNoContent {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, withRetryAfter(unexpectedStatusError(status, body), retryAfter)
	}
	var response struct {
		Data struct {
			Command          json.RawMessage                         `json:"command"`
			InventoryRefresh string                                  `json:"inventory_refresh"`
			Binding          *guardbinding.Binding                   `json:"binding"`
			Resolutions      []guardbinding.OperatorResolutionNotice `json:"resolutions"`
			Predecessor      *guardbinding.PredecessorRecovery       `json:"predecessor_recovery"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decode typed command: %w", err)
	}
	if response.Data.InventoryRefresh != "" {
		c.requestInventoryRefresh(response.Data.InventoryRefresh)
	}
	if len(response.Data.Command) == 0 && (len(response.Data.Resolutions) > 0 || response.Data.Predecessor != nil) {
		return &offeredCommand{resolutions: response.Data.Resolutions, predecessor: response.Data.Predecessor}, nil
	}
	if len(response.Data.Command) == 0 && response.Data.InventoryRefresh != "" {
		return nil, nil
	}
	command := &agentpb.StackKitCommand{}
	if len(response.Data.Command) == 0 || json.Unmarshal(response.Data.Command, command) != nil || strings.TrimSpace(command.GetCommandId()) == "" {
		return nil, errors.New("typed command response is empty")
	}
	return &offeredCommand{raw: response.Data.Command, command: command, binding: response.Data.Binding}, nil
}
