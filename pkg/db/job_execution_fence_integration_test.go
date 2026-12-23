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

// The execution fence of homelab/docs/APPLICATION-MOVE-UNWIND.md section 6
// against real Postgres: a fenced send enqueues only while its job runs under
// the fence's owner with an unexpired lease, and an unfenced send runs the
// Hub's existing statements, never touching the jobs table.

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

func TestIntegrationExecutionFenceUnfencedSendKeepsExistingStatements(t *testing.T) {
	database := openFenceTestDB(t)
	hub := agentcontrol.NewHub(database.DB)
	suffix := uuid.NewString()
	tenantID, agentID := "fence-tenant-"+suffix, "fence-agent-"+suffix
	cleanupFenceTenant(t, database, tenantID)

	// No job row exists for this id: a fence statement would refuse the send.
	missingJob := "fence-missing-" + suffix
	if err := sendUntilQueued(t, t.Context(), database, hub, tenantID, agentID, missingJob+"-validate"); !errors.Is(err, context.Canceled) {
		t.Fatalf("unfenced send without a job row = %v, want it queued and then cancelled", err)
	}
	if got := commandState(t, database, tenantID, missingJob+"-validate"); got != "failed" {
		t.Fatalf("withdrawn unfenced command state = %q, want failed", got)
	}

	// A job row locked by another transaction does not delay an unfenced send:
	// it takes no lock on jobs.
	lockedJob := "fence-locked-" + suffix
	seedRunningJob(t, database, tenantID, lockedJob, "owner-a", time.Minute)
	holder, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(t.Context(), `SELECT 1 FROM jobs WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, tenantID, lockedJob); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := sendUntilQueued(t, ctx, database, hub, tenantID, agentID, lockedJob+"-validate"); !errors.Is(err, context.Canceled) {
		t.Fatalf("unfenced send beside a locked job row = %v, want it queued without waiting", err)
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

// TO-1 (a), the half that needs only the fence: a fenced send that meets a
// concurrent writer of its job row waits for it, re-reads the committed row
// and refuses once the job no longer runs. A reclaim itself never makes the
// send wait: it only takes rows whose lease has expired, which the fence
// never matches (both compare with clock_timestamp()).
func TestIntegrationExecutionFenceWaitsForAConcurrentWriterAndRefusesAfterIt(t *testing.T) {
	database := openFenceTestDB(t)
	hub := agentcontrol.NewHub(database.DB)
	suffix := uuid.NewString()
	tenantID, agentID := "fence-tenant-"+suffix, "fence-agent-"+suffix
	jobID := "fence-job-" + suffix
	seedRunningJob(t, database, tenantID, jobID, "owner-a", time.Minute)

	writer, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback() }()
	if _, err := writer.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ExecContext(t.Context(), `
		UPDATE jobs SET state = 'failed', completed_at = now(), execution_owner_id = NULL, execution_lease_expires_at = NULL
		WHERE tenant_id = $1 AND id = $2
	`, tenantID, jobID); err != nil {
		t.Fatal(err)
	}

	sendCtx, cancelSend := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelSend()
	ctx := agentcontrol.WithExecutionFence(sendCtx, agentcontrol.ExecutionFence{TenantID: tenantID, JobID: jobID, OwnerID: "owner-a"})
	done := make(chan error, 1)
	go func() {
		_, sendErr := hub.SendStackKitCommandForTenant(ctx, tenantID, agentID, fenceTestCommand(jobID+"-validate"))
		done <- sendErr
	}()
	select {
	case sendErr := <-done:
		t.Fatalf("fenced send did not wait for the row writer: %v", sendErr)
	case <-time.After(750 * time.Millisecond):
	}
	if err := writer.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case sendErr := <-done:
		requireFenced(t, sendErr)
	case <-time.After(10 * time.Second):
		t.Fatal("fenced send did not finish after the writer committed")
	}
	if got := commandState(t, database, tenantID, jobID+"-validate"); got != "" {
		t.Fatalf("fenced send after the job ended left command row %q", got)
	}
}

// TO-1 (a), the renewal half: a fenced send that meets a lease renewal of its
// own execution waits for it, re-reads the renewed row and is admitted.
func TestIntegrationExecutionFenceWaitsForALeaseRenewalAndAdmitsAfterIt(t *testing.T) {
	database := openFenceTestDB(t)
	hub := agentcontrol.NewHub(database.DB)
	suffix := uuid.NewString()
	tenantID, agentID := "fence-tenant-"+suffix, "fence-agent-"+suffix
	jobID := "fence-job-" + suffix
	seedRunningJob(t, database, tenantID, jobID, "owner-a", time.Minute)

	renewal, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = renewal.Rollback() }()
	if _, err := renewal.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := renewal.ExecContext(t.Context(), `
		UPDATE jobs SET execution_lease_expires_at = clock_timestamp() + interval '2 minutes', updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND execution_owner_id = 'owner-a'
	`, tenantID, jobID); err != nil {
		t.Fatal(err)
	}

	sendCtx, cancelSend := context.WithCancel(t.Context())
	defer cancelSend()
	ctx := agentcontrol.WithExecutionFence(sendCtx, agentcontrol.ExecutionFence{TenantID: tenantID, JobID: jobID, OwnerID: "owner-a"})
	commandID := jobID + "-validate"
	done := make(chan error, 1)
	go func() {
		_, sendErr := hub.SendStackKitCommandForTenant(ctx, tenantID, agentID, fenceTestCommand(commandID))
		done <- sendErr
	}()
	select {
	case sendErr := <-done:
		t.Fatalf("fenced send did not wait for the lease renewal: %v", sendErr)
	case <-time.After(750 * time.Millisecond):
	}
	if got := commandState(t, database, tenantID, commandID); got != "" {
		t.Fatalf("fenced send enqueued before the renewal committed: %q", got)
	}
	if err := renewal.Commit(); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(10 * time.Second)
	for commandState(t, database, tenantID, commandID) != "queued" {
		select {
		case sendErr := <-done:
			t.Fatalf("fenced send after the renewal ended without enqueueing: %v", sendErr)
		case <-deadline:
			t.Fatal("fenced send after the renewal was not queued")
		case <-time.After(50 * time.Millisecond):
		}
	}
	cancelSend()
	if sendErr := <-done; !errors.Is(sendErr, context.Canceled) {
		t.Fatalf("admitted send ended with %v, want it queued and then cancelled", sendErr)
	}
}

// A fenced command never carries automatic-policy authority: the fence would
// lock jobs before the update breaker and claim tables, the reverse of the
// automatic reclaim's order.
func TestIntegrationExecutionFenceRefusesAnAutomaticPolicyCommand(t *testing.T) {
	database := openFenceTestDB(t)
	hub := agentcontrol.NewHub(database.DB)
	suffix := uuid.NewString()
	tenantID, agentID := "fence-tenant-"+suffix, "fence-agent-"+suffix
	jobID := "fence-job-" + suffix
	seedRunningJob(t, database, tenantID, jobID, "owner-a", time.Minute)
	command := fenceTestCommand(jobID + "-automatic")
	command.AutomaticPolicyAuthorized = true
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = agentcontrol.WithExecutionFence(ctx, agentcontrol.ExecutionFence{TenantID: tenantID, JobID: jobID, OwnerID: "owner-a"})
	_, err := hub.SendStackKitCommandForTenant(ctx, tenantID, agentID, command)
	if !errors.Is(err, agentcontrol.ErrExecutionFenceUnavailable) || !errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
		t.Fatalf("fenced automatic-policy send = %v, want ErrExecutionFenceUnavailable", err)
	}
	if got := commandState(t, database, tenantID, jobID+"-automatic"); got != "" {
		t.Fatalf("refused automatic-policy send left command row %q", got)
	}
}

type staticFenceChecker struct{ err error }

func (c staticFenceChecker) CheckExecutionFence(context.Context, agentcontrol.ExecutionFence) error {
	return c.err
}

// The Hub without a durable store validates a fence exactly as the durable
// path does (complete, same tenant as the send) and then asks its checker,
// failing closed without one. It needs no database.
func TestExecutionFenceMemoryHubValidatesLikeTheDurablePath(t *testing.T) {
	fenced := func(fence agentcontrol.ExecutionFence) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		t.Cleanup(cancel)
		return agentcontrol.WithExecutionFence(ctx, fence)
	}
	holding := agentcontrol.ExecutionFence{TenantID: "tenant-a", JobID: "job-a", OwnerID: "owner-a"}

	hub := agentcontrol.NewHub()
	if _, err := hub.SendStackKitCommandForTenant(fenced(holding), "tenant-a", "agent-a", fenceTestCommand("job-a-unchecked")); !errors.Is(err, agentcontrol.ErrExecutionFenceUnavailable) {
		t.Fatalf("memory send without a fence checker = %v, want ErrExecutionFenceUnavailable", err)
	}

	hub.SetExecutionFenceChecker(staticFenceChecker{})
	refusals := map[string]struct {
		fence  agentcontrol.ExecutionFence
		tenant string
	}{
		"foreign-tenant": {holding, "tenant-b"},
		"no-tenant":      {holding, ""},
		"no-owner":       {agentcontrol.ExecutionFence{TenantID: "tenant-a", JobID: "job-a"}, "tenant-a"},
		"no-job":         {agentcontrol.ExecutionFence{TenantID: "tenant-a", OwnerID: "owner-a"}, "tenant-a"},
	}
	for name, refusal := range refusals {
		_, err := hub.SendStackKitCommandForTenant(fenced(refusal.fence), refusal.tenant, "agent-a", fenceTestCommand("job-a-"+name))
		requireFenced(t, err)
	}
	if _, err := hub.SendStackKitCommand(fenced(holding), "agent-a", fenceTestCommand("job-a-untenanted")); !errors.Is(err, agentcontrol.ErrExecutionFenced) {
		t.Fatalf("memory send without a tenant = %v, want ErrExecutionFenced", err)
	}

	hub.SetExecutionFenceChecker(staticFenceChecker{err: errors.New("job lost its execution")})
	_, err := hub.SendStackKitCommandForTenant(fenced(holding), "tenant-a", "agent-a", fenceTestCommand("job-a-lost"))
	requireFenced(t, err)

	// An admitted send waits for its outcome until its deadline.
	hub.SetExecutionFenceChecker(staticFenceChecker{})
	if _, err := hub.SendStackKitCommandForTenant(fenced(holding), "tenant-a", "agent-a", fenceTestCommand("job-a-admitted")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("admitted memory send = %v, want it pending until its deadline", err)
	}
}
