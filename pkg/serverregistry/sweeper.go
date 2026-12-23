package serverregistry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/outcome"
	"github.com/kombifyio/homelab/pkg/runtimehealth"
)

const (
	// DefaultSweepInterval is how often the observation sweeper demotes stale
	// Guard evidence and prunes outbox and inventory history.
	DefaultSweepInterval = 30 * time.Second
	// DefaultOutboxRetention bounds server_registry_outbox history. The future
	// K6 central projector bootstraps via full aggregate resync, not by
	// replaying outbox history, so pruning unclaimed rows older than the
	// retention window is safe (commitment recorded on bead
	// kombify-Techstack-nzy1.1).
	DefaultOutboxRetention = 30 * 24 * time.Hour

	defaultSweepTenantPageSize   = 50
	defaultSweepMaxTenantsPerRun = 500
	defaultOutboxPruneBatch      = 1000
	maxOutboxPruneBatchesPerRun  = 100

	// SweeperSource labels sweeper-written transitions and outbox events.
	SweeperSource = "registry-sweeper"

	// ReasonHeartbeatStale marks a connection/health demotion because the last
	// authenticated Guard heartbeat aged past the fresh window.
	ReasonHeartbeatStale = "heartbeat_stale"
	// ReasonHeartbeatExpired marks a demotion to offline because the last
	// authenticated Guard heartbeat aged past the stale window.
	ReasonHeartbeatExpired = "heartbeat_expired"
)

// SweepStore is the tenant-scoped registry surface the sweeper drives. Every
// demotion is a WRITE through the single ApplyServerEvent boundary; the
// sweeper never mutates rows directly.
type SweepStore interface {
	Repository
	// ListObservationSweepTenants pages tenant IDs whose earliest tracked
	// Guard heartbeat is older than the cutoff.
	ListObservationSweepTenants(ctx context.Context, afterTenantID string, limit int, heartbeatCutoff time.Time) ([]string, error)
	// ListServerRuntimesByTenant returns the tenant's aggregate heads.
	ListServerRuntimesByTenant(ctx context.Context, tenantID, stackID string) ([]Aggregate, error)
	// CompactObservationSweepTenant refreshes or retires the tenant's wake-up
	// entry after a sweep pass. Implementations without a directory no-op.
	CompactObservationSweepTenant(ctx context.Context, tenantID string) error
}

// OutboxStats is the secret-free size signal for server_registry_outbox.
type OutboxStats struct {
	// EstimatedRows is a planner estimate (pg_class.reltuples); it can lag
	// behind exact counts but is cheap enough for a 30s gauge.
	EstimatedRows int64
	// OldestCreatedAt is the oldest unpruned outbox row across tenants.
	OldestCreatedAt *time.Time
}

// OutboxMaintenanceStore bounds server_registry_outbox until the K6 projector
// lands: retention pruning plus a size gauge for the monitoring path.
type OutboxMaintenanceStore interface {
	ListOutboxPruneTenants(ctx context.Context, afterTenantID string, limit int, retentionCutoff time.Time) ([]string, error)
	// PruneServerRegistryOutbox deletes at most batchLimit rows older than the
	// cutoff inside the tenant's RLS scope and reports the deleted count.
	PruneServerRegistryOutbox(ctx context.Context, tenantID string, retentionCutoff time.Time, batchLimit int) (int64, error)
	// CompactOutboxPruneTenant refreshes or retires the tenant's prune wake-up
	// entry after a prune pass.
	CompactOutboxPruneTenant(ctx context.Context, tenantID string) error
	ServerRegistryOutboxStats(ctx context.Context) (OutboxStats, error)
}

// InventoryMaintenanceStore includes dormant tenants, even after their last
// heartbeat and outbox wake-ups have been compacted.
type InventoryMaintenanceStore interface {
	ListServerProjectionTenants(context.Context, string, int) ([]string, error)
	PruneServerInventory(ctx context.Context, tenantID string) (observations, snapshots int64, err error)
}

// SweeperConfig wires the observation sweeper.
type SweeperConfig struct {
	Registry SweepStore
	// Outbox enables retention pruning and the size gauge when non-nil.
	Outbox           OutboxMaintenanceStore
	Interval         time.Duration
	OutboxRetention  time.Duration
	TenantPageSize   int
	MaxTenantsPerRun int
	OutboxPruneBatch int
	Now              func() time.Time
	Logger           *slog.Logger
	OnError          func(error)
	// IsBenignConflict filters expected CAS/admission losses (another instance
	// or the Guard itself won the revision race) out of the error path.
	IsBenignConflict  func(error) bool
	RecordOutboxStats func(OutboxStats)
}

// Sweeper persists honest observed state: it demotes server connection/health
// through ApplyServerEvent (control-plane authority, fenced by the aggregate's
// compare-and-swap revision) whenever the persisted heartbeat ages past the
// pkg/runtimehealth freshness windows, and it bounds server_registry_outbox.
//
// Multi-instance safety needs no extra locking: every demotion carries the
// observed aggregate revision. The Guard source epoch and sequence stay on
// the last accepted observation so a live Guard's next heartbeat is not
// fenced; losers surface as benign CAS conflicts.
type Sweeper struct {
	registry          SweepStore
	inventoryMu       sync.Mutex
	inventoryAfter    string
	outbox            OutboxMaintenanceStore
	interval          time.Duration
	outboxRetention   time.Duration
	tenantPageSize    int
	maxTenantsPerRun  int
	outboxPruneBatch  int
	now               func() time.Time
	logger            *slog.Logger
	onError           func(error)
	isBenignConflict  func(error) bool
	recordOutboxStats func(OutboxStats)
}

// SweepResult reports one demotion/prune pass for logging and tests.
type SweepResult struct {
	TenantsSwept       int
	Demotions          int
	BenignConflicts    int
	OutboxPruned       int64
	ObservationsPruned int64
	SnapshotsPruned    int64
}

func NewSweeper(cfg SweeperConfig) (*Sweeper, error) {
	if cfg.Registry == nil {
		return nil, fmt.Errorf("serverregistry: sweeper registry store is required")
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultSweepInterval
	}
	if cfg.OutboxRetention <= 0 {
		cfg.OutboxRetention = DefaultOutboxRetention
	}
	if cfg.TenantPageSize <= 0 || cfg.TenantPageSize > 100 {
		cfg.TenantPageSize = defaultSweepTenantPageSize
	}
	if cfg.MaxTenantsPerRun <= 0 {
		cfg.MaxTenantsPerRun = defaultSweepMaxTenantsPerRun
	}
	if cfg.OutboxPruneBatch <= 0 {
		cfg.OutboxPruneBatch = defaultOutboxPruneBatch
	}
	if cfg.Now == nil {
		cfg.Now = func() time.Time { return time.Now().UTC() }
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.IsBenignConflict == nil {
		cfg.IsBenignConflict = func(error) bool { return false }
	}
	if cfg.RecordOutboxStats == nil {
		cfg.RecordOutboxStats = func(OutboxStats) {}
	}
	return &Sweeper{
		registry:          cfg.Registry,
		outbox:            cfg.Outbox,
		interval:          cfg.Interval,
		outboxRetention:   cfg.OutboxRetention,
		tenantPageSize:    cfg.TenantPageSize,
		maxTenantsPerRun:  cfg.MaxTenantsPerRun,
		outboxPruneBatch:  cfg.OutboxPruneBatch,
		now:               cfg.Now,
		logger:            cfg.Logger,
		onError:           cfg.OnError,
		isBenignConflict:  cfg.IsBenignConflict,
		recordOutboxStats: cfg.RecordOutboxStats,
	}, nil
}

// Run sweeps immediately and then on every interval tick until ctx ends.
func (s *Sweeper) Run(ctx context.Context) {
	if s == nil {
		return
	}
	s.runPass(ctx)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runPass(ctx)
		}
	}
}

func (s *Sweeper) runPass(ctx context.Context) {
	result, err := s.SweepOnce(ctx)
	if err != nil && !errors.Is(err, context.Canceled) {
		s.reportError(err)
	}
	if result.Demotions > 0 || result.OutboxPruned > 0 || result.ObservationsPruned > 0 || result.SnapshotsPruned > 0 {
		s.logger.Info("server_registry_sweep",
			"tenants", result.TenantsSwept,
			"demotions", result.Demotions,
			"benign_conflicts", result.BenignConflicts,
			"outbox_pruned", result.OutboxPruned,
			"observations_pruned", result.ObservationsPruned,
			"snapshots_pruned", result.SnapshotsPruned,
		)
	}
}

// SweepOnce runs one demotion and retention pass.
func (s *Sweeper) SweepOnce(ctx context.Context) (SweepResult, error) {
	var result SweepResult
	if s == nil || s.registry == nil {
		return result, fmt.Errorf("serverregistry: sweeper is not configured")
	}
	demotionErr := s.sweepObservations(ctx, &result)
	outboxErr := s.maintainOutbox(ctx, &result)
	inventoryErr := s.maintainInventory(ctx, &result)
	return result, errors.Join(demotionErr, outboxErr, inventoryErr)
}

// Rotate through a bounded page each tick. A tenant with a backlog or an
// unavailable database must not monopolize heartbeat maintenance.
func (s *Sweeper) maintainInventory(ctx context.Context, result *SweepResult) error {
	store, ok := s.registry.(InventoryMaintenanceStore)
	if !ok {
		return nil
	}
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	limit := min(10, s.tenantPageSize, s.maxTenantsPerRun)
	tenants, err := store.ListServerProjectionTenants(ctx, s.inventoryAfter, limit)
	if err != nil {
		return fmt.Errorf("serverregistry: list inventory tenants: %w", err)
	}
	for _, tenant := range tenants {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.inventoryAfter = tenant
		observations, snapshots, err := store.PruneServerInventory(ctx, tenant)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.reportError(fmt.Errorf("serverregistry: prune inventory tenant %s: %w", tenant, err))
			continue
		}
		result.ObservationsPruned += observations
		result.SnapshotsPruned += snapshots
	}
	if len(tenants) < limit {
		s.inventoryAfter = ""
	}
	return nil
}

func (s *Sweeper) sweepObservations(ctx context.Context, result *SweepResult) error {
	now := s.now().UTC()
	cutoff := now.Add(-runtimehealth.FreshHeartbeatWindow)
	afterTenant := ""
	for result.TenantsSwept < s.maxTenantsPerRun {
		limit := s.tenantPageSize
		if remaining := s.maxTenantsPerRun - result.TenantsSwept; limit > remaining {
			limit = remaining
		}
		tenants, err := s.registry.ListObservationSweepTenants(ctx, afterTenant, limit, cutoff)
		if err != nil {
			return fmt.Errorf("serverregistry: list sweep tenants: %w", err)
		}
		if len(tenants) == 0 {
			return nil
		}
		for _, tenantID := range tenants {
			afterTenant = tenantID
			result.TenantsSwept++
			if err := s.sweepTenant(ctx, tenantID, result); err != nil {
				if errors.Is(err, context.Canceled) {
					return err
				}
				s.reportError(fmt.Errorf("serverregistry: sweep tenant %s: %w", tenantID, err))
			}
			if err := s.registry.CompactObservationSweepTenant(ctx, tenantID); err != nil && !errors.Is(err, context.Canceled) {
				s.reportError(fmt.Errorf("serverregistry: compact sweep tenant %s: %w", tenantID, err))
			}
		}
		if len(tenants) < limit {
			return nil
		}
	}
	return nil
}

func (s *Sweeper) sweepTenant(ctx context.Context, tenantID string, result *SweepResult) error {
	servers, err := s.registry.ListServerRuntimesByTenant(ctx, tenantID, "")
	if err != nil {
		return err
	}
	now := s.now().UTC()
	for i := range servers {
		command, due := DemotionCommand(now, servers[i])
		if !due {
			continue
		}
		applied, applyErr := s.registry.ApplyServerEvent(ctx, command)
		switch {
		case applyErr == nil && applied != nil && applied.Applied:
			result.Demotions++
		case applyErr == nil:
			// Unapplied replay: the Guard or another sweeper superseded this
			// observation between the read and the write. Nothing to record.
			result.BenignConflicts++
		case s.isBenignConflict(applyErr):
			result.BenignConflicts++
		case errors.Is(applyErr, context.Canceled):
			return applyErr
		default:
			s.reportError(fmt.Errorf("serverregistry: demote server %s/%s: %w", tenantID, servers[i].ID, applyErr))
		}
	}
	return nil
}

func (s *Sweeper) maintainOutbox(ctx context.Context, result *SweepResult) error {
	if s.outbox == nil {
		return nil
	}
	if stats, err := s.outbox.ServerRegistryOutboxStats(ctx); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		s.reportError(fmt.Errorf("serverregistry: outbox stats: %w", err))
	} else {
		s.recordOutboxStats(stats)
	}

	cutoff := s.now().UTC().Add(-s.outboxRetention)
	afterTenant := ""
	tenantsPruned := 0
	for tenantsPruned < s.maxTenantsPerRun {
		limit := s.tenantPageSize
		if remaining := s.maxTenantsPerRun - tenantsPruned; limit > remaining {
			limit = remaining
		}
		tenants, err := s.outbox.ListOutboxPruneTenants(ctx, afterTenant, limit, cutoff)
		if err != nil {
			return fmt.Errorf("serverregistry: list outbox prune tenants: %w", err)
		}
		if len(tenants) == 0 {
			return nil
		}
		for _, tenantID := range tenants {
			afterTenant = tenantID
			tenantsPruned++
			pruned, pruneErr := s.pruneTenantOutbox(ctx, tenantID, cutoff)
			result.OutboxPruned += pruned
			if pruneErr != nil {
				if errors.Is(pruneErr, context.Canceled) {
					return pruneErr
				}
				s.reportError(fmt.Errorf("serverregistry: prune outbox tenant %s: %w", tenantID, pruneErr))
			}
			if pruned > 0 {
				s.logger.Info("server_registry_outbox_pruned", "tenant_id", tenantID, "rows", pruned, "retention", s.outboxRetention.String())
			}
			if err := s.outbox.CompactOutboxPruneTenant(ctx, tenantID); err != nil && !errors.Is(err, context.Canceled) {
				s.reportError(fmt.Errorf("serverregistry: compact outbox prune tenant %s: %w", tenantID, err))
			}
		}
		if len(tenants) < limit {
			return nil
		}
	}
	return nil
}

func (s *Sweeper) pruneTenantOutbox(ctx context.Context, tenantID string, cutoff time.Time) (int64, error) {
	var total int64
	for batch := 0; batch < maxOutboxPruneBatchesPerRun; batch++ {
		deleted, err := s.outbox.PruneServerRegistryOutbox(ctx, tenantID, cutoff, s.outboxPruneBatch)
		total += deleted
		if err != nil {
			return total, err
		}
		if deleted < int64(s.outboxPruneBatch) {
			return total, nil
		}
	}
	return total, nil
}

func (s *Sweeper) reportError(err error) {
	if s.onError != nil {
		s.onError(err)
		return
	}
	s.logger.Error("server_registry_sweep_error", "error", err)
}

// EffectiveDemotion is the demotion the heartbeat age already earns an
// aggregate head, whether or not the sweeper has persisted it yet. Read paths
// apply it so the documented freshness windows hold exactly instead of lagging
// by the sweep interval; the sweeper persists the same answer. It only ever
// demotes: it reports due=false for a server without demotable Guard evidence,
// with a fresh heartbeat, or whose persisted state already matches.
func EffectiveDemotion(now time.Time, server Aggregate) (ConnectionState, HealthState, string, bool) {
	if server.LastHeartbeatAt == nil || server.LastHeartbeatAt.IsZero() {
		return "", "", "", false
	}
	// Only Guard-checkpointed rows carry authenticated heartbeat evidence the
	// sweeper is allowed to age out. Legacy projections and freshly fenced
	// generations have no Guard observation to demote.
	if strings.TrimSpace(server.WorkerID) == "" ||
		strings.TrimSpace(server.SourceEpoch) == "" ||
		server.SourceAuthority != AuthorityGuard ||
		strings.TrimSpace(server.SourceID) != strings.TrimSpace(server.WorkerID) {
		return "", "", "", false
	}
	switch LifecycleState(strings.TrimSpace(server.LifecycleState)) {
	case LifecycleDecommissioning, LifecycleDecommissioned:
		return "", "", "", false
	}
	switch ConnectionState(strings.TrimSpace(server.ConnectionState)) {
	case ConnectionConnected, ConnectionDegraded, ConnectionStale:
	default:
		// pending/connecting carry no heartbeat promise; revoked and offline
		// are already terminal observations.
		return "", "", "", false
	}

	observedHostState := ""
	if value, ok := server.Metadata["observed_host_state"].(string); ok {
		observedHostState = value
	}
	connection, health := DeriveObservedState(now, server.LastHeartbeatAt, observedHostState)
	if connection != ConnectionStale && connection != ConnectionOffline {
		return "", "", "", false
	}
	if server.ConnectionState == string(connection) && server.HealthState == string(health) {
		return "", "", "", false
	}
	reason := ReasonHeartbeatStale
	if connection == ConnectionOffline {
		reason = ReasonHeartbeatExpired
	}
	return connection, health, reason, true
}

// DemotionCommand derives the sweeper's write for one aggregate head. It
// returns false when the server carries no demotable Guard evidence, when the
// heartbeat is still fresh, or when the persisted state already matches the
// derived state (change-only: no no-op transitions).
func DemotionCommand(now time.Time, server Aggregate) (Command, bool) {
	connection, health, reason, due := EffectiveDemotion(now, server)
	if !due {
		return Command{}, false
	}
	heartbeatAge := now.Sub(server.LastHeartbeatAt.UTC())
	return Command{
		TenantID:         server.TenantID,
		ServerID:         server.ID,
		ExpectedRevision: server.Revision,
		Generation:       server.Generation,
		Authority:        AuthorityControlPlane,
		Source:           SweeperSource,
		// Control-plane demotion leaves the Guard checkpoint untouched. A
		// binding-change event would zero SourceEpoch/SourceSequence; this
		// write must not look like one, or the next Guard heartbeat is fenced.
		SourceID:   SweeperSource,
		ObservedAt: now,
		Outcome: &outcome.Decision{
			Status: outcome.StatusDegraded, ReasonCode: reason,
			Capability: "homelab.server.connect", ProviderID: strings.TrimSpace(server.ProviderRef), Retryable: true,
			UserGuidance: &outcome.Guidance{
				Title: "The server connection needs attention",
				Body:  "Homelab Runtime has not received a recent authenticated Guard heartbeat. The last verified inventory is retained while the connection recovers.",
				NextSteps: []outcome.Step{{
					ID: "check-guard", Label: "Check that the server and Guard service are online", Kind: "connect",
				}},
			},
		},
		Runtime: Aggregate{
			ConnectionState:      string(connection),
			HealthState:          string(health),
			ConnectionReasonCode: reason,
			HealthReasonCode:     reason,
		},
		Evidence: map[string]any{
			"sweep":                 true,
			"last_heartbeat_at":     server.LastHeartbeatAt.UTC().Format(time.RFC3339Nano),
			"heartbeat_age_seconds": int64(heartbeatAge.Seconds()),
		},
	}, true
}
