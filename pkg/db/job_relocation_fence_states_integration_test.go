package db_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kombifyio/homelab/pkg/controlplane"
	pgkdb "github.com/kombifyio/homelab/pkg/db"
)

// TO-3 of homelab/docs/APPLICATION-MOVE-UNWIND.md (section 15): migrations
// 238 and 240 and their manifest entries, the backup worker's preserved privileges, the fenced
// outcome states and a running unwind job fencing both nodes of a move at
// every fence site, and the execution fence's FOR SHARE under tenant row
// security as the application login.

var relocationFenceStates = []string{
	"transferring", "destination_verification_required", "transfer_receipt_incomplete",
	"source_resume_required", "destination_activated_unconfirmed",
}

// source_resume_required joined the fence with the owner's unwind action
// (migration 240, design section 16).
var unfencedRelocationStates = []string{"exporting", "aborted"}

type relocationFenceFixture struct {
	database               *pgkdb.DB
	store                  *controlplane.PostgresStore
	tenantID               string
	sourceStack, destStack string
	sourceAgent, destAgent string
	suffix                 string
}

func openRelocationFenceFixture(t *testing.T) relocationFenceFixture {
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
	f := relocationFenceFixture{
		database: database, store: controlplane.NewPostgresStore(database.DB),
		tenantID:    "unwind-fence-tenant-" + suffix,
		sourceStack: "unwind-src-" + suffix, destStack: "unwind-dst-" + suffix,
		sourceAgent: "unwind-agent-src-" + suffix, destAgent: "unwind-agent-dst-" + suffix,
		suffix: suffix,
	}
	f.exec(t, `INSERT INTO stacks (id, tenant_id, name) VALUES ($1, $2, 'unwind source'), ($3, $2, 'unwind destination')`,
		f.sourceStack, f.tenantID, f.destStack)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := database.WithTenant(ctx, f.tenantID, func(tx *sql.Tx) error {
			for _, statement := range []string{
				`DELETE FROM server_maintenance_jobs WHERE tenant_id = $1`,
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

func (f relocationFenceFixture) exec(t *testing.T, statement string, args ...any) {
	t.Helper()
	if err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), statement, args...)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", strings.Fields(statement)[0], err)
	}
}

func (f relocationFenceFixture) targetsJSON(t *testing.T, agentID string) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"agent_id": agentID,
		"execution_targets": []map[string]string{
			{"stack_id": f.sourceStack, "agent_id": f.sourceAgent},
			{"stack_id": f.destStack, "agent_id": f.destAgent},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// seedMove inserts a terminal move whose outcome holds the given state.
func (f relocationFenceFixture) seedMove(t *testing.T, id, state string) {
	t.Helper()
	f.exec(t, `INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, result_json, completed_at)
		VALUES ($1, $2, $3, 'workload_relocation', 'failed', $4::jsonb, jsonb_build_object('workload_relocation', jsonb_build_object('state', $5::text)), now())`,
		id, f.tenantID, f.sourceStack, f.targetsJSON(t, f.sourceAgent), state)
}

// seedRunningUnwind inserts a running unwind job holding both targets.
func (f relocationFenceFixture) seedRunningUnwind(t *testing.T, id string) {
	t.Helper()
	f.exec(t, `INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, started_at, execution_owner_id, execution_lease_expires_at)
		VALUES ($1, $2, $3, 'workload_relocation_unwind', 'running', $4::jsonb, now(), 'owner-unwind', clock_timestamp() + interval '1 minute')`,
		id, f.tenantID, f.sourceStack, f.targetsJSON(t, f.sourceAgent))
}

func (f relocationFenceFixture) deleteJob(t *testing.T, id string) {
	t.Helper()
	f.exec(t, `DELETE FROM jobs WHERE tenant_id = $1 AND id = $2`, f.tenantID, id)
}

// maintenanceBusy admits a plan-only maintenance job on the agent: the busy
// node check (refuseBusyNodeTx) decides it.
func (f relocationFenceFixture) maintenanceBusy(t *testing.T, agentID, stackID string) bool {
	t.Helper()
	_, err := f.store.AdmitServerMaintenanceJob(t.Context(), controlplane.ServerMaintenanceJob{
		ID: "unwind-maint-" + uuid.NewString(), TenantID: f.tenantID, ServerID: "server-" + agentID,
		AgentID: agentID, StackID: stackID, OwnerSubjectID: "owner-" + f.suffix,
		Action: controlplane.ServerMaintenanceActionPlan, RequestDigest: strings.Repeat("c", 64),
		State: controlplane.ServerMaintenanceStateQueued,
	})
	f.exec(t, `DELETE FROM server_maintenance_jobs WHERE tenant_id = $1`, f.tenantID)
	var busy *controlplane.NodeBusyError
	if errors.As(err, &busy) {
		return true
	}
	if err != nil {
		t.Fatalf("admit maintenance on %s: %v", agentID, err)
	}
	return false
}

// startBusy starts a pending job on the agent: the execution target conflict
// check (refuseExecutionTargetConflictTx) decides it.
func (f relocationFenceFixture) startBusy(t *testing.T, agentID string) bool {
	t.Helper()
	id := "unwind-probe-" + uuid.NewString()
	f.exec(t, `INSERT INTO jobs (id, tenant_id, type, state, payload_json) VALUES ($1, $2, 'deploy', 'pending', jsonb_build_object('agent_id', $3::text))`,
		id, f.tenantID, agentID)
	defer f.deleteJob(t, id)
	_, err := f.store.StartJob(t.Context(), f.tenantID, id, time.Now().UTC())
	if errors.Is(err, controlplane.ErrStackExecutionBusy) {
		return true
	}
	if err != nil {
		t.Fatalf("start probe job on %s: %v", agentID, err)
	}
	return false
}

func TestIntegrationRelocationUnwindMigrationAdmitsOnlyTheNewType(t *testing.T) {
	f := openRelocationFenceFixture(t)
	batch, err := pgkdb.DeliveryForwardBatch()
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"238_workload_relocation_unwind_type.sql", "240_workload_relocation_fence_source_resume.sql"} {
		listed := false
		for _, artifact := range batch {
			listed = listed || artifact.Version == version
		}
		if !listed {
			t.Fatalf("migration %s is missing from the forward manifest", version)
		}
		var applied bool
		if err = f.database.QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, version).Scan(&applied); err != nil || !applied {
			t.Fatalf("migration %s applied = %v, %v", version, applied, err)
		}
	}

	f.exec(t, `INSERT INTO jobs (id, tenant_id, type, state) VALUES ($1, $2, 'workload_relocation_unwind', 'pending')`,
		"unwind-type-"+f.suffix, f.tenantID)
	err = f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		_, insertErr := tx.ExecContext(t.Context(), `INSERT INTO jobs (id, tenant_id, type, state) VALUES ($1, $2, 'workload_relocation_rewind', 'pending')`,
			"unwind-bogus-"+f.suffix, f.tenantID)
		return insertErr
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("an unknown job type was not refused by jobs_type_check: %v", err)
	}
}

func TestIntegrationRelocationFenceStatesHoldBothNodes(t *testing.T) {
	f := openRelocationFenceFixture(t)
	cases := map[string]bool{}
	for _, state := range unfencedRelocationStates {
		cases[state] = false
	}
	for _, state := range relocationFenceStates {
		cases[state] = true
	}
	for state, fences := range cases {
		moveID := "unwind-move-" + state + "-" + f.suffix
		f.seedMove(t, moveID, state)
		for _, node := range []struct{ agent, stack string }{{f.sourceAgent, f.sourceStack}, {f.destAgent, f.destStack}} {
			if got := f.maintenanceBusy(t, node.agent, node.stack); got != fences {
				t.Errorf("%s: maintenance on %s busy = %v, want %v", state, node.agent, got, fences)
			}
			if got := f.startBusy(t, node.agent); got != fences {
				t.Errorf("%s: job start on %s busy = %v, want %v", state, node.agent, got, fences)
			}
		}
		f.deleteJob(t, moveID)
	}

	unwindID := "unwind-running-" + f.suffix
	f.seedRunningUnwind(t, unwindID)
	for _, node := range []struct{ agent, stack string }{{f.sourceAgent, f.sourceStack}, {f.destAgent, f.destStack}} {
		if !f.maintenanceBusy(t, node.agent, node.stack) {
			t.Errorf("running unwind: maintenance on %s was admitted", node.agent)
		}
		if !f.startBusy(t, node.agent) {
			t.Errorf("running unwind: job start on %s was admitted", node.agent)
		}
	}
	f.deleteJob(t, unwindID)
}

// The backup worker reads other jobs only through its definer projection. It
// runs as the worker login, which the guard lane does not carry: set
// HOMELAB_TEST_BACKUP_WORKER_DATABASE_URL to the worker's DSN on the same
// database to run it.
func TestIntegrationRelocationFenceStatesReachTheBackupWorker(t *testing.T) {
	f := openRelocationFenceFixture(t)
	workerDSN := strings.TrimSpace(os.Getenv("HOMELAB_TEST_BACKUP_WORKER_DATABASE_URL"))
	if workerDSN == "" {
		t.Skip("HOMELAB_TEST_BACKUP_WORKER_DATABASE_URL not set; the backup worker projection needs its login")
	}
	worker, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: workerDSN, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Close() }()
	owner, err := pgkdb.ApplicationAuthorityOwner(t.Context(), worker.DB)
	if err != nil {
		t.Fatal(err)
	}
	// Migrations 238 and 240 replaced the projection: the worker keeps exactly
	// its finite privileges, including EXECUTE on it.
	if err = pgkdb.VerifyApplicationPrivileges(t.Context(), worker.DB, pgkdb.ApplicationPrincipal{Role: pgkdb.BackupWorkerRole, AuthorityOwner: owner}, true); err != nil {
		t.Fatalf("backup worker privileges after migration 240: %v", err)
	}

	want := map[string]bool{}
	for _, state := range append(append([]string{}, relocationFenceStates...), unfencedRelocationStates...) {
		id := "unwind-move-" + state + "-" + f.suffix
		f.seedMove(t, id, state)
		want[id] = relocationFenceStateSet()[state]
	}
	// A running unwind job is listed through its job state, with both targets.
	unwindID := "unwind-running-" + f.suffix
	f.seedRunningUnwind(t, unwindID)
	want[unwindID] = true
	got := map[string]bool{}
	err = worker.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		rows, queryErr := tx.QueryContext(t.Context(), `SELECT id, targets_json::text FROM techstack_backup_execution_conflicts($1, $2)`, f.tenantID, "unwind-backup-"+f.suffix)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id, targets string
			if scanErr := rows.Scan(&id, &targets); scanErr != nil {
				return scanErr
			}
			if !strings.Contains(targets, f.destAgent) {
				t.Errorf("projection of %s lacks the destination target: %s", id, targets)
			}
			got[id] = true
		}
		return rows.Err()
	})
	if err != nil {
		t.Fatalf("backup conflict projection: %v", err)
	}
	for id, fences := range want {
		if got[id] != fences {
			t.Errorf("backup projection lists %s = %v, want %v", id, got[id], fences)
		}
	}
}

func relocationFenceStateSet() map[string]bool {
	set := map[string]bool{}
	for _, state := range relocationFenceStates {
		set[state] = true
	}
	return set
}

// The execution fence of PR 2 holds the job row FOR SHARE as the application
// role under tenant row security. The guard lane's login is the migration
// owner, so the case connects as the application login named by
// HOMELAB_TEST_APPLICATION_LOGIN_URL (the variable of the managed inventory
// probe) and skips without it.
func TestIntegrationExecutionFenceRowLockUnderTenantRowSecurity(t *testing.T) {
	f := openRelocationFenceFixture(t)
	appDSN := strings.TrimSpace(os.Getenv("HOMELAB_TEST_APPLICATION_LOGIN_URL"))
	if appDSN == "" {
		t.Skip("HOMELAB_TEST_APPLICATION_LOGIN_URL not set; the row lock is proven as the application login")
	}
	app, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: appDSN, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close() }()
	var login string
	if err = app.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&login); err != nil {
		t.Fatal(err)
	}
	if login != "techstack_application" {
		t.Fatalf("HOMELAB_TEST_APPLICATION_LOGIN_URL logs in as %s, want techstack_application", login)
	}
	owner, err := pgkdb.ApplicationAuthorityOwner(t.Context(), app.DB)
	if err != nil {
		t.Fatal(err)
	}
	if err = pgkdb.VerifyApplicationPrivileges(t.Context(), app.DB, pgkdb.ApplicationPrincipal{Role: login, AuthorityOwner: owner}, true); err != nil {
		t.Fatalf("application login privileges: %v", err)
	}
	jobID := "unwind-fenced-" + f.suffix
	f.seedRunningUnwind(t, jobID)
	lockAs := func(tenantID string) (int, error) {
		held := 0
		lockErr := app.WithTenant(t.Context(), tenantID, func(tx *sql.Tx) error {
			rows, queryErr := tx.QueryContext(t.Context(), `
				SELECT 1 FROM jobs
				WHERE tenant_id = $1 AND id = $2 AND state = 'running'
					AND execution_owner_id = $3 AND execution_lease_expires_at > clock_timestamp()
				FOR SHARE`, f.tenantID, jobID, "owner-unwind")
			if queryErr != nil {
				return queryErr
			}
			defer func() { _ = rows.Close() }()
			for rows.Next() {
				held++
			}
			return rows.Err()
		})
		return held, lockErr
	}
	if held, lockErr := lockAs(f.tenantID); lockErr != nil || held != 1 {
		t.Fatalf("application FOR SHARE in its own tenant = %d rows, %v", held, lockErr)
	}
	if held, lockErr := lockAs("unwind-other-" + f.suffix); lockErr != nil || held != 0 {
		t.Fatalf("application FOR SHARE from another tenant = %d rows, %v", held, lockErr)
	}
}

// TO-4 and TO-5 of the move-unwind design (section 15): the unwind claim
// against a concurrent StartJob and a concurrent claim, the StartJob
// exemption of a terminal move, and the epoch-conditional record update. Both
// sides are the real store code; the waits are ordered through row-lock
// queues, which Postgres grants first come, first served.

func (f relocationFenceFixture) unwindOwner() string { return "owner-" + f.suffix }

// seedUnwindableMove inserts a native move of this design in jobState whose
// outcome is state, with an optional unwind record.
func (f relocationFenceFixture) seedUnwindableMove(t *testing.T, id, jobState, state string, unwind map[string]any) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"tenant_id": f.tenantID, "owner_id": f.unwindOwner(), "agent_id": f.sourceAgent,
		"execution_targets": []map[string]string{{"stack_id": f.sourceStack, "agent_id": f.sourceAgent}, {"stack_id": f.destStack, "agent_id": f.destAgent}},
		"workload_relocation": map[string]any{
			"tenant_id": f.tenantID, "owner_id": f.unwindOwner(), "engine": "native",
			"source":      map[string]string{"stack_id": f.sourceStack, "agent_id": f.sourceAgent},
			"destination": map[string]string{"stack_id": f.destStack, "agent_id": f.destAgent},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	outcome := map[string]any{"state": state, "unwind_protocol": 1, "transport": "direct", "transferring_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}
	if unwind != nil {
		outcome["unwind"] = unwind
	}
	result, _ := json.Marshal(map[string]any{"workload_relocation": outcome})
	f.exec(t, `INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, result_json, completed_at)
		VALUES ($1, $2, $3, 'workload_relocation', $4, $5::jsonb, $6::jsonb, CASE WHEN $4 IN ('failed', 'cancelled') THEN now() END)`,
		id, f.tenantID, f.sourceStack, jobState, string(payload), string(result))
}

// seedPendingUnwind inserts a pending unwind job of move created age ago.
func (f relocationFenceFixture) seedPendingUnwind(t *testing.T, id, moveID string, age time.Duration) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"tenant_id": f.tenantID, "owner_id": f.unwindOwner(), "agent_id": f.sourceAgent, "relocation_job_id": moveID,
		"execution_targets": []map[string]string{{"stack_id": f.sourceStack, "agent_id": f.sourceAgent}, {"stack_id": f.destStack, "agent_id": f.destAgent}},
	})
	f.exec(t, `INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, created_at)
		VALUES ($1, $2, $3, 'workload_relocation_unwind', 'pending', $4::jsonb, now() - make_interval(secs => $5))`,
		id, f.tenantID, f.sourceStack, string(payload), age.Seconds())
}

func (f relocationFenceFixture) claimUnwind(ctx context.Context, moveID string) (*controlplane.RelocationUnwindClaim, error) {
	return f.store.ClaimRelocationUnwind(ctx, controlplane.ClaimRelocationUnwindRequest{
		TenantID: f.tenantID, SourceStackID: f.sourceStack, MoveID: moveID, OwnerID: f.unwindOwner(), Now: time.Now().UTC(),
		AttemptDeadline: func(_ map[string]any, now time.Time) time.Time { return now.Add(30 * time.Minute) },
	})
}

func (f relocationFenceFixture) jobState(t *testing.T, id string) string {
	t.Helper()
	var state string
	if err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT state FROM jobs WHERE tenant_id = $1 AND id = $2`, f.tenantID, id).Scan(&state)
	}); errors.Is(err, sql.ErrNoRows) {
		return ""
	} else if err != nil {
		t.Fatal(err)
	}
	return state
}

func (f relocationFenceFixture) unwindEpoch(t *testing.T, moveID string) (int, string) {
	t.Helper()
	var epoch sql.NullInt64
	var jobID sql.NullString
	if err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT (result_json->'workload_relocation'->'unwind'->>'epoch')::int, result_json->'workload_relocation'->'unwind'->>'job_id'
			FROM jobs WHERE tenant_id = $1 AND id = $2`, f.tenantID, moveID).Scan(&epoch, &jobID)
	}); err != nil {
		t.Fatal(err)
	}
	return int(epoch.Int64), jobID.String
}

// lockJobRow holds one job row FOR UPDATE until release is called.
func (f relocationFenceFixture) lockJobRow(t *testing.T, id string) (release func()) {
	t.Helper()
	holder, err := f.database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, f.tenantID); err != nil {
		t.Fatal(err)
	}
	var held string
	if err := holder.QueryRowContext(t.Context(), `SELECT id FROM jobs WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, f.tenantID, id).Scan(&held); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	release = func() { once.Do(func() { _ = holder.Rollback() }) }
	t.Cleanup(release)
	return release
}

// awaitLockWaiters waits until n sessions of this database wait on a lock.
func (f relocationFenceFixture) awaitLockWaiters(t *testing.T, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := f.database.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fewer than %d sessions waited on a lock", n)
}

func noDeadlock(t *testing.T, err error) {
	t.Helper()
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
		t.Fatalf("deadlock: %v", err)
	}
}

// TO-4: the claim against StartJob of an orphaned pending unwind job, and two
// concurrent claims.
func TestIntegrationRelocationUnwindClaimAgainstStartJob(t *testing.T) {
	type outcome struct {
		job   *controlplane.Job
		claim *controlplane.RelocationUnwindClaim
		err   error
	}
	orphaned := func(t *testing.T, f relocationFenceFixture) (moveID, prevID string) {
		moveID = "unwind-move-" + uuid.NewString()
		prevID = moveID + "-unwind-1"
		f.seedUnwindableMove(t, moveID, "failed", "transferring", map[string]any{"epoch": 1, "job_id": prevID, "state": "stopping_destination"})
		f.seedPendingUnwind(t, prevID, moveID, 2*time.Minute)
		return moveID, prevID
	}
	t.Run("(a) StartJob holds the previous job first", func(t *testing.T) {
		f := openRelocationFenceFixture(t)
		moveID, prevID := orphaned(t, f)
		release := f.lockJobRow(t, prevID)
		started, claimed := make(chan outcome, 1), make(chan outcome, 1)
		go func() {
			job, err := f.store.StartJob(context.Background(), f.tenantID, prevID, time.Now().UTC())
			started <- outcome{job: job, err: err}
		}()
		f.awaitLockWaiters(t, 1)
		go func() {
			claim, err := f.claimUnwind(context.Background(), moveID)
			claimed <- outcome{claim: claim, err: err}
		}()
		f.awaitLockWaiters(t, 2)
		release()
		start, claim := <-started, <-claimed
		noDeadlock(t, start.err)
		noDeadlock(t, claim.err)
		if start.err != nil || start.job.State != "running" {
			t.Fatalf("StartJob = %+v, %v", start.job, start.err)
		}
		if !errors.Is(claim.err, controlplane.ErrUnwindRunning) {
			t.Fatalf("claim = %+v, %v; want ErrUnwindRunning", claim.claim, claim.err)
		}
		if state := f.jobState(t, moveID+"-unwind-2"); state != "" {
			t.Fatalf("a refused claim created %s-unwind-2 (%s)", moveID, state)
		}
		if epoch, jobID := f.unwindEpoch(t, moveID); epoch != 1 || jobID != prevID {
			t.Fatalf("epoch %d job %s after a refused claim", epoch, jobID)
		}
	})
	t.Run("(b) the claim holds the previous job first", func(t *testing.T) {
		f := openRelocationFenceFixture(t)
		moveID, prevID := orphaned(t, f)
		release := f.lockJobRow(t, prevID)
		started, claimed := make(chan outcome, 1), make(chan outcome, 1)
		go func() {
			claim, err := f.claimUnwind(context.Background(), moveID)
			claimed <- outcome{claim: claim, err: err}
		}()
		f.awaitLockWaiters(t, 1)
		go func() {
			job, err := f.store.StartJob(context.Background(), f.tenantID, prevID, time.Now().UTC())
			started <- outcome{job: job, err: err}
		}()
		f.awaitLockWaiters(t, 2)
		release()
		claim, start := <-claimed, <-started
		noDeadlock(t, start.err)
		noDeadlock(t, claim.err)
		if claim.err != nil || claim.claim.Epoch != 2 || claim.claim.UnwindJobID != moveID+"-unwind-2" {
			t.Fatalf("claim = %+v, %v", claim.claim, claim.err)
		}
		if !errors.Is(start.err, controlplane.ErrConflict) {
			t.Fatalf("StartJob of the cancelled job = %+v, %v; want ErrConflict", start.job, start.err)
		}
		if state := f.jobState(t, prevID); state != "cancelled" {
			t.Fatalf("previous job is %s", state)
		}
		if state := f.jobState(t, moveID+"-unwind-2"); state != "pending" {
			t.Fatalf("new unwind job is %q", state)
		}
	})
	t.Run("(c) two concurrent claims", func(t *testing.T) {
		f := openRelocationFenceFixture(t)
		moveID := "unwind-move-" + uuid.NewString()
		f.seedUnwindableMove(t, moveID, "failed", "destination_verification_required", nil)
		release := f.lockJobRow(t, moveID)
		claimed := make(chan outcome, 2)
		for range 2 {
			go func() {
				claim, err := f.claimUnwind(context.Background(), moveID)
				claimed <- outcome{claim: claim, err: err}
			}()
		}
		f.awaitLockWaiters(t, 2)
		release()
		first, second := <-claimed, <-claimed
		noDeadlock(t, first.err)
		noDeadlock(t, second.err)
		wins, running := 0, 0
		for _, result := range []outcome{first, second} {
			switch {
			case result.err == nil && result.claim.Epoch == 1:
				wins++
			case errors.Is(result.err, controlplane.ErrUnwindRunning):
				running++
			default:
				t.Fatalf("claim = %+v, %v", result.claim, result.err)
			}
		}
		if wins != 1 || running != 1 {
			t.Fatalf("%d claims won, %d refused", wins, running)
		}
	})
}

// TO-5 (a): StartJob of an unwind job passes only its own terminal move, and
// still meets every other conflict on both nodes.
func TestIntegrationRelocationUnwindStartJobExemption(t *testing.T) {
	t.Run("move running", func(t *testing.T) {
		f := openRelocationFenceFixture(t)
		moveID := "unwind-move-" + uuid.NewString()
		f.seedUnwindableMove(t, moveID, "running", "transferring", nil)
		f.seedPendingUnwind(t, moveID+"-unwind-1", moveID, 0)
		if _, err := f.store.StartJob(t.Context(), f.tenantID, moveID+"-unwind-1", time.Now().UTC()); !errors.Is(err, controlplane.ErrStackExecutionBusy) {
			t.Fatalf("StartJob while the move runs = %v", err)
		}
	})
	for _, jobState := range []string{"failed", "cancelled"} {
		for _, state := range relocationFenceStates {
			t.Run(fmt.Sprintf("move %s in %s", jobState, state), func(t *testing.T) {
				f := openRelocationFenceFixture(t)
				moveID := "unwind-move-" + uuid.NewString()
				f.seedUnwindableMove(t, moveID, jobState, state, nil)
				f.seedPendingUnwind(t, moveID+"-unwind-1", moveID, 0)
				job, err := f.store.StartJob(t.Context(), f.tenantID, moveID+"-unwind-1", time.Now().UTC())
				if err != nil || job.State != "running" {
					t.Fatalf("StartJob of the unwind = %+v, %v", job, err)
				}
			})
		}
	}
	for _, side := range []string{"source", "destination"} {
		t.Run("unrelated job on the "+side, func(t *testing.T) {
			f := openRelocationFenceFixture(t)
			moveID := "unwind-move-" + uuid.NewString()
			f.seedUnwindableMove(t, moveID, "failed", "transferring", nil)
			f.seedPendingUnwind(t, moveID+"-unwind-1", moveID, 0)
			agent := f.sourceAgent
			if side == "destination" {
				agent = f.destAgent
			}
			f.exec(t, `INSERT INTO jobs (id, tenant_id, type, state, payload_json, started_at, execution_owner_id, execution_lease_expires_at)
				VALUES ($1, $2, 'deploy', 'running', jsonb_build_object('agent_id', $3::text), now(), 'owner-other', clock_timestamp() + interval '1 minute')`,
				"unwind-other-"+uuid.NewString(), f.tenantID, agent)
			if _, err := f.store.StartJob(t.Context(), f.tenantID, moveID+"-unwind-1", time.Now().UTC()); !errors.Is(err, controlplane.ErrStackExecutionBusy) {
				t.Fatalf("StartJob beside a running job on the %s = %v", side, err)
			}
		})
	}
	t.Run("another fencing move on a node", func(t *testing.T) {
		f := openRelocationFenceFixture(t)
		moveID := "unwind-move-" + uuid.NewString()
		f.seedUnwindableMove(t, moveID, "failed", "transferring", nil)
		f.seedMove(t, "unwind-other-move-"+uuid.NewString(), "transferring")
		f.seedPendingUnwind(t, moveID+"-unwind-1", moveID, 0)
		if _, err := f.store.StartJob(t.Context(), f.tenantID, moveID+"-unwind-1", time.Now().UTC()); !errors.Is(err, controlplane.ErrStackExecutionBusy) {
			t.Fatalf("StartJob beside another fencing move = %v", err)
		}
	})
}

// TO-5 (b): an epoch-1 update racing the write that advances the move to
// epoch 2. The stale update waits on the row, re-reads it after the advance
// commits and updates nothing; the epoch-2 update then commits. (An update
// whose epoch already differs from the committed row matches no row and
// never waits.)
func TestIntegrationRelocationUnwindUpdateIsEpochConditional(t *testing.T) {
	f := openRelocationFenceFixture(t)
	moveID := "unwind-move-" + uuid.NewString()
	f.seedUnwindableMove(t, moveID, "failed", "transferring", map[string]any{"epoch": 1, "job_id": moveID + "-unwind-1", "state": "stopping_destination"})
	holder, err := f.database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	if _, err := holder.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, f.tenantID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.ExecContext(t.Context(), `UPDATE jobs SET result_json = jsonb_set(jsonb_set(result_json, '{workload_relocation,unwind,epoch}', '2'),
		'{workload_relocation,unwind,job_id}', to_jsonb($3::text)) WHERE tenant_id = $1 AND id = $2`, f.tenantID, moveID, moveID+"-unwind-2"); err != nil {
		t.Fatal(err)
	}
	stale := make(chan error, 1)
	go func() {
		stale <- f.store.UpdateRelocationUnwind(context.Background(), f.tenantID, moveID, 1, controlplane.RelocationUnwindExecution{JobID: moveID + "-unwind-1", OwnerID: "owner-unwind"}, map[string]any{
			"state": "aborted", "unwind": map[string]any{"epoch": 1, "job_id": moveID + "-unwind-1", "state": "done"}})
	}()
	f.awaitLockWaiters(t, 1)
	if err := holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-stale; !errors.Is(err, controlplane.ErrConflict) {
		noDeadlock(t, err)
		t.Fatalf("epoch 1 update = %v, want ErrConflict", err)
	}
	f.seedRunningUnwind(t, moveID+"-unwind-2")
	if err := f.store.UpdateRelocationUnwind(t.Context(), f.tenantID, moveID, 2, controlplane.RelocationUnwindExecution{JobID: moveID + "-unwind-2", OwnerID: "owner-unwind"}, map[string]any{
		"state": "destination_verification_required", "unwind": map[string]any{"epoch": 2, "job_id": moveID + "-unwind-2", "state": "retryable"}}); err != nil {
		t.Fatalf("epoch 2 update = %v", err)
	}
	if epoch, jobID := f.unwindEpoch(t, moveID); epoch != 2 || jobID != moveID+"-unwind-2" {
		t.Fatalf("epoch %d job %s", epoch, jobID)
	}
	var state string
	if err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT result_json->'workload_relocation'->'unwind'->>'state' FROM jobs WHERE tenant_id = $1 AND id = $2`, f.tenantID, moveID).Scan(&state)
	}); err != nil || state != "retryable" {
		t.Fatalf("unwind state %q, %v", state, err)
	}
	// A running move is never written by an unwind.
	running := "unwind-move-" + uuid.NewString()
	f.seedUnwindableMove(t, running, "running", "transferring", map[string]any{"epoch": 1})
	if err := f.store.UpdateRelocationUnwind(t.Context(), f.tenantID, running, 1, controlplane.RelocationUnwindExecution{JobID: running + "-unwind-1", OwnerID: "owner-unwind"},
		map[string]any{"unwind": map[string]any{"epoch": 1, "state": "done"}}); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("update of a running move = %v", err)
	}
}

// moveOutcomeText reads result.workload_relocation of a move as stored.
func (f relocationFenceFixture) moveOutcomeText(t *testing.T, moveID string) string {
	t.Helper()
	var outcome string
	if err := f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(t.Context(), `SELECT (result_json->'workload_relocation')::text FROM jobs WHERE tenant_id = $1 AND id = $2`, f.tenantID, moveID).Scan(&outcome)
	}); err != nil {
		t.Fatal(err)
	}
	return outcome
}

// reclaimUnwind expires the unwind job's lease and reclaims it as the
// reclaimer does; its process may keep running.
func (f relocationFenceFixture) reclaimUnwind(t *testing.T, id string) {
	t.Helper()
	f.exec(t, `UPDATE jobs SET execution_lease_expires_at = clock_timestamp() - interval '1 second' WHERE tenant_id = $1 AND id = $2`, f.tenantID, id)
	if _, err := f.store.ReclaimExpiredJobExecution(t.Context(), controlplane.ReclaimExpiredJobExecutionRequest{TenantID: f.tenantID, JobID: id, StackID: f.sourceStack,
		ExpectedOwnerID: "owner-unwind", LeaseExpiredBefore: time.Now().UTC().Add(time.Minute), Error: "execution lease expired", ReclaimedAt: time.Now().UTC(),
		ReasonCode: "job_execution_lease_expired", JobType: "workload_relocation_unwind"}); err != nil {
		t.Fatalf("reclaim %s: %v", id, err)
	}
}

// Review of part 5, F1: an unwind job that was reclaimed never changes the
// move row, whatever its process still writes; the next claim finds the move
// as the job's last live write left it, with its command records.
func TestIntegrationReclaimedUnwindJobChangesNoMoveRow(t *testing.T) {
	for _, tc := range []struct {
		name, state, unwindState string
		zombie                   map[string]any
	}{
		{"A: the resume completed", "source_resume_required", "resuming_source",
			map[string]any{"state": "aborted", "unwind": map[string]any{"state": "done"}}},
		{"B: the stop was refused", "transferring", "stopping_destination",
			map[string]any{"state": "destination_activated_unconfirmed", "unwind": map[string]any{"state": "activated", "reason_code": "destination_activated"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := openRelocationFenceFixture(t)
			moveID := "unwind-move-" + uuid.NewString()
			unwindID := moveID + "-unwind-1"
			commands := map[string]any{"abort": map[string]any{"id": unwindID + "-abort-1", "seq": 1, "issued_at": time.Now().UTC().Format(time.RFC3339Nano)}}
			record := map[string]any{"epoch": 1, "job_id": unwindID, "state": tc.unwindState, "commands": commands}
			f.seedUnwindableMove(t, moveID, "failed", tc.state, map[string]any{"epoch": 1, "job_id": unwindID, "state": "stopping_destination"})
			f.seedRunningUnwind(t, unwindID)
			execution := controlplane.RelocationUnwindExecution{JobID: unwindID, OwnerID: "owner-unwind"}
			// While the job holds its execution, its write commits; another
			// owner's does not.
			if err := f.store.UpdateRelocationUnwind(t.Context(), f.tenantID, moveID, 1, execution, map[string]any{"unwind": record}); err != nil {
				t.Fatalf("live write = %v", err)
			}
			if err := f.store.UpdateRelocationUnwind(t.Context(), f.tenantID, moveID, 1, controlplane.RelocationUnwindExecution{JobID: unwindID, OwnerID: "owner-other"},
				map[string]any{"unwind": record}); !errors.Is(err, controlplane.ErrConflict) {
				t.Fatalf("another owner's write = %v", err)
			}
			before := f.moveOutcomeText(t, moveID)
			f.reclaimUnwind(t, unwindID)
			zombie := map[string]any{"state": tc.zombie["state"]}
			ending := map[string]any{"epoch": 1, "job_id": unwindID, "commands": commands}
			for key, value := range tc.zombie["unwind"].(map[string]any) {
				ending[key] = value
			}
			zombie["unwind"] = ending
			if err := f.store.UpdateRelocationUnwind(t.Context(), f.tenantID, moveID, 1, execution, zombie); !errors.Is(err, controlplane.ErrConflict) {
				t.Fatalf("write of the reclaimed job = %v, want ErrConflict", err)
			}
			if after := f.moveOutcomeText(t, moveID); after != before {
				t.Fatalf("the reclaimed job changed the move:\n%s\n%s", before, after)
			}
			// The next attempt claims at once (the reclaimed job is terminal)
			// and finds the live state and the recorded command to read back.
			claim, err := f.claimUnwind(t.Context(), moveID)
			if err != nil || claim.Epoch != 2 {
				t.Fatalf("next claim = %+v, %v", claim, err)
			}
			var outcome map[string]any
			if err := json.Unmarshal([]byte(f.moveOutcomeText(t, moveID)), &outcome); err != nil {
				t.Fatal(err)
			}
			unwind, _ := outcome["unwind"].(map[string]any)
			recorded, _ := unwind["commands"].(map[string]any)
			abort, _ := recorded["abort"].(map[string]any)
			if outcome["state"] != tc.state || unwind["state"] != tc.unwindState || abort["id"] != unwindID+"-abort-1" || unwind["job_id"] != moveID+"-unwind-2" {
				t.Fatalf("the next attempt finds %v", outcome)
			}
		})
	}
	t.Run("a reclaim that holds the job first", func(t *testing.T) {
		f := openRelocationFenceFixture(t)
		moveID := "unwind-move-" + uuid.NewString()
		unwindID := moveID + "-unwind-1"
		f.seedUnwindableMove(t, moveID, "failed", "transferring", map[string]any{"epoch": 1, "job_id": unwindID, "state": "stopping_destination"})
		f.seedRunningUnwind(t, unwindID)
		before := f.moveOutcomeText(t, moveID)
		holder, err := f.database.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err = holder.ExecContext(t.Context(), `SELECT set_config('app.tenant_id', $1, true)`, f.tenantID); err != nil {
			t.Fatal(err)
		}
		// The reclaim's first statement: the job row FOR UPDATE.
		if _, err = holder.ExecContext(t.Context(), `SELECT id FROM jobs WHERE tenant_id = $1 AND id = $2 FOR UPDATE`, f.tenantID, unwindID); err != nil {
			t.Fatal(err)
		}
		write := make(chan error, 1)
		go func() {
			write <- f.store.UpdateRelocationUnwind(context.Background(), f.tenantID, moveID, 1, controlplane.RelocationUnwindExecution{JobID: unwindID, OwnerID: "owner-unwind"},
				map[string]any{"state": "aborted", "unwind": map[string]any{"epoch": 1, "job_id": unwindID, "state": "done"}})
		}()
		f.awaitLockWaiters(t, 1)
		if _, err = holder.ExecContext(t.Context(), `UPDATE jobs SET state = 'failed', completed_at = now() WHERE tenant_id = $1 AND id = $2`, f.tenantID, unwindID); err != nil {
			t.Fatal(err)
		}
		if err = holder.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-write; !errors.Is(err, controlplane.ErrConflict) {
			noDeadlock(t, err)
			t.Fatalf("write behind the reclaim = %v", err)
		}
		if after := f.moveOutcomeText(t, moveID); after != before {
			t.Fatalf("the move changed behind the reclaim: %s", after)
		}
	})
}

// Review of part 5, F5: the claim takes the source stack's content lock
// before the move row, the order of the stack deletion purge, so a claim and
// a deletion never deadlock. The held side runs the purge's statements.
func TestIntegrationRelocationUnwindClaimAgainstStackDeletion(t *testing.T) {
	f := openRelocationFenceFixture(t)
	moveID := "unwind-move-" + uuid.NewString()
	f.seedUnwindableMove(t, moveID, "failed", "transferring", nil)
	holder, err := f.database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('app.tenant_id', $1, true)`, []any{f.tenantID}},
		{`UPDATE stacks SET deleted_at = now() WHERE tenant_id = $1 AND id = $2`, []any{f.tenantID, f.sourceStack}},
		// stackContentLockKey's format (stack_postgres.go).
		{`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, []any{fmt.Sprintf("stack-content:%d:%s:%s", len(f.tenantID), f.tenantID, f.sourceStack)}},
	} {
		if _, err = holder.ExecContext(t.Context(), statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	claimed := make(chan error, 1)
	go func() {
		_, claimErr := f.claimUnwind(context.Background(), moveID)
		claimed <- claimErr
	}()
	f.awaitLockWaiters(t, 1)
	// The purge's job statement must not wait on the claim.
	purgeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err = holder.ExecContext(purgeCtx, `UPDATE jobs SET payload_json = payload_json - 'spec' - 'stack_spec_v2' WHERE tenant_id = $1 AND stack_id = $2`, f.tenantID, f.sourceStack); err != nil {
		noDeadlock(t, err)
		t.Fatalf("purge statement = %v", err)
	}
	if err = holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-claimed; !errors.Is(err, controlplane.ErrConflict) || !errors.Is(err, controlplane.ErrRelocationSourceStackDeleted) {
		noDeadlock(t, err)
		t.Fatalf("claim on a deleted stack = %v, want ErrConflict with ErrRelocationSourceStackDeleted", err)
	}
	// Review of part 7, F2: only the move's owner learns that the stack is
	// deleted; another owner of the tenant, and a move that does not exist,
	// get the answer of a move that does not exist.
	for _, probe := range []struct{ name, move, owner string }{
		{"another owner", moveID, "owner-other-" + f.suffix},
		{"no such move", "unwind-move-" + uuid.NewString(), "owner-other-" + f.suffix},
		{"no such move, the owner", "unwind-move-" + uuid.NewString(), f.unwindOwner()},
	} {
		_, err := f.store.ClaimRelocationUnwind(t.Context(), controlplane.ClaimRelocationUnwindRequest{TenantID: f.tenantID, SourceStackID: f.sourceStack, MoveID: probe.move,
			OwnerID: probe.owner, Now: time.Now().UTC(), AttemptDeadline: func(_ map[string]any, now time.Time) time.Time { return now.Add(30 * time.Minute) }})
		if !errors.Is(err, controlplane.ErrNotFound) || errors.Is(err, controlplane.ErrConflict) {
			t.Fatalf("%s: claim on a deleted stack = %v, want ErrNotFound", probe.name, err)
		}
	}
	if epoch, jobID := f.unwindEpoch(t, moveID); epoch != 0 || jobID != "" || f.jobState(t, moveID+"-unwind-1") != "" {
		t.Fatalf("a claim on a deleted stack wrote epoch %d job %q", epoch, jobID)
	}
}

// Review of part 5, F9: the claim and the record update stay in their
// tenant under row security, as the application login.
func TestIntegrationRelocationUnwindStaysInItsTenant(t *testing.T) {
	f := openRelocationFenceFixture(t)
	appDSN := strings.TrimSpace(os.Getenv("HOMELAB_TEST_APPLICATION_LOGIN_URL"))
	if appDSN == "" {
		t.Skip("HOMELAB_TEST_APPLICATION_LOGIN_URL not set; tenant isolation is proven as the application login")
	}
	app, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: appDSN, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Close() }()
	store := controlplane.NewPostgresStore(app.DB)
	moveID := "unwind-move-" + uuid.NewString()
	unwindID := moveID + "-unwind-1"
	f.seedUnwindableMove(t, moveID, "failed", "transferring", map[string]any{"epoch": 1, "job_id": unwindID, "state": "stopping_destination"})
	f.seedRunningUnwind(t, unwindID)
	before := f.moveOutcomeText(t, moveID)
	other := "unwind-other-" + f.suffix
	execution := controlplane.RelocationUnwindExecution{JobID: unwindID, OwnerID: "owner-unwind"}
	record := map[string]any{"unwind": map[string]any{"epoch": 1, "job_id": unwindID, "state": "retryable"}}
	if _, err := store.ClaimRelocationUnwind(t.Context(), controlplane.ClaimRelocationUnwindRequest{TenantID: other, SourceStackID: f.sourceStack, MoveID: moveID,
		OwnerID: f.unwindOwner(), Now: time.Now().UTC(), AttemptDeadline: func(_ map[string]any, now time.Time) time.Time { return now.Add(30 * time.Minute) }}); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("claim from another tenant = %v, want ErrNotFound", err)
	}
	if err := store.UpdateRelocationUnwind(t.Context(), other, moveID, 1, execution, record); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("update from another tenant = %v, want ErrConflict", err)
	}
	if after := f.moveOutcomeText(t, moveID); after != before {
		t.Fatalf("another tenant changed the move: %s", after)
	}
	if err := store.UpdateRelocationUnwind(t.Context(), f.tenantID, moveID, 1, execution, record); err != nil {
		t.Fatalf("update in its own tenant as the application = %v", err)
	}
}

// Re-review R3: the record update takes the source stack's content lock
// before the move row, so a stack deletion purge whose job-row scan meets the
// unwind job before the move cannot wait on it in a cycle. The held side runs
// the purge's statements in that scan order.
func TestIntegrationRelocationUnwindUpdateAgainstStackDeletion(t *testing.T) {
	f := openRelocationFenceFixture(t)
	moveID := "unwind-move-" + uuid.NewString()
	unwindID := moveID + "-unwind-1"
	f.seedUnwindableMove(t, moveID, "failed", "transferring", map[string]any{"epoch": 1, "job_id": unwindID, "state": "stopping_destination"})
	f.seedRunningUnwind(t, unwindID)
	holder, err := f.database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback() }()
	for _, statement := range []struct {
		sql  string
		args []any
	}{
		{`SELECT set_config('app.tenant_id', $1, true)`, []any{f.tenantID}},
		{`UPDATE stacks SET deleted_at = now() WHERE tenant_id = $1 AND id = $2`, []any{f.tenantID, f.sourceStack}},
		{`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, []any{fmt.Sprintf("stack-content:%d:%s:%s", len(f.tenantID), f.tenantID, f.sourceStack)}},
		// The purge's job statement reaches the unwind job first.
		{`UPDATE jobs SET payload_json = payload_json - 'spec' WHERE tenant_id = $1 AND id = $2`, []any{f.tenantID, unwindID}},
	} {
		if _, err = holder.ExecContext(t.Context(), statement.sql, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	updated := make(chan error, 1)
	go func() {
		updated <- f.store.UpdateRelocationUnwind(context.Background(), f.tenantID, moveID, 1, controlplane.RelocationUnwindExecution{JobID: unwindID, OwnerID: "owner-unwind"},
			map[string]any{"unwind": map[string]any{"epoch": 1, "job_id": unwindID, "state": "retryable"}})
	}()
	f.awaitLockWaiters(t, 1)
	purgeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err = holder.ExecContext(purgeCtx, `UPDATE jobs SET payload_json = payload_json - 'spec' - 'stack_spec_v2' WHERE tenant_id = $1 AND stack_id = $2`, f.tenantID, f.sourceStack); err != nil {
		noDeadlock(t, err)
		t.Fatalf("purge statement = %v", err)
	}
	if err = holder.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-updated; err != nil {
		noDeadlock(t, err)
		t.Fatalf("record update behind the purge = %v", err)
	}
}

// TO-6 of the move-unwind design (section 15), database part: migration 239
// and its manifest entry, the projection index, and the move_status
// projection as the application login under tenant row security. Each
// reported can_unwind is then checked against the real claim.

// seedStatusMove inserts a move of owner with engine, the request fields
// extra, outcome (nil: no result yet) and its creation age.
func (f relocationFenceFixture) seedStatusMove(t *testing.T, id, jobState, engine, owner string, extra, outcome map[string]any, age time.Duration) {
	t.Helper()
	f.seedStatusMoveOn(t, f.sourceStack, id, jobState, engine, owner, extra, outcome, age)
}

// seedStatusMoveOn is seedStatusMove with the move's source stack.
func (f relocationFenceFixture) seedStatusMoveOn(t *testing.T, stackID, id, jobState, engine, owner string, extra, outcome map[string]any, age time.Duration) {
	t.Helper()
	request := map[string]any{
		"tenant_id": f.tenantID, "owner_id": owner, "engine": engine,
		"source":      map[string]string{"stack_id": stackID, "agent_id": f.sourceAgent, "node_ref": "node-src"},
		"destination": map[string]string{"stack_id": f.destStack, "agent_id": f.destAgent, "node_ref": "node-dst"},
	}
	for key, value := range extra {
		request[key] = value
	}
	payload, err := json.Marshal(map[string]any{
		"tenant_id": f.tenantID, "owner_id": owner, "agent_id": f.sourceAgent,
		"execution_targets":   []map[string]string{{"stack_id": f.sourceStack, "agent_id": f.sourceAgent}, {"stack_id": f.destStack, "agent_id": f.destAgent}},
		"workload_relocation": request,
	})
	if err != nil {
		t.Fatal(err)
	}
	result := "{}"
	if outcome != nil {
		raw, _ := json.Marshal(map[string]any{"workload_relocation": outcome})
		result = string(raw)
	}
	f.exec(t, `INSERT INTO jobs (id, tenant_id, stack_id, type, state, payload_json, result_json, created_at, completed_at)
		VALUES ($1, $2, $3, 'workload_relocation', $4, $5::jsonb, $6::jsonb, now() - make_interval(secs => $7),
			CASE WHEN $4 IN ('failed', 'cancelled', 'completed') THEN now() END)`,
		id, f.tenantID, stackID, jobState, string(payload), result, age.Seconds())
}

func (f relocationFenceFixture) applicationStore(t *testing.T) *controlplane.PostgresStore {
	t.Helper()
	appDSN := strings.TrimSpace(os.Getenv("HOMELAB_TEST_APPLICATION_LOGIN_URL"))
	if appDSN == "" {
		t.Skip("HOMELAB_TEST_APPLICATION_LOGIN_URL not set; the projection is proven as the application login")
	}
	app, err := pgkdb.Open(pgkdb.Config{Backend: pgkdb.StoreBackendPostgres, DSN: appDSN, DriverName: pgkdb.PostgresDriverName})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	var login string
	if err = app.QueryRowContext(t.Context(), `SELECT current_user`).Scan(&login); err != nil || login != "techstack_application" {
		t.Fatalf("HOMELAB_TEST_APPLICATION_LOGIN_URL logs in as %q (%v), want techstack_application", login, err)
	}
	return controlplane.NewPostgresStore(app.DB)
}

func TestIntegrationMoveStatusProjectionUnderTenantRowSecurity(t *testing.T) {
	f := openRelocationFenceFixture(t)
	batch, err := pgkdb.DeliveryForwardBatch()
	if err != nil {
		t.Fatal(err)
	}
	listed := false
	for _, artifact := range batch {
		listed = listed || artifact.Version == "239_workload_relocation_recent_index.sql"
	}
	var indexDefinition string
	if err = f.database.QueryRowContext(t.Context(), `SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'jobs' AND indexname = 'jobs_workload_relocation_recent'`).Scan(&indexDefinition); err != nil || !listed {
		t.Fatalf("migration 239 listed = %v, index = %v", listed, err)
	}
	if !strings.Contains(indexDefinition, "(tenant_id, created_at DESC) WHERE (type = 'workload_relocation'::text)") {
		t.Fatalf("index definition %s", indexDefinition)
	}
	store := f.applicationStore(t)

	owner, now := f.unwindOwner(), time.Now().UTC()
	protocol := func(state string) map[string]any {
		return map[string]any{"state": state, "unwind_protocol": 1, "transport": "direct"}
	}
	id := func(name string) string { return "status-" + name + "-" + f.suffix }
	photos := map[string]any{"use_case": "photos"}
	app := map[string]any{"workloads": []string{"immich"}}
	// Oldest first; each later seed is newer.
	// An ended move older than every unfinished one is not read at all.
	f.seedStatusMove(t, id("ended-before"), "failed", "native", owner, app, protocol("aborted"), 130*time.Second)
	f.seedStatusMove(t, id("pending"), "pending", "native", owner, photos, nil, 120*time.Second)
	f.seedStatusMove(t, id("running"), "running", "native", owner, app, protocol("transferring"), 110*time.Second)
	f.seedStatusMove(t, id("exporting"), "failed", "native", owner, app, protocol("exporting"), 100*time.Second)
	f.seedStatusMove(t, id("transferring"), "failed", "native", owner, photos, protocol("transferring"), 90*time.Second)
	f.seedStatusMove(t, id("activated"), "failed", "native", owner, app, protocol("destination_activated_unconfirmed"), 80*time.Second)
	f.seedStatusMove(t, id("predesign"), "failed", "native", owner, app, map[string]any{"state": "transferring"}, 70*time.Second)
	f.seedStatusMove(t, id("aborted"), "failed", "native", owner, map[string]any{"workloads": []string{"paperless"}}, protocol("aborted"), 60*time.Second)
	f.seedStatusMove(t, id("moved"), "completed", "native", owner, app, protocol("moved"), 50*time.Second)
	f.seedStatusMove(t, id("coolify"), "failed", "coolify", owner, nil, protocol("transferring"), 40*time.Second)
	f.seedStatusMove(t, id("other-owner"), "failed", "native", "owner-other-"+f.suffix, app, protocol("transferring"), 30*time.Second)
	orphan := protocol("transferring")
	orphan["unwind"] = map[string]any{"epoch": 1, "job_id": id("orphan") + "-unwind-1", "state": "stopping_destination"}
	f.seedStatusMove(t, id("orphan"), "failed", "native", owner, app, orphan, 20*time.Second)
	f.seedPendingUnwind(t, id("orphan")+"-unwind-1", id("orphan"), 2*time.Minute)
	young := protocol("source_resume_required")
	young["unwind"] = map[string]any{"epoch": 1, "job_id": id("young") + "-unwind-1", "state": "retryable", "reason_code": "destination_busy"}
	f.seedStatusMove(t, id("young"), "failed", "native", owner, app, young, 10*time.Second)
	f.seedPendingUnwind(t, id("young")+"-unwind-1", id("young"), 10*time.Second)

	type want struct {
		jobState, outcome, unwindState, unwindJobState string
		protocol                                       int
		canUnwind, final                               bool
		useCase                                        string
	}
	// Review of part 7, F6: the ended moves newer than the oldest unfinished
	// one are read as Final, so the newest move of an application can be an
	// ended one that hides an older unfinished move.
	expected := map[string]want{
		id("young"):  {"failed", "source_resume_required", "retryable", "pending", 1, false, false, ""},
		id("orphan"): {"failed", "transferring", "stopping_destination", "pending", 1, true, false, ""},
		// Hiding moves are read in narrow columns: no protocol or unwind.
		id("moved"):        {"completed", "moved", "", "", 0, false, true, ""},
		id("aborted"):      {"failed", "aborted", "", "", 0, false, true, ""},
		id("predesign"):    {"failed", "transferring", "", "", 0, false, false, ""},
		id("activated"):    {"failed", "destination_activated_unconfirmed", "", "", 1, false, false, ""},
		id("transferring"): {"failed", "transferring", "", "", 1, true, false, "photos"},
		id("exporting"):    {"failed", "exporting", "", "", 1, false, false, ""},
		id("running"):      {"running", "transferring", "", "", 1, false, false, ""},
		id("pending"):      {"pending", "", "", "", 0, false, false, "photos"},
	}
	order := []string{id("young"), id("orphan"), id("moved"), id("aborted"), id("predesign"), id("activated"), id("transferring"), id("exporting"), id("running"), id("pending")}
	statuses, err := store.ListWorkloadRelocationStatuses(t.Context(), f.tenantID, owner, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != len(order) {
		t.Fatalf("projection returned %d moves, want %d: %+v", len(statuses), len(order), statuses)
	}
	for i, status := range statuses {
		w := expected[status.JobID]
		if status.JobID != order[i] || status.JobState != w.jobState || status.OutcomeState != w.outcome || status.UnwindState != w.unwindState ||
			status.UnwindJobState != w.unwindJobState || status.UnwindProtocol != w.protocol || status.CanUnwind != w.canUnwind || status.Final != w.final ||
			status.UseCase != w.useCase || status.SourceStackID != f.sourceStack || status.SourceNodeRef != "node-src" {
			t.Fatalf("status %d = %+v, want %s %+v", i, status, order[i], w)
		}
		if w.useCase == "" && status.JobID != id("aborted") && (len(status.Workloads) != 1 || status.Workloads[0] != "immich") {
			t.Fatalf("status %s workloads %v", status.JobID, status.Workloads)
		}
	}
	other, err := store.ListWorkloadRelocationStatuses(t.Context(), "unwind-other-"+f.suffix, owner, now)
	if err != nil || len(other) != 0 {
		t.Fatalf("another tenant read %d moves (%v)", len(other), err)
	}
	// can_unwind is the claim's predicate: the claim succeeds exactly where
	// the projection reported it, and refuses everywhere else.
	for _, status := range statuses {
		claim, claimErr := store.ClaimRelocationUnwind(t.Context(), controlplane.ClaimRelocationUnwindRequest{TenantID: f.tenantID, SourceStackID: f.sourceStack,
			MoveID: status.JobID, OwnerID: owner, Now: time.Now().UTC(), AttemptDeadline: func(_ map[string]any, at time.Time) time.Time { return at.Add(30 * time.Minute) }})
		if (claimErr == nil) != status.CanUnwind {
			t.Fatalf("claim of %s = %+v, %v; projection said can_unwind %v", status.JobID, claim, claimErr, status.CanUnwind)
		}
	}
	// The projection's access path is the partial index.
	var plan strings.Builder
	if err = f.database.WithTenant(t.Context(), f.tenantID, func(tx *sql.Tx) error {
		if _, setErr := tx.ExecContext(t.Context(), `SET LOCAL enable_seqscan = off`); setErr != nil {
			return setErr
		}
		rows, queryErr := tx.QueryContext(t.Context(), `EXPLAIN SELECT id FROM jobs WHERE tenant_id = $1 AND type = 'workload_relocation' ORDER BY created_at DESC, id DESC`, f.tenantID)
		if queryErr != nil {
			return queryErr
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var line string
			if scanErr := rows.Scan(&line); scanErr != nil {
				return scanErr
			}
			plan.WriteString(line + "\n")
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "jobs_workload_relocation_recent") {
		t.Fatalf("the projection does not use the index:\n%s", plan.String())
	}
}

// Review of part 7, D1: the projection reads each move by the table "Which
// move is shown" of section 10, one row per line: a shown move, a move that
// hides an older one (aborted, moved: Final), or a move skipped as if it did
// not exist (preflight_failed, no outcome). Hiding moves are read only on a
// stack of a shown move, not before the oldest shown move, and only the
// newest per identical coverage.
func TestIntegrationMoveStatusReadsEveryEndStateByTheTable(t *testing.T) {
	f := openRelocationFenceFixture(t)
	store := f.applicationStore(t)
	owner := f.unwindOwner()
	id := func(name string) string { return "table-" + name + "-" + f.suffix }
	on := func(workload string) map[string]any { return map[string]any{"workloads": []string{workload}} }
	outcome := func(state string) map[string]any {
		if state == "" {
			return map[string]any{"unwind_protocol": 1}
		}
		return map[string]any{"state": state, "unwind_protocol": 1}
	}
	type row struct {
		name, jobState, state string
		want                  string // shown, final or absent
	}
	rows := []row{
		{"pending", "pending", "", "shown"},
		{"running", "running", "transferring", "shown"},
		{"exporting", "failed", "exporting", "shown"},
		{"source-verification", "failed", "source_verification_required", "shown"},
		{"transferring", "failed", "transferring", "shown"},
		{"destination-verification", "cancelled", "destination_verification_required", "shown"},
		{"source-resume", "failed", "source_resume_required", "shown"},
		{"receipt-incomplete", "failed", "transfer_receipt_incomplete", "shown"},
		{"activated", "failed", "destination_activated_unconfirmed", "shown"},
		{"destination-verified", "failed", "destination_verified", "shown"},
		{"retirement-pending", "completed", "moved_source_retirement_pending", "shown"},
		{"aborted", "failed", "aborted", "final"},
		{"moved", "completed", "moved", "final"},
		{"preflight-failed", "failed", "preflight_failed", "absent"},
		{"no-outcome-failed", "failed", "", "absent"},
		{"no-outcome-cancelled", "cancelled", "", "absent"},
	}
	// The oldest shown move fixes the scope; every row is newer.
	f.seedStatusMove(t, id("anchor"), "failed", "native", owner, on("anchor"), outcome("transferring"), 300*time.Second)
	for i, r := range rows {
		f.seedStatusMove(t, id(r.name), r.jobState, "native", owner, on("w-"+r.name), outcome(r.state), time.Duration(200-i)*time.Second)
	}
	// Out of scope: a settled move older than every shown move, and one on a
	// stack without a shown move.
	f.seedStatusMove(t, id("aborted-before"), "failed", "native", owner, on("w-before"), outcome("aborted"), 400*time.Second)
	f.seedStatusMoveOn(t, f.destStack, id("aborted-elsewhere"), "failed", "native", owner, on("w-elsewhere"), outcome("aborted"), 100*time.Second)
	// Two settled moves with the same coverage: only the newer one is read.
	f.seedStatusMove(t, id("moved-older-same"), "completed", "native", owner, on("w-moved"), outcome("moved"), 250*time.Second)

	statuses, err := store.ListWorkloadRelocationStatuses(t.Context(), f.tenantID, owner, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]controlplane.WorkloadRelocationStatus{}
	for i, status := range statuses {
		got[status.JobID] = status
		if i > 0 && status.CreatedAt.After(statuses[i-1].CreatedAt) {
			t.Fatalf("statuses not newest first at %d: %v after %v", i, status.CreatedAt, statuses[i-1].CreatedAt)
		}
	}
	for _, r := range append(rows, row{name: "anchor", want: "shown"}, row{name: "aborted-before", want: "absent"},
		row{name: "aborted-elsewhere", want: "absent"}, row{name: "moved-older-same", want: "absent"}) {
		status, read := got[id(r.name)]
		switch {
		case r.want == "absent" && read:
			t.Fatalf("%s was read: %+v", r.name, status)
		case r.want == "shown" && (!read || status.Final):
			t.Fatalf("%s: read %v, %+v; want shown", r.name, read, status)
		case r.want == "final" && (!read || !status.Final || status.CanUnwind || len(status.Workloads) != 1 || status.Workloads[0] != "w-"+r.name || status.SourceNodeRef != "node-src"):
			t.Fatalf("%s: read %v, %+v; want a hiding move", r.name, read, status)
		}
	}
	if len(statuses) != 14 {
		t.Fatalf("read %d moves, want 14 (12 shown, 2 hiding)", len(statuses))
	}
}
