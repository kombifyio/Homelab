package db_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/pkg/agentcontrol"
	"github.com/kombifyio/homelab/pkg/api/agentpb"
	pgkdb "github.com/kombifyio/homelab/pkg/db"
)

func openFenceTestDB(t *testing.T) *pgkdb.DB {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("HOMELAB_TEST_POSTGRES_URL"))
	if dsn == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set; skipping Postgres integration test")
	}
	database, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: dsn, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return database
}

func fenceTestCommand(id string) *agentpb.StackKitCommand {
	return &agentpb.StackKitCommand{
		CommandId:        id,
		Operation:        agentpb.StackKitOperation_STACKKIT_OPERATION_VALIDATE,
		WorkingDirectory: "/opt/kombify/stacks/fence-test",
		Release: &agentpb.StackKitReleasePin{
			Version: "v0.65.4", PlatformOs: "linux", PlatformArch: "amd64",
			ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64),
		},
	}
}

// seedRunningJob inserts a running job held by owner with a lease of ttl
// from the database clock (negative: already expired).
func seedRunningJob(t *testing.T, database *pgkdb.DB, tenantID, jobID, owner string, ttl time.Duration) {
	t.Helper()
	if err := database.WithTenant(t.Context(), tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO jobs (id, tenant_id, type, state, started_at, execution_owner_id, execution_lease_expires_at)
			VALUES ($1, $2, 'deploy', 'running', now(), $3, clock_timestamp() + make_interval(secs => $4))
		`, jobID, tenantID, owner, ttl.Seconds())
		return err
	}); err != nil {
		t.Fatalf("seed running job: %v", err)
	}
	cleanupFenceTenant(t, database, tenantID)
}

// cleanupFenceTenant removes the tenant's synthetic jobs and commands once the
// test ends, so the shared test database keeps no running rows.
func cleanupFenceTenant(t *testing.T, database *pgkdb.DB, tenantID string) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := database.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM typed_agent_commands WHERE tenant_id = $1`, tenantID); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE tenant_id = $1`, tenantID)
			return err
		}); err != nil {
			t.Errorf("clean up tenant %s: %v", tenantID, err)
		}
	})
}

func commandState(t *testing.T, database *pgkdb.DB, tenantID, commandID string) string {
	t.Helper()
	var state string
	err := database.WithTenant(t.Context(), tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT state FROM typed_agent_commands WHERE tenant_id = $1 AND command_id = $2`, tenantID, commandID).Scan(&state)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ""
	}
	if err != nil {
		t.Fatalf("read command %s: %v", commandID, err)
	}
	return state
}

// sendUntilQueued starts a send, waits until its row is queued, then cancels
// it (the Hub withdraws the queued row). It returns the send's error.
func sendUntilQueued(t *testing.T, ctx context.Context, database *pgkdb.DB, hub *agentcontrol.Hub, tenantID, agentID, commandID string) error {
	t.Helper()
	sendCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := hub.SendStackKitCommandForTenant(sendCtx, tenantID, agentID, fenceTestCommand(commandID))
		done <- err
	}()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case err := <-done:
			return err
		case <-deadline:
			t.Fatalf("command %s was neither queued nor refused", commandID)
		case <-time.After(50 * time.Millisecond):
		}
		if commandState(t, database, tenantID, commandID) == "queued" {
			cancel()
			return <-done
		}
	}
}

func requireFenced(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, agentcontrol.ErrExecutionFenced) || !errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
		t.Fatalf("send error = %v, want ErrExecutionFenced and ErrCommandCancelledBeforeDispatch", err)
	}
}

func TestIntegrationExecutionFenceAdmitsOnlyTheHoldingExecution(t *testing.T) {
	database := openFenceTestDB(t)
	hub := agentcontrol.NewHub(database.DB)
	suffix := uuid.NewString()
	tenantID, agentID := "fence-tenant-"+suffix, "fence-agent-"+suffix
	jobID := "fence-job-" + suffix
	seedRunningJob(t, database, tenantID, jobID, "owner-a", time.Minute)

	// A send that is not refused waits for its outcome; the deadline turns a
	// missing refusal into a fast failure.
	fenced := func(fence agentcontrol.ExecutionFence) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		return agentcontrol.WithExecutionFence(ctx, fence)
	}
	holding := agentcontrol.ExecutionFence{TenantID: tenantID, JobID: jobID, OwnerID: "owner-a"}
	if err := sendUntilQueued(t, fenced(holding), database, hub, tenantID, agentID, jobID+"-admitted"); !errors.Is(err, context.Canceled) {
		t.Fatalf("fenced send of the holding execution = %v, want it queued", err)
	}

	refusals := map[string]agentcontrol.ExecutionFence{
		"foreign-owner":  {TenantID: tenantID, JobID: jobID, OwnerID: "owner-b"},
		"foreign-tenant": {TenantID: "fence-other-" + suffix, JobID: jobID, OwnerID: "owner-a"},
		"unknown-job":    {TenantID: tenantID, JobID: "fence-none-" + suffix, OwnerID: "owner-a"},
		"no-owner":       {TenantID: tenantID, JobID: jobID},
	}
	for name, fence := range refusals {
		commandID := jobID + "-" + name
		_, err := hub.SendStackKitCommandForTenant(fenced(fence), tenantID, agentID, fenceTestCommand(commandID))
		requireFenced(t, err)
		if got := commandState(t, database, tenantID, commandID); got != "" {
			t.Fatalf("%s: refused send left command row %q", name, got)
		}
	}

	expiredJob := "fence-expired-" + suffix
	seedRunningJob(t, database, tenantID, expiredJob, "owner-a", -time.Second)
	_, err := hub.SendStackKitCommandForTenant(fenced(agentcontrol.ExecutionFence{TenantID: tenantID, JobID: expiredJob, OwnerID: "owner-a"}),
		tenantID, agentID, fenceTestCommand(expiredJob+"-validate"))
	requireFenced(t, err)
	if got := commandState(t, database, tenantID, expiredJob+"-validate"); got != "" {
		t.Fatalf("send with an expired lease left command row %q", got)
	}
}
