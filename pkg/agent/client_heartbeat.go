package agent

import (
	"context"
	"fmt"
	"runtime"
	"time"

	"github.com/kombifyio/homelab/pkg/api/agentpb"
)

// SetResourceProvider installs a callback that supplies host resource usage
// for heartbeats. Pass nil to fall back to process-local proxy metrics.
func (c *Client) SetResourceProvider(fn func() *agentpb.ResourceUsage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.resourceProvider = fn
}

// maxConsecutiveHeartbeatFailures aborts the heartbeat loop (and thereby the
// supervisor session) once the connection is evidently dead. The command
// stream usually notices first; this is the backstop for half-open links.
const maxConsecutiveHeartbeatFailures = 5

// SetProgress installs the hook called at every heartbeat attempt.
func (c *Client) SetProgress(progress func()) {
	c.mu.Lock()
	c.progress = progress
	c.mu.Unlock()
}

func (c *Client) reportProgress() {
	c.mu.RLock()
	progress := c.progress
	c.mu.RUnlock()
	if progress != nil {
		progress()
	}
}

// StartHeartbeat begins sending periodic heartbeats to Core.
// Uses the interval from config or defaults to 30 seconds.
// Returns an error once maxConsecutiveHeartbeatFailures heartbeats in a row
// have failed, so callers can tear down and re-dial.
func (c *Client) StartHeartbeat(ctx context.Context, interval time.Duration) error {
	// Use config interval if available and no override specified
	if interval == 0 {
		c.mu.RLock()
		if c.config != nil && c.config.HeartbeatIntervalSeconds > 0 {
			interval = time.Duration(c.config.HeartbeatIntervalSeconds) * time.Second
		}
		c.mu.RUnlock()
	}
	if interval == 0 {
		interval = 30 * time.Second // Default
	}

	c.logger().Info("starting_heartbeat", "interval", interval.String())

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	consecutiveFailures := 0

	// Send initial heartbeat immediately
	c.reportProgress()
	if err := c.sendHeartbeat(ctx); err != nil {
		c.logger().Warn("initial_heartbeat_failed", "error", err.Error())
		consecutiveFailures++
	}

	for {
		select {
		case <-ctx.Done():
			c.logger().Info("heartbeat_stopped", "reason", ctx.Err().Error())
			return ctx.Err()
		case <-ticker.C:
			c.reportProgress()
			if err := c.sendHeartbeat(ctx); err != nil {
				consecutiveFailures++
				c.logger().Warn("heartbeat_failed",
					"error", err.Error(),
					"consecutive_failures", consecutiveFailures,
				)
				if consecutiveFailures >= maxConsecutiveHeartbeatFailures {
					return fmt.Errorf("heartbeat failed %d times in a row: %w", consecutiveFailures, err)
				}
				continue
			}
			consecutiveFailures = 0
		}
	}
}

func (c *Client) sendHeartbeat(ctx context.Context) error {
	c.mu.RLock()
	client := c.client
	agentID := c.agentID
	provider := c.resourceProvider
	c.mu.RUnlock()

	if client == nil {
		return fmt.Errorf("not connected to core")
	}

	var resources *agentpb.ResourceUsage
	if provider != nil {
		resources = provider()
	}
	if resources == nil {
		// Fallback without a ResourceSampler: process-local proxy metrics.
		// CpuPercent carries the core count (true CPU% requires sampling over
		// time), memory is the Go heap, disk is the root filesystem.
		var memStats runtime.MemStats
		runtime.ReadMemStats(&memStats)

		// Disk stats (platform-specific, implemented in resource_*.go)
		diskUsed, diskTotal := getDiskUsage()

		resources = &agentpb.ResourceUsage{
			CpuPercent:       float64(runtime.NumCPU()),          // CPU core count as baseline metric
			MemoryUsedBytes:  clampUint64ToInt64(memStats.Alloc), // Bytes currently allocated on Go heap
			MemoryTotalBytes: clampUint64ToInt64(memStats.Sys),   // Total bytes obtained from OS for Go heap
			DiskUsedBytes:    clampUint64ToInt64(diskUsed),
			DiskTotalBytes:   clampUint64ToInt64(diskTotal),
		}
	}

	req := &agentpb.HeartbeatRequest{
		AgentId:       agentID,
		TimestampUnix: time.Now().Unix(),
		Resources:     resources,
	}

	resp, err := client.Heartbeat(ctx, req)
	if err != nil {
		return fmt.Errorf("heartbeat request failed: %w", err)
	}

	if !resp.Acknowledged {
		c.logger().Warn("heartbeat_not_acknowledged")
	}

	// Process any pending commands returned with heartbeat
	for _, pending := range resp.PendingCommands {
		c.logger().Debug("pending_command_received",
			"command_id", pending.CommandId,
			"type", pending.Type,
		)
		// Queue command for processing
		cmd := Command{
			ID:   pending.CommandId,
			Type: pending.Type,
		}
		select {
		case c.commands <- cmd:
		default:
			c.logger().Warn("command_queue_full", "command_id", pending.CommandId)
		}
	}

	return nil
}
