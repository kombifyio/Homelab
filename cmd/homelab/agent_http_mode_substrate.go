package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/substrate"
	agentpkg "github.com/kombifyio/homelab/pkg/agent"
	"github.com/kombifyio/homelab/pkg/agent/httpguard"
	"github.com/kombifyio/homelab/pkg/guardexec"
)

// convergeSubstrateGuard keeps a substrate Guard on the signed release its control
// plane publishes. A started update ends this process: the trial supervisor
// restarts the service, and systemd stops only the Guard's own control group, so
// the guests in qemu.slice never notice. A provider command in flight finishes
// and reports its result first.
func convergeSubstrateGuard(ctx context.Context, stop context.CancelFunc, selfUpdate *guardexec.SubstrateSelfUpdate, holdWorker func(context.Context) (func(), error), cfg agentpkg.HomelabRuntimeConvergenceConfig, interval time.Duration, log *slog.Logger) {
	failures := 0
	for {
		result, err := selfUpdate.EnsureGuardExecutable(ctx, cfg, holdWorker)
		delay := interval
		var denied *guardexec.UpdateDeniedError
		switch {
		case err == nil && result.AgentUpdated:
			log.Info("homelab_runtime_updated", "version", result.Version, "sha256", result.SHA256, "restart", true)
			stop()
			return
		case err == nil:
			failures = 0
		case errors.As(err, &denied):
			// A refused candidate leaves the installed Guard exactly as it was.
			failures = 0
			log.Warn("guard_update_denied", "code", denied.Code, "reason", denied.Message)
		default:
			failures++
			delay = max(runtimePackageConvergenceRetryDelay(failures), artifactRetryAfter(err))
			log.Warn("homelab_runtime_convergence_failed", "error", err.Error(), "attempt", failures, "delay", delay.String())
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// The existing authenticated inventory channel transports observations only.
type substrateInventoryCollector struct {
	base   httpguard.Collector
	client *substrate.Client
	config substrate.Config
	// accelerator is nil only in tests that do not look at the PCI bus.
	accelerator *localAcceleratorCache
}

func (c substrateInventoryCollector) Collect(ctx context.Context) (httpguard.Snapshot, error) {
	snapshot, err := c.base.Collect(ctx)
	if err != nil {
		return snapshot, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	inventory, err := c.client.Inventory(ctx)
	if err != nil {
		return snapshot, err
	}
	images := map[string]substrate.Image{}
	for _, profile := range substrate.Profiles() {
		image, err := substrate.DefaultImage(profile.ID)
		if err != nil {
			return snapshot, err
		}
		images[profile.ID] = image
	}
	if c.accelerator != nil {
		inventory.Accelerator = c.accelerator.current(ctx)
	}
	snapshot.Substrate, err = json.Marshal(substrate.GuardObservation{Node: c.config.Node, MinGuestID: c.config.MinGuestID, MaxGuestID: c.config.MaxGuestID, Images: images, Inventory: inventory, OwnedGuests: c.client.ObserveOwnedGuests(ctx, inventory)})
	return snapshot, err
}

// localAcceleratorCache repeats the node's GPU observation only every few
// minutes: the inventory goes out far more often than a GPU is plugged in or
// prepared. A failed look reports nothing rather than an old answer.
type localAcceleratorCache struct {
	observe func(context.Context) (substrate.AcceleratorObservation, error)
	mu      sync.Mutex
	at      time.Time
	last    *substrate.AcceleratorObservation
}

const localAcceleratorRefresh = 5 * time.Minute

func (c *localAcceleratorCache) current(ctx context.Context) *substrate.AcceleratorObservation {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && time.Since(c.at) < localAcceleratorRefresh {
		return c.last
	}
	c.at, c.last = time.Now(), nil
	if observed, err := c.observe(ctx); err == nil {
		c.last = &observed
	}
	return c.last
}

// localHardwareCache repeats the machine's hardware probe only every half hour:
// a CPU, a GPU, a disk or a chassis does not change between heartbeats. The
// probe runs in the background, so a slow shell never delays a heartbeat; the
// first inventory after start goes out without hardware facts and the next one
// carries them. A failed probe keeps the last good observation for a day (its
// own ObservedAt says how old it is) and then reports nothing rather than an
// old answer.
type localHardwareCache struct {
	observe func(context.Context) (*httpguard.HostHardware, error)
	mu      sync.Mutex
	started time.Time
	good    time.Time
	last    *httpguard.HostHardware
	running bool
}

const (
	localHardwareRefresh = 30 * time.Minute
	localHardwareKeep    = 24 * time.Hour
)

func (c *localHardwareCache) current(context.Context) *httpguard.HostHardware {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.running && (c.started.IsZero() || time.Since(c.started) >= localHardwareRefresh) {
		c.running, c.started = true, time.Now()
		// #nosec G118 -- the hardware probe runs detached by design (see localHardwareCache): it must outlive the heartbeat request whose ctx current ignores.
		go func() {
			observed, err := c.observe(context.Background())
			c.mu.Lock()
			defer c.mu.Unlock()
			c.running = false
			if err == nil && observed != nil {
				c.last, c.good = observed, time.Now()
			}
		}()
	}
	if c.last != nil && time.Since(c.good) > localHardwareKeep {
		c.last = nil
	}
	return c.last
}
