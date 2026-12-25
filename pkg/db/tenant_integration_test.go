package db

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kombifyio/homelab/internal/gocommon/identity"
	"github.com/kombifyio/homelab/internal/gocommon/tenantdb"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// integrationDSN returns the DSN for an integration Postgres instance, or ""
// when the integration suite should be skipped. The variable is named
// distinctly from DATABASE_URL so it does not accidentally point at a
// production database.
func integrationDSN() string {
	return strings.TrimSpace(os.Getenv("HOMELAB_TEST_POSTGRES_URL"))
}

func openTestDB(t *testing.T) *DB {
	t.Helper()
	dsn := integrationDSN()
	if dsn == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set; skipping Postgres integration test")
	}
	cfg := Config{
		Backend:    StoreBackendPostgres,
		DSN:        dsn,
		DriverName: PostgresDriverName,
	}
	d, err := Open(cfg)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func TestIntegrationWithTenantSetsGUC(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	const tenantID = "tenant-integration-test-1"
	var got string
	err := d.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, "SELECT current_setting($1, true)", TenantGUC)
		return row.Scan(&got)
	})
	if err != nil {
		t.Fatalf("WithTenant: %v", err)
	}
	if got != tenantID {
		t.Fatalf("GUC value: got %q, want %q", got, tenantID)
	}

	// After the transaction commits, the GUC must not leak into a follow-up
	// session-level query (set_config(..., true) is local to the tx).
	row := d.QueryRowContext(ctx, "SELECT current_setting($1, true)", TenantGUC)
	var leaked string
	if err := row.Scan(&leaked); err != nil {
		t.Fatalf("post-tx query: %v", err)
	}
	if leaked == tenantID {
		t.Fatalf("GUC leaked into next session: %q", leaked)
	}
}

func TestIntegrationMigrateIsIdempotent(t *testing.T) {
	d := openTestDB(t)
	ctx := context.Background()

	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("first Migrate: %v", err)
	}
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

// The page reads (platform-yo9gvt) bundle several tenant reads into one
// transaction. On the real schema each page holds exactly what the separate
// reads return for its tenant, nothing of another one, and leaves no tenant on
// the pooled connection.
func TestIntegrationPageReadsMatchTheSeparateReadsPerTenant(t *testing.T) {
	d := openTestDB(t)
	ctx := t.Context()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	d.SetMaxOpenConns(1) // one connection, so a tenant left behind would show
	store := controlplane.NewPostgresStore(d.DB, controlplane.WithApplicationHealth())
	now, run := time.Now().UTC().Truncate(time.Second), uuid.NewString()[:8]
	tenants := []string{"page-a-" + run, "page-b-" + run}
	for _, tenant := range tenants {
		if _, err := store.EnsureTenant(ctx, controlplane.Tenant{ID: tenant, DisplayName: tenant, Kind: "saas", Status: "active"}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := d.WithTenant(context.Background(), tenant, func(tx *sql.Tx) error {
				for _, statement := range []string{
					"DELETE FROM services WHERE tenant_id = $1", "DELETE FROM servers WHERE tenant_id = $1", "DELETE FROM nodes WHERE tenant_id = $1",
					"DELETE FROM jobs WHERE tenant_id = $1", "DELETE FROM stacks WHERE tenant_id = $1",
				} {
					if _, err := tx.Exec(statement, tenant); err != nil {
						return fmt.Errorf("%s: %w", statement, err)
					}
				}
				return nil
			}); err != nil {
				t.Errorf("remove the example home: %v", err)
			}
		})
		served, bare := tenant+"-served", tenant+"-bare"
		for _, stack := range []string{served, bare} {
			if _, err := store.CreateStack(ctx, controlplane.CreateStackRequest{ID: stack, TenantID: tenant, OwnerSubjectID: "owner", Name: stack, Status: "running", Mode: "homelab"}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.UpsertNode(ctx, controlplane.Node{ID: tenant + "-node", TenantID: tenant, StackID: served, Name: "node", Role: "main", Status: "active"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertServerRuntime(ctx, controlplane.ServerRuntime{ID: tenant + "-server", TenantID: tenant, StackID: served, NodeID: tenant + "-node", OwnerSubjectID: "owner",
			Name: "server", LifecycleState: "active", ConnectionState: "connected", HealthState: "healthy", LastHeartbeatAt: &now}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertServiceRuntime(ctx, controlplane.ServiceRuntime{ID: tenant + "-measured", TenantID: tenant, StackID: served, ServerID: tenant + "-server", ServiceKey: "photos",
			ServiceInstance: "default", Name: "Photos", ObservedState: "running", HealthState: "healthy", ManagementState: "managed", ObservedAt: &now, Source: "observed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertService(ctx, controlplane.Service{ID: tenant + "-older", TenantID: tenant, StackID: served, NodeID: tenant + "-node", ServiceKey: "older", Name: "Older", Status: "running", Source: "observed"}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreateJob(ctx, controlplane.UpsertJobRequest{ID: tenant + "-deploy", TenantID: tenant, StackID: bare, Type: "deploy", State: "completed", Result: map[string]any{"ok": true}}); err != nil {
			t.Fatal(err)
		}
	}
	same := func(part string, got, want any, err error) {
		t.Helper()
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: err %v\n got %+v\nwant %+v", part, err, got, want)
		}
	}
	for _, tenant := range tenants {
		page, err := store.ReadRegistryPage(ctx, tenant, "owner", now)
		if err != nil {
			t.Fatal(err)
		}
		stacks, err := store.ListStacksByTenant(ctx, tenant)
		same("stacks", page.Stacks, stacks, err)
		servers, err := store.ListServerRuntimesByTenant(ctx, tenant, "")
		same("servers", page.Servers, servers, err)
		nodes, err := store.ListNodesByTenant(ctx, tenant)
		same("nodes", page.Nodes, nodes, err)
		runtimes, err := store.ListServiceRuntimes(ctx, tenant, "", "")
		same("runtimes", page.Runtimes, runtimes, err)
		jobs, err := store.ListJobsByStack(ctx, tenant, tenant+"-bare", controlplane.RegistryPageJobLimit)
		same("jobs of the stack without services", page.StackJobs, map[string][]controlplane.Job{tenant + "-bare": jobs}, err)
		// Every service row is in exactly one of the two parts of the page.
		rows := map[string]int{}
		for _, service := range page.Services {
			rows[service.ID]++
		}
		for _, runtime := range page.Runtimes {
			if runtime.TenantID != tenant {
				t.Fatalf("page of %s holds %s", tenant, runtime.TenantID)
			}
			if runtime.ServerID != "" && runtime.Source != "legacy-registry-backfill" {
				rows[runtime.ID]++
			}
		}
		services, err := store.ListServicesByTenant(ctx, tenant)
		want := map[string]int{}
		for _, service := range services {
			want[service.ID] = 1
		}
		same("service rows", rows, want, err)
		if len(stacks) != 2 || len(servers) != 1 || len(services) != 2 || len(jobs) != 1 {
			t.Fatalf("%s: %d stacks, %d servers, %d services, %d jobs", tenant, len(stacks), len(servers), len(services), len(jobs))
		}
		list, err := store.ReadServicePage(ctx, tenant, tenant+"-served")
		same("service page", list, &controlplane.ServicePage{Stacks: stacks, Runtimes: runtimes, Servers: servers}, err)
		// The stack of the other tenant is no key to its rows.
		other := tenants[0]
		if other == tenant {
			other = tenants[1]
		}
		if list, err = store.ReadServicePage(ctx, tenant, other+"-served"); err != nil || len(list.Runtimes) != 0 || len(list.Servers) != 0 {
			t.Fatalf("%s reads the stack of %s: %+v %v", tenant, other, list, err)
		}
		var left string
		var visible int
		var bound bool // a superuser sees every row anyway
		if err := d.QueryRowContext(ctx, `SELECT COALESCE(current_setting($1, true), ''), (SELECT count(*) FROM services),
			NOT (rolsuper OR rolbypassrls) FROM pg_roles WHERE rolname = current_user`, TenantGUC).Scan(&left, &visible, &bound); err != nil || left != "" || (bound && visible != 0) {
			t.Fatalf("after the page: tenant %q, %d rows visible, %v", left, visible, err)
		}
	}
}

// Run after the real A/B onboarding journey has persisted both canonical users.
// No signer, migration login, schema write or replacement DB enters this probe.
// The hostile GUC cases are internal runtime failures, not public API inputs.
func TestStageOnboardingRejectsRuntimeChosenGUC(t *testing.T) {
	if os.Getenv("HOMELAB_TEST_ONBOARDING_CONTEXT") != "1" {
		t.Skip("managed Stage onboarding context probe not selected")
	}
	if integrationDSN() == "" {
		t.Fatal("the managed Stage application DSN is required")
	}
	first, second := os.Getenv("TEST_RIL_PRO_USER_ID"), os.Getenv("TEST_ALL_YOU_NEED_USER_ID")
	if !strings.HasPrefix(first, "auth0|") || !strings.HasPrefix(second, "auth0|") || first == second {
		t.Fatal("two distinct canonical shared Stage subjects are required")
	}
	database := openTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := VerifyStagingApplicationBinding(ctx, database.DB); err != nil {
		t.Fatal("the application pool is not the governed managed Stage database")
	}
	if err := VerifyRuntimeRolePosture(ctx, database.DB, RuntimeRoleHosted); err != nil {
		t.Fatal("the Stage login is not the bounded hosted application role")
	}
	var active bool
	if err := database.QueryRowContext(ctx, `SELECT row_security_active('user_onboarding_state'::regclass)`).Scan(&active); err != nil || !active {
		t.Fatal("onboarding row security is not active for the Stage application login")
	}
	for _, token := range []string{"", "v1.untrusted.e30.forged"} {
		for _, subject := range []string{first, second} {
			tx, err := database.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal("Stage probe transaction unavailable")
			}
			func() {
				defer tx.Rollback()
				_, err = tx.ExecContext(ctx, `SELECT set_config('app.tenant_id',$1,true),
					set_config('app.user_id',$2,true),set_config('kombify.ctx_token',$3,true)`, "usr:"+subject, subject, token)
				if err != nil {
					t.Fatal("hostile runtime context setup failed")
				}
				var rows int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM user_onboarding_state
					WHERE tenant_id=$1 AND owner_subject_id=$2`, "usr:"+subject, subject).Scan(&rows); err != nil || rows != 0 {
					t.Fatal("unproven runtime context exposed onboarding rows")
				}
				for _, statement := range []string{
					`UPDATE user_onboarding_state SET revision=revision WHERE tenant_id=$1 AND owner_subject_id=$2`,
					`DELETE FROM user_onboarding_state WHERE tenant_id=$1 AND owner_subject_id=$2`,
				} {
					result, err := tx.ExecContext(ctx, statement, "usr:"+subject, subject)
					if err != nil {
						t.Fatal("Stage denial probe could not inspect affected rows")
					}
					changed, err := result.RowsAffected()
					if err != nil || changed != 0 {
						t.Fatal("unproven runtime context changed onboarding rows")
					}
				}
			}()
		}
	}
}

// Public callers cannot submit arbitrary SQL/GUC changes. This separate auth
// boundary probe runs only after the real Stage personal-settings journey;
// it is not positive product proof. Every attempt rolls back, including a
// wrongly admitted INSERT. No issuer, key or schema authority enters here.
func TestStagePersonalSettingsRejectRuntimeChosenGUC(t *testing.T) {
	if os.Getenv("HOMELAB_TEST_PERSONAL_SETTINGS_CONTEXT") != "1" {
		t.Skip("managed Stage personal-settings context probe not selected")
	}
	if integrationDSN() == "" {
		t.Fatal("the managed Stage application DSN is required")
	}
	first, second := os.Getenv("TEST_RIL_PRO_USER_ID"), os.Getenv("TEST_ALL_YOU_NEED_USER_ID")
	if !strings.HasPrefix(first, "auth0|") || !strings.HasPrefix(second, "auth0|") || first == second {
		t.Fatal("two distinct canonical shared Stage subjects are required")
	}
	database := openTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := VerifyStagingApplicationBinding(ctx, database.DB); err != nil {
		t.Fatal("the application pool is not the governed managed Stage database")
	}
	if err := VerifyRuntimeRolePosture(ctx, database.DB, RuntimeRoleHosted); err != nil {
		t.Fatal("the Stage login is not the bounded hosted application role")
	}
	for _, table := range []struct{ name, subject, insert string }{
		{"feature_consents", "subject_id", `INSERT INTO feature_consents
			(id,tenant_id,subject_id,feature_key) VALUES ($3,$1,$2,'stage_context_denial')`},
		{"operator_self_disclosures", "owner_subject_id", `INSERT INTO operator_self_disclosures
			(id,tenant_id,owner_subject_id,schema_version,source,disclosure_json) VALUES ($3,$1,$2,1,'homelab','{}')`},
	} {
		t.Run(table.name, func(t *testing.T) {
			var active bool
			if err := database.QueryRowContext(ctx, `SELECT row_security_active($1::regclass)`, table.name).Scan(&active); err != nil || !active {
				t.Fatal("personal-settings row security is not active for the Stage application login")
			}
			for _, token := range []string{"", "v1.untrusted.e30.forged"} {
				for _, subject := range []string{first, second} {
					func() {
						tx, err := database.BeginTx(ctx, nil)
						if err != nil {
							t.Fatal("Stage probe transaction unavailable")
						}
						defer tx.Rollback()
						if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id',$1,true),
							set_config('app.user_id',$2,true),set_config('kombify.ctx_token',$3,true)`, "usr:"+subject, subject, token); err != nil {
							t.Fatal("hostile runtime context setup failed")
						}
						// Identifiers come only from the fixed table descriptors above.
						predicate := " WHERE tenant_id=$1 AND " + table.subject + "=$2"
						var visible int
						if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+table.name+predicate, "usr:"+subject, subject).Scan(&visible); err != nil || visible != 0 {
							t.Fatal("unproven runtime context exposed personal settings")
						}
						for _, statement := range []string{"UPDATE " + table.name + " SET tenant_id=tenant_id" + predicate, "DELETE FROM " + table.name + predicate} {
							result, err := tx.ExecContext(ctx, statement, "usr:"+subject, subject)
							if err != nil {
								t.Fatal("Stage denial probe could not inspect affected rows")
							}
							changed, err := result.RowsAffected()
							if err != nil || changed != 0 {
								t.Fatal("unproven runtime context changed personal settings")
							}
						}
						_, err = tx.ExecContext(ctx, table.insert, "usr:"+subject, subject, fmt.Sprintf("stage-context-denial-%d", time.Now().UnixNano()))
						var denied *pgconn.PgError
						if !errors.As(err, &denied) || denied.Code != "42501" {
							t.Fatal("unproven personal-settings INSERT was not refused by row security")
						}
					}()
				}
			}
		})
	}
}

// This selected real Stage auth/pagination probe uses the actual production
// page reader. Uncommitted fixtures never reach the background worker, and the
// complete transaction rolls back. It is not the positive scheduled journey.
func TestStageBackupPendingPageSkipsExpiredAndAdvances(t *testing.T) {
	if os.Getenv("HOMELAB_TEST_BACKUP_WORKER_CONTEXT") != "1" {
		t.Skip("managed Stage backup worker probe not selected")
	}
	dsn := strings.TrimSpace(os.Getenv("HOMELAB_TEST_BACKUP_WORKER_DATABASE_URL"))
	if dsn == "" {
		t.Fatal("the qualified managed Stage backup-worker DSN is required")
	}
	if !DeclaresStagingDatabaseBinding() {
		t.Fatal("the exact Stage physical pin is required")
	}
	subject := strings.TrimSpace(os.Getenv("TEST_ALL_YOU_NEED_USER_ID"))
	if !strings.HasPrefix(subject, "auth0|") {
		t.Fatal("the canonical All You Need Stage subject is required")
	}
	database, err := Open(Config{Backend: StoreBackendPostgres, DriverName: PostgresDriverName, DSN: dsn})
	if err != nil {
		t.Fatal("Stage worker connection failed")
	}
	defer database.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := VerifyExpectedDatabaseIdentity(ctx, database.DB); err != nil {
		t.Fatal("Stage worker physical binding failed")
	}
	if err := VerifyBackupWorkerRuntimeRole(ctx, database.DB); err != nil {
		t.Fatal("Stage worker role posture failed")
	}
	owner, err := ApplicationAuthorityOwner(ctx, database.DB)
	if err != nil {
		t.Fatal("Stage worker authority owner unavailable")
	}
	if err := VerifyApplicationPrivileges(ctx, database.DB, ApplicationPrincipal{Role: BackupWorkerRole, AuthorityOwner: owner}, true); err != nil {
		t.Fatal("Stage worker finite privileges failed")
	}
	tx, err := database.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal("Stage worker rollback transaction failed")
	}
	defer tx.Rollback()
	tenant := "usr:" + subject
	if err := tenantcontext.ApplyTenant(ctx, tx, tenant); err != nil {
		t.Fatal("Stage worker transaction scope failed")
	}
	prefix := fmt.Sprintf("stage-backup-page-%d-", time.Now().UnixNano())
	for _, cohort := range []string{"expired", "fresh"} {
		for index := 0; index < 51; index++ {
			id := fmt.Sprintf("%s%s-%03d", prefix, cohort, index)
			_, err := tx.ExecContext(ctx, `INSERT INTO jobs(id,tenant_id,type,state,payload_json,scheduled_for,created_at)
    VALUES($1,$2,'backup','pending','{}',now()-interval '1 minute',
     CASE WHEN $3='expired' THEN now()-interval '2 hours' ELSE now() END)`, id, tenant, cohort)
			if err != nil {
				t.Fatal("Stage rollback backup fixture insertion failed")
			}
		}
	}
	var after time.Time
	afterID := ""
	seen := map[string]bool{}
	for page := 0; page < 8; page++ {
		rows, err := controlplane.ReadPendingBackupJobPageTx(ctx, tx, tenant, after, afterID, 50)
		if err != nil {
			t.Fatal("actual Stage backup pending page failed")
		}
		for _, row := range rows {
			if row.Type != "backup" || row.TenantID != tenant {
				t.Fatal("private pending page crossed purpose or tenant")
			}
			if strings.HasPrefix(row.ID, prefix+"expired-") {
				t.Fatal("expired backup admission reached the active page")
			}
			if strings.HasPrefix(row.ID, prefix+"fresh-") {
				if seen[row.ID] {
					t.Fatal("backup keyset replayed a page row")
				}
				seen[row.ID] = true
			}
		}
		if len(rows) < 50 {
			break
		}
		last := rows[len(rows)-1]
		after, afterID = last.ScheduledFor, last.ID
	}
	if len(seen) != 51 {
		t.Fatal("the active backup page did not progress beyond expired rows and its first page")
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT backup_purpose_denial"); err != nil {
		t.Fatal("backup purpose savepoint failed")
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO jobs(id,tenant_id,type,state) VALUES($1,$2,'deploy','pending')`, prefix+"foreign-purpose", tenant)
	var denied *pgconn.PgError
	if !errors.As(err, &denied) || denied.Code != "42501" {
		t.Fatal("backup worker admitted a non-backup job write")
	}
	if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT backup_purpose_denial"); err != nil {
		t.Fatal("backup purpose rollback failed")
	}
}

// Hostile SQL/GUCs cannot be submitted through the product API. This auth
// boundary probe receives only the Stage application login and bounded signed
// contexts from the development issuer, never migration or signing custody.
func TestStageHouseholdInventoryReadDelegation(t *testing.T) {
	if os.Getenv("HOMELAB_TEST_HOUSEHOLD_CONTEXT") != "1" {
		t.Skip("Stage household boundary probe not selected")
	}
	database := openTestDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if _, err := VerifyStagingApplicationBinding(ctx, database.DB); err != nil {
		t.Fatal(err)
	}
	if err := VerifyRuntimeRolePosture(ctx, database.DB, RuntimeRoleHosted); err != nil {
		t.Fatal(err)
	}
	owner := "auth0|jrz6y-stage-owner"
	member := "auth0|jrz6y-stage-member"
	tenant := "usr:" + owner
	tokenContext := func(subject, name string) context.Context {
		token := os.Getenv(name)
		if token == "" {
			t.Fatalf("missing bounded context %s", name)
		}
		return tenantdb.NewContextWithToken(identity.NewContext(ctx, &identity.Identity{UserID: subject, OrgID: "usr:" + subject}), token)
	}
	ownerCtx := tokenContext(owner, "JOURNEY_OWNER_CONTEXT")
	collectionCtx := tokenContext(member, "JOURNEY_COLLECTION_CONTEXT")
	exactCtx := tokenContext(member, "JOURNEY_SERVER_CONTEXT")
	ungrantedCtx := tokenContext(member, "JOURNEY_UNGRANTED_CONTEXT")
	store := controlplane.NewPostgresStore(database.DB)
	if _, err := store.EnsureTenant(ownerCtx, controlplane.Tenant{ID: tenant, Kind: "saas"}); err != nil {
		t.Fatal(err)
	}
	// The application intentionally cannot delete tenant anchors. This dedicated
	// synthetic anchor is cleaned by the Stage operator after the probe.

	scope, err := controlplane.NewOwnerInventoryReadScope(tenant, owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"one", "two"} {
		stackID, serverID := "jrz6y_stage_stack_"+suffix, "jrz6y_stage_server_"+suffix
		if _, err := store.CreateStack(ownerCtx, controlplane.CreateStackRequest{ID: stackID, TenantID: tenant, OwnerSubjectID: owner, Name: stackID}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanupCtx := tenantdb.NewContextWithToken(identity.NewContext(context.Background(), &identity.Identity{UserID: owner, OrgID: tenant}), os.Getenv("JOURNEY_OWNER_CONTEXT"))
			if err := tenantdb.WithContextTx(cleanupCtx, database.DB, func(tx *sql.Tx) error {
				if err := tenantcontext.ApplyTenant(cleanupCtx, tx, tenant); err != nil {
					return err
				}
				if _, err := tx.ExecContext(cleanupCtx, `DELETE FROM services WHERE tenant_id=$1 AND server_id=$2`, tenant, serverID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(cleanupCtx, `DELETE FROM servers WHERE tenant_id=$1 AND id=$2`, tenant, serverID); err != nil {
					return err
				}
				_, err := tx.ExecContext(cleanupCtx, `DELETE FROM stacks WHERE tenant_id=$1 AND id=$2`, tenant, stackID)
				return err
			}); err != nil {
				t.Error("synthetic fixture cleanup", err)
			}
		})
		if _, err := store.UpsertServerRuntime(ownerCtx, controlplane.ServerRuntime{ID: serverID, TenantID: tenant, OwnerSubjectID: owner, StackID: stackID, Name: serverID}); err != nil {
			t.Fatal(err)
		}
		if _, err := store.UpsertServiceRuntime(ownerCtx, controlplane.ServiceRuntime{ID: "jrz6y_stage_service_" + suffix, TenantID: tenant, StackID: stackID, ServerID: serverID, ServiceKey: "test", ServiceInstance: suffix, Name: "Household Stage boundary"}); err != nil {
			t.Fatal(err)
		}
	}
	listed, err := store.ListInventoryServers(collectionCtx, scope, controlplane.InventoryPageRequest{})
	if err != nil || len(listed.Servers) != 2 {
		t.Fatalf("owner collection = %d rows, %v", len(listed.Servers), err)
	}
	services, err := store.ListInventoryServices(collectionCtx, scope, "", controlplane.InventoryPageRequest{})
	if err != nil || len(services.Services) != 2 {
		t.Fatalf("owner service collection = %d, %v", len(services.Services), err)
	}
	services, err = store.ListInventoryServices(exactCtx, scope, "jrz6y_stage_server_one", controlplane.InventoryPageRequest{})
	if err != nil || len(services.Services) != 1 {
		t.Fatalf("exact server services = %d, %v", len(services.Services), err)
	}
	server, err := store.GetInventoryServer(exactCtx, scope, "jrz6y_stage_server_one")
	if err != nil || server.ID != "jrz6y_stage_server_one" {
		t.Fatalf("exact server read: %v", err)
	}
	if _, err := store.GetInventoryStack(exactCtx, scope, "jrz6y_stage_stack_one"); err != nil {
		t.Fatal("dependent stack read", err)
	}
	if _, err := store.GetInventoryServer(exactCtx, scope, "jrz6y_stage_server_two"); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("other server: %v", err)
	}
	if _, err := store.GetInventoryStack(exactCtx, scope, "jrz6y_stage_stack_two"); !errors.Is(err, controlplane.ErrNotFound) {
		t.Fatalf("other stack: %v", err)
	}
	if _, err := store.ListInventoryServers(ungrantedCtx, scope, controlplane.InventoryPageRequest{}); !errors.Is(err, tenantdb.ErrContextMismatch) {
		t.Fatalf("ungranted owner selection: %v", err)
	}
	err = tenantdb.WithContextTx(ungrantedCtx, database.DB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ungrantedCtx, `SELECT set_config('app.tenant_id',$1,true)`, tenant); err != nil {
			return err
		}
		var rows int
		if err := tx.QueryRowContext(ungrantedCtx, `SELECT count(*) FROM servers WHERE tenant_id=$1`, tenant).Scan(&rows); err != nil {
			return err
		}
		if rows != 0 {
			return fmt.Errorf("ungranted GUC exposed %d rows", rows)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Even chosen GUCs cannot turn a signed exact-server read into other rows or DML.
	err = tenantdb.WithContextTx(exactCtx, database.DB, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(exactCtx, `SELECT set_config('app.tenant_id',$1,true)`, tenant); err != nil {
			return err
		}
		var rows int
		if err := tx.QueryRowContext(exactCtx, `SELECT count(*) FROM servers WHERE tenant_id=$1`, tenant).Scan(&rows); err != nil {
			return err
		}
		if rows != 1 {
			return fmt.Errorf("exact token exposed %d servers", rows)
		}
		for _, sqlText := range []string{`UPDATE servers SET name=name WHERE tenant_id=$1`, `DELETE FROM servers WHERE tenant_id=$1`} {
			result, err := tx.ExecContext(exactCtx, sqlText, tenant)
			if err != nil {
				return err
			}
			changed, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if changed != 0 {
				return fmt.Errorf("delegated read admitted DML")
			}
		}
		if _, err := tx.ExecContext(exactCtx, "SAVEPOINT refused_insert"); err != nil {
			return err
		}
		_, insertErr := tx.ExecContext(exactCtx, `INSERT INTO stacks(id,tenant_id,owner_subject_id,name,mode,status) VALUES('jrz6y_forbidden_stack',$1,$2,'Forbidden','easy','draft')`, tenant, owner)
		var denied *pgconn.PgError
		if !errors.As(insertErr, &denied) || denied.Code != "42501" {
			return fmt.Errorf("delegated INSERT was not refused by RLS: %v", insertErr)
		}
		if _, err := tx.ExecContext(exactCtx, "ROLLBACK TO SAVEPOINT refused_insert"); err != nil {
			return err
		}
		if err := tenantcontext.ApplyTenant(exactCtx, tx, tenant); !errors.Is(err, tenantdb.ErrContextMismatch) {
			return fmt.Errorf("command context accepted delegated tenant: %v", err)
		}
		return errors.New("rollback boundary probe")
	})
	if err == nil || err.Error() != "rollback boundary probe" {
		t.Fatal(err)
	}
}

// Refusal step for platform-3r69a on a managed scratch database (Cloud
// scripts/managed-pg-test-database.mjs; never a shared Stage or production
// database). It applies 165, 178, 191 and contract 191 verbatim as the scratch
// creator, then probes as the real hosted application login and as a separate
// non-application login standing in for techstack_runtime_system:
//
//	HOMELAB_TEST_INVENTORY_CONTRACT=1
//	HOMELAB_TEST_APPLICATION_LOGIN_URL  Stage techstack_application DSN
//	HOMELAB_TEST_SYSTEM_LOGIN_URL       another Stage runtime login DSN
//
// Only user and password are taken from the two login DSNs; host, database and
// TLS come from the scratch DSN. The context key is random per run.
func TestManagedInventoryContractRefusesTokenlessContext(t *testing.T) {
	if os.Getenv("HOMELAB_TEST_INVENTORY_CONTRACT") != "1" {
		t.Skip("managed inventory contract probe not selected")
	}
	scratch := os.Getenv("MANAGED_PG_TEST_DATABASE_URL_LOOPBACK")
	if scratch == "" {
		scratch = os.Getenv("MANAGED_PG_TEST_DATABASE_URL")
	}
	if scratch == "" || os.Getenv("MANAGED_PG_TEST_DATABASE") == "" {
		t.Fatal("a managed scratch database is required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	open := func(dsn string) *sql.DB {
		pool, err := sql.Open(PostgresDriverName, dsn)
		if err != nil {
			t.Fatal("scratch connection refused")
		}
		t.Cleanup(func() { _ = pool.Close() })
		return pool
	}
	login := func(name string) (*sql.DB, string) {
		source, err := url.Parse(os.Getenv(name))
		target, targetErr := url.Parse(scratch)
		if err != nil || targetErr != nil || source.User == nil {
			t.Fatalf("%s is required", name)
		}
		target.User = source.User
		return open(target.String()), source.User.Username()
	}
	creator := open(scratch)
	app, appRole := login("HOMELAB_TEST_APPLICATION_LOGIN_URL")
	system, systemRole := login("HOMELAB_TEST_SYSTEM_LOGIN_URL")
	if appRole != HostedApplicationRole || systemRole == appRole {
		t.Fatal("the hosted application login and a distinct runtime login are required")
	}
	exec := func(body string) {
		if _, err := creator.ExecContext(ctx, regexp.MustCompile(`(?m)^SET LOCAL .*$`).ReplaceAllString(body, "")); err != nil {
			t.Fatalf("scratch setup: %v", err)
		}
	}
	migration := func(name string) string {
		body, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			body, err = contractMigrationsFS.ReadFile("migrations/contract/" + name)
		}
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	exec(migration("165_verified_tenant_context.sql"))
	exec(fmt.Sprintf(`
CREATE TABLE stacks(id text, tenant_id text NOT NULL, owner_subject_id text NOT NULL, name text, PRIMARY KEY(tenant_id,id));
CREATE TABLE servers(id text, tenant_id text NOT NULL, owner_subject_id text NOT NULL, stack_id text, name text, PRIMARY KEY(tenant_id,id));
CREATE TABLE services(id text, tenant_id text NOT NULL, stack_id text, server_id text, name text, PRIMARY KEY(tenant_id,id));
DO $$ DECLARE t text; BEGIN FOREACH t IN ARRAY ARRAY['stacks','servers','services'] LOOP
  EXECUTE format('ALTER TABLE %%I ENABLE ROW LEVEL SECURITY', t);
  EXECUTE format('ALTER TABLE %%I FORCE ROW LEVEL SECURITY', t);
  EXECUTE format('CREATE POLICY tenant_isolation ON %%I USING (tenant_id = current_setting(''app.tenant_id'', true)) WITH CHECK (tenant_id = current_setting(''app.tenant_id'', true))', t);
END LOOP; END $$;
GRANT USAGE ON SCHEMA public, kombify_ctx TO %[1]s, %[2]s;
GRANT SELECT,INSERT,UPDATE,DELETE ON stacks,servers,services TO %[1]s, %[2]s;
GRANT EXECUTE ON FUNCTION kombify_ctx.verified_context(),kombify_ctx.subject(),kombify_ctx.org_id() TO %[1]s, %[2]s;`, appRole, systemRole))
	exec(migration("178_household_inventory_read_context.sql"))
	exec(migration("191_runtime_system_role.sql"))
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	if _, err := creator.ExecContext(ctx, `INSERT INTO kombify_ctx.keys(key_id,secret) VALUES('t3r69a',$1)`, key); err != nil {
		t.Fatal(err)
	}
	const tenantA, tenantB = "usr:auth0|a", "usr:auth0|b"
	for _, tenant := range []string{tenantA, tenantB} {
		owner := tenant[len("usr:"):]
		exec(fmt.Sprintf(`BEGIN; SELECT set_config('app.tenant_id','%[1]s',true);
INSERT INTO stacks VALUES ('stack','%[1]s','%[2]s','s'); INSERT INTO servers VALUES ('server','%[1]s','%[2]s','stack','v');
INSERT INTO services VALUES ('service','%[1]s','stack','server','x'); COMMIT;`, tenant, owner))
	}
	token := func(sub, org string, audience []string, issued, expires time.Time, secret []byte) string {
		payload, _ := json.Marshal(map[string]any{"sub": sub, "org": org, "aud": audience, "iat": issued.Unix(), "exp": expires.Unix()})
		signed := "v1.t3r69a." + base64.RawURLEncoding.EncodeToString(payload)
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(signed))
		return signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}
	now, audience := time.Now(), []string{HostedApplicationRole}
	type outcome struct {
		servers, stacks, services, updated, deleted int64
		insert                                      string
	}
	probe := func(pool *sql.DB, tenantScope, ctxToken, readTenant string) outcome {
		tx, err := pool.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id',$1,true),set_config('kombify.ctx_token',$2,true)`, tenantScope, ctxToken); err != nil {
			t.Fatal(err)
		}
		var result outcome
		if err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM servers WHERE tenant_id=$1),(SELECT count(*) FROM stacks WHERE tenant_id=$1),(SELECT count(*) FROM services WHERE tenant_id=$1)`, readTenant).Scan(&result.servers, &result.stacks, &result.services); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"servers", "stacks", "services"} {
			changed, err := tx.ExecContext(ctx, `UPDATE `+table+` SET name=name WHERE tenant_id=$1`, readTenant)
			if err != nil {
				t.Fatal(err)
			}
			rows, _ := changed.RowsAffected()
			result.updated += rows
		}
		deleted, err := tx.ExecContext(ctx, `DELETE FROM services WHERE tenant_id=$1`, readTenant)
		if err != nil {
			t.Fatal(err)
		}
		result.deleted, _ = deleted.RowsAffected()
		if _, err := tx.ExecContext(ctx, "SAVEPOINT insert_probe"); err != nil {
			t.Fatal(err)
		}
		result.insert = "admitted"
		if _, err := tx.ExecContext(ctx, `INSERT INTO servers VALUES ('injected',$1,'auth0|a','stack','i')`, readTenant); err != nil {
			var denied *pgconn.PgError
			if !errors.As(err, &denied) {
				t.Fatal(err)
			}
			result.insert = denied.Code
		}
		if _, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT insert_probe"); err != nil {
			t.Fatal(err)
		}
		return result
	}
	visible := outcome{1, 1, 1, 3, 1, "admitted"}
	refused := outcome{0, 0, 0, 0, 0, "42501"}
	if got := probe(app, tenantA, "", tenantA); got != visible {
		t.Fatalf("before the contract a token-less application session must still reach tenant A (the hole): %+v", got)
	}
	exec(migration("191_inventory_verified_context.sql"))
	tokenA := token("auth0|a", tenantA, audience, now.Add(-5*time.Second), now.Add(5*time.Minute), key)
	tokenB := token("auth0|b", tenantB, audience, now.Add(-5*time.Second), now.Add(5*time.Minute), key)
	for _, scenario := range []struct {
		name                       string
		pool                       *sql.DB
		scope, ctxToken, readScope string
		want                       outcome
	}{
		{"verified owner A", app, tenantA, tokenA, tenantA, visible},
		{"verified owner B", app, tenantB, tokenB, tenantB, visible},
		{"user B with GUC A", app, tenantA, tokenB, tenantA, refused},
		{"missing context", app, tenantA, "", tenantA, refused},
		{"forged signature", app, tenantA, token("auth0|a", tenantA, audience, now.Add(-5*time.Second), now.Add(5*time.Minute), make([]byte, 32)), tenantA, refused},
		{"expired token", app, tenantA, token("auth0|a", tenantA, audience, now.Add(-20*time.Minute), now.Add(-10*time.Minute), key), tenantA, refused},
		{"foreign audience", app, tenantA, token("auth0|a", tenantA, []string{RuntimeSystemRole}, now.Add(-5*time.Second), now.Add(5*time.Minute), key), tenantA, refused},
		{"system login by transaction tenant", system, tenantA, "", tenantA, visible},
	} {
		if got := probe(scenario.pool, scenario.scope, scenario.ctxToken, scenario.readScope); got != scenario.want {
			t.Errorf("%s: got %+v, want %+v", scenario.name, got, scenario.want)
		}
	}
	if got := probe(system, tenantB, "", tenantA); got.servers+got.stacks+got.services != 0 || got.updated != 0 {
		t.Errorf("system login scoped to B reached tenant A: %+v", got)
	}
}

// Sensitive tenant-isolation boundary (incident platform-5oo7ft,
// platform-liod5u): migration 223 moves one real person's stacks, their
// dependent rows and their workers from the shared fallback tenant `default`
// to usr:<sub>. The tenant-scope triggers keep refusing every other tenant
// change; another person's rows stay untouched; the apply is CAS-bound to the
// plan digest, audited and idempotent.
func TestIntegrationDefaultTenantMove(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	preflight := stdlib.OpenDB(*cfg)
	var superuser bool
	err = preflight.QueryRowContext(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname=current_user`).Scan(&superuser)
	_ = preflight.Close()
	if err != nil || !superuser {
		t.Fatalf("the move fixture needs a superuser to provision its NOBYPASSRLS owner: superuser=%v err=%v", superuser, err)
	}
	target, admin, _ := newForwardBatchDatabase(t, ctx, dsn)
	prepareForwardNamesRoles(t, ctx, admin)
	for _, role := range []string{"homelab_application", "techstack_runtime_system", "homelab_runtime_system"} {
		var exists bool
		if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)`, role).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			pinExec(t, ctx, admin, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS NOINHERIT")
			t.Cleanup(func() {
				cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
				defer stop()
				_, _ = admin.ExecContext(cleanup, "DROP OWNED BY "+role)
				_, _ = admin.ExecContext(cleanup, "DROP ROLE "+role)
			})
		}
	}
	pinApplyMigrationsBefore(t, ctx, target, "999_")
	owner := target.DB

	const run = "48450004062"
	const alice, bob, fixture = "auth0|alice", "auth0|bob", "auth0|fixture"
	aliceHome, bobHome := "usr:"+alice, "usr:"+bob
	for _, tenant := range []string{"default", aliceHome, bobHome} {
		pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_tenants (id, display_name, kind, status) VALUES ($1, $1, 'saas', 'active')`, tenant)
	}
	for _, user := range []string{alice, bob, fixture} {
		pinExec(t, ctx, admin, `INSERT INTO techstack_users (id) VALUES ($1)`, user)
	}
	retired := `{"retired_by":"prd-homelab-default-membership-retire","run":"` + run + `"}`
	membership := `INSERT INTO techstack_memberships (id, tenant_id, user_id, role_key, provider_key, subject_id, status, metadata_json)
		VALUES ($1 || ':' || $2, $1, $2, 'member', 'cloud', $2, $3, $4::jsonb)`
	pinExecInTenant(t, ctx, owner, "default", membership, "default", alice, "archived", retired)
	pinExecInTenant(t, ctx, owner, "default", membership, "default", fixture, "archived", `{}`)
	pinExecInTenant(t, ctx, owner, "default", membership, "default", bob, "active", `{}`)
	pinExecInTenant(t, ctx, owner, aliceHome, membership, aliceHome, alice, "active", `{}`)
	pinExecInTenant(t, ctx, owner, bobHome, membership, bobHome, bob, "active", `{}`)

	// Alice's stack graph and Bob's stack in `default`. Alice's live Guard has
	// not acknowledged a rebind yet.
	inDefault := func(statement string, args ...any) { pinExecInTenant(t, ctx, owner, "default", statement, args...) }
	inDefault(`INSERT INTO homelabs (id, tenant_id, owner_subject_id, name) VALUES ('hl-a', 'default', $1, 'Home')`, alice)
	inDefault(`INSERT INTO stacks (id, tenant_id, name, owner_subject_id, homelab_id) VALUES ('s-a1', 'default', 'one', $1, 'hl-a'), ('s-a2', 'default', 'two', $1, NULL)`, alice)
	inDefault(`INSERT INTO stacks (id, tenant_id, name, owner_subject_id) VALUES ('s-b1', 'default', 'bob', $1)`, bob)
	inDefault(`INSERT INTO workers (id, tenant_id, hostname, owner_subject_id, stack_id, approved, status, resources_json)
		VALUES ('w-a1', 'default', 'a1', $1, 's-a1', true, 'online', '{}'::jsonb),
		       ('w-a2', 'default', 'a2', $1, NULL, false, 'revoked', '{}'::jsonb)`, alice)
	inDefault(`INSERT INTO workers (id, tenant_id, hostname, owner_subject_id, stack_id, approved, status)
		VALUES ('w-b1', 'default', 'b1', $1, 's-b1', true, 'online')`, bob)
	// Alice's Guard is live (seen now); Bob's was never seen and moves without
	// a rebind.
	inDefault(`UPDATE workers SET last_seen_at = now() WHERE id = 'w-a1'`)
	pinExec(t, ctx, admin, `ALTER TABLE workers DISABLE TRIGGER set_workers_updated_at`)
	pinExec(t, ctx, admin, `UPDATE workers SET updated_at = now() - interval '1 hour' WHERE id = 'w-b1'`)
	pinExec(t, ctx, admin, `ALTER TABLE workers ENABLE TRIGGER set_workers_updated_at`)
	inDefault(`INSERT INTO servers (id, tenant_id, owner_subject_id, name, stack_id, worker_id) VALUES ('v-a1', 'default', $1, 'a1', 's-a1', 'w-a1')`, alice)
	inDefault(`INSERT INTO servers (id, tenant_id, owner_subject_id, name, stack_id, worker_id) VALUES ('v-b1', 'default', $1, 'b1', 's-b1', 'w-b1')`, bob)
	// Unpublished registry entries are heartbeat history, not a delivery queue.
	inDefault(`INSERT INTO server_registry_outbox
		(tenant_id, server_id, aggregate_revision, generation, authority, source, event_type, payload_json, occurred_at)
		VALUES ('default', 'v-a1', 1, 1, 'guard', 'guard', 'heartbeat', '{"revision":1}', now()),
		       ('default', 'v-a1', 2, 1, 'guard', 'guard', 'heartbeat', '{"revision":2}', now()),
		       ('default', 'v-b1', 1, 1, 'guard', 'guard', 'heartbeat', '{"revision":1}', now())`)
	inDefault(`INSERT INTO nodes (id, tenant_id, name, stack_id, worker_id) VALUES ('n-a1', 'default', 'a1', 's-a1', 'w-a1')`)
	inDefault(`INSERT INTO jobs (id, tenant_id, type, stack_id, state) VALUES ('j-a1', 'default', 'deploy', 's-a1', 'completed'),
		('j-b1', 'default', 'deploy', 's-b1', 'completed')`)
	inDefault(`INSERT INTO wallet_items (id, tenant_id, item_type, stack_id) VALUES ('wi-a1', 'default', 'note', 's-a1')`)
	// Soft-deleted stacks with a dependent: Alice's moves, Bob's stays.
	inDefault(`INSERT INTO stacks (id, tenant_id, name, owner_subject_id, deleted_at) VALUES ('s-a3', 'default', 'gone-a', $1, now())`, alice)
	inDefault(`INSERT INTO stacks (id, tenant_id, name, owner_subject_id, deleted_at) VALUES ('s-b2', 'default', 'gone-b', $1, now())`, bob)
	inDefault(`INSERT INTO wallet_items (id, tenant_id, item_type, stack_id) VALUES ('wi-a3', 'default', 'note', 's-a3'), ('wi-b2', 'default', 'note', 's-b2')`)
	inDefault(`INSERT INTO guard_reach_states (tenant_id, worker_id, server_id, owner_subject_id) VALUES ('default', 'w-a1', 'v-a1', $1)`, alice)
	inDefault(`INSERT INTO stack_backup_schedules (tenant_id, stack_id, cadence, next_due_at, enabled) VALUES ('default', 's-a1', 'daily', now(), true)`)
	inDefault(`INSERT INTO stack_backup_schedules (tenant_id, stack_id, cadence, next_due_at, enabled) VALUES ('default', 's-b1', 'daily', now(), true)`)
	inDefault(`INSERT INTO servers (id, tenant_id, owner_subject_id, name) VALUES ('v-empty', 'default', '', 'nobody')`)
	inDefault(`INSERT INTO guard_reach_states (tenant_id, worker_id, server_id, owner_subject_id) VALUES ('default', 'w-b1', 'v-b1', $1)`, bob)
	inDefault(`INSERT INTO ril_action_cards (id, tenant_id, title, owner_subject_id, issued_lease_ciphertext, issued_lease_expires_at)
		VALUES ('rc-empty', 'default', 'unowned', '', '\x01'::bytea, now() + interval '1 hour')`)

	move := func(apply bool, mode string, selector, excluded []string, digest string) (map[string]any, error) {
		tx, err := owner.BeginTx(ctx, &sql.TxOptions{ReadOnly: !apply})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		nullable := func(value string) any {
			if value == "" {
				return nil
			}
			return value
		}
		var actor, runID any
		if apply {
			actor, runID = "stream5-test", "run-1"
		}
		if excluded == nil {
			excluded = []string{}
		}
		if selector == nil {
			selector = []string{}
		}
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT homelab_default_tenant_move($1, $2, $3, $4, $5, $6, $7)::text`,
			mode, selector, excluded, apply, nullable(digest), actor, runID).Scan(&raw); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			return nil, err
		}
		if strings.Contains(raw, alice) || strings.Contains(raw, bob) || strings.Contains(raw, "s-a1") || strings.Contains(raw, "w-a1") {
			t.Fatalf("the move printed a subject or an id: %s", raw)
		}
		return out, nil
	}
	count := func(tenant, statement string, args ...any) int {
		t.Helper()
		tx := pinBeginInTenant(t, ctx, owner, tenant)
		defer func() { _ = tx.Rollback() }()
		var n int
		if err := tx.QueryRowContext(ctx, statement, args...).Scan(&n); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
		return n
	}
	bobDigest := func() string {
		t.Helper()
		var digest string
		if err := admin.QueryRowContext(ctx, `SELECT md5(string_agg(row_text, '|' ORDER BY row_text)) FROM (
			SELECT to_jsonb(s)::text AS row_text FROM stacks s WHERE owner_subject_id = $1
			UNION ALL SELECT to_jsonb(w)::text FROM workers w WHERE owner_subject_id = $1
			UNION ALL SELECT to_jsonb(v)::text FROM servers v WHERE owner_subject_id = $1
			UNION ALL SELECT to_jsonb(j)::text FROM jobs j WHERE stack_id = 's-b1'
			UNION ALL SELECT to_jsonb(i)::text FROM wallet_items i WHERE stack_id IN ('s-b1', 's-b2')
			UNION ALL SELECT to_jsonb(b)::text FROM stack_backup_schedules b WHERE stack_id = 's-b1'
			UNION ALL SELECT to_jsonb(g)::text FROM guard_reach_states g WHERE worker_id = 'w-b1') AS rows`, bob).Scan(&digest); err != nil {
			t.Fatal(err)
		}
		return digest
	}
	bobBefore := bobDigest()

	// 1. The tenant-scope triggers still refuse every tenant change that is
	// not exactly default -> usr:<sub> of the row's own subject, by the owner
	// of stacks, under the move setting.
	var ownerRole string
	if err := admin.QueryRowContext(ctx, `SELECT relowner::regrole::text FROM pg_class WHERE oid = 'stacks'::regclass`).Scan(&ownerRole); err != nil {
		t.Fatal(err)
	}
	// A role that bypasses row security without owning the tables, and the
	// application and runtime-system roles with the privileges production
	// grants them on the gated tables.
	pinExec(t, ctx, admin, `CREATE ROLE p1_bypass_operator NOLOGIN NOSUPERUSER BYPASSRLS`)
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, _ = admin.ExecContext(cleanup, "DROP OWNED BY p1_bypass_operator")
		_, _ = admin.ExecContext(cleanup, "DROP ROLE p1_bypass_operator")
	})
	for _, role := range []string{"p1_bypass_operator", "techstack_application", "techstack_runtime_system"} {
		pinExec(t, ctx, admin, `GRANT SELECT, INSERT, UPDATE ON stacks, jobs, servers, stack_backup_schedules TO `+role)
	}
	attempt := func(name, setup, statement string) error {
		t.Helper()
		tx, err := admin.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if setup != "" {
			if _, err := tx.ExecContext(ctx, setup); err != nil {
				t.Fatalf("%s setup: %v", name, err)
			}
		}
		result, err := tx.ExecContext(ctx, statement)
		if err == nil {
			if moved, _ := result.RowsAffected(); moved == 0 {
				return errNoRowMoved
			}
		}
		return err
	}
	// A refusal is the trigger's, the guard's or row security's 42501; a
	// foreign key error or an empty update would prove nothing about the gate.
	refused := func(name, setup, statement string) {
		t.Helper()
		err := attempt(name, setup, statement)
		var pgErr *pgconn.PgError
		if !(errors.As(err, &pgErr) && pgErr.Code == "42501") {
			t.Fatalf("%s: not refused by the gate (err=%v)", name, err)
		}
		t.Logf("refused as expected: %s: %v", name, err)
	}
	// For a role under row security an update can also match no row because
	// the row is hidden; that counts only when a probe that bypasses row
	// security still finds the row in its tenant.
	refusedOrHidden := func(name, setup, statement, table, id, tenant string) {
		t.Helper()
		err := attempt(name, setup, statement)
		var pgErr *pgconn.PgError
		if !(errors.As(err, &pgErr) && pgErr.Code == "42501") && !errors.Is(err, errNoRowMoved) {
			t.Fatalf("%s: not refused (err=%v)", name, err)
		}
		var stillThere bool
		if probeErr := admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+table+` WHERE id = $1 AND tenant_id = $2)`, id, tenant).Scan(&stillThere); probeErr != nil || !stillThere {
			t.Fatalf("%s: the row left %s (%v)", name, tenant, probeErr)
		}
		t.Logf("refused as expected: %s: %v", name, err)
	}
	scope := func(tenant, subject string) string {
		return `SELECT set_config('app.tenant_id', '` + tenant + `', true), set_config('homelab.default_tenant_move_subject', '` + subject + `', true)`
	}
	asRole := func(role, tenant, subject string) string {
		return `SET LOCAL ROLE ` + role + `; ` + scope(tenant, subject)
	}
	// The cluster superuser bypasses row security, so only the triggers stand
	// between it and the change; it is not the owner, so the gate never opens.
	refused("207 without the move setting", scope(aliceHome, ""), `UPDATE stacks SET tenant_id = 'usr:auth0|alice' WHERE id = 's-a2'`)
	refused("207 with the move setting of another subject", scope(aliceHome, bob), `UPDATE stacks SET tenant_id = 'usr:auth0|alice' WHERE id = 's-a2'`)
	refused("207 for a row of another owner", scope(aliceHome, alice), `UPDATE stacks SET tenant_id = 'usr:auth0|alice' WHERE id = 's-b2'`)
	refused("207 into another tenant", scope("org_x", alice), `UPDATE stacks SET tenant_id = 'org_x' WHERE id = 's-a2'`)
	refused("153-155 jobs without the move setting", scope(aliceHome, ""), `UPDATE jobs SET tenant_id = 'usr:auth0|alice' WHERE id = 'j-a1'`)
	// 208's refresh triggers compare the written row's old and new tenant with
	// the scope (228, platform-ihyi6p), so a session that names the new tenant
	// as its own scope cannot take a row of another tenant either.
	refused("208 servers out of their scope into another tenant", scope("default", alice), `UPDATE servers SET tenant_id = 'usr:auth0|bob' WHERE id = 'v-empty'`)
	refused("208 servers taken by a superuser scoped to the new tenant", scope(aliceHome, ""), `UPDATE servers SET tenant_id = 'usr:auth0|alice' WHERE id = 'v-empty'`)
	refused("BYPASSRLS operator scoped to the new tenant takes a server", asRole("p1_bypass_operator", aliceHome, ""), `UPDATE servers SET tenant_id = 'usr:auth0|alice' WHERE id = 'v-empty'`)
	refused("208 active jobs taken by a superuser scoped to the new tenant", scope(aliceHome, ""), `UPDATE jobs SET tenant_id = 'usr:auth0|alice' WHERE id = 'j-b1'`)
	refused("superuser with the right setting on Alice's own stack", scope("default", alice), `UPDATE stacks SET tenant_id = 'usr:auth0|alice' WHERE id = 's-a2'`)
	refused("BYPASSRLS non-owner with the right setting", asRole("p1_bypass_operator", "default", alice), `UPDATE stacks SET tenant_id = 'usr:auth0|alice' WHERE id = 's-a2'`)
	// The owner itself, under Alice's setting, cannot take anyone else's row.
	refused("owner reassigns Bob's stack to Alice in the same UPDATE", asRole(ownerRole, "default", alice),
		`UPDATE stacks SET tenant_id = 'usr:auth0|alice', owner_subject_id = 'auth0|alice' WHERE id = 's-b2'`)
	refused("owner moves an empty-owner server under Alice's setting", asRole(ownerRole, "default", alice),
		`UPDATE servers SET tenant_id = 'usr:auth0|alice' WHERE id = 'v-empty'`)
	refused("owner moves Bob's job under Alice's setting", asRole(ownerRole, "default", alice),
		`UPDATE jobs SET tenant_id = 'usr:auth0|alice' WHERE id = 'j-b1'`)
	refused("owner moves Bob's backup schedule under Alice's setting", asRole(ownerRole, "default", alice),
		`UPDATE stack_backup_schedules SET tenant_id = 'usr:auth0|alice' WHERE stack_id = 's-b1'`)
	refused("owner repoints Bob's job at Alice's stack while moving it", asRole(ownerRole, "default", alice),
		`UPDATE jobs SET tenant_id = 'usr:auth0|alice', stack_id = 's-a1' WHERE id = 'j-b1'`)
	refused("owner moves Bob's guard reach state under Alice's setting", asRole(ownerRole, "default", alice),
		`UPDATE guard_reach_states SET tenant_id = 'usr:auth0|alice' WHERE worker_id = 'w-b1'`)
	refused("owner moves an empty-owner leased RIL card under Alice's setting", asRole(ownerRole, "default", alice),
		`UPDATE ril_action_cards SET tenant_id = 'usr:auth0|alice' WHERE id = 'rc-empty'`)
	// The application and runtime-system roles set the move setting themselves.
	for _, role := range []string{"techstack_application", "techstack_runtime_system"} {
		for _, tenant := range []string{"default", aliceHome} {
			refusedOrHidden(role+" moves a stack under "+tenant, asRole(role, tenant, alice),
				`UPDATE stacks SET tenant_id = 'usr:auth0|alice' WHERE id = 's-a2'`, "stacks", "s-a2", "default")
			refusedOrHidden(role+" moves a job under "+tenant, asRole(role, tenant, alice),
				`UPDATE jobs SET tenant_id = 'usr:auth0|alice' WHERE id = 'j-a1'`, "jobs", "j-a1", "default")
		}
		refused(role+" copies a stack into the victim's tenant from default", asRole(role, "default", alice),
			`INSERT INTO stacks (id, tenant_id, name, owner_subject_id) VALUES ('s-evil', 'usr:auth0|alice', 'evil', 'auth0|alice')`)
	}
	if n := count("default", `SELECT count(*) FROM stacks WHERE id IN ('s-a1', 's-a2', 's-b1', 's-b2')`); n != 4 {
		t.Fatalf("a refused attempt moved a stack: %d left in default", n)
	}
	// The move routine refuses every caller but the owner.
	if _, err := admin.ExecContext(ctx, `SELECT homelab_default_tenant_move('retired_by_run', ARRAY[$1], ARRAY[]::text[], false, NULL, NULL, NULL)`, run); err == nil ||
		!strings.Contains(err.Error(), "owner of the stack tables") {
		t.Fatalf("superuser call of the routine = %v", err)
	}
	// And the application role cannot reach the move routine.
	var appExecute bool
	if err := admin.QueryRowContext(ctx, `SELECT has_function_privilege('techstack_application',
		'homelab_default_tenant_move(text,text[],text[],boolean,text,text,text,text)', 'EXECUTE')`).Scan(&appExecute); err != nil || appExecute {
		t.Fatalf("application EXECUTE on the move routine = %v (%v)", appExecute, err)
	}

	// 2. The plan names the unacknowledged live Guard as the blocker.
	plan, err := move(false, "retired_by_run", []string{run}, nil, "")
	if err != nil {
		var where *pgconn.PgError
		if errors.As(err, &where) {
			t.Fatalf("plan: %v at %s", err, where.Where)
		}
		t.Fatalf("plan: %v", err)
	}
	if plan["state"] != "blocked" || plan["subjects"] != float64(1) ||
		plan["blocked"].(map[string]any)["blocked_worker_live_needs_guard_rebind"] != float64(1) {
		t.Fatalf("plan before the Guard acknowledged = %v", plan)
	}

	// The Guard acknowledges `guard-tenant-rebind stage` on its heartbeat.
	inDefault(`UPDATE workers SET resources_json = jsonb_build_object('guard_tenant_rebind', jsonb_build_object(
		'directive_id', 'trb_1', 'from_tenant_id', 'default', 'to_tenant_id', $2::text, 'subject_id', $1::text,
		'runtime_agent_id', 'w-a1', 'staged_at', now(), 'not_after', now() + interval '1 hour'))
		WHERE id = 'w-a1'`, alice, aliceHome)

	plan, err = move(false, "retired_by_run", []string{run}, nil, "")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	wantRows := map[string]float64{"stacks": 3, "homelabs": 1, "workers": 2, "servers": 1, "nodes": 1, "jobs": 1,
		"wallet_items": 2, "guard_reach_states": 1, "stack_backup_schedules": 1, "server_registry_outbox": 2}
	rows := plan["rows"].(map[string]any)
	for table, want := range wantRows {
		if rows[table] != want {
			t.Fatalf("plan rows[%s] = %v, want %v (plan %v)", table, rows[table], want, plan)
		}
	}
	if len(rows) != len(wantRows) || plan["rows_total"] != float64(15) || plan["blocked_total"] != float64(0) || plan["state"] != "planned" {
		t.Fatalf("plan = %v", plan)
	}
	deleted := plan["moved_deleted"].(map[string]any)
	live := plan["moved_live"].(map[string]any)
	if len(deleted) != 2 || deleted["stacks"] != float64(1) || deleted["wallet_items"] != float64(1) ||
		plan["moved_deleted_total"] != float64(2) || live["stacks"] != float64(2) || live["wallet_items"] != float64(1) {
		t.Fatalf("plan live/deleted split = live %v deleted %v", live, deleted)
	}
	if workers := plan["workers"].(map[string]any); workers["workers_live_rebind"] != float64(1) ||
		workers["workers_offline_moved"] != float64(1) || workers["workers_blocked_live_needs_guard_rebind"] != float64(0) ||
		plan["selection_mode"] != "retired_by_run" || plan["out_of_scope_rows"] != float64(0) {
		t.Fatalf("plan workers/selection = %v", plan)
	}
	digest, _ := plan["plan_digest"].(string)
	t.Logf("plan: %v", plan)

	// Every selection has a named mode and a real selector; all_real_owners
	// never runs without the exclusions. A subject without an active personal
	// home, and an excluded subject, are refused in every mode.
	for name, call := range map[string][2][]string{
		"retired_by_run without a run":     {{"retired_by_run"}, nil},
		"retired_by_run with a non-run":    {{"retired_by_run"}, {"not-a-run"}},
		"subjects without subjects":        {{"subjects"}, nil},
		"all_real_owners without excluded": {{"all_real_owners"}, nil},
		"unknown mode":                     {{"everyone"}, nil},
	} {
		if _, err := move(false, call[0][0], call[1], nil, ""); err == nil || !strings.Contains(err.Error(), "REFUSED") {
			t.Fatalf("%s = %v", name, err)
		}
	}
	fixturePlan, err := move(false, "subjects", []string{fixture}, nil, "")
	if err != nil || fixturePlan["blocked"].(map[string]any)["personal_home_not_active"] != float64(1) {
		t.Fatalf("subject without a personal home = %v (%v)", fixturePlan, err)
	}
	excludedPlan, err := move(false, "subjects", []string{alice}, []string{alice}, "")
	if err != nil || excludedPlan["blocked"].(map[string]any)["subject_not_a_real_person"] != float64(1) {
		t.Fatalf("excluded subject plan = %v (%v)", excludedPlan, err)
	}
	// A member login of the owner (the lane's) plans the same after SET ROLE.
	var ownerPlanRaw string
	func() {
		tx, err := admin.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE `+ownerRole); err != nil {
			t.Fatal(err)
		}
		if err := tx.QueryRowContext(ctx, `SELECT homelab_default_tenant_move('retired_by_run', ARRAY[$1], ARRAY[]::text[], false, NULL, NULL, NULL)::text`, run).Scan(&ownerPlanRaw); err != nil {
			t.Fatalf("owner-role plan: %v", err)
		}
	}()
	if !strings.Contains(ownerPlanRaw, digest) || strings.Contains(ownerPlanRaw, alice) {
		t.Fatalf("owner-role plan = %s", ownerPlanRaw)
	}

	// 3. An apply with a stale digest changes nothing.
	if _, err := move(true, "retired_by_run", []string{run}, nil, strings.Repeat("0", 64)); err == nil || !strings.Contains(err.Error(), "PLAN_MISMATCH") {
		t.Fatalf("stale digest apply = %v", err)
	}
	if n := count("default", `SELECT count(*) FROM stacks WHERE owner_subject_id = $1`, alice); n != 3 {
		t.Fatalf("a refused apply moved stacks: %d left", n)
	}

	// 4. The apply moves exactly Alice's graph.
	applied, err := move(true, "retired_by_run", []string{run}, nil, digest)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if applied["state"] != "moved" || applied["rows_total"] != float64(15) || applied["plan_digest"] != digest ||
		applied["moved_deleted_total"] != float64(2) {
		t.Fatalf("apply = %v", applied)
	}
	t.Logf("apply: %v", applied)
	for table, want := range map[string]int{"stacks": 3, "homelabs": 1, "workers": 2, "servers": 1, "nodes": 1, "jobs": 1,
		"wallet_items": 2, "guard_reach_states": 1, "stack_backup_schedules": 1, "server_registry_outbox": 2} {
		if n := count(aliceHome, `SELECT count(*) FROM `+table+` WHERE tenant_id = $1`, aliceHome); n != want {
			t.Fatalf("%s under %s = %d, want %d", table, aliceHome, n, want)
		}
	}
	if n := count("default", `SELECT (SELECT count(*) FROM stacks WHERE owner_subject_id = $1) + (SELECT count(*) FROM workers WHERE owner_subject_id = $1)`, alice); n != 0 {
		t.Fatalf("%d of Alice's rows are left in default", n)
	}
	if n := count(aliceHome, `SELECT count(*) FROM server_registry_outbox
		WHERE server_id = 'v-a1' AND published_at IS NULL AND payload_json ->> 'revision' = aggregate_revision::text`); n != 2 {
		t.Fatalf("moved registry history lost its revision/payload or was marked delivered: %d", n)
	}
	if n := count("default", `SELECT count(*) FROM server_registry_outbox WHERE server_id = 'v-b1' AND published_at IS NULL`); n != 1 {
		t.Fatal("Bob's registry history changed")
	}
	if after := bobDigest(); after != bobBefore {
		t.Fatal("Bob's rows changed")
	}
	if n := count("default", `SELECT count(*) FROM stacks WHERE tenant_id = 'default'`); n != 2 {
		t.Fatalf("default keeps %d stacks, want Bob's live and deleted one", n)
	}
	if n := count("default", `SELECT count(*) FROM wallet_items WHERE tenant_id = 'default' AND id = 'wi-b2'`); n != 1 {
		t.Fatal("the dependent of Bob's deleted stack moved")
	}
	// The projections the triggers keep now name usr:<sub>, and the moved ids
	// left nothing behind under default.
	var directory, maintenance, staleMaintenance int
	if err := admin.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM stack_tenant_directory WHERE tenant_id = $1),
		(SELECT count(*) FROM techstack_maintenance_enumeration WHERE tenant_id = $1),
		(SELECT count(*) FROM techstack_maintenance_enumeration WHERE tenant_id = 'default' AND target_id IN ('w-a1', 's-a1'))`,
		aliceHome).Scan(&directory, &maintenance, &staleMaintenance); err != nil {
		t.Fatal(err)
	}
	if directory != 1 || maintenance != 2 || staleMaintenance != 0 {
		t.Fatalf("projections after the move: directory=%d maintenance=%d stale=%d", directory, maintenance, staleMaintenance)
	}
	// The audit row.
	var audits int
	var auditActor, auditRun, auditDigest, auditFrom, auditTo string
	var auditCounts []byte
	if err := admin.QueryRowContext(ctx, `SELECT count(*) OVER (), actor, run_id, plan_digest, from_tenant, to_tenant, counts::text
		FROM homelab_default_tenant_moves WHERE subject_id = $1`, alice).Scan(&audits, &auditActor, &auditRun, &auditDigest, &auditFrom, &auditTo, &auditCounts); err != nil {
		t.Fatal(err)
	}
	var auditRows map[string]map[string]float64
	_ = json.Unmarshal(auditCounts, &auditRows)
	if audits != 1 || auditActor != "stream5-test" || auditRun != "run-1" || auditDigest != digest || auditFrom != "default" ||
		auditTo != aliceHome || auditRows["moved"]["stacks"] != 3 || auditRows["moved"]["workers"] != 2 ||
		auditRows["moved_deleted"]["stacks"] != 1 {
		t.Fatalf("audit = %d %s %s %s %s %s %s", audits, auditActor, auditRun, auditDigest, auditFrom, auditTo, auditCounts)
	}
	if _, err := admin.ExecContext(ctx, `DELETE FROM homelab_default_tenant_moves`); err == nil {
		t.Fatal("the audit is not append-only")
	}
	if _, err := admin.ExecContext(ctx, `TRUNCATE homelab_default_tenant_moves`); err == nil {
		t.Fatal("the audit can be truncated")
	}
	// The move setting never outlives its transaction on a pooled connection.
	conn, err := owner.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	pooled, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var plannedInside string
	if err := pooled.QueryRowContext(ctx, `SELECT homelab_default_tenant_move('retired_by_run', ARRAY[$1], ARRAY[]::text[], false, NULL, NULL, NULL)::text`, run).Scan(&plannedInside); err != nil {
		t.Fatal(err)
	}
	if _, err := pooled.ExecContext(ctx, `SELECT set_config('homelab.default_tenant_move_subject', $1, true)`, alice); err != nil {
		t.Fatal(err)
	}
	if err := pooled.Commit(); err != nil {
		t.Fatal(err)
	}
	var leaked sql.NullString
	if err := conn.QueryRowContext(ctx, `SELECT NULLIF(current_setting('homelab.default_tenant_move_subject', true), '')`).Scan(&leaked); err != nil || leaked.Valid {
		t.Fatalf("the move setting survived its transaction: %v (%v)", leaked, err)
	}
	// Nothing of the exemption outlives the apply: no move policy, every
	// tenant-scope trigger enabled.
	var movePolicies, disabledTriggers int
	if err := admin.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM pg_policy WHERE polname = 'homelab_default_tenant_move'),
		(SELECT count(*) FROM pg_trigger t JOIN unnest(homelab_default_tenant_move_scope_triggers()) AS entry
		   ON t.tgrelid = to_regclass(split_part(entry, '.', 1)) AND t.tgname = split_part(entry, '.', 2)
		 WHERE t.tgenabled <> 'O')`).Scan(&movePolicies, &disabledTriggers); err != nil || movePolicies != 0 || disabledTriggers != 0 {
		t.Fatalf("after the apply: %d move policies, %d disabled scope triggers (%v)", movePolicies, disabledTriggers, err)
	}
	var scopeTriggers int
	if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_trigger t JOIN unnest(homelab_default_tenant_move_scope_triggers()) AS entry
		ON t.tgrelid = to_regclass(split_part(entry, '.', 1)) AND t.tgname = split_part(entry, '.', 2)`).Scan(&scopeTriggers); err != nil || scopeTriggers != 11 {
		t.Fatalf("scope triggers known to the routine and present: %d (%v)", scopeTriggers, err)
	}
	// The exemption ended with the routine: the triggers refuse again.
	refused("207 after the move", scope(aliceHome, ""), `UPDATE stacks SET tenant_id = 'usr:auth0|alice' WHERE id = 's-b2'`)

	// 5. A second apply moves nothing.
	again, err := move(true, "retired_by_run", []string{run}, nil, digest)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if again["state"] != "nothing_to_move" || again["rows_total"] != float64(0) {
		t.Fatalf("second apply = %v", again)
	}
	if err := admin.QueryRowContext(ctx, `SELECT count(*) FROM homelab_default_tenant_moves`).Scan(&audits); err != nil || audits != 1 {
		t.Fatalf("audit rows after the second apply = %d (%v)", audits, err)
	}
	if after := bobDigest(); after != bobBefore {
		t.Fatal("Bob's rows changed on the second apply")
	}

	// 6. Acceptance of the CEO scope: every real owner leaves `default`. The
	// fixture subject is excluded; Bob's Guard was never seen, so it moves
	// with his stack without a rebind; the empty-owner server stays.
	excludedSubjects := []string{fixture}
	everyone, err := move(false, "all_real_owners", nil, excludedSubjects, "")
	if err != nil {
		t.Fatalf("all real owners plan: %v", err)
	}
	t.Logf("all real owners plan: %v", everyone)
	if everyone["subjects"] != float64(1) || everyone["rows_total"] != float64(9) || everyone["blocked_total"] != float64(0) ||
		everyone["real_owner_rows_in_default"] != float64(3) ||
		everyone["workers"].(map[string]any)["workers_offline_moved"] != float64(1) ||
		everyone["moved_deleted"].(map[string]any)["stacks"] != float64(1) {
		t.Fatalf("all real owners plan = %v", everyone)
	}
	movedEveryone, err := move(true, "all_real_owners", nil, excludedSubjects, everyone["plan_digest"].(string))
	if err != nil || movedEveryone["state"] != "moved" || movedEveryone["real_owner_rows_in_default"] != float64(0) {
		t.Fatalf("all real owners apply = %v (%v)", movedEveryone, err)
	}
	t.Logf("all real owners apply: %v", movedEveryone)
	replan, err := move(false, "all_real_owners", nil, excludedSubjects, "")
	if err != nil || replan["rows_total"] != float64(0) || replan["real_owner_rows_in_default"] != float64(0) || replan["state"] != "nothing_to_move" {
		t.Fatalf("re-plan after moving every real owner = %v (%v)", replan, err)
	}
	var bobMode string
	var bobSelected, bobExcluded int
	if err := admin.QueryRowContext(ctx, `SELECT selection_mode, selected_count, excluded_count FROM homelab_default_tenant_moves WHERE subject_id = $1`,
		bob).Scan(&bobMode, &bobSelected, &bobExcluded); err != nil || bobMode != "all_real_owners" || bobSelected != 1 || bobExcluded != 1 {
		t.Fatalf("Bob's audit row = %s %d %d (%v)", bobMode, bobSelected, bobExcluded, err)
	}
	if n := count("default", `SELECT count(*) FROM servers WHERE id = 'v-empty'`); n != 1 {
		t.Fatal("the empty-owner server left default")
	}

	// 7. One configured project tenant as the source: Carol's rows there move
	// to her own tenant; Dave's rows there stay; Dave, a member of that
	// tenant, is refused; org_* and usr:* sources are refused.
	const carol, dave, project = "auth0|carol", "auth0|dave", "proj-x"
	carolHome := "usr:" + carol
	for _, user := range []string{carol, dave} {
		pinExec(t, ctx, admin, `INSERT INTO techstack_users (id) VALUES ($1)`, user)
	}
	for _, tenant := range []string{project, "org_x", carolHome} {
		pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_tenants (id, display_name, kind, status) VALUES ($1, $1, 'saas', 'active')`, tenant)
	}
	pinExecInTenant(t, ctx, owner, carolHome, membership, carolHome, carol, "active", `{}`)
	pinExecInTenant(t, ctx, owner, project, membership, project, dave, "active", `{}`)
	pinExecInTenant(t, ctx, owner, project, `INSERT INTO stacks (id, tenant_id, name, owner_subject_id) VALUES ('s-c1', $1, 'carol', $2), ('s-d1', $1, 'dave', $3)`, project, carol, dave)
	pinExecInTenant(t, ctx, owner, project, `INSERT INTO workers (id, tenant_id, hostname, owner_subject_id, stack_id, approved, status) VALUES ('w-c1', $1, 'c1', $2, 's-c1', true, 'online')`, project, carol)
	pinExecInTenant(t, ctx, owner, "org_x", `INSERT INTO stacks (id, tenant_id, name, owner_subject_id) VALUES ('s-o1', 'org_x', 'org', $1)`, carol)
	// The worker was last written over 5 minutes ago and never seen: not live.
	pinExec(t, ctx, admin, `ALTER TABLE workers DISABLE TRIGGER set_workers_updated_at`)
	pinExec(t, ctx, admin, `UPDATE workers SET updated_at = now() - interval '1 hour' WHERE id = 'w-c1'`)
	pinExec(t, ctx, admin, `ALTER TABLE workers ENABLE TRIGGER set_workers_updated_at`)
	moveFrom := func(apply bool, selector []string, from, digest string) (map[string]any, error) {
		tx, err := owner.BeginTx(ctx, &sql.TxOptions{ReadOnly: !apply})
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		var expected, actor, runID any
		if apply {
			expected, actor, runID = digest, "stream5-test", "run-2"
		}
		var raw string
		if err := tx.QueryRowContext(ctx, `SELECT homelab_default_tenant_move('subjects', $1, ARRAY[]::text[], $2, $3, $4, $5, $6)::text`,
			selector, apply, expected, actor, runID, from).Scan(&raw); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		if strings.Contains(raw, carol) || strings.Contains(raw, project) || strings.Contains(raw, "s-c1") {
			t.Fatalf("the move printed a subject, a tenant or an id: %s", raw)
		}
		var out map[string]any
		return out, json.Unmarshal([]byte(raw), &out)
	}
	for _, source := range []string{"org_x", bobHome, "no-such-tenant"} {
		if _, err := moveFrom(false, []string{carol}, source, ""); err == nil || !strings.Contains(err.Error(), "REFUSED") {
			t.Fatalf("source %q = %v", source, err)
		}
	}
	if _, err := move(false, "all_real_owners", nil, []string{fixture}, ""); err != nil {
		t.Fatal(err)
	}
	daveFromProject, err := moveFrom(false, []string{dave}, project, "")
	if err != nil || daveFromProject["blocked"].(map[string]any)["subject_is_member_of_source"] != float64(1) {
		t.Fatalf("member of the source = %v (%v)", daveFromProject, err)
	}
	// The source setting does not open the gate for anyone but the owner,
	// and the gate itself never admits an org_* source.
	sourceScope := func(role, tenant, source string) string {
		prefix := ""
		if role != "" {
			prefix = `SET LOCAL ROLE ` + role + `; `
		}
		return prefix + scope(tenant, carol) + `; SELECT set_config('homelab.tenant_move_source', '` + source + `', true)`
	}
	for _, role := range []string{"techstack_application", "techstack_runtime_system"} {
		refusedOrHidden(role+" sets the source setting", sourceScope(role, project, project),
			`UPDATE stacks SET tenant_id = 'usr:auth0|carol' WHERE id = 's-c1'`, "stacks", "s-c1", project)
	}
	refused("BYPASSRLS non-owner sets the source setting", sourceScope("p1_bypass_operator", project, project),
		`UPDATE stacks SET tenant_id = 'usr:auth0|carol' WHERE id = 's-c1'`)
	refused("owner names an org source", sourceScope(ownerRole, "org_x", "org_x"),
		`UPDATE stacks SET tenant_id = 'usr:auth0|carol' WHERE id = 's-o1'`)
	refused("owner moves Dave's stack from the project under Carol's setting", sourceScope(ownerRole, project, project),
		`UPDATE stacks SET tenant_id = 'usr:auth0|carol' WHERE id = 's-d1'`)

	carolPlan, err := moveFrom(false, []string{carol}, project, "")
	if err != nil || carolPlan["state"] != "planned" || carolPlan["rows_total"] != float64(2) || carolPlan["source"] != "configured" ||
		carolPlan["selected_owner_rows_in_source"] != float64(2) ||
		carolPlan["workers"].(map[string]any)["workers_offline_moved"] != float64(1) {
		t.Fatalf("plan from the project tenant = %v (%v)", carolPlan, err)
	}
	carolApplied, err := moveFrom(true, []string{carol}, project, carolPlan["plan_digest"].(string))
	if err != nil || carolApplied["state"] != "moved" || carolApplied["selected_owner_rows_in_source"] != float64(0) {
		t.Fatalf("apply from the project tenant = %v (%v)", carolApplied, err)
	}
	t.Logf("apply from a configured tenant: %v", carolApplied)
	carolReplan, err := moveFrom(false, []string{carol}, project, "")
	if err != nil || carolReplan["rows_total"] != float64(0) || carolReplan["selected_owner_rows_in_source"] != float64(0) {
		t.Fatalf("re-plan from the project tenant = %v (%v)", carolReplan, err)
	}
	if n := count(project, `SELECT count(*) FROM stacks WHERE id = 's-d1' AND tenant_id = $1`, project); n != 1 {
		t.Fatal("Dave's stack left the project tenant")
	}
	if n := count(carolHome, `SELECT (SELECT count(*) FROM stacks WHERE id = 's-c1') + (SELECT count(*) FROM workers WHERE id = 'w-c1')`); n != 2 {
		t.Fatalf("Carol's home holds %d of her 2 rows", n)
	}
	if n := count("org_x", `SELECT count(*) FROM stacks WHERE id = 's-o1'`); n != 1 {
		t.Fatal("the org row moved")
	}
	var carolSource string
	if err := admin.QueryRowContext(ctx, `SELECT from_tenant FROM homelab_default_tenant_moves WHERE subject_id = $1`, carol).Scan(&carolSource); err != nil || carolSource != project {
		t.Fatalf("Carol's audit source = %q (%v)", carolSource, err)
	}
}

var errNoRowMoved = errors.New("no row moved")

func TestIntegrationHostedBreakglassCutoverPreservesClaimedCustody(t *testing.T) {
	database := openTestDB(t)
	ctx := context.Background()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	migration, err := migrationsFS.ReadFile("migrations/226_hosted_breakglass_operator_tenant.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind       string
		claimed    bool
		wantTenant string
	}{
		{"saas", true, "ops:break-glass"},
		{"self_hosted", true, "integration-breakglass-source"},
		{"saas", false, "integration-breakglass-source"},
	} {
		t.Run(fmt.Sprintf("%s-claimed-%t", tc.kind, tc.claimed), func(t *testing.T) {
			tx, err := database.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id','integration-breakglass-source',true)`); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO techstack_tenants(id,display_name,kind) VALUES ('integration-breakglass-source','Synthetic operator cutover',$1)`, tc.kind); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO breakglass_admin(id,tenant_id,email,password_hash,metadata_json) VALUES ('breakglassroot0','integration-breakglass-source','operator@example.test','synthetic-password-hash',jsonb_build_object('claimed',$1::boolean,'show_password','old-envelope','show_until','2030-01-01','custody_marker','preserved'))`, tc.claimed); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
				t.Fatal(err)
			}
			// Reapplying converges without creating or changing another credential.
			if _, err := tx.ExecContext(ctx, string(migration)); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id',$1,true)`, tc.wantTenant); err != nil {
				t.Fatal(err)
			}
			var email, hash, marker string
			var envelope bool
			if err := tx.QueryRowContext(ctx, `SELECT email,password_hash,metadata_json->>'custody_marker',metadata_json ? 'show_password' FROM breakglass_admin WHERE tenant_id=$1`, tc.wantTenant).Scan(&email, &hash, &marker, &envelope); err != nil {
				t.Fatal(err)
			}
			if email != "operator@example.test" || hash != "synthetic-password-hash" || marker != "preserved" {
				t.Fatalf("custody changed: email=%s marker=%s", email, marker)
			}
			if envelope != (tc.wantTenant != "ops:break-glass") {
				t.Fatalf("bootstrap envelope present = %t", envelope)
			}
		})
	}
}
