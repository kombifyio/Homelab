package httpguard

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
	"github.com/kombifyio/homelab/pkg/stackkitcommand"
)

func (c *Client) sendCycle(ctx context.Context) error {
	if collector, ok := c.cfg.Collector.(stagedCollector); ok {
		snapshot, err := collector.CollectHostSnapshot(ctx)
		if err != nil {
			return fmt.Errorf("collect host heartbeat: %w", err)
		}
		c.prepareObservation(&snapshot)
		if publishErr := c.postHeartbeat(ctx, c.heartbeat(ctx, snapshot)); publishErr != nil {
			return fmt.Errorf("publish heartbeat: %w", publishErr)
		}
		c.firstHeartbeat.Do(func() {
			if c.cfg.OnFirstHeartbeat != nil {
				c.cfg.OnFirstHeartbeat()
			}
		})
		if time.Now().Before(c.inventoryResumeAt) {
			return errInventoryDeferred
		}
		finished := c.finishedCommandIDs()
		snapshot, err = collector.CollectInventory(ctx, snapshot)
		if err != nil {
			return fmt.Errorf("collect service inventory after heartbeat: %w", err)
		}
		snapshot.MeasuredAfterCommands = finished
		c.prepareObservation(&snapshot)
		if publishErr := c.publishInventoryIfChanged(ctx, snapshot); publishErr != nil {
			return fmt.Errorf("publish inventory: %w", publishErr)
		}
		return nil
	}

	finished := c.finishedCommandIDs()
	snapshot, err := c.cfg.Collector.Collect(ctx)
	if err != nil {
		return fmt.Errorf("collect inventory: %w", err)
	}
	snapshot.MeasuredAfterCommands = finished
	c.prepareObservation(&snapshot)
	if publishErr := c.postHeartbeat(ctx, c.heartbeat(ctx, snapshot)); publishErr != nil {
		return fmt.Errorf("publish heartbeat: %w", publishErr)
	}
	c.firstHeartbeat.Do(func() {
		if c.cfg.OnFirstHeartbeat != nil {
			c.cfg.OnFirstHeartbeat()
		}
	})
	c.prepareObservation(&snapshot)
	if publishErr := c.publishInventoryIfChanged(ctx, snapshot); publishErr != nil {
		return fmt.Errorf("publish inventory: %w", publishErr)
	}
	return nil
}

type inventoryUnchangedRequest struct {
	SourceEpoch             string    `json:"source_epoch"`
	SourceSequence          int64     `json:"source_sequence"`
	ObservedAt              time.Time `json:"observed_at"`
	TenantID                string    `json:"tenant_id,omitempty"`
	OwnerID                 string    `json:"owner_id,omitempty"`
	StackID                 string    `json:"stack_id,omitempty"`
	LeaseID                 string    `json:"lease_id,omitempty"`
	ServerID                string    `json:"server_id,omitempty"`
	RuntimeAgentID          string    `json:"runtime_agent_id"`
	InventoryMaterialDigest string    `json:"inventory_material_digest"`
}

// A 202 can mean the server was busy or fenced out this observation. Do not
// mark it fresh, or send an extra request before the next collection cycle.
var errInventoryDeferred = errors.New("inventory observation not applied")

func (c *Client) deferInventory(status int, reason string, requested time.Duration) error {
	// One transient refusal can recover on the next cycle. A sustained
	// refusal must not keep uploading full snapshots every 30 seconds.
	c.inventoryRetryDelay = max(c.cfg.Interval, 2*min(c.inventoryRetryDelay, 5*time.Minute/2))
	delay := max(c.inventoryRetryDelay, requested)
	c.inventoryResumeAt = time.Now().Add(delay)
	c.log.Warn("guard_inventory_deferred", "http_status", status, "reason", reason, "retry_in", delay.String())
	return withRetryAfter(errInventoryDeferred, delay)
}

func (c *Client) inventoryFailure(err error) error {
	var response *postStatusError
	if !errors.As(err, &response) ||
		(response.status != http.StatusTooManyRequests && response.status != http.StatusServiceUnavailable) {
		return err
	}
	// Wait on the inventory channel only. A long pause here must not make
	// an online Guard disappear or prevent a tenant rebind heartbeat.
	return c.deferInventory(response.status, "load_refusal", retryAfterOf(err))
}

func (c *Client) publishInventoryIfChanged(ctx context.Context, snapshot Snapshot) error {
	if time.Now().Before(c.inventoryResumeAt) {
		return errInventoryDeferred
	}
	forced := c.forceInventoryPublish.Swap(false)
	digest, digestOK := inventoryMaterialDigest(snapshot)
	digestHex := ""
	if digestOK {
		digestHex = hex.EncodeToString(digest[:])
		snapshot.InventoryMaterialDigest = digestHex
	}

	unchanged := !forced && c.hasInventoryDigest && digestOK && digest == c.lastInventoryDigest
	if unchanged {
		fullInterval := inventoryFullRefreshInterval
		if c.unchangedUnsupported {
			fullInterval = inventoryLegacyRefreshInterval
		}
		if time.Since(c.lastInventorySentAt) < fullInterval {
			if time.Since(c.lastInventoryFreshAt) < inventoryUnchangedRefreshInterval {
				c.log.Debug("guard_inventory_unchanged_skipped", "runtime_agent_id", c.cfg.RuntimeAgentID)
				return nil
			}
			if !c.unchangedUnsupported {
				outcome, touchErr := c.postInventoryUnchanged(ctx, snapshot, digestHex)
				if touchErr != nil {
					// The transport owns its retry budget and any Retry-After.
					return c.inventoryFailure(touchErr)
				}
				if outcome.reason != "" {
					return c.deferInventory(outcome.status, outcome.reason, 0)
				}
				if !outcome.fullRefreshRequired {
					c.inventoryRetryDelay = 0
					c.lastInventoryFreshAt = time.Now()
					return nil
				}
				if outcome.status == http.StatusNotFound {
					c.unchangedUnsupported = true
				}
				// Bump SourceSequence before falling back to a full upload so the
				// full snapshot is strictly newer than any accepted touch.
				c.prepareObservation(&snapshot)
			}
		}
	}

	var outcome inventoryReceipt
	err := c.postJSONWith(ctx, c.cfg.InventoryURL, snapshot, func(status int, answer []byte) {
		outcome = readInventoryReceipt(status, answer, snapshot.RuntimeAgentID, false)
	})
	if err != nil {
		// This may also be a full refresh the server explicitly requested.
		c.forceInventoryPublish.Store(true)
		return c.inventoryFailure(err)
	}
	if outcome.reason != "" {
		c.forceInventoryPublish.Store(true)
		return c.deferInventory(outcome.status, outcome.reason, 0)
	}
	now := time.Now()
	c.inventoryRetryDelay = 0
	c.lastInventoryDigest = digest
	c.hasInventoryDigest = digestOK
	c.lastInventorySentAt = now
	c.lastInventoryFreshAt = now
	return nil
}

type inventoryReceipt struct {
	status              int
	reason              string
	fullRefreshRequired bool
}

// A full upload returns the agent id. A touch also requires applied:true.
// Only known local reason codes enter the journal, never a response body.
func readInventoryReceipt(status int, answer []byte, agentID string, touch bool) inventoryReceipt {
	var envelope struct {
		Data struct {
			RuntimeAgentID      string          `json:"runtime_agent_id"`
			Applied             json.RawMessage `json:"applied"`
			FullRefreshRequired bool            `json:"full_refresh_required"`
			ReasonCode          string          `json:"reason_code"`
		} `json:"data"`
	}
	outcome := inventoryReceipt{status: status}
	if json.Unmarshal(answer, &envelope) != nil {
		outcome.reason = "invalid_receipt"
		return outcome
	}
	data := envelope.Data
	switch {
	case status == http.StatusAccepted && data.ReasonCode == "inventory_projection_busy":
		outcome.reason = "inventory_projection_busy"
	case status != http.StatusOK:
		outcome.reason = "not_applied"
	case data.RuntimeAgentID != "" && data.RuntimeAgentID != agentID:
		outcome.reason = "agent_mismatch"
	case touch && data.FullRefreshRequired && string(data.Applied) == "false":
		outcome.fullRefreshRequired = true
	case data.FullRefreshRequired || data.RuntimeAgentID == "":
		outcome.reason = "invalid_receipt"
	case (touch || data.Applied != nil) && string(data.Applied) != "true":
		outcome.reason = "not_applied"
	}
	return outcome
}

func (c *Client) postInventoryUnchanged(ctx context.Context, snapshot Snapshot, digestHex string) (inventoryReceipt, error) {
	endpoint := strings.TrimRight(c.cfg.InventoryURL, "/") + "/unchanged"
	payload := inventoryUnchangedRequest{
		SourceEpoch:             snapshot.SourceEpoch,
		SourceSequence:          snapshot.SourceSequence,
		ObservedAt:              snapshot.ObservedAt,
		TenantID:                snapshot.TenantID,
		OwnerID:                 snapshot.OwnerID,
		StackID:                 snapshot.StackID,
		LeaseID:                 snapshot.LeaseID,
		ServerID:                snapshot.ServerID,
		RuntimeAgentID:          snapshot.RuntimeAgentID,
		InventoryMaterialDigest: digestHex,
	}
	var outcome inventoryReceipt
	err := c.postJSONWith(ctx, endpoint, payload, func(status int, answer []byte) {
		outcome = readInventoryReceipt(status, answer, snapshot.RuntimeAgentID, true)
	})
	var failure *postStatusError
	if errors.As(err, &failure) && failure.status == http.StatusNotFound {
		return inventoryReceipt{status: failure.status, fullRefreshRequired: true}, nil
	}
	return outcome, err
}

// inventoryMaterialDigest hashes the non-volatile inventory fields so an idle
// Guard skips redundant 30 s full-inventory uploads while live metrics continue
// on the lightweight heartbeat path.
func inventoryMaterialDigest(snapshot Snapshot) ([32]byte, bool) {
	normalized := snapshot
	normalized.SourceSequence = 0
	normalized.ObservedAt = time.Time{}
	normalized.InventoryMaterialDigest = ""
	normalized.Host.CPUPercent = nil
	normalized.Host.MemoryUsedBytes = 0
	normalized.Host.DiskUsedBytes = 0
	normalized.Host.UptimeSeconds = 0
	if normalized.RuntimeConvergence != nil {
		rc := *normalized.RuntimeConvergence
		rc.ObservedAt = time.Time{}
		if len(rc.Components) > 0 {
			rc.Components = append([]runtimeconvergence.Component(nil), rc.Components...)
			for i := range rc.Components {
				rc.Components[i].ObservedAt = time.Time{}
			}
		}
		normalized.RuntimeConvergence = &rc
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return [32]byte{}, false
	}
	return sha256.Sum256(encoded), true
}

func (c *Client) prepareObservation(snapshot *Snapshot) {
	c.applyIdentity(snapshot)
	snapshot.RuntimeConvergence = c.runtimeConvergenceSnapshot()
	snapshot.StackKitCapabilities = nil
	for _, capability := range c.controlIdentity().Capabilities {
		if slices.Contains(stackkitcommand.ObservedStackKitCapabilities, capability) &&
			!slices.Contains(snapshot.StackKitCapabilities, capability) {
			snapshot.StackKitCapabilities = append(snapshot.StackKitCapabilities, capability)
		}
	}
	snapshot.HostMaintenance = slices.Contains(c.hostMaintenanceCapabilities(), stackkitcommand.HostMaintenanceCapability)
	snapshot.SourceEpoch = c.sourceEpoch
	snapshot.SourceSequence = c.sequence.Add(1)
	snapshot.ObservedAt = time.Now().UTC()
}

func (c *Client) applyIdentity(snapshot *Snapshot) {
	snapshot.RuntimeAgentID = c.cfg.RuntimeAgentID
	snapshot.ServerID = firstNonEmpty(snapshot.ServerID, c.cfg.ServerID)
	snapshot.TenantID = firstNonEmpty(snapshot.TenantID, c.cfg.TenantID)
	snapshot.OwnerID = firstNonEmpty(snapshot.OwnerID, c.cfg.OwnerID)
	snapshot.StackID = firstNonEmpty(snapshot.StackID, c.cfg.StackID)
	snapshot.LeaseID = firstNonEmpty(snapshot.LeaseID, c.cfg.LeaseID)
	snapshot.AgentVersion = firstNonEmpty(snapshot.AgentVersion, c.cfg.AgentVersion)
}

func (c *Client) runtimeConvergenceSnapshot() *runtimeconvergence.Snapshot {
	if c == nil || c.cfg.RuntimeConvergence == nil {
		return nil
	}
	snapshot, err := runtimeconvergence.Normalize(c.cfg.RuntimeConvergence())
	if err != nil {
		// The tracker is an internal boundary. If a future implementation sends
		// an invalid value, preserve the liveness heartbeat with a safe pending
		// status instead of serializing an unbounded or secret-bearing payload.
		safe := runtimeconvergence.Pending(time.Now().UTC())
		return &safe
	}
	return &snapshot
}

func heartbeatFromSnapshot(snapshot Snapshot) Heartbeat {
	cpuPercent := 0.0
	if snapshot.Host.CPUPercent != nil {
		cpuPercent = *snapshot.Host.CPUPercent
	}
	return Heartbeat{
		SourceEpoch: snapshot.SourceEpoch, SourceSequence: snapshot.SourceSequence,
		ObservedAt:           snapshot.ObservedAt,
		CPUPercent:           cpuPercent,
		MemoryUsedBytes:      snapshot.Host.MemoryUsedBytes,
		MemoryTotalBytes:     snapshot.Host.MemoryTotalBytes,
		DiskUsedBytes:        snapshot.Host.DiskUsedBytes,
		DiskTotalBytes:       snapshot.Host.DiskTotalBytes,
		UptimeSeconds:        snapshot.Host.UptimeSeconds,
		RuntimeConvergence:   snapshot.RuntimeConvergence,
		HostMaintenanceFacts: snapshot.HostMaintenanceFacts,
		StackKitCapabilities: append([]string(nil), snapshot.StackKitCapabilities...),
	}
}
