// Package routes provides health and runtime identity routes.
package routes

import (
	"context"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/ionospooltunnel"
	"github.com/kombifyio/homelab/internal/providercontrol"
	"github.com/kombifyio/homelab/internal/stackkitrelease"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/config"
	"github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/httpx"
)

var fullHealthRevisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// HealthDependencies holds optional dependencies for health checks.
// This allows readiness probes to verify critical services.
type HealthDependencies struct {
	// Edition is the boot-time product lane used for release smoke checks.
	Edition config.Edition
	// DeploymentMode is the derived legacy deployment mode.
	DeploymentMode config.DeploymentMode
	// GRPCRunning is a function that returns true if gRPC server is running
	GRPCRunning func() bool
	// DB is the control-plane Postgres connection. When set, readiness and
	// startup probes report Postgres connectivity, schema version, and applied
	// migration count (PocketBase retirement: Postgres is the source of truth).
	DB             *db.DB
	ExecutionScope func() map[string]string
	// BackupOwner names the process that owns scheduled backups, so a
	// declared in-process Stable mode is visible, never silent.
	BackupOwner string
	// ServiceIdentity is set when a hosted process lacks the key it signs calls
	// to other kombify services with. Like the two below it is reported and
	// never fails readiness: everything else still works.
	ServiceIdentity *ServiceIdentityStatus
	IONOSSharedPool func() ionospooltunnel.Status
	FlyMachines     func() providercontrol.FlyMachinesStatus
}

// ServiceIdentityStatus names the setting the process needs to sign its calls.
type ServiceIdentityStatus struct {
	State          string `json:"state"`
	MissingSetting string `json:"missing_setting"`
}

// dbHealthStatus captures control-plane Postgres connectivity and schema state.
type dbHealthStatus struct {
	Connected         bool          `json:"connected"`
	Backend           string        `json:"backend,omitempty"`
	SchemaVersion     string        `json:"schema_version,omitempty"`
	MigrationsApplied int           `json:"migrations_applied"`
	Pool              *dbPoolStatus `json:"pool,omitempty"`
	Error             string        `json:"error,omitempty"`
}

// dbPoolStatus shows how busy the shared pool is. A saturated pool is load,
// not an outage: it is reported here and never fails readiness by itself.
type dbPoolStatus struct {
	MaxOpen        int   `json:"max_open"`
	Open           int   `json:"open"`
	InUse          int   `json:"in_use"`
	Idle           int   `json:"idle"`
	WaitCount      int64 `json:"wait_count"`
	WaitDurationMS int64 `json:"wait_duration_ms"`
}

// probeWorkLimit bounds database work a health request started on the probe
// connection. The request still answers within its own 1-2 s budget, fail
// closed, but does not cancel that work: a canceled pgx dial is lost and a
// canceled pgx query closes the connection, so where opening a connection
// costs about the budget, every request started cold and the probe never
// answered although the database did. Unfinished work completes in the
// background and leaves the connection open for the next request.
const probeWorkLimit = 15 * time.Second

// probeWorkSlots caps concurrent probe work; the probe holds one connection,
// so more queued work would only wait. A request finding every slot taken
// fails closed at once.
var probeWorkSlots = make(chan struct{}, 4)

const probeBusy = "database probe busy"

// startProbeWork runs work under probeWorkLimit, independent of the request.
// The returned channel closes when work returns; ok is false when no slot is free.
func startProbeWork(work func(context.Context)) (done <-chan struct{}, ok bool) {
	select {
	case probeWorkSlots <- struct{}{}:
	default:
		return nil, false
	}
	finished := make(chan struct{})
	go func() {
		defer func() { <-probeWorkSlots }()
		defer close(finished)
		ctx, cancel := context.WithTimeout(context.Background(), probeWorkLimit)
		defer cancel()
		work(ctx)
	}()
	return finished, true
}

// controlPlaneDBHealth pings the control-plane Postgres database and reads the
// latest applied schema migration version + count from schema_migrations. It
// runs on the database's dedicated probe connection, so it answers whether the
// database is reachable even while every pooled connection is busy. It answers
// with what its own probe work reached within 2 s.
func controlPlaneDBHealth(database *db.DB) dbHealthStatus {
	status := dbHealthStatus{}
	if database == nil || database.DB == nil {
		status.Error = "control-plane database not configured"
		return status
	}
	status.Backend = string(database.Backend())
	stats := database.Stats()
	status.Pool = &dbPoolStatus{
		MaxOpen: stats.MaxOpenConnections, Open: stats.OpenConnections, InUse: stats.InUse, Idle: stats.Idle,
		WaitCount: stats.WaitCount, WaitDurationMS: stats.WaitDuration.Milliseconds(),
	}

	var mu sync.Mutex
	reached := status
	done, ok := startProbeWork(func(ctx context.Context) {
		probe := database.Probe()
		if err := probe.PingContext(ctx); err != nil {
			mu.Lock()
			reached.Error = err.Error()
			mu.Unlock()
			return
		}
		mu.Lock()
		reached.Connected = true
		mu.Unlock()

		// schema_migrations is created/populated by pkg/db.(*DB).Migrate. version is a
		// TEXT primary key (the migration filename); the lexically greatest value is
		// the latest applied migration. Count and latest come from one statement, so
		// both describe the same ledger snapshot and cost one query of the budget.
		var count int
		var latest string
		err := probe.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(MAX(version), '') FROM schema_migrations").Scan(&count, &latest)
		mu.Lock()
		defer mu.Unlock()
		if err != nil {
			reached.Error = err.Error()
			return
		}
		reached.MigrationsApplied = count
		reached.SchemaVersion = latest
	})
	if !ok {
		status.Error = probeBusy
		return status
	}

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	finished := true
	select {
	case <-done:
	case <-timer.C:
		finished = false
	}
	mu.Lock()
	defer mu.Unlock()
	result := reached
	if !finished && result.Error == "" {
		result.Error = context.DeadlineExceeded.Error()
	}
	return result
}

// schemaHealth reports this binary's schema floor, its newest embedded
// migration and the newest applied ledger row. The post-activation contract
// step reads embedded_max from every live revision (D-2026-10-27-06).
func schemaHealth(deps *HealthDependencies) db.SchemaState {
	state := db.EmbeddedSchemaState()
	if deps == nil || deps.DB == nil || deps.DB.DB == nil {
		return state
	}
	type ledger struct {
		applied int
		err     error
	}
	read := make(chan ledger, 1)
	_, ok := startProbeWork(func(ctx context.Context) {
		applied, err := db.AppliedSchemaMax(ctx, deps.DB.Probe())
		read <- ledger{applied, err}
	})
	if !ok {
		return state
	}
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case got := <-read:
		if got.err == nil {
			state.AppliedMax = &got.applied
		}
	case <-timer.C:
	}
	return state
}

// RegisterHealthRoutesWithDeps adds health endpoints with dependency checks.
// This is the preferred method for production deployments with Kubernetes.
func RegisterHealthRoutesWithDeps(r *httpx.Router, version string, buildRevision string, startTime time.Time, deps *HealthDependencies) {
	// Main health endpoint (backwards compatible)
	r.GET("/api/v1/health", func(e *httpx.Event) error {
		now := time.Now().UTC().Format(time.RFC3339)
		edition, mode := runtimeIdentityFields(deps)
		payload := map[string]any{
			"status":          "healthy",
			"version":         version,
			"service":         "kombify-homelab",
			"timestamp":       now,
			"time":            now, // backwards compat
			"edition":         string(edition),
			"deployment_mode": string(mode),
			"release_channel": db.ReleaseChannel(),
		}
		if revision := normalizedBuildRevision(buildRevision); revision != "" {
			payload["revision"] = revision
		}
		payload["schema"] = schemaHealth(deps)
		if deps != nil && deps.ServiceIdentity != nil {
			payload["service_identity"] = deps.ServiceIdentity
		}
		if deps != nil && deps.IONOSSharedPool != nil {
			payload["ionos_shared_pool"] = deps.IONOSSharedPool()
		}
		if deps != nil && deps.FlyMachines != nil {
			payload["fly_machines"] = deps.FlyMachines()
		}
		if deps != nil && deps.BackupOwner != "" {
			payload["backup_owner"] = deps.BackupOwner
		}
		if deps != nil && deps.ExecutionScope != nil {
			if scope := deps.ExecutionScope(); scope != nil {
				payload["execution_scope"] = scope
			}
		}
		// The StackKits release this image executes, read from the catalog
		// asset the image verified at build. The StackKits release train
		// reads it back to prove a repin is live, not only merged.
		if catalog, configured, err := stackkitrelease.UseCaseCatalogFromEnv(); configured && err == nil && catalog.Release.Tag != "" {
			payload["stackkits_release"] = catalog.Release.Tag
		}
		return httpx.Success(e, http.StatusOK, payload)
	})

	// Kubernetes Liveness Probe: GET /api/v1/health/live
	// Returns 200 if the process is running. Fast, simple check.
	// Does NOT check database or other dependencies.
	r.GET("/api/v1/health/live", func(e *httpx.Event) error {
		return httpx.Success(e, http.StatusOK, map[string]string{"status": "alive"})
	})

	// Kubernetes Readiness Probe: GET /api/v1/health/ready
	// Returns 200 if the service can handle requests.
	// Checks database connectivity and critical dependencies.
	r.GET("/api/v1/health/ready", func(e *httpx.Event) error {
		checks := make(map[string]bool)

		// Control-plane Postgres connectivity is the authoritative readiness gate
		// (PocketBase retirement). Report schema version + migration status too.
		var database *db.DB
		if deps != nil {
			database = deps.DB
		}
		dbStatus := controlPlaneDBHealth(database)
		checks["database"] = dbStatus.Connected

		// Check gRPC only when the deployment configured that listener as a
		// critical dependency. SaaS may deliberately use the HTTPS Guard path.
		if deps != nil && deps.GRPCRunning != nil {
			checks["grpc"] = deps.GRPCRunning()
		}

		var poolStatus *ionospooltunnel.Status
		if deps != nil && deps.IONOSSharedPool != nil {
			status := deps.IONOSSharedPool()
			poolStatus = &status
		}

		var flyStatus *providercontrol.FlyMachinesStatus
		if deps != nil && deps.FlyMachines != nil {
			status := deps.FlyMachines()
			flyStatus = &status
		}

		// Determine overall readiness
		allReady := true
		for _, ready := range checks {
			if !ready {
				allReady = false
				break
			}
		}

		status := "ready"
		statusCode := http.StatusOK
		if !allReady {
			status = "not_ready"
			statusCode = http.StatusServiceUnavailable
		}

		payload := map[string]any{
			"status": status,
			"checks": checks,
		}
		payload["database_detail"] = dbStatus
		if deps != nil && deps.ServiceIdentity != nil {
			payload["service_identity"] = deps.ServiceIdentity
		}
		if poolStatus != nil {
			payload["ionos_shared_pool"] = poolStatus
		}
		if flyStatus != nil {
			payload["fly_machines"] = flyStatus
		}
		return httpx.Success(e, statusCode, payload)
	})

	// Kubernetes Startup Probe: GET /api/v1/health/startup
	// Returns 200 if the service has finished initializing.
	// Use this for slow-starting containers to avoid premature restarts.
	r.GET("/api/v1/health/startup", func(e *httpx.Event) error {
		var database *db.DB
		if deps != nil {
			database = deps.DB
		}
		dbStatus := controlPlaneDBHealth(database)
		if !dbStatus.Connected {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Service still starting", map[string]any{"database": dbStatus})
		}
		return httpx.Success(e, http.StatusOK, map[string]any{"status": "started", "database": dbStatus})
	})
}

// RegisterInfoRoutes adds the /api/v1/info endpoint. environment is the
// runtime posture (development, staging, production, local).
func RegisterInfoRoutes(r *httpx.Router, database *db.DB, version string, buildRevision string, startTime time.Time, edition config.Edition, mode config.DeploymentMode, environment string) {
	r.GET("/api/v1/info", func(e *httpx.Event) error {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		edition, mode := normalizeRuntimeIdentity(edition, mode)

		payload := map[string]any{
			"service":          "homelab",
			"version":          version,
			"go_version":       runtime.Version(),
			"uptime_secs":      time.Since(startTime).Seconds(),
			"memory_mb":        m.Alloc / 1024 / 1024,
			"goroutines":       runtime.NumGoroutine(),
			"database_backend": databaseBackend(database),
			"edition":          string(edition),
			"deployment_mode":  string(mode),
			"environment":      environment,
		}
		if revision := normalizedBuildRevision(buildRevision); revision != "" {
			payload["revision"] = revision
		}
		return httpx.Success(e, http.StatusOK, payload)
	})
}

func databaseBackend(database *db.DB) string {
	if database == nil || database.DB == nil {
		return "unconfigured"
	}
	return string(database.Backend())
}

func runtimeIdentityFields(deps *HealthDependencies) (config.Edition, config.DeploymentMode) {
	if deps == nil {
		return normalizeRuntimeIdentity("", "")
	}
	return normalizeRuntimeIdentity(deps.Edition, deps.DeploymentMode)
}

func normalizeRuntimeIdentity(edition config.Edition, mode config.DeploymentMode) (config.Edition, config.DeploymentMode) {
	if edition.IsValid() {
		return edition, edition.DeploymentMode()
	}
	if mode.IsSaaS() {
		return config.EditionSaaSStandalone, config.ModeSaaS
	}
	return config.EditionSelfHostOSS, config.ModeSelfHosted
}

func normalizedBuildRevision(buildRevision string) string {
	revision := strings.ToLower(strings.TrimSpace(buildRevision))
	if fullHealthRevisionPattern.MatchString(revision) {
		return revision
	}
	return ""
}
