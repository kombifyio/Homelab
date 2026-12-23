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
	"github.com/kombifyio/homelab/pkg/controlplane"
	pgkdb "github.com/kombifyio/homelab/pkg/db"
	"github.com/kombifyio/homelab/pkg/guardbinding"
)

// TO-1 (b) and TO-2 of homelab/docs/APPLICATION-MOVE-UNWIND.md (section 15)
// against real Postgres: the reclaim of a move or an unwind withdraws the
// job's queued commands in its own transaction, loses to a Guard poll that
// dispatched one first, and every other job type keeps its single statement.

type reclaimFixture struct {
	database *pgkdb.DB
	store    *controlplane.PostgresStore
	hub      *agentcontrol.Hub
	tenantID string
	stackID  string
	agentID  string
	suffix   string
}

func openReclaimFixture(t *testing.T) reclaimFixture {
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
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	f := reclaimFixture{
		database: database, store: controlplane.NewPostgresStore(database.DB), hub: agentcontrol.NewHub(database.DB),
		tenantID: "reclaim-tenant-" + suffix, stackID: "reclaim-stack-" + suffix, agentID: "reclaim-agent-" + suffix, suffix: suffix,
	}
	f.exec(t, `INSERT INTO stacks (id, tenant_id, name) VALUES ($1, $2, 'reclaim stack')`, f.stackID, f.tenantID)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := database.WithTenant(ctx, f.tenantID, func(tx *sql.Tx) error {
			for _, statement := range []string{
				`DELETE FROM typed_agent_commands WHERE tenant_id = $1`,
				`DELETE FROM jobs WHERE tenant_id = $1`,
				`DELETE FROM stacks WHERE tenant_id = $1`,
			} {
				if _, err := tx.ExecContext(ctx, statement, f.tenantID); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Errorf("clean up tenant %s: %v", f.tenantID, err)
		}
	})
	return f
}

func (f reclaimFixture) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	if err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), statement, args...)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", strings.Fields(statement)[0], err)
	}
}

func (f reclaimFixture) query(t *testing.T, statement string, args []any, dest ...any) {
	t.Helper()
	if err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), statement, args...).Scan(dest...)
	}); err != nil {
		t.Fatalf("%s: %v", strings.Fields(statement)[0], err)
	}
}

// requireUnwindType skips a case for the unwind job type on a schema without
// migration 238, which admits the type (a separate pull request).
func (f reclaimFixture) requireUnwindType(t *testing.T, jobType string) {
	t.Helper()
	if jobType != "workload_relocation_unwind" {
		return
	}
	var admitted bool
	if err := f.database.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = '238_workload_relocation_unwind_type.sql')`).Scan(&admitted); err != nil {
		t.Fatal(err)
	}
	if !admitted {
		t.Skip("migration 238 (the unwind job type) is not applied on this schema")
	}
}

// seedExpiredJob inserts a running job of jobType whose lease expired a
// second ago.
func (f reclaimFixture) seedExpiredJob(t *testing.T, jobID, jobType string) {
	t.Helper()
	f.exec(t, `INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, started_at, execution_owner_id, execution_lease_expires_at)
		VALUES ($1, $2, $3, $4, 'running', jsonb_build_object('agent_id', $5::text), now(), 'owner-reclaim', clock_timestamp() - interval '1 second')`,
		jobID, f.tenantID, f.stackID, jobType, f.agentID)
}

// queueCommand sends a mutating command through the Hub and returns once it is
// queued. The send keeps waiting for its outcome; its result arrives on the
// returned channel.
func (f reclaimFixture) queueCommand(t *testing.T, commandID string) <-chan error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, err := f.hub.SendStackKitCommandForTenant(ctx, f.tenantID, f.agentID, &agentpb.StackKitCommand{
			CommandId:        commandID,
			Operation:        agentpb.StackKitOperation_STACKKIT_OPERATION_GENERATE,
			WorkingDirectory: "/opt/kombify/stacks/reclaim-test",
			Release: &agentpb.StackKitReleasePin{
				Version: "v0.65.4", PlatformOs: "linux", PlatformArch: "amd64",
				ArchiveSha256: strings.Repeat("a", 64), ReleaseIndexSha256: strings.Repeat("b", 64),
			},
		})
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if state, _ := f.command(t, commandID); state == "queued" {
			return done
		}
		select {
		case err := <-done:
			t.Fatalf("send of %s ended before it was queued: %v", commandID, err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("command %s was not queued", commandID)
	return nil
}

func (f reclaimFixture) command(t *testing.T, commandID string) (state, message string) {
	t.Helper()
	err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT state, COALESCE(error, '') FROM typed_agent_commands WHERE tenant_id = $1 AND command_id = $2`, f.tenantID, commandID).Scan(&state, &message)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", ""
	}
	if err != nil {
		t.Fatalf("read command %s: %v", commandID, err)
	}
	return state, message
}

func (f reclaimFixture) jobState(t *testing.T, jobID string) string {
	t.Helper()
	var state string
	f.query(t, `SELECT state FROM jobs WHERE tenant_id = $1 AND id = $2`, []any{f.tenantID, jobID}, &state)
	return state
}

func (f reclaimFixture) reclaim(t *testing.T, jobID, jobType string) error {
	t.Helper()
	_, err := f.store.ReclaimExpiredJobExecution(t.Context(), controlplane.ReclaimExpiredJobExecutionRequest{
		TenantID: f.tenantID, JobID: jobID, StackID: f.stackID, ExpectedOwnerID: "owner-reclaim",
		LeaseExpiredBefore: time.Now().UTC(), Error: "job execution reclaimed in test", ReasonCode: "test_reclaim",
		JobType: jobType,
	})
	return err
}

// pollOffers runs one real bound Guard poll pass and reports whether it
// offered a command. A poll that blocks instead of skipping fails the test.
func (f reclaimFixture) pollOffers(t *testing.T) bool {
	t.Helper()
	type outcome struct {
		found bool
		err   error
	}
	result := make(chan outcome, 1)
	go func() {
		// No deadline: exactly one pass, no long poll.
		_, found, err := f.hub.PollBoundForTenant(context.Background(), agentcontrol.PollOptions{
			TenantID: f.tenantID, AgentID: f.agentID, Capabilities: []string{guardbinding.Capability}, CurrentGeneration: 1,
		})
		result <- outcome{found, err}
	}()
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatalf("guard poll: %v", got.err)
		}
		return got.found
	case <-time.After(10 * time.Second):
		t.Fatal("guard poll blocked")
	}
	return false
}

// TO-1 (b): a queued command of a move or an unwind is withdrawn by the
// reclaim; its sender learns it never ran and no Guard is offered it. A job of
// any other type keeps the single reclaim statement and its queued command.
func TestIntegrationRelocationReclaimWithdrawsQueuedCommands(t *testing.T) {
	f := openReclaimFixture(t)
	for _, jobType := range []string{"workload_relocation", "workload_relocation_unwind"} {
		t.Run(jobType, func(t *testing.T) {
			f.requireUnwindType(t, jobType)
			withdrawsQueuedCommand(t, f, jobType)
		})
	}

	deployID := "reclaim-deploy-" + f.suffix
	f.seedExpiredJob(t, deployID, "deploy")
	f.queueCommand(t, deployID+"-apply")
	if err := f.reclaim(t, deployID, "deploy"); err != nil {
		t.Fatalf("deploy: reclaim: %v", err)
	}
	if got := f.jobState(t, deployID); got != "failed" {
		t.Fatalf("deploy: job state after reclaim = %q, want failed", got)
	}
	if state, _ := f.command(t, deployID+"-apply"); state != "queued" {
		t.Fatalf("deploy: the reclaim of another job type changed its queued command to %q", state)
	}
}

// withdrawsQueuedCommand runs TO-1 (b) for one relocation job type.
func withdrawsQueuedCommand(t *testing.T, f reclaimFixture, jobType string) {
	jobID := "reclaim-" + jobType + "-" + f.suffix
	f.seedExpiredJob(t, jobID, jobType)
	sent := f.queueCommand(t, jobID+"-abort-1")
	if err := f.reclaim(t, jobID, jobType); err != nil {
		t.Fatalf("%s: reclaim: %v", jobType, err)
	}
	if got := f.jobState(t, jobID); got != "failed" {
		t.Fatalf("%s: job state after reclaim = %q, want failed", jobType, got)
	}
	state, message := f.command(t, jobID+"-abort-1")
	if state != "failed" || message != "cancelled_before_dispatch: job execution reclaimed" {
		t.Fatalf("%s: queued command after reclaim = %q %q, want it withdrawn", jobType, state, message)
	}
	select {
	case err := <-sent:
		if !errors.Is(err, agentcontrol.ErrCommandCancelledBeforeDispatch) {
			t.Fatalf("%s: sender of the withdrawn command got %v", jobType, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: sender did not learn the withdrawal", jobType)
	}
	if f.pollOffers(t) {
		t.Fatalf("%s: the guard was offered a command of the reclaimed job", jobType)
	}
}

// TO-2 (a): a Guard poll holds the queued command and dispatches it while the
// reclaim waits; the reclaim then withdraws nothing, sees the dispatched
// mutating command in its fresh statement and refuses, so the job stays
// running. The poll's row lock and dispatch update are made by a transaction
// that performs exactly those two statements, because the Hub's poll cannot be
// paused between them.
func TestIntegrationRelocationReclaimLosesToADispatchingPoll(t *testing.T) {
	f := openReclaimFixture(t)
	for _, jobType := range []string{"workload_relocation", "workload_relocation_unwind"} {
		t.Run(jobType, func(t *testing.T) {
			f.requireUnwindType(t, jobType)
			reclaimLosesToDispatchingPoll(t, f, jobType)
		})
	}
}

// reclaimLosesToDispatchingPoll runs TO-2 (a) for one relocation job type.
func reclaimLosesToDispatchingPoll(t *testing.T, f reclaimFixture, jobType string) {
	jobID := "reclaim-race-" + jobType + "-" + f.suffix
	f.seedExpiredJob(t, jobID, jobType)
	f.queueCommand(t, jobID+"-abort-1")

	poll, err := f.database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = poll.Rollback() }()
	if _, err := poll.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, f.tenantID); err != nil {
		t.Fatal(err)
	}
	var locked string
	if err := poll.QueryRowContext(t.Context(), `
		SELECT command_id FROM typed_agent_commands
		WHERE tenant_id = $1 AND agent_id = $2 AND command_family = 'stackkit' AND state = 'queued' AND expires_at > now()
		ORDER BY created_at FOR UPDATE SKIP LOCKED LIMIT 1`, f.tenantID, f.agentID).Scan(&locked); err != nil || locked != jobID+"-abort-1" {
		t.Fatalf("poll lock = %q, %v", locked, err)
	}

	reclaimed := make(chan error, 1)
	go func() { reclaimed <- f.reclaim(t, jobID, jobType) }()
	select {
	case err := <-reclaimed:
		t.Fatalf("reclaim did not wait for the poll's row lock: %v", err)
	case <-time.After(750 * time.Millisecond):
	}
	if _, err := poll.ExecContext(t.Context(), `
		UPDATE typed_agent_commands SET state = 'dispatched', dispatched_at = now(), last_offered_at = now(),
			authority_expires_at = expires_at, contract_version = $2, mutating = true
		WHERE command_id = $1`, locked, guardbinding.ContractVersion); err != nil {
		t.Fatal(err)
	}
	if err := poll.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-reclaimed:
		if !errors.Is(err, controlplane.ErrConflict) {
			t.Fatalf("reclaim after a dispatch = %v, want ErrConflict", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reclaim did not finish after the poll committed")
	}
	if got := f.jobState(t, jobID); got != "running" {
		t.Fatalf("job state after the refused reclaim = %q, want running", got)
	}
	if state, _ := f.command(t, jobID+"-abort-1"); state != "dispatched" {
		t.Fatalf("command after the refused reclaim = %q, want dispatched", state)
	}
}

// TO-2 (b): while the reclaim holds the queued command (its withdrawal is
// uncommitted), the real Guard poll skips it instead of waiting; once the
// reclaim commits, no poll offers it. The held lock is taken by a transaction
// running the withdrawal statement, because the store's reclaim cannot be
// paused before its commit.
func TestIntegrationGuardPollSkipsACommandTheReclaimHolds(t *testing.T) {
	f := openReclaimFixture(t)
	for _, jobType := range []string{"workload_relocation", "workload_relocation_unwind"} {
		t.Run(jobType, func(t *testing.T) {
			f.requireUnwindType(t, jobType)
			pollSkipsHeldCommand(t, f, jobType)
		})
	}
}

// pollSkipsHeldCommand runs TO-2 (b) for one relocation job type.
func pollSkipsHeldCommand(t *testing.T, f reclaimFixture, jobType string) {
	jobID := "reclaim-skip-" + jobType + "-" + f.suffix
	f.seedExpiredJob(t, jobID, jobType)
	f.queueCommand(t, jobID+"-resume-1")

	holder, err := f.database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, f.tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(t.Context(), `
		UPDATE typed_agent_commands SET state = 'failed', error = 'cancelled_before_dispatch: job execution reclaimed', completed_at = now()
		WHERE tenant_id = $1 AND command_id = $2 AND state = 'queued'`, f.tenantID, jobID+"-resume-1"); err != nil {
		t.Fatal(err)
	}
	if f.pollOffers(t) {
		t.Fatal("the guard was offered a command the reclaim holds")
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}

	if err := f.reclaim(t, jobID, jobType); err != nil {
		t.Fatalf("reclaim: %v", err)
	}
	if f.pollOffers(t) {
		t.Fatal("the guard was offered a command of the reclaimed job")
	}
	if state, _ := f.command(t, jobID+"-resume-1"); state != "failed" {
		t.Fatalf("command after the reclaim = %q, want failed", state)
	}
}

// A reclaim request that does not name the relocation type of its row fails
// closed: the store refuses it instead of terminalizing the move without
// withdrawing its queued commands.
func TestIntegrationRelocationReclaimWithoutItsTypeFailsClosed(t *testing.T) {
	f := openReclaimFixture(t)
	jobID := "reclaim-untyped-" + f.suffix
	f.seedExpiredJob(t, jobID, "workload_relocation")
	f.queueCommand(t, jobID+"-abort-1")
	for _, claimed := range []string{"", "deploy"} {
		if err := f.reclaim(t, jobID, claimed); !errors.Is(err, controlplane.ErrConflict) {
			t.Fatalf("reclaim of a move claimed as %q = %v, want ErrConflict", claimed, err)
		}
		if got := f.jobState(t, jobID); got != "running" {
			t.Fatalf("move after a reclaim claimed as %q = %q, want running", claimed, got)
		}
		if state, _ := f.command(t, jobID+"-abort-1"); state != "queued" {
			t.Fatalf("command after a refused reclaim claimed as %q = %q, want queued", claimed, state)
		}
	}
	if err := f.reclaim(t, jobID, "workload_relocation"); err != nil {
		t.Fatalf("reclaim with its type: %v", err)
	}
	if state, _ := f.command(t, jobID+"-abort-1"); state != "failed" {
		t.Fatalf("command after the typed reclaim = %q, want failed", state)
	}
}
