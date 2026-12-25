package db

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"database/sql"
	"errors"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/core"
	"sync/atomic"
)

func TestIntegrationMigrateSerializesConcurrentStarters(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	// Migrations 151+ qualify public.* explicitly and require a non-bypass
	// owner, so concurrent starters share one fresh isolated database.
	target, _, _ := newForwardBatchDatabase(t, ctx, dsn)
	target.SetMaxOpenConns(2)

	starters := []*DB{target, target}
	start := make(chan struct{})
	errs := make(chan error, len(starters))
	var wg sync.WaitGroup
	for index, starter := range starters {
		wg.Add(1)
		go func(index int, starter *DB) {
			defer wg.Done()
			<-start
			if err := starter.Migrate(ctx); err != nil {
				errs <- fmt.Errorf("starter %d: %w", index+1, err)
			}
		}(index, starter)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	var applied, distinct int
	if err := starters[0].QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT version)
		FROM schema_migrations
	`).Scan(&applied, &distinct); err != nil {
		t.Fatalf("read migration tracker: %v", err)
	}
	if applied == 0 || applied != distinct {
		t.Fatalf("migration tracker rows = %d, distinct versions = %d", applied, distinct)
	}
	assertMigrationCountMatchesEmbeddedFiles(t, applied)
}

func assertMigrationCountMatchesEmbeddedFiles(t *testing.T, applied int) {
	t.Helper()
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}
	want := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			want++
		}
	}
	if applied != want {
		t.Fatalf("applied migrations = %d, want %d embedded files", applied, want)
	}
}

const selfDisclosureCutoverMigration = "222_operator_self_disclosure_v2_cutover.sql"

// The trace pauses the real store immediately after its mode SELECT completes
// (or after the query prefix names), with the transaction and shared lock still
// held. No production pause hook or database substitute is needed to exercise
// the exact writer/cutover race. It also counts deadlock victims it observed.
type disclosureModePause struct {
	prefix    string
	armed     atomic.Bool
	deadlocks atomic.Int32
	read      chan struct{}
	resume    chan struct{}
}
type disclosureModeQueryKey struct{}

func (p *disclosureModePause) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	prefix := p.prefix
	if prefix == "" {
		prefix = "SELECT write_v2 FROM operator_self_disclosure_schema_mode"
	}
	return context.WithValue(ctx, disclosureModeQueryKey{}, strings.HasPrefix(data.SQL, prefix))
}
func (p *disclosureModePause) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	var deadlock *pgconn.PgError
	if errors.As(data.Err, &deadlock) && deadlock.Code == "40P01" {
		p.deadlocks.Add(1)
	}
	mode, _ := ctx.Value(disclosureModeQueryKey{}).(bool)
	if mode && p.armed.CompareAndSwap(true, false) {
		close(p.read)
		select {
		case <-p.resume:
		case <-ctx.Done():
		}
	}
}

func TestIntegrationOperatorSelfDisclosureSchemaCutover(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	// A configured but unusable cluster is a failure, never a silent skip.
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	preflight := stdlib.OpenDB(*cfg)
	var superuser bool
	err = preflight.QueryRowContext(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname=current_user`).Scan(&superuser)
	_ = preflight.Close()
	if err != nil || !superuser {
		t.Fatalf("local migration fixture requires a superuser to provision its NOBYPASSRLS owner: superuser=%v err=%v", superuser, err)
	}
	target, admin, databaseName := newForwardBatchDatabase(t, ctx, dsn)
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
	pinApplyMigrationsBefore(t, ctx, target, "218_")
	var owner string
	var bypass bool
	if err := target.QueryRowContext(ctx, `SELECT current_user, rolsuper OR rolbypassrls FROM pg_roles WHERE rolname=current_user`).Scan(&owner, &bypass); err != nil || bypass {
		t.Fatalf("migration owner posture: %s bypass=%v err=%v", owner, bypass, err)
	}
	var pin ExpectedDatabaseIdentity
	if err := target.QueryRowContext(ctx, `SELECT current_database(), system_identifier::text FROM pg_control_system()`).Scan(&pin.DatabaseName, &pin.SystemIdentifier); err != nil {
		t.Fatal(err)
	}
	if err := target.VerifyMigrationsAtFloor(ctx, pin, 218); !errors.Is(err, ErrSchemaFloorUnmet) {
		t.Fatalf("218 floor admitted the 216 schema: %v", err)
	}
	pinApplyMigration(t, ctx, target, "218_operator_self_disclosure_schema_mode.sql")
	// The floor requires embedded identities, not an invented 217 row.
	if err := target.VerifyMigrationsAtFloor(ctx, pin, 218); err != nil {
		t.Fatalf("non-contiguous 216 -> 218 floor: %v", err)
	}
	if err := target.VerifyMigrationsAtFloor(ctx, pin, 219); !errors.Is(err, ErrSchemaFloorUnmet) {
		t.Fatalf("219 floor admitted the 218 schema: %v", err)
	}
	pinApplyMigration(t, ctx, target, "219_app_update_automatic_authority.additive.sql")
	if err := target.VerifyMigrationsAtFloor(ctx, pin, 219); err != nil {
		t.Fatalf("219 floor after applying 218 + 219: %v", err)
	}
	pinApplyMigration(t, ctx, target, "221_security_update_policies.additive.sql")
	if err := target.VerifyMigrationsAtFloor(ctx, pin, 221); err != nil {
		t.Fatalf("221 floor after applying 218 + 219 + 221: %v", err)
	}
	// Release 1b pods serve only once the 222 flip and backfill committed.
	const selfDisclosureFloor = 222
	if err := target.VerifyMigrationsAtFloor(ctx, pin, selfDisclosureFloor); !errors.Is(err, ErrSchemaFloorUnmet) {
		t.Fatalf("222 floor admitted the 221 schema: %v", err)
	}
	cutoverBody, err := migrationsFS.ReadFile("migrations/" + selfDisclosureCutoverMigration)
	if err != nil {
		t.Fatal(err)
	}
	// Idempotent seed must never reset a previously flipped singleton.
	body, err := migrationsFS.ReadFile("migrations/218_operator_self_disclosure_schema_mode.sql")
	if err != nil {
		t.Fatal(err)
	}
	pinExec(t, ctx, target.DB, string(body))
	var mode, rowSecurity bool
	if err := target.QueryRowContext(ctx, `SELECT write_v2, (SELECT relrowsecurity FROM pg_class WHERE oid='operator_self_disclosure_schema_mode'::regclass) FROM operator_self_disclosure_schema_mode WHERE id`).Scan(&mode, &rowSecurity); err != nil || mode || rowSecurity {
		t.Fatalf("218 singleton mode=%v RLS=%v err=%v", mode, rowSecurity, err)
	}
	for _, role := range []string{"techstack_application", "homelab_application", "techstack_runtime_system", "homelab_runtime_system"} {
		var read, write bool
		if err := admin.QueryRowContext(ctx, `SELECT has_table_privilege($1,'operator_self_disclosure_schema_mode','SELECT'), has_table_privilege($1,'operator_self_disclosure_schema_mode','INSERT,UPDATE,DELETE')`, role).Scan(&read, &write); err != nil || !read || write {
			t.Fatalf("218 role %s read=%v write=%v err=%v", role, read, write, err)
		}
	}
	// At migration 221, post-221 capability functions (e.g. migration 234) do
	// not exist yet; verify the mode-table policy here and full capability
	// installation once the remaining migrations apply after the 222 cutover.
	policy, err := loadApplicationPolicy(ctx, target.DB, false)
	if err != nil {
		t.Fatal(err)
	}
	var modeOID int64
	if err := target.QueryRowContext(ctx, `SELECT 'operator_self_disclosure_schema_mode'::regclass::oid::bigint`).Scan(&modeOID); err != nil {
		t.Fatal(err)
	}
	if privileges := policy.Tables[modeOID]; len(privileges) != 1 || !privileges["SELECT"] {
		t.Fatalf("mode policy = %v", privileges)
	}
	principal := prepareDisclosureApplicationPre222(t, ctx, target, admin, owner, databaseName)
	if err := VerifyApplicationPrivileges(ctx, target.DB, principal, false); err != nil {
		t.Fatalf("218 VerifyApplicationPrivileges (no excess): %v", err)
	}

	tenants := []string{"disclosure-tenant-a", "disclosure-tenant-b"}
	originalTime := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	for _, tenant := range tenants {
		pinExecInTenant(t, ctx, target.DB, tenant, `INSERT INTO techstack_tenants(id,display_name) VALUES($1,$1)`, tenant)
		for _, experience := range []string{"hands-off", "guided", "curious", "techie", "expert"} {
			pinExecInTenant(t, ctx, target.DB, tenant, `INSERT INTO operator_self_disclosures(id,tenant_id,owner_subject_id,source,disclosure_json,updated_at) VALUES($1,$2,$3,'homelab',jsonb_build_object('experience',$3::text),$4)`, uuid.NewString(), tenant, experience, originalTime)
		}
	}
	store := controlplane.NewPostgresStore(target.DB)
	before, err := store.GetOperatorSelfDisclosure(ctx, tenants[0], "curious")
	if err != nil || before.Disclosure.Experience != "curious" || before.Disclosure.TechAffinity != "" || before.Disclosure.SchemaMode != "" {
		t.Fatalf("legacy GET must omit v2 fields for pre-1a pod compatibility: %+v %v", before, err)
	}
	expected := &controlplane.OperatorSelfDisclosureValue{Source: before.Source, Disclosure: before.Disclosure}
	_, err = store.UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[0], "curious", core.OperatorSelfDisclosure{SetupAutonomy: "manual"}), nil)
	if !errors.Is(err, controlplane.ErrSelfDisclosureV2Disabled) {
		t.Fatalf("pre-flip autonomy must be rejected: %v", err)
	}

	// Missing singleton is defensively legacy, without dropping an answer.
	pinExec(t, ctx, target.DB, `DELETE FROM operator_self_disclosure_schema_mode`)
	_, err = store.UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[0], "missing-mode", core.OperatorSelfDisclosure{TechAffinity: "builder"}), nil)
	if err != nil {
		t.Fatalf("missing singleton fallback: %v", err)
	}
	var legacy bool
	if err := admin.QueryRowContext(ctx, `SELECT disclosure_json->>'experience'='techie' AND NOT disclosure_json ? 'tech_affinity' FROM operator_self_disclosures WHERE owner_subject_id='missing-mode'`).Scan(&legacy); err != nil || !legacy {
		t.Fatalf("legacy-only JSON: %v %v", legacy, err)
	}
	pinExec(t, ctx, target.DB, string(body))

	// One writer pauses after observing false. The exclusive migration must
	// wait for its legacy commit, then backfill that just-committed value.
	pause := &disclosureModePause{read: make(chan struct{}), resume: make(chan struct{})}
	pause.armed.Store(true)
	pausedCfg := cfg.Copy()
	pausedCfg.Database = databaseName
	// Only the database fixture administrator provisions this separate
	// connection. Actual writes execute as the restricted application login.
	pausedCfg.User, pausedCfg.Password = principal.Role, disclosureApplicationPassword(t, ctx, admin, principal.Role)
	pausedCfg.Tracer = pause
	pausedDB := stdlib.OpenDB(*pausedCfg)
	defer pausedDB.Close()
	writerDone := make(chan error, 1)
	go func() {
		_, err := controlplane.NewPostgresStore(pausedDB).UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[0], "paused-writer", core.OperatorSelfDisclosure{Experience: "techie"}), nil)
		writerDone <- err
	}()
	select {
	case <-pause.read:
	case err := <-writerDone:
		t.Fatalf("writer did not reach mode read: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	resumed := false
	defer func() {
		if !resumed {
			close(pause.resume)
		}
	}()
	cutoverDone := make(chan error, 1)
	var cutoverPID int
	cutover, err := target.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cutover.Rollback()
	if err := cutover.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&cutoverPID); err != nil {
		t.Fatal(err)
	}
	go func() {
		// The shipped file through the shared runner, exactly as db.Migrate
		// applies it: the exclusive advisory lock is its first statement.
		err := executePendingMigration(ctx, cutover, selfDisclosureCutoverMigration, cutoverBody)
		if err == nil {
			_, err = cutover.ExecContext(ctx, "INSERT INTO schema_migrations(version) VALUES($1)", selfDisclosureCutoverMigration)
		}
		if err == nil {
			err = cutover.Commit()
		}
		cutoverDone <- err
	}()
	waitDisclosureAdvisoryBlocked(t, ctx, admin, cutoverPID, cutoverDone)
	close(pause.resume)
	resumed = true
	if err := <-writerDone; err != nil {
		t.Fatalf("paused unconditional write: %v", err)
	}
	if err := <-cutoverDone; err != nil {
		t.Fatalf("222 NOBYPASSRLS cutover: %v", err)
	}
	if err := target.VerifyMigrationsAtFloor(ctx, pin, selfDisclosureFloor); err != nil {
		t.Fatalf("222 floor after cutover: %v", err)
	}

	rows, err := admin.QueryContext(ctx, `SELECT owner_subject_id, disclosure_json->>'tech_affinity', coalesce(disclosure_json->>'setup_autonomy',''), updated_at FROM operator_self_disclosures WHERE owner_subject_id IN ('hands-off','guided','curious','techie','expert') ORDER BY tenant_id,owner_subject_id`)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for rows.Next() {
		var experience, affinity, autonomy string
		var updated time.Time
		if err := rows.Scan(&experience, &affinity, &autonomy, &updated); err != nil {
			t.Fatal(err)
		}
		if affinity != core.SelfDisclosureTechAffinity(experience) || autonomy != "" || !updated.Equal(originalTime) {
			t.Fatalf("backfill invented preference or changed timestamp: %s %s %s %s", experience, affinity, autonomy, updated)
		}
		count++
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if count != 10 {
		t.Fatalf("FORCE RLS backfill updated %d records, want 10", count)
	}
	paused, err := store.GetOperatorSelfDisclosure(ctx, tenants[0], "paused-writer")
	if err != nil || paused.Disclosure.TechAffinity != "builder" || paused.Disclosure.SchemaMode != "v2" {
		t.Fatalf("paused legacy write escaped backfill: %+v %v", paused, err)
	}
	after, err := store.GetOperatorSelfDisclosure(ctx, tenants[0], "curious")
	if err != nil || after.Disclosure.Experience != "guided" || after.Disclosure.SchemaMode != "v2" {
		t.Fatalf("v2 old-UI projection: %+v %v", after, err)
	}
	// The pre-backfill expected document spans the exact migration boundary.
	changed := disclosureWrite(tenants[0], "curious", core.OperatorSelfDisclosure{Experience: "expert", SetupAutonomy: "assisted"})
	saved, err := store.UpsertOperatorSelfDisclosure(ctx, changed, expected)
	if err != nil {
		t.Fatalf("migration-induced CAS conflict: %v", err)
	}
	if _, err := store.UpsertOperatorSelfDisclosure(ctx, changed, expected); !errors.Is(err, controlplane.ErrConflict) {
		t.Fatalf("genuine concurrent edit must conflict: %v", err)
	}
	// Old UI's {...stored, experience:newLevel} echoes stale affinity.
	echoed := saved.Disclosure
	echoed.Experience = "hands-off"
	oldUI, err := store.UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[0], "curious", echoed), nil)
	if err != nil || oldUI.Disclosure.TechAffinity != "starter" || oldUI.Disclosure.SetupAutonomy != "assisted" {
		t.Fatalf("old UI lost edit/autonomy: %+v %v", oldUI, err)
	}
	noEcho, err := store.UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[0], "curious", core.OperatorSelfDisclosure{Experience: "techie"}), nil)
	if err != nil || noEcho.Disclosure.SetupAutonomy != "assisted" {
		t.Fatalf("stored autonomy lost: %+v %v", noEcho, err)
	}
	var canonical bool
	if err := admin.QueryRowContext(ctx, `SELECT NOT disclosure_json ? 'experience' AND NOT disclosure_json ? 'schema_mode' AND disclosure_json->>'tech_affinity'='builder' FROM operator_self_disclosures WHERE tenant_id=$1 AND owner_subject_id='curious'`, tenants[0]).Scan(&canonical); err != nil || !canonical {
		t.Fatalf("noncanonical v2 JSON: %v %v", canonical, err)
	}
	tx, err := target.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.tenant_id',$1,true)`, tenants[0]); err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE operator_self_disclosures SET disclosure_json='{"experience":"expert"}' WHERE tenant_id=$1 AND owner_subject_id='curious'`, tenants[0])
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("legacy writes must fail CHECK: %v", err)
	}
	_ = tx.Rollback()
	insert, err := target.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer insert.Rollback()
	if _, err := insert.ExecContext(ctx, `SELECT set_config('app.tenant_id',$1,true)`, tenants[1]); err != nil {
		t.Fatal(err)
	}
	_, err = insert.ExecContext(ctx, `INSERT INTO operator_self_disclosures(id,tenant_id,owner_subject_id,source,disclosure_json) VALUES($1,$2,'raw-legacy','homelab','{"experience":"guided","setup_autonomy":"manual"}')`, uuid.NewString(), tenants[1])
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("legacy inserts must fail CHECK: %v", err)
	}
	_ = insert.Rollback()
	pinExec(t, ctx, target.DB, string(body))
	if err := target.QueryRowContext(ctx, `SELECT write_v2 FROM operator_self_disclosure_schema_mode WHERE id`).Scan(&mode); err != nil || !mode {
		t.Fatalf("218 replay reset mode: %v %v", mode, err)
	}
	// A replayed 222 body finds nothing to rewrite and keeps one fence.
	pinExec(t, ctx, target.DB, string(cutoverBody))
	var fences int
	if err := target.QueryRowContext(ctx, `SELECT count(*) FROM pg_constraint WHERE conrelid='operator_self_disclosures'::regclass AND conname='operator_self_disclosures_v2_only'`).Scan(&fences); err != nil || fences != 1 {
		t.Fatalf("222 replay fence count=%d err=%v", fences, err)
	}
	var secured bool
	if err := admin.QueryRowContext(ctx, `SELECT (SELECT bool_and(relrowsecurity AND relforcerowsecurity) FROM pg_class WHERE oid IN ('techstack_tenants'::regclass,'operator_self_disclosures'::regclass)) AND (SELECT tgenabled='O' FROM pg_trigger WHERE tgname='set_operator_self_disclosures_updated_at')`).Scan(&secured); err != nil || !secured {
		t.Fatalf("222 failed to restore RLS/trigger: %v %v", secured, err)
	}
	if err := VerifyApplicationPrivileges(ctx, target.DB, principal, false); err != nil {
		t.Fatalf("post-flip VerifyApplicationPrivileges (no excess): %v", err)
	}
	t.Run("check-violation-retry", func(t *testing.T) {
		// PostgreSQL sequences survive rollback. Fail once with the real
		// SQLSTATE, then prove a fresh transaction retried exactly once.
		pinExec(t, ctx, target.DB, `CREATE SEQUENCE self_disclosure_retry_attempt;
            CREATE FUNCTION self_disclosure_retry_once() RETURNS trigger LANGUAGE plpgsql AS $$
            BEGIN
                IF NEW.owner_subject_id IN ('retry-once','retry-always') THEN
                    IF nextval('self_disclosure_retry_attempt') = 1 OR NEW.owner_subject_id = 'retry-always' THEN
                        RAISE EXCEPTION 'synthetic cutover check race' USING ERRCODE='23514';
                    END IF;
                END IF;
                RETURN NEW;
            END $$;
            CREATE TRIGGER self_disclosure_retry_once BEFORE INSERT ON operator_self_disclosures
                FOR EACH ROW EXECUTE FUNCTION self_disclosure_retry_once();`)
		retry, err := store.UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[0], "retry-once", core.OperatorSelfDisclosure{Experience: "expert"}), nil)
		if err != nil || retry.Disclosure.TechAffinity != "expert" {
			t.Fatalf("23514 retry failed: %+v %v", retry, err)
		}
		var attempts int
		if err := target.QueryRowContext(ctx, `SELECT last_value FROM self_disclosure_retry_attempt`).Scan(&attempts); err != nil || attempts != 2 {
			t.Fatalf("retry attempts=%d err=%v", attempts, err)
		}
		_, err = store.UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[0], "retry-always", core.OperatorSelfDisclosure{Experience: "expert"}), nil)
		var checkErr *pgconn.PgError
		if !errors.As(err, &checkErr) || checkErr.Code != "23514" {
			t.Fatalf("persistent check failure must escape after one retry: %v", err)
		}
		if err := target.QueryRowContext(ctx, `SELECT last_value FROM self_disclosure_retry_attempt`).Scan(&attempts); err != nil || attempts != 4 {
			t.Fatalf("unbounded retry attempts=%d err=%v", attempts, err)
		}
		pinExec(t, ctx, target.DB, `DROP TRIGGER self_disclosure_retry_once ON operator_self_disclosures;
            DROP FUNCTION self_disclosure_retry_once(); DROP SEQUENCE self_disclosure_retry_attempt;`)
	})
	t.Run("forward-prelock-deadlock-retry", func(t *testing.T) {
		// The hosted forward batch locks every table the 222 body names
		// before the body takes the exclusive advisory lock. A writer that
		// holds only the shared lock then waits on the mode table: a real
		// deadlock whose writer victim must retry once, never fail the save.
		blocked := &disclosureModePause{prefix: "SELECT pg_advisory_xact_lock_shared", read: make(chan struct{}), resume: make(chan struct{})}
		blocked.armed.Store(true)
		blockedCfg := pausedCfg.Copy()
		blockedCfg.Tracer = blocked
		blockedDB := stdlib.OpenDB(*blockedCfg)
		defer blockedDB.Close()
		writer := make(chan error, 1)
		go func() {
			_, err := controlplane.NewPostgresStore(blockedDB).UpsertOperatorSelfDisclosure(ctx, disclosureWrite(tenants[1], "prelock-writer", core.OperatorSelfDisclosure{TechAffinity: "expert", SetupAutonomy: "manual"}), nil)
			writer <- err
		}()
		select {
		case <-blocked.read:
		case err := <-writer:
			t.Fatalf("writer did not reach its shared lock: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		released := false
		defer func() {
			if !released {
				close(blocked.resume)
			}
		}()
		batch, err := target.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer batch.Rollback()
		if _, err := batch.ExecContext(ctx, `SET LOCAL lock_timeout = '30s'; LOCK TABLE operator_self_disclosure_schema_mode IN ACCESS EXCLUSIVE MODE`); err != nil {
			t.Fatal(err)
		}
		close(blocked.resume)
		released = true
		waitDisclosureModeTableBlocked(t, ctx, admin, writer)
		// Let the writer's deadlock_timeout lead batch's so PostgreSQL
		// deterministically selects the writer as the deadlock victim even under load.
		time.Sleep(250 * time.Millisecond)
		if _, err := batch.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, controlplane.OperatorSelfDisclosureSchemaLock); err != nil {
			t.Fatalf("pre-locked exclusive advisory lock: %v", err)
		}
		if err := batch.Commit(); err != nil {
			t.Fatal(err)
		}
		if err := <-writer; err != nil {
			t.Fatalf("deadlock victim must retry once: %v", err)
		}
		if victims := blocked.deadlocks.Load(); victims != 1 {
			t.Fatalf("writer deadlock victims = %d, want exactly 1", victims)
		}
		saved, err := store.GetOperatorSelfDisclosure(ctx, tenants[1], "prelock-writer")
		if err != nil || saved.Disclosure.TechAffinity != "expert" || saved.Disclosure.SetupAutonomy != "manual" {
			t.Fatalf("retried writer lost its answers: %+v %v", saved, err)
		}
	})
	// Apply the remaining migrations after 222 so the full current capability
	// installer and strict verifier prove operator_self_disclosure_schema_mode
	// alongside every post-222 capability function.
	if err := target.Migrate(ctx); err != nil {
		t.Fatalf("apply post-222 migrations: %v", err)
	}
	installDisclosureApplicationFull(t, ctx, target, principal)
	if err := VerifyApplicationPrivileges(ctx, target.DB, principal, true); err != nil {
		t.Fatalf("full-schema VerifyApplicationPrivileges: %v", err)
	}
	t.Log("218, 219, 221 and shipped 222 ran live as NOSUPERUSER NOBYPASSRLS; SchemaFloor 222 gate, SELECT-only application policy, paused writer fence, multi-tenant FORCE RLS backfill, preserved timestamps, unanswered setup_autonomy, CHECK 23514 fence, idempotent replay, old UI compatibility, CAS, pre-lock deadlock retry and full-schema capability verification passed")
}

func disclosureWrite(tenant, owner string, answers core.OperatorSelfDisclosure) controlplane.OperatorSelfDisclosure {
	return controlplane.OperatorSelfDisclosure{ID: uuid.NewString(), TenantID: tenant, OwnerSubjectID: owner, Source: "homelab", Disclosure: answers}
}

func waitDisclosureAdvisoryBlocked(t *testing.T, ctx context.Context, admin *sql.DB, pid int, done <-chan error) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted)`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("cutover crossed paused writer's shared lock: %v", err)
		case <-timer.C:
			t.Fatal("cutover never waited for writer's advisory lock")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitDisclosureModeTableBlocked(t *testing.T, ctx context.Context, admin *sql.DB, done <-chan error) {
	t.Helper()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='relation' AND relation='operator_self_disclosure_schema_mode'::regclass AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("writer crossed the pre-locked mode table: %v", err)
		case <-timer.C:
			t.Fatal("writer never waited for the pre-locked mode table")
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
}

// prepareDisclosureApplicationPre222 provisions the restricted application
// login before migration 222 with only the disclosure/mode-table privileges
// needed for the paused-writer cutover test (zero excess authority).
func prepareDisclosureApplicationPre222(t *testing.T, ctx context.Context, target *DB, admin *sql.DB, owner, databaseName string) ApplicationPrincipal {
	t.Helper()
	role := "disclosure_app_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	pinExec(t, ctx, admin, "CREATE ROLE "+role+" LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, _ = admin.ExecContext(cleanup, "DROP OWNED BY "+role)
		_, _ = admin.ExecContext(cleanup, "DROP ROLE "+role)
	})
	pinExec(t, ctx, target.DB, "REVOKE ALL ON DATABASE "+databaseName+" FROM PUBLIC")
	pinExec(t, ctx, target.DB, "REVOKE CREATE ON SCHEMA public FROM PUBLIC")
	pinExec(t, ctx, target.DB, "REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM PUBLIC")
	pinExec(t, ctx, target.DB, "GRANT CONNECT ON DATABASE "+databaseName+" TO "+role)
	pinExec(t, ctx, target.DB, "GRANT USAGE ON SCHEMA public, kombify_ctx TO "+role)
	pinExec(t, ctx, target.DB, "GRANT SELECT ON TABLE public.operator_self_disclosure_schema_mode, kombify_ctx.role_class TO "+role)
	pinExec(t, ctx, target.DB, "GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.operator_self_disclosures TO "+role)
	pinExec(t, ctx, target.DB, "GRANT SELECT, INSERT, UPDATE ON TABLE public.techstack_tenants TO "+role)
	pinExec(t, ctx, target.DB, "GRANT EXECUTE ON FUNCTION kombify_ctx.verified_context(), kombify_ctx.subject(), kombify_ctx.org_id(), kombify_ctx.scopes(), kombify_ctx.has_scope(text) TO "+role)
	return ApplicationPrincipal{Role: role, AuthorityOwner: owner}
}

func installDisclosureApplicationFull(t *testing.T, ctx context.Context, target *DB, principal ApplicationPrincipal) {
	t.Helper()
	var pin ExpectedDatabaseIdentity
	if err := target.QueryRowContext(ctx, `SELECT current_database(), system_identifier::text FROM pg_control_system()`).Scan(&pin.DatabaseName, &pin.SystemIdentifier); err != nil {
		t.Fatal(err)
	}
	tx, err := target.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := InstallApplicationCapabilitiesWithIdentity(ctx, tx, principal, pin); err != nil {
		t.Fatalf("prepare exact application privileges: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func disclosureApplicationPassword(t *testing.T, ctx context.Context, admin *sql.DB, role string) string {
	t.Helper()
	password := uuid.NewString()
	pinExec(t, ctx, admin, fmt.Sprintf("ALTER ROLE %s PASSWORD '%s'", role, password))
	return password
}
