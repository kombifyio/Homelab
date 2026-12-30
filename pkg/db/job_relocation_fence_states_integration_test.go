package db_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/pkg/controlplane"
	pgkdb "github.com/kombifyio/homelab/pkg/db"
)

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
