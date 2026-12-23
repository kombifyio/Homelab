package db

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	mathrand "math/rand/v2"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/kombifyio/homelab/internal/runtimeproduct/vmlease"
	"github.com/kombifyio/homelab/pkg/vmleases"
)

// Sensitive migration boundary: the shared staging ledger must not be edited to
// manufacture partial-prefix, hole, duplicate or foreign-ledger failure cases.
func TestForwardBatchRejectsChangedLedger(t *testing.T) {
	batch, err := DeliveryForwardBatch()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	pending := map[string]bool{}
	for _, artifact := range batch {
		pending[artifact.Version] = true
	}
	basis := []string{}
	for _, entry := range entries {
		if !entry.IsDir() && !pending[entry.Name()] {
			basis = append(basis, entry.Name())
		}
	}
	check := func(applied []string) (int, error) {
		expected := map[string]bool{}
		for _, version := range basis {
			expected[version] = true
		}
		return compareForwardBatchLedger(expected, applied, batch)
	}
	for prefix := 0; prefix <= len(batch); prefix++ {
		applied := append([]string{}, basis...)
		for _, artifact := range batch[:prefix] {
			applied = append(applied, artifact.Version)
		}
		if observed, err := check(applied); err != nil || observed != prefix {
			t.Fatalf("committed prefix %d refused: %d %v", prefix, observed, err)
		}
	}
	for _, applied := range [][]string{append(append([]string{}, basis...), batch[1].Version),
		append(append([]string{}, basis...), batch[0].Version, batch[2].Version),
		append(append([]string{}, basis...), batch[0].Version, batch[0].Version),
		append(append([]string{}, basis...), "unexpected.sql"), basis[1:],
		append(append([]string{}, basis...), batch[0].Version, "999_newer.sql")} {
		if _, err := check(applied); !errors.Is(err, ErrForwardBatchLedger) {
			t.Fatalf("changed ledger admitted: %v", err)
		}
	}
	newer := append([]string{}, basis...)
	for _, artifact := range batch {
		newer = append(newer, artifact.Version)
	}
	if observed, err := check(append(newer, "999_newer.sql")); err != nil || observed != len(batch) {
		t.Fatalf("ledger of a newer deploy refused: %d %v", observed, err)
	}
	badHash := append([]ForwardMigrationArtifact{}, batch...)
	badHash[0].SHA256 = strings.Repeat("0", 64)
	for _, invalid := range [][]ForwardMigrationArtifact{nil, batch[:len(batch)-1],
		append(append([]ForwardMigrationArtifact{}, batch[:1]...), batch[2:]...), badHash,
		{{Version: "../164.sql", SHA256: strings.Repeat("0", 64)}}} {
		if _, err := forwardBatchBodies(invalid); err == nil {
			t.Fatal("invalid or incomplete manifest admitted")
		}
	}
}

// Sensitive migration boundary: the previous binary keeps serving after a
// database leg only when every newer ledger entry is a proven additive
// migration. Every embedded *.additive.sql must pass the allowlist.
func TestAdditiveMigrationsStayAdditive(t *testing.T) {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), AdditiveMigrationSuffix) {
			continue
		}
		if _, ok := migrationNumber(entry.Name()); !ok {
			t.Errorf("%s: additive migration needs a numbered lower-case name", entry.Name())
		}
		body, err := migrationsFS.ReadFile(path.Join("migrations", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := ValidateAdditiveMigrationSQL(string(body)); err != nil {
			t.Errorf("%s: %v", entry.Name(), err)
		}
	}

	admitted := []string{
		"SET LOCAL lock_timeout = '5s';\nCREATE TABLE guard_notes (id uuid PRIMARY KEY, note text NOT NULL);\nCREATE UNIQUE INDEX guard_notes_note ON guard_notes (note);\nALTER TABLE guard_notes ENABLE ROW LEVEL SECURITY;\nCREATE POLICY guard_notes_owner ON guard_notes USING (true);\nGRANT SELECT, INSERT ON guard_notes TO techstack_application;\nCOMMENT ON TABLE guard_notes IS 'a; b';",
		"-- nullable and constant defaults neither rewrite nor break old inserts\nALTER TABLE servers ADD COLUMN label text, ADD COLUMN IF NOT EXISTS retries integer NOT NULL DEFAULT 0;",
		"ALTER TABLE servers ADD COLUMN settings jsonb DEFAULT '{}'::jsonb;",
		"ALTER TABLE servers ADD COLUMN owner_id uuid REFERENCES users(id);",
		`CREATE TABLE "Servers" (id integer); ALTER TABLE "Servers" ADD COLUMN name text;`,
	}
	for _, body := range admitted {
		if err := ValidateAdditiveMigrationSQL(body); err != nil {
			t.Errorf("additive migration refused: %v", err)
		}
	}
	refused := []string{
		"",
		`CREATE TABLE "Servers" (id integer); ALTER TABLE servers DROP COLUMN name;`,
		`CREATE TABLE "a  b" (id integer); ALTER TABLE "a b" DROP COLUMN name;`,
		`CREATE TABLE public.servers (id integer); ALTER TABLE servers DROP COLUMN name;`,
		`CREATE TABLE servers (id integer); SET LOCAL search_path = other; ALTER TABLE servers DROP COLUMN name;`,
		`CREATE TABLE servers (id integer); SELECT pg_catalog.set_config('search_path', 'other', true); ALTER TABLE servers DROP COLUMN name;`,
		`GRANT SELECT ON servers TO public;`,
		`CREATE TABLE new_table (id integer); GRANT SELECT ON new_table TO public;`,
		`GRANT SELECT ON servers TO techstack_application;`,
		"DROP TABLE servers;",
		"ALTER TABLE servers DROP COLUMN label;",
		"ALTER TABLE servers RENAME COLUMN label TO name;",
		"ALTER TABLE servers ALTER COLUMN label SET NOT NULL;",
		"ALTER TABLE servers ADD CONSTRAINT servers_label CHECK (label <> '');",
		"ALTER TABLE servers ADD COLUMN label text NOT NULL;",
		"ALTER TABLE servers ADD COLUMN created timestamptz DEFAULT now();",
		"ALTER TABLE servers ADD COLUMN id2 uuid NOT NULL DEFAULT gen_random_uuid();",
		"ALTER TABLE servers ADD COLUMN label text UNIQUE;",
		"ALTER TABLE servers ENABLE ROW LEVEL SECURITY;",
		"CREATE INDEX servers_label ON servers (label);",
		"CREATE UNIQUE INDEX servers_label ON servers (label);",
		"CREATE POLICY servers_all ON servers USING (true);",
		"CREATE TABLE IF NOT EXISTS servers (id uuid);",
		"CREATE TABLE servers_copy AS SELECT * FROM servers;",
		"CREATE OR REPLACE FUNCTION f() RETURNS int AS $$ SELECT 1 $$ LANGUAGE sql;",
		"DO $$ BEGIN END $$;",
		"CREATE TRIGGER t BEFORE INSERT ON servers FOR EACH ROW EXECUTE FUNCTION f();",
		"INSERT INTO servers (id) VALUES ('x');",
		"UPDATE servers SET label = 'x';",
		"REVOKE SELECT ON servers FROM techstack_application;",
		"SET search_path = public;",
	}
	for _, body := range refused {
		if err := ValidateAdditiveMigrationSQL(body); err == nil {
			t.Errorf("non-additive migration admitted: %q", body)
		}
	}
}

func TestForwardExpandHoldsContractAndLaterMigrations(t *testing.T) {
	migrations := []forwardExpandInput{
		{name: "177_first.additive.sql", body: []byte("SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '2min'; ALTER TABLE servers ADD COLUMN label text;")},
		{name: "178_contract.sql", body: []byte("ALTER TABLE servers DROP COLUMN old_label;")},
		{name: "179_later.additive.sql", body: []byte("SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '2min'; ALTER TABLE servers ADD COLUMN note text;")},
	}
	limit, err := forwardExpandLimit(migrations, 0)
	if err != nil || limit != 1 {
		t.Fatalf("expand limit = %d, error = %v; want first migration only", limit, err)
	}
	limit, err = forwardExpandLimit(migrations, 2)
	if err != nil || limit != 3 {
		t.Fatalf("expand limit after applied contract = %d, error = %v; want 3", limit, err)
	}
	limit, err = forwardExpandLimit(migrations, 1)
	if err != nil || limit != 1 {
		t.Fatalf("contract was not held: limit = %d, error = %v", limit, err)
	}
	if _, err = forwardExpandLimit(migrations, 4); err == nil {
		t.Fatal("out-of-range ledger prefix admitted")
	}
	unsafe := []forwardExpandInput{{name: "180_unsafe.additive.sql", body: []byte("SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '2min'; DROP TABLE servers;")}}
	if limit, err = forwardExpandLimit(unsafe, 0); err != nil || limit != 0 {
		t.Fatalf("unsafe marked migration admitted: limit = %d, error = %v", limit, err)
	}
	unsafe = []forwardExpandInput{{name: "180_unsafe.additive.sql", body: []byte("SET LOCAL lock_timeout = '5s'; SET LOCAL statement_timeout = '2min'; CREATE TABLE x (tenant_id text); CREATE POLICY x_all ON x USING (true);")}}
	if err := ValidateAdditiveMigrationSQL(string(unsafe[0].body)); err != nil {
		t.Fatalf("control no longer demonstrates the additional shared classifier: %v", err)
	}
	if limit, err = forwardExpandLimit(unsafe, 0); err != nil || limit != 0 {
		t.Fatalf("unconfined tenant policy admitted: limit = %d, error = %v", limit, err)
	}
}

func TestEmbeddedForwardExpandHoldsLegacyTail(t *testing.T) {
	batch, err := DeliveryForwardBatch()
	if err != nil {
		t.Fatal(err)
	}
	limit, err := embeddedForwardExpandLimit(batch, 0)
	if err != nil || limit != 0 {
		t.Fatalf("legacy forward tail: limit = %d, error = %v; want hold", limit, err)
	}
}

func TestForwardExpandRefusesSelectedTail(t *testing.T) {
	batch, err := DeliveryForwardBatch()
	if err != nil || len(batch) < 2 {
		t.Fatalf("delivery batch unavailable: %v", err)
	}
	t.Setenv(EnvDatabaseMigrationMode, "apply")
	t.Setenv(EnvAllowDBGenesis, "false")
	var target *DB
	_, err = target.MigrateForwardExpand(context.Background(), batch[1:])
	if err == nil || !strings.Contains(err.Error(), "complete embedded delivery manifest") {
		t.Fatalf("selected tail error = %v", err)
	}
}

// Sensitive migration boundary: boot admits a ledger that meets the schema
// floor, whatever is newer or not applied above it (D-2026-10-27-06).
func TestSchemaFloorAdmitsAnyOrder(t *testing.T) {
	expected := map[string]bool{"163_servers.sql": true, "164_routine.sql": true, "165_notes.sql": true}
	applied := func(versions ...string) map[string]bool {
		set := map[string]bool{}
		for _, version := range versions {
			set[version] = true
		}
		return set
	}
	for _, ledger := range []map[string]bool{
		applied("163_servers.sql", "164_routine.sql", "165_notes.sql"),
		applied("163_servers.sql", "164_routine.sql"),
		applied("163_servers.sql", "164_routine.sql", "166_drop.sql", "170_labels.sql"),
	} {
		if err := verifySchemaFloor(expected, ledger, 164); err != nil {
			t.Errorf("floor 164 refused %v: %v", ledger, err)
		}
	}
	for _, ledger := range []map[string]bool{
		applied("163_servers.sql", "165_notes.sql"),
		applied("164_routine.sql"),
	} {
		if err := verifySchemaFloor(expected, ledger, 164); !errors.Is(err, ErrSchemaFloorUnmet) {
			t.Errorf("floor 164 admitted %v: %v", ledger, err)
		}
	}
	if state := EmbeddedSchemaState(); state.Floor < 1 || state.Floor > state.EmbeddedMax {
		t.Errorf("SchemaFloor %d must name an embedded migration (newest %d)", state.Floor, state.EmbeddedMax)
	}
}

// Sensitive migration boundary (kombify-Techstack-qhrf, kombify-StackKits-uk0u):
// the forward batch prelocks the targets of statements, never every name. This
// replaces the earlier behaviour that named every identifier outside comments,
// string literals included, which made migration 223 queue about 60 hot tables
// in ACCESS EXCLUSIVE on 2026-12-10.
func TestForwardLockTargetsAreStatementTargets(t *testing.T) {
	const (
		re  = forwardLockRowExclusive
		sue = forwardLockShareUpdateExclusive
		sh  = forwardLockShare
		sre = forwardLockShareRowExclusive
		ae  = forwardLockAccessExclusive
	)
	cases := []struct {
		name string
		sql  string
		want map[string]forwardLockMode
	}{
		{"comments are not targets", "-- ALTER TABLE servers ADD COLUMN x int;\n/* ALTER TABLE services ADD COLUMN y int; /* nested */ ALTER TABLE jobs ADD COLUMN z int; */\nSELECT 1;", nil},
		{"function body names nothing", `CREATE OR REPLACE FUNCTION f() RETURNS void AS $fn$
BEGIN ALTER TABLE servers ADD COLUMN x int; UPDATE workers SET a = 1; END $fn$ LANGUAGE plpgsql;
CREATE FUNCTION g() RETURNS void AS 'ALTER TABLE services ADD COLUMN y int;' LANGUAGE sql;`, nil},
		{"DO block names nothing", `DO $$ BEGIN FOREACH t IN ARRAY ARRAY['workers','stacks'] LOOP EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t); END LOOP; END $$;`, nil},
		{"string list and regclass name nothing", `SELECT 'servers'::regclass, 'it''s; services', E'a\'; DROP TABLE jobs; \\' FROM x;
INSERT INTO audit_log (note) VALUES ('UPDATE workers SET a = 1');`, map[string]forwardLockMode{"audit_log": re}},
		{"create trigger", `CREATE TRIGGER t1 BEFORE INSERT OR UPDATE OF a ON servers FOR EACH ROW EXECUTE FUNCTION f();
CREATE OR REPLACE CONSTRAINT TRIGGER t2 AFTER INSERT ON public.jobs FOR EACH ROW EXECUTE FUNCTION f();
DROP TRIGGER IF EXISTS t3 ON workers;`, map[string]forwardLockMode{"servers": sre, "public.jobs": sre, "workers": sre}},
		{"alter table trigger switches", `ALTER TABLE servers DISABLE TRIGGER t1; ALTER TABLE ONLY jobs ENABLE ALWAYS TRIGGER t2; ALTER TABLE IF EXISTS workers ENABLE REPLICA TRIGGER ALL;`,
			map[string]forwardLockMode{"servers": sre, "jobs": sre, "workers": sre}},
		{"alter table add column is exclusive", `ALTER TABLE stacks ADD COLUMN x int; ALTER TABLE ONLY public.nodes DROP COLUMN y; ALTER TABLE a ENABLE ROW LEVEL SECURITY;`,
			map[string]forwardLockMode{"stacks": ae, "public.nodes": ae, "a": ae}},
		{"alter table weaker actions", `ALTER TABLE a VALIDATE CONSTRAINT c; ALTER TABLE b ALTER COLUMN x SET STATISTICS 100; ALTER TABLE c SET (fillfactor = 70); ALTER TABLE d CLUSTER ON idx;
ALTER TABLE e ADD CONSTRAINT fk FOREIGN KEY (x) REFERENCES f(id) NOT VALID;`,
			map[string]forwardLockMode{"a": sue, "b": sue, "c": sue, "d": sue, "e": sre, "f": sre}},
		{"alter table set takes share update exclusive only for its listed parameters", `ALTER TABLE a SET (autovacuum_vacuum_scale_factor = 0.05, toast.autovacuum_enabled = false, parallel_workers = 2);
ALTER TABLE b SET (fillfactor = 70, user_catalog_table = true); ALTER TABLE c SET (toast_tuple_target = 256);`,
			map[string]forwardLockMode{"a": sue, "b": ae, "c": ae}},
		{"alter table takes the strongest action", `ALTER TABLE a VALIDATE CONSTRAINT c, ADD COLUMN x int DEFAULT (1 + 2), DISABLE TRIGGER t;
ALTER TABLE b DISABLE TRIGGER t, VALIDATE CONSTRAINT c;`, map[string]forwardLockMode{"a": ae, "b": sre}},
		{"insert update delete merge", `INSERT INTO a (x) SELECT x FROM src; UPDATE ONLY b SET x = 1 WHERE y IN (SELECT y FROM other);
DELETE FROM ONLY c WHERE x = 1; MERGE INTO d USING s ON d.id = s.id WHEN MATCHED THEN DELETE; INSERT INTO public.e DEFAULT VALUES;`,
			map[string]forwardLockMode{"a": re, "b": re, "c": re, "d": re, "public.e": re}},
		{"create index", `CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS i1 ON ONLY public.servers (a); CREATE INDEX ON jobs USING btree (b);`,
			map[string]forwardLockMode{"public.servers": sh, "jobs": sh}},
		{"references target", `CREATE TABLE child (t text REFERENCES techstack_tenants(id) ON DELETE CASCADE, s text REFERENCES public.servers (id), w text REFERENCES "Odd Name"(id));
GRANT REFERENCES ON stacks TO someone; GRANT SELECT ON kombify_ctx.role_class TO someone;`,
			map[string]forwardLockMode{"techstack_tenants": sre, "public.servers": sre, `"Odd Name"`: sre}},
		{"drop and truncate lists", `DROP TABLE IF EXISTS a, public.b CASCADE; TRUNCATE TABLE ONLY c, d RESTART IDENTITY; TRUNCATE e;`,
			map[string]forwardLockMode{"a": ae, "public.b": ae, "c": ae, "d": ae, "e": ae}},
		{"policy and rule", `CREATE POLICY p ON "Odd Name" FOR SELECT USING (true); ALTER POLICY p ON a USING (true); DROP POLICY IF EXISTS p ON b;
CREATE RULE r AS ON INSERT TO c DO INSTEAD NOTHING;`, map[string]forwardLockMode{`"Odd Name"`: ae, "a": ae, "b": ae, "c": ae}},
		{"reads and new tables name nothing", `SELECT * FROM servers JOIN jobs ON true; CREATE TABLE fresh (id int); COMMENT ON TABLE servers IS 'x'; CREATE VIEW v AS SELECT 1 FROM services;`, nil},
		{"strongest mode wins across statements and bodies", `INSERT INTO a VALUES (1); CREATE INDEX ON a (x); ALTER TABLE a ADD COLUMN y int; CREATE TABLE b (a int REFERENCES a(id)); INSERT INTO b VALUES (1);`,
			map[string]forwardLockMode{"a": ae, "b": re}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			names, modes := forwardLockTargets([][]byte{[]byte(tc.sql)})
			if len(modes) != len(tc.want) || len(names) != len(tc.want) {
				t.Fatalf("targets = %v, want %v", modes, tc.want)
			}
			for name, want := range tc.want {
				if modes[name] != want {
					t.Fatalf("mode %s = %s, want %s (%v)", name, modes[name].sql(), want.sql(), modes)
				}
			}
		})
	}
	// The strongest mode also wins across bodies, and the names stay sorted.
	names, modes := forwardLockTargets([][]byte{[]byte("INSERT INTO b VALUES (1);"), []byte("ALTER TABLE b ADD COLUMN x int; UPDATE a SET x = 1;")})
	if strings.Join(names, ",") != "a,b" || modes["b"] != forwardLockAccessExclusive || modes["a"] != forwardLockRowExclusive {
		t.Fatalf("targets across bodies = %v %v", names, modes)
	}
	if forwardLockName("Servers") != "servers" || forwardLockName(`"Odd ""Name"""`) != `Odd "Name"` {
		t.Fatal("candidates fold like the parser: unquoted to lower case, quoted exactly")
	}
	order := forwardLockOrder([]string{"public.a", "public.b", "public.c"}, []string{"public.c", "public.x", "public.c"})
	if strings.Join(order, ",") != "public.c,public.a,public.b" {
		t.Fatalf("refused tables must lead, the rest stay sorted: %v", order)
	}
	if !retryableForwardLock(forwardRolledBackError{fmt.Errorf("w: %w", &pgconn.PgError{Code: "55P03"})}) ||
		!retryableForwardLock(forwardRolledBackError{&pgconn.PgError{Code: "40P01"}}) {
		t.Fatal("only confirmed rolled-back lock timeouts and deadlocks retry")
	}
	if retryableForwardLock(forwardCommitError{&pgconn.PgError{Code: "40P01"}}) ||
		retryableForwardLock(&pgconn.PgError{Code: "42P01"}) || retryableForwardLock(errors.New("x")) {
		t.Fatal("a commit failure or any other error must never retry")
	}
}

func TestForwardLockBudgetRefusesManyExclusiveTables(t *testing.T) {
	exclusive := func(n int) map[string]forwardLockMode {
		modes := map[string]forwardLockMode{"shared": forwardLockShareRowExclusive, "writer": forwardLockRowExclusive}
		for i := range n {
			modes[fmt.Sprintf("public.t%d", i)] = forwardLockAccessExclusive
		}
		return modes
	}
	if forwardAccessExclusiveBudget != 4 || forwardLockBudget([][]byte{[]byte("ALTER TABLE a ADD COLUMN x int;")}) != 4 {
		t.Fatalf("the default budget is 4, got %d", forwardAccessExclusiveBudget)
	}
	if err := forwardLockBudgetCheck(exclusive(4), 4); err != nil {
		t.Fatalf("the budget itself passes: %v", err)
	}
	err := forwardLockBudgetCheck(exclusive(5), 4)
	if err == nil || !errors.Is(err, errForwardLockBudget) || retryableForwardLock(err) ||
		!strings.Contains(err.Error(), "public.t0, public.t1, public.t2, public.t3, public.t4") ||
		!strings.Contains(err.Error(), "-- forward-lock-budget: access-exclusive 5") || strings.Contains(err.Error(), "shared") {
		t.Fatalf("five exclusive tables must be refused without a retry, naming them and the way out: %v", err)
	}
	if retryableForwardLock(fmt.Errorf("wrapped: %w", err)) {
		t.Fatal("a wrapped budget refusal must never retry")
	}
	// The header is read before the comment masking would hide it, and only the
	// pending bodies count; a malformed line or one inside a statement is ignored.
	header := []byte("-- forward-lock-budget: access-exclusive 12\nALTER TABLE a ADD COLUMN x int;\n")
	if got := forwardLockBudget([][]byte{[]byte("ALTER TABLE b ADD COLUMN x int;"), header}); got != 12 {
		t.Fatalf("header budget = %d, want 12", got)
	}
	if got := forwardLockBudget([][]byte{[]byte("-- forward-lock-budget: access-exclusive 2\n"), []byte("--forward-lock-budget:   ACCESS-EXCLUSIVE 7  \r\n")}); got != 7 {
		t.Fatalf("a lower header never lowers the default and the largest wins, got %d", got)
	}
	if got := forwardLockBudget([][]byte{[]byte("CREATE FUNCTION f() RETURNS void AS $$\n-- forward-lock-budget: access-exclusive 9\n$$ LANGUAGE sql;\n")}); got != 4 {
		t.Fatalf("a header line inside a function body must not raise the budget, got %d", got)
	}
	if got := forwardLockBudget([][]byte{[]byte("-- forward-lock-budget: access-exclusive many\nSELECT 'x -- forward-lock-budget: access-exclusive 9';")}); got != 4 {
		t.Fatalf("a malformed or embedded header must not raise the budget, got %d", got)
	}
	if err := forwardLockBudgetCheck(exclusive(12), forwardLockBudget([][]byte{header})); err != nil {
		t.Fatalf("the header raises the budget for its batch: %v", err)
	}
	if err := forwardLockBudgetCheck(exclusive(13), forwardLockBudget([][]byte{header})); err == nil {
		t.Fatal("the raised budget is still a budget")
	}
	// Migrations pinned before the budget existed never count: a database
	// catching up from an old schema (206 alone needs 14 exclusive tables)
	// still upgrades; every later migration is governed.
	batch := []ForwardMigrationArtifact{{Version: "206_old.sql"}, {Version: "223_default_tenant_move.sql"}, {Version: "224_next.sql"}, {Version: "unnumbered.sql"}}
	bodies := [][]byte{[]byte("206"), []byte("223"), []byte("224"), []byte("unnumbered")}
	governed := forwardBudgetBodies(batch, bodies)
	if len(governed) != 2 || string(governed[0]) != "224" || string(governed[1]) != "unnumbered" {
		t.Fatalf("only migrations after %d are governed, got %q", forwardLockBudgetSince, governed)
	}
	// 242's policies are top-level, so the budget sees them. The header is the
	// exact ACCESS EXCLUSIVE set: the household read, the four cross-tenant
	// anchor reads, and the directory backfill on identity_subject_links.
	coverage, err := migrationsFS.ReadFile("migrations/242_datasubject_account_coverage.sql")
	if err != nil {
		t.Fatal(err)
	}
	if got := forwardLockBudget([][]byte{coverage}); got != 6 {
		t.Fatalf("242 lock budget = %d, want 6", got)
	}
	names, modes := forwardLockTargets([][]byte{coverage})
	var locked []string
	for _, name := range names {
		if modes[name] == forwardLockAccessExclusive {
			locked = append(locked, name)
		}
	}
	want := []string{
		"public.auth_sessions",
		"public.breakglass_admin",
		"public.household_projection_bindings",
		"public.identity_subject_links",
		"public.local_auth_identities",
		"public.techstack_memberships",
	}
	if strings.Join(locked, ",") != strings.Join(want, ",") {
		t.Fatalf("242 ACCESS EXCLUSIVE tables = %v, want %v", locked, want)
	}
	if modes["public.techstack_tenants"] != forwardLockNone || modes["public.servers"] != forwardLockNone || modes["public.jobs"] != forwardLockNone {
		t.Fatalf("242 must not take a hot table: %v", modes)
	}
}

// Sensitive migration boundary (kombify-Techstack-qhrf): the real pending
// tail (165-173) against a synthetic load that holds short locks on the same
// tables. The unchanged single attempt fails as production did (55P03 on an
// application wait cycle, 40P01 as the deadlock victim); the batch with
// up-front locks and bounded retry commits, with its ledger complete.
func TestIntegrationForwardBatchSurvivesConcurrentShortLocks(t *testing.T) {
	dsn := integrationDSN()
	if dsn == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set; skipping Postgres integration test")
	}
	batch, err := DeliveryForwardBatch()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, refusal string
		load          func(context.Context, *sql.DB) error
	}{
		// A transaction holds servers and waits in the application for another
		// connection that reads jobs: Postgres cannot see this cycle.
		{name: "application wait cycle", refusal: "55P03", load: func(ctx context.Context, db *sql.DB) error {
			holder, err := db.Conn(ctx)
			if err != nil {
				return err
			}
			defer holder.Close()
			reader, err := db.Conn(ctx)
			if err != nil {
				return err
			}
			defer reader.Close()
			tx, err := holder.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "LOCK TABLE servers IN ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
			readCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if _, err := reader.ExecContext(readCtx, "SELECT count(*) FROM jobs"); err != nil {
				return err
			}
			return tx.Commit()
		}},
		// The same transaction waits on jobs itself, a cycle Postgres detects;
		// its long deadlock_timeout makes the migration the victim.
		{name: "deadlock", refusal: "40P01", load: func(ctx context.Context, db *sql.DB) error {
			conn, err := db.Conn(ctx)
			if err != nil {
				return err
			}
			defer conn.Close()
			if _, err := conn.ExecContext(ctx, "SET deadlock_timeout = '60s'"); err != nil {
				return err
			}
			tx, err := conn.BeginTx(ctx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "LOCK TABLE servers IN ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "SELECT count(*) FROM jobs"); err != nil {
				return err
			}
			return tx.Commit()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
			defer cancel()
			target, load, name := newForwardBatchDatabase(t, ctx, dsn)
			applyForwardBatchBasis(t, ctx, target, batch)
			var system string
			if err := target.QueryRowContext(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&system); err != nil {
				t.Fatal(err)
			}
			t.Setenv(EnvDatabaseMigrationMode, "apply")
			t.Setenv(EnvAllowDBGenesis, "false")
			t.Setenv(EnvExpectedDatabaseIdentity, name+"@"+system)
			verify := func(context.Context, *sql.Tx) error { return nil }
			for _, statement := range []string{
				"CREATE SCHEMA forward_private", "CREATE TABLE forward_private.hidden (id int)",
				"CREATE TABLE public.forward_readonly (id int)", "GRANT SELECT ON public.forward_readonly TO PUBLIC",
			} {
				if _, err := load.ExecContext(ctx, statement); err != nil {
					t.Fatal(err)
				}
			}
			if tx, err := target.BeginTx(ctx, &sql.TxOptions{ReadOnly: true}); err == nil {
				tables, _, err := forwardLockSet(ctx, tx, [][]byte{[]byte("ALTER TABLE forward_private.hidden ADD COLUMN x int; ALTER TABLE forward_readonly ADD COLUMN x int; ALTER TABLE servers ADD COLUMN x int;")})
				if err != nil || strings.Join(tables, ",") != "public.servers" {
					_ = tx.Rollback()
					t.Fatalf("only tables the owner may lock become locks, without raising: %v %v", tables, err)
				}
				tables, modes, err := forwardLockSet(ctx, tx, [][]byte{
					[]byte("CREATE TABLE forward_child (t text REFERENCES techstack_tenants(id), s text REFERENCES public.servers(id))"),
					[]byte("ALTER TABLE servers ADD COLUMN y int"),
				})
				_ = tx.Rollback()
				if err != nil || strings.Join(tables, ",") != "public.servers,public.techstack_tenants" ||
					modes["public.techstack_tenants"] != forwardLockShareRowExclusive || modes["public.servers"] != forwardLockAccessExclusive {
					t.Fatalf("a table named only after REFERENCES takes the shared mode, any other use the strongest one: %v %v %v", tables, modes, err)
				}
			}
			if tx, err := target.BeginTx(ctx, &sql.TxOptions{ReadOnly: true}); err == nil {
				bodies, _ := forwardBatchBodies(batch)
				prefix, err := forwardBatchPrefix(ctx, tx, batch)
				if err != nil {
					t.Fatal(err)
				}
				tables, _, err := forwardLockSet(ctx, tx, bodies[prefix:])
				_ = tx.Rollback()
				if err != nil || len(tables) == 0 {
					t.Fatalf("the pending tail must name its existing tables: %v %v", tables, err)
				}
				t.Logf("pending tail locks %d tables up front: %s", len(tables), strings.Join(tables, ", "))
			}
			preLock, attempts, retryLog := forwardPreLock, forwardMaxAttempts, forwardRetryLog
			t.Cleanup(func() { forwardPreLock, forwardMaxAttempts, forwardRetryLog = preLock, attempts, retryLog })

			// The unchanged runner: one attempt, no up-front locks, under the
			// case's cycle alone, so its refusal is the production one.
			stopCycle, cycleRounds := startForwardBatchLoad(ctx, load, tc.load, 0)
			defer stopCycle()
			time.Sleep(300 * time.Millisecond)
			forwardPreLock, forwardMaxAttempts = false, 1
			err := target.MigrateForwardBatch(ctx, batch, verify)
			var refusal *pgconn.PgError
			if !errors.As(err, &refusal) || refusal.Code != tc.refusal {
				t.Fatalf("the unchanged single attempt must fail with %s under this load, got %v", tc.refusal, err)
			}
			if state, err := target.InspectForwardBatch(ctx, batch); err != nil || len(state.Pending) != len(batch)-state.AppliedPrefix || len(state.Pending) == 0 {
				t.Fatalf("the refused attempt must leave its whole tail pending: %+v %v", state, err)
			}

			// The runner as shipped, under the same cycle plus four workers that
			// hold short row locks on the policy tables in random order.
			stopNoise, noiseRounds := startForwardBatchLoad(ctx, load, nil, 4)
			defer stopNoise()
			var log strings.Builder
			forwardPreLock, forwardMaxAttempts, forwardRetryLog = true, attempts, &log
			started := time.Now()
			if err := target.MigrateForwardBatch(ctx, batch, verify); err != nil {
				t.Fatalf("the batch must survive the load: %v\n%s", err, log.String())
			}
			t.Logf("committed after %s with %d cycle and %d noise rounds; retries:\n%s",
				time.Since(started).Round(time.Millisecond), cycleRounds.Load(), noiseRounds.Load(), log.String())
			state, err := target.InspectForwardBatch(ctx, batch)
			if err != nil || len(state.Pending) != 0 || state.AppliedPrefix != len(batch) {
				t.Fatalf("the ledger must hold the whole batch: %+v %v", state, err)
			}
			before := cycleRounds.Load() + noiseRounds.Load()
			time.Sleep(300 * time.Millisecond)
			if cycleRounds.Load()+noiseRounds.Load() == before {
				t.Fatal("the application load must keep running after the commit")
			}
		})
	}
}

// newForwardBatchDatabase creates an empty database per case, owned by a
// non-bypass migration owner as production's is (several migrations refuse a
// superuser owner, and name public explicitly, so a schema per test cannot
// hold them). The superuser prepares only what production's prerequisites
// prepare: the two NOLOGIN roles the tail would otherwise create, the grant
// option on pg_control_system and the public schema owner.
func newForwardBatchDatabase(t *testing.T, ctx context.Context, dsn string) (*DB, *sql.DB, string) {
	t.Helper()
	adminConfig, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*adminConfig)
	t.Cleanup(func() { _ = admin.Close() })
	var superuser bool
	if err := admin.QueryRowContext(ctx, "SELECT rolsuper FROM pg_roles WHERE rolname = current_user").Scan(&superuser); err != nil || !superuser {
		t.Skip("the forward batch case prepares a migration owner and needs a superuser test cluster")
	}
	id := strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	name, owner, password := "homelab_forward_"+id, "homelab_forward_owner_"+id, uuid.NewString()
	statements := []string{"CREATE ROLE " + owner + " LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE PASSWORD '" + password + "'"}
	created := []string{}
	for _, role := range []string{"techstack_household_worker", "techstack_platform_projection_system", "homelab_datasubject_definer"} {
		var exists bool
		if err := admin.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", role).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			statements = append(statements, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION")
			created = append(created, role)
		}
	}
	statements = append(statements,
		"GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO "+owner+" WITH GRANT OPTION",
		// Migration 242 reassigns its routines to this non-login role. The
		// migration owner has no CREATEROLE, so production bootstrap prepares
		// the role. PostgreSQL 16 will not let that owner revoke a bootstrap
		// grant. ADMIN lets the migration grant itself SET for ALTER FUNCTION
		// OWNER and then revoke that grant. INHERIT and SET stay off here so
		// the leftover membership cannot inherit the definer or become it.
		"GRANT homelab_datasubject_definer TO "+owner+" WITH ADMIN TRUE, INHERIT FALSE, SET FALSE",
		"CREATE DATABASE "+name+" OWNER "+owner)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = admin.ExecContext(cleanupCtx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_, _ = admin.ExecContext(cleanupCtx, "REVOKE homelab_datasubject_definer FROM "+owner)
		_, _ = admin.ExecContext(cleanupCtx, "REVOKE EXECUTE ON FUNCTION pg_catalog.pg_control_system() FROM "+owner+" CASCADE")
		for _, role := range append(created, owner) {
			_, _ = admin.ExecContext(cleanupCtx, "DROP ROLE IF EXISTS "+role)
		}
	})
	for _, statement := range statements {
		if _, err := admin.ExecContext(ctx, statement); err != nil {
			t.Fatalf("prepare the forward batch database: %v", err)
		}
	}
	config := adminConfig.Copy()
	config.Database, config.User, config.Password = name, owner, password
	sqlDB := stdlib.OpenDB(*config)
	sqlDB.SetMaxOpenConns(4)
	// The synthetic application load holds only locks; it connects as the
	// cluster superuser so the deadlock case may set its deadlock_timeout.
	loadConfig := adminConfig.Copy()
	loadConfig.Database = name
	loadDB := stdlib.OpenDB(*loadConfig)
	loadDB.SetMaxOpenConns(16)
	t.Cleanup(func() { _ = loadDB.Close(); _ = sqlDB.Close() })
	// Production's public schema belongs to the migration owner.
	if _, err := loadDB.ExecContext(ctx, "ALTER SCHEMA public OWNER TO "+owner); err != nil {
		t.Fatalf("prepare the forward batch schema owner: %v", err)
	}
	return &DB{DB: sqlDB, backend: StoreBackendPostgres}, loadDB, name
}

// applyForwardBatchBasis applies every embedded migration before the tail
// production still has pending (165), as the normal runner does.
func applyForwardBatchBasis(t *testing.T, ctx context.Context, target *DB, batch []ForwardMigrationArtifact) {
	t.Helper()
	if _, err := target.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version TEXT PRIMARY KEY, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	pendingFrom := "165_"
	if !strings.HasPrefix(batch[len(batch)-1].Version, "179_") {
		t.Fatalf("the case is calibrated on the 165-179 tail, the manifest ends at %s", batch[len(batch)-1].Version)
	}
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() >= pendingFrom {
			continue
		}
		body, err := migrationsFS.ReadFile(path.Join("migrations", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		tx, err := target.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := executePendingMigration(ctx, tx, entry.Name(), body); err != nil {
			_ = tx.Rollback()
			t.Fatalf("basis migration %s: %v", entry.Name(), err)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(version) VALUES($1)", entry.Name()); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
}

// startForwardBatchLoad runs the cycle worker, when given, without pause and
// noise workers that hold short row locks on the policy tables in random order.
func startForwardBatchLoad(ctx context.Context, db *sql.DB, cycle func(context.Context, *sql.DB) error, noise int) (func(), *atomic.Int64) {
	loadCtx, cancel := context.WithCancel(ctx)
	rounds := &atomic.Int64{}
	var wg sync.WaitGroup
	run := func(round func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for loadCtx.Err() == nil {
				if round() == nil {
					rounds.Add(1)
				}
			}
		}()
	}
	if cycle != nil {
		run(func() error { return cycle(loadCtx, db) })
	}
	tables := []string{"servers", "services", "stacks", "workers", "homelabs", "typed_agent_commands"}
	for worker := 0; worker < noise; worker++ {
		run(func() error {
			tx, err := db.BeginTx(loadCtx, nil)
			if err != nil {
				return err
			}
			defer tx.Rollback()
			for _, index := range mathrand.Perm(len(tables))[:3] {
				if _, err := tx.ExecContext(loadCtx, "LOCK TABLE "+tables[index]+" IN ROW EXCLUSIVE MODE"); err != nil {
					return err
				}
				time.Sleep(time.Duration(20+mathrand.IntN(180)) * time.Millisecond)
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			time.Sleep(time.Duration(mathrand.IntN(150)) * time.Millisecond)
			return nil
		})
	}
	return func() { cancel(); wg.Wait() }, rounds
}

// Production created provider_resource_free_terminalization_validate_insert
// from a CRLF migration file, so the exact LF patch targets of migration 190
// never matched there and Homelab 0.48.3 stopped at the release preparation
// (2026-11-10). The bounded correction folds the read definition to LF before
// patching and stays bound to the shipped SQL, CRLF checkout or not.
func TestSubstrateAbsenceMigrationFoldsCRLFDefinition(t *testing.T) {
	body, err := migrationsFS.ReadFile("migrations/190_substrate_failed_provision_guest_absence.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range [][]byte{body, []byte(strings.ReplaceAll(string(body), "\n", "\r\n"))} {
		effective, err := substrateAbsenceEffectiveBody(source)
		if err != nil {
			t.Fatalf("correction refused the shipped migration: %v", err)
		}
		fold := "    ) INTO function_definition;\n    function_definition := pg_catalog.replace(function_definition, E'\\r\\n', E'\\n');\n"
		if strings.Count(string(effective), fold) != 1 || strings.Contains(string(effective), "\r") {
			t.Fatal("effective migration does not fold the definition to LF exactly once")
		}
	}
	if _, err := substrateAbsenceEffectiveBody(append([]byte("-- changed\n"), body...)); err == nil {
		t.Fatal("correction admitted a changed migration")
	}
}

const forwardNamesMigration = "199_homelab_forward_names.sql"

// forwardNamesFloor is the schema floor 0.50.x introduced with migration 199.
// The serving floor has moved on since (SchemaFloor); this test keeps proving
// the 199 boundary itself.
const forwardNamesFloor = 199

// Sensitive migration boundary (platform-2jlnx7.14): migration 199 moves the
// values a 0.49.19 server stored to the spelling 0.50.x reads, in place, with
// no second reader. The rows are seeded on the schema of migration 198 as the
// 0.49.19 server wrote them, then the migration runs as the non-superuser
// migration owner under FORCE ROW LEVEL SECURITY, exactly as the release's
// database leg does.
func TestIntegrationHomelabForwardNames(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	target, admin, _ := newForwardBatchDatabase(t, ctx, dsn)
	prepareForwardNamesRoles(t, ctx, admin)
	pinApplyMigrationsBefore(t, ctx, target, "199_")

	seed := seedForwardNameRows(t, ctx, admin)
	// The 0.50.x boot check refuses the 0.49.19-era ledger and admits it once
	// 199 is applied.
	var pin ExpectedDatabaseIdentity
	if err := admin.QueryRowContext(ctx, `SELECT current_database(), system_identifier::text FROM pg_control_system()`).Scan(
		&pin.DatabaseName, &pin.SystemIdentifier); err != nil {
		t.Fatal(err)
	}
	if err := target.VerifyMigrationsAtFloor(ctx, pin, forwardNamesFloor); !errors.Is(err, ErrSchemaFloorUnmet) {
		t.Fatalf("schema floor %d before 199 = %v, want ErrSchemaFloorUnmet", forwardNamesFloor, err)
	}
	pinApplyMigration(t, ctx, target, forwardNamesMigration)
	if err := target.VerifyMigrationsAtFloor(ctx, pin, forwardNamesFloor); err != nil {
		t.Fatalf("schema floor %d after 199: %v", forwardNamesFloor, err)
	}

	var keyIssuer, bindingIssuer, procedure, source, journey string
	var stateJSON, resultJSON, payloadJSON []byte
	var stateUpdated time.Time
	if err := admin.QueryRowContext(ctx, `SELECT
			(SELECT issuer_id FROM advanced_issuer_keys WHERE singleton),
			(SELECT issuer_id FROM advanced_trust_bindings WHERE tenant_id = $1),
			(SELECT procedure_ref FROM failure_resolution_outcomes WHERE tenant_id = $1),
			(SELECT source FROM operator_self_disclosures WHERE tenant_id = $1),
			(SELECT journey_id FROM user_onboarding_state WHERE tenant_id = $1),
			(SELECT state_json::text FROM user_onboarding_state WHERE tenant_id = $1),
			(SELECT updated_at FROM user_onboarding_state WHERE tenant_id = $1),
			(SELECT result_json::text FROM jobs WHERE id = $2),
			(SELECT payload_json::text FROM jobs WHERE id = $2)`, seed.tenantID, seed.jobID).Scan(
		&keyIssuer, &bindingIssuer, &procedure, &source, &journey, &stateJSON, &stateUpdated, &resultJSON, &payloadJSON); err != nil {
		t.Fatal(err)
	}
	// The binding keeps the bare issuer 0.49.19 bound; its bundle digest names
	// that issuer, so the host's trust re-import creates it again.
	if want := "homelab." + seed.issuerUUID; keyIssuer != want || bindingIssuer != "techstack" {
		t.Fatalf("issuer labels = %q, %q; want %q and the bound techstack", keyIssuer, bindingIssuer, want)
	}
	if procedure != "homelab:stackkit/repair-volume" || source != "homelab" || journey != "homelab.platform" {
		t.Fatalf("procedure=%q source=%q journey=%q", procedure, source, journey)
	}
	if !stateUpdated.Equal(seed.stateUpdated) {
		t.Fatalf("the rewrite fired the updated_at trigger: %s, seeded %s", stateUpdated, seed.stateUpdated)
	}
	var state struct {
		JourneyID string `json:"journey_id"`
		Completed []struct {
			StepID string `json:"step_id"`
		} `json:"completed"`
		SeenSteps []string `json:"seen_steps"`
	}
	if err := json.Unmarshal(stateJSON, &state); err != nil {
		t.Fatal(err)
	}
	if state.JourneyID != "homelab.platform" || len(state.Completed) != 1 || state.Completed[0].StepID != "homelab.configure_intent" ||
		strings.Join(state.SeenSteps, ",") != "homelab.configure_intent,homelab.add_server" {
		t.Fatalf("onboarding state = %s", stateJSON)
	}
	var result map[string]any
	if err := json.Unmarshal(resultJSON, &result); err != nil {
		t.Fatal(err)
	}
	receipt, _ := result["service_action_receipt"].(map[string]any)
	switch {
	case result["schema_version"] != "homelab.stackkit-lifecycle-result/v1", result["kit_deployment_id"] != "stack-forward",
		result["techstack_id"] != nil, receipt == nil, receipt["schema_version"] != "homelab.service-action-receipt/v1",
		receipt["kit_deployment_id"] != "stack-forward", receipt["techstack_id"] != nil:
		t.Fatalf("moved job result = %s", resultJSON)
	case result["kept"] != "techstack.provider-control-operation/v1",
		result["note"] != `the old id "techstack.wizard-intent/v1" inside a sentence stays`,
		result["techstack_id_note"] != "techstack_id":
		t.Fatalf("a value outside the move changed: %s", resultJSON)
	}
	if !strings.Contains(string(payloadJSON), `"homelab_enrollment"`) || strings.Contains(string(payloadJSON), "techstack_enrollment") {
		t.Fatalf("job payload = %s", payloadJSON)
	}

	// The lease digest: every stored copy of the 0.49.19 digest is now the
	// digest 0.50.x computes for the same lease generation.
	var leaseJSON []byte
	var journalDigest string
	if err := admin.QueryRowContext(ctx, `SELECT
			(SELECT lease_json::text FROM techstack_vm_leases WHERE id = $1),
			(SELECT resource_generation_digest FROM techstack_vm_lease_operation_journal WHERE lease_id = $1)`, seed.leaseID).Scan(
		&leaseJSON, &journalDigest); err != nil {
		t.Fatal(err)
	}
	var lease vmlease.Lease
	if err := json.Unmarshal(leaseJSON, &lease); err != nil {
		t.Fatal(err)
	}
	newDigest, err := vmleases.ResourceGenerationDigest(seed.tenantID, lease)
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		t.Fatal(err)
	}
	if newDigest == seed.oldLeaseDigest || lease.Metadata[vmleases.MetadataKeyDecommissionClaimDigest] != newDigest ||
		journalDigest != newDigest || payload["resource_generation_digest"] != newDigest {
		t.Fatalf("lease digest not moved: claim=%q journal=%q payload=%v want %q (old %q)",
			lease.Metadata[vmleases.MetadataKeyDecommissionClaimDigest], journalDigest, payload["resource_generation_digest"],
			newDigest, seed.oldLeaseDigest)
	}

	var forcedTables int
	var forced, triggerEnabled, journalGuarded bool
	if err := admin.QueryRowContext(ctx, `SELECT
			count(*) FILTER (WHERE c.relname IN ('jobs', 'user_onboarding_state', 'operator_self_disclosures',
				'failure_resolution_outcomes', 'advanced_trust_bindings', 'techstack_vm_leases', 'techstack_vm_lease_operation_journal')),
			coalesce(bool_and(c.relforcerowsecurity) FILTER (WHERE c.relname IN ('jobs', 'user_onboarding_state', 'operator_self_disclosures',
				'failure_resolution_outcomes', 'advanced_trust_bindings', 'techstack_vm_leases', 'techstack_vm_lease_operation_journal')), false),
			(SELECT tgenabled = 'O' FROM pg_trigger WHERE tgname = 'set_user_onboarding_state_updated_at'),
			(SELECT tgenabled = 'O' FROM pg_trigger WHERE tgname = 'techstack_vm_lease_operation_journal_reject_mutation')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'public'`).Scan(
		&forcedTables, &forced, &triggerEnabled, &journalGuarded); err != nil {
		t.Fatal(err)
	}
	if forcedTables != 7 || !forced || !triggerEnabled || !journalGuarded {
		t.Fatalf("row level security tables=%d forced=%t, updated_at trigger=%t, journal append-only trigger=%t after the migration",
			forcedTables, forced, triggerEnabled, journalGuarded)
	}

	// The checks admit exactly what 0.50.x writes.
	for _, statement := range []string{
		`INSERT INTO failure_resolution_outcomes (tenant_id, resolution_id, receipt_kind, receipt_ref, signature, procedure_ref, outcome, completed_at)
			VALUES ($1, gen_random_uuid()::text, 'job', 'job-new', repeat('b', 64), 'techstack:stackkit/repair-volume', 'failed', now())`,
		`INSERT INTO operator_self_disclosures (id, tenant_id, owner_subject_id, source, disclosure_json)
			VALUES ('disclosure-old-source', $1, 'subject-old-source', 'techstack', '{}')`,
	} {
		if _, err := admin.ExecContext(ctx, statement, seed.tenantID); err == nil || !strings.Contains(err.Error(), "check") {
			t.Fatalf("an old spelling was admitted after the move: %v", err)
		}
	}
	// Whatever 0.49.19 would still write under an old spelling before 0.50.x
	// serves is refused at write, never stored for 0.50.x to misread.
	for _, refused := range []struct {
		statement string
		args      []any
		want      string
	}{
		{`UPDATE jobs SET result_json = '{"schema_version":"techstack.stackkit-lifecycle-result/v1"}' WHERE id = $1`, []any{seed.jobID}, "check"},
		{`UPDATE jobs SET payload_json = '{"techstack_id":"stack-forward"}' WHERE id = $1`, []any{seed.jobID}, "check"},
		{`UPDATE user_onboarding_state SET journey_id = 'techstack.platform' WHERE tenant_id = $1`, []any{seed.tenantID}, "check"},
		{`UPDATE advanced_issuer_keys SET issuer_id = 'techstack.' || $1 WHERE singleton`, []any{seed.issuerUUID}, "check"},
		{`UPDATE techstack_vm_leases SET lease_json = jsonb_set(lease_json, '{metadata,resource_decommission_claim_digest}', to_jsonb($1::text))
			WHERE id = $2`, []any{seed.oldLeaseDigest, seed.leaseID}, "check"},
		{`INSERT INTO techstack_vm_lease_operation_journal (tenant_id, lease_id, event_type, status, resource_generation_digest)
			VALUES ($1, $2, 'decommission', 'decommissioned', $3)`, []any{seed.tenantID, seed.leaseID, seed.oldLeaseDigest},
			"refuses a 0.49.19 resource generation digest"},
	} {
		if _, err := admin.ExecContext(ctx, refused.statement, refused.args...); err == nil || !strings.Contains(err.Error(), refused.want) {
			t.Fatalf("a 0.49.19 write was admitted after the move (%s): %v", refused.statement, err)
		}
	}
	// 0.50.x keeps writing its own spelling and digest.
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO techstack_vm_lease_operation_journal (tenant_id, lease_id, event_type, status, resource_generation_digest)
		VALUES ($1, $2, 'decommission', 'decommissioned', $3)`, seed.tenantID, seed.leaseID, newDigest)
	pinExecInTenant(t, ctx, admin, seed.tenantID, `UPDATE jobs SET result_json = '{"schema_version":"homelab.stackkit-lifecycle-result/v1"}' WHERE id = $1`, seed.jobID)
	pinExec(t, ctx, admin, `INSERT INTO failure_resolution_outcomes (tenant_id, resolution_id, receipt_kind, receipt_ref, signature, procedure_ref, outcome, completed_at)
		VALUES ($1, gen_random_uuid()::text, 'job', 'job-new', repeat('b', 64), 'homelab:stackkit/repair-volume', 'failed', now())`, seed.tenantID)
	for _, value := range []string{"homelab", "link", "cloud"} {
		pinExec(t, ctx, admin, `INSERT INTO operator_self_disclosures (id, tenant_id, owner_subject_id, source, disclosure_json)
			VALUES ($2, $1, $2, $3, '{}')`, seed.tenantID, "subject-"+value, value)
	}
}

// An object that would carry both the old and the new key refuses the whole
// migration: nothing is moved and the release's database leg fails.
func TestIntegrationHomelabForwardNamesKeepsTheNewKeyOfATwin(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	target, admin, _ := newForwardBatchDatabase(t, ctx, dsn)
	prepareForwardNamesRoles(t, ctx, admin)
	pinApplyMigrationsBefore(t, ctx, target, "199_")

	seed := seedForwardNameRows(t, ctx, admin)
	// Production held objects that carry the new key next to the old one.
	pinExecInTenant(t, ctx, admin, seed.tenantID, `UPDATE jobs SET result_json = result_json || '{"kit_deployment_id":"other","nested":[{"techstack_id":"a","kit_deployment_id":"b"}]}'::jsonb WHERE id = $1`, seed.jobID)
	if err := applyForwardNamesMigration(ctx, target); err != nil {
		t.Fatalf("twin apply = %v", err)
	}
	var top, nested string
	var old bool
	if err := admin.QueryRowContext(ctx, `SELECT result_json->>'kit_deployment_id', result_json->'nested'->0->>'kit_deployment_id',
			result_json::text ~ '"techstack_id"[[:space:]]*:' FROM jobs WHERE id = $1`, seed.jobID).Scan(&top, &nested, &old); err != nil {
		t.Fatal(err)
	}
	if top != "other" || nested != "b" || old {
		t.Fatalf("twin kept top=%q nested=%q old key left=%t", top, nested, old)
	}
	var helper bool
	if err := admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_proc WHERE proname = 'homelab_forward_drop_twin_key')`).Scan(&helper); err != nil {
		t.Fatal(err)
	}
	if helper {
		t.Fatal("the twin helper function outlived the migration")
	}
}

// forwardNamesDSN prefers the throwaway superuser server of CI and falls back
// to a private embedded server under the embeddedpg build tag.
func forwardNamesDSN(t *testing.T) string {
	t.Helper()
	dsn := integrationDSN()
	if dsn == "" {
		dsn = forwardNamesEmbeddedDSN(t)
	}
	if dsn == "" {
		t.Skip("HOMELAB_TEST_POSTGRES_URL not set and no embeddedpg tag; skipping Postgres integration test")
	}
	return dsn
}

// prepareForwardNamesRoles creates the NOLOGIN roles production prepares
// before the migration chain (scripts/schema-old-binary-check.sh) when the
// test cluster lacks them, and removes only what it created.
func prepareForwardNamesRoles(t *testing.T, ctx context.Context, admin *sql.DB) {
	t.Helper()
	for _, role := range []string{"techstack_application", "techstack_backup_worker"} {
		var exists bool
		if err := admin.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = $1)", role).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			continue
		}
		pinExec(t, ctx, admin, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION")
		t.Cleanup(func() {
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = admin.ExecContext(cleanupCtx, "DROP OWNED BY "+role)
			_, _ = admin.ExecContext(cleanupCtx, "DROP ROLE IF EXISTS "+role)
		})
	}
}

type forwardNameSeed struct {
	tenantID       string
	jobID          string
	issuerUUID     string
	leaseID        string
	oldLeaseDigest string
	stateUpdated   time.Time
}

// forwardNamesOldLeaseDigest is the 0.49.19 ResourceGenerationDigest: the
// same fixed struct and steps as pkg/vmleases/resource_generation.go under the
// old domain marker techstack.vmlease.resource-generation/v1.
func forwardNamesOldLeaseDigest(t *testing.T, lease vmlease.Lease) string {
	t.Helper()
	payload, err := json.Marshal(struct {
		Version              string `json:"version"`
		TenantID             string `json:"tenant_id"`
		LeaseID              string `json:"lease_id"`
		ResourceGenerationID string `json:"resource_generation_id"`
		ProviderID           string `json:"provider_id"`
		EngineVMID           string `json:"engine_vm_id"`
		SimulationID         string `json:"simulation_id"`
		VMID                 string `json:"vm_id"`
	}{
		Version:              "techstack.vmlease.resource-generation/v1",
		TenantID:             strings.TrimSpace(lease.Subject.OrgID),
		LeaseID:              strings.TrimSpace(string(lease.ID)),
		ResourceGenerationID: strings.TrimSpace(lease.Metadata[vmleases.MetadataKeyResourceGenerationID]),
		ProviderID:           strings.ToLower(strings.TrimSpace(lease.Resource.ProviderID)),
		EngineVMID:           strings.TrimSpace(lease.Resource.EngineVMID),
		SimulationID:         strings.TrimSpace(lease.Resource.SimulationID),
		VMID:                 strings.TrimSpace(lease.Resource.VMID),
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:])
}

// seedForwardNameRows writes the rows as the 0.49.19 server stored them. The
// superuser connection bypasses row level security only for the seed.
func seedForwardNameRows(t *testing.T, ctx context.Context, admin *sql.DB) forwardNameSeed {
	t.Helper()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	seed := forwardNameSeed{tenantID: "forward-names-" + suffix, jobID: "job-forward-" + suffix, issuerUUID: uuid.NewString(),
		leaseID: "lease-forward-" + suffix, stateUpdated: time.Date(2026, 11, 20, 9, 26, 0, 0, time.UTC)}
	keyID := "ed25519://sha256/" + strings.Repeat("c", 64)
	pinExec(t, ctx, admin, `INSERT INTO techstack_tenants (id, display_name, kind, status) VALUES ($1, $1, 'saas', 'active')`, seed.tenantID)
	pinExec(t, ctx, admin, `INSERT INTO advanced_issuer_keys (singleton, issuer_id, key_id, public_key, private_key_enc)
		VALUES (true, $1, $2, 'public-key', 'enc:v1:sealed')`, "techstack."+seed.issuerUUID, keyID)
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO advanced_trust_bindings (tenant_id, stack_id, owner_ref, bundle_sha256, issuer_id, key_id, imported_at)
		VALUES ($1, 'stack-forward', $2, $3, $4, $5, now())`,
		seed.tenantID, "owner/local/"+strings.Repeat("d", 32), "sha256:"+strings.Repeat("e", 64), "techstack", keyID)
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO failure_resolution_outcomes (tenant_id, resolution_id, receipt_kind, receipt_ref, signature, procedure_ref, outcome, completed_at)
		VALUES ($1, gen_random_uuid()::text, 'job', 'job-old', repeat('a', 64), 'techstack:stackkit/repair-volume', 'succeeded', now())`, seed.tenantID)
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO operator_self_disclosures (id, tenant_id, owner_subject_id, source, disclosure_json)
		VALUES ($2, $1, 'subject-typed', 'techstack', '{"experience":"technical"}')`, seed.tenantID, "disclosure-"+suffix)
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO user_onboarding_state (id, tenant_id, owner_subject_id, product, journey_id, journey_version, state_json, status, updated_at)
		VALUES ($2, $1, 'subject-typed', 'techstack', 'techstack.platform', 3, $3::jsonb, 'active', $4)`, seed.tenantID, "onboarding-"+suffix,
		`{"schema_version":1,"journey_id":"techstack.platform","journey_version":3,"completed":[{"step_id":"techstack.configure_intent","at":"2026-11-16T09:25:00Z","source":"derived"}],"seen_steps":["techstack.configure_intent","techstack.add_server"],"status":"active","dismissed_at":null,"reopened_at":null,"revision":2,"updated_at":"2026-11-20T09:26:00Z"}`,
		seed.stateUpdated)
	// A lease whose decommission 0.49.19 claimed. The fields exercise the
	// encoding the SQL must share with Go: surrounding Unicode space, HTML
	// escaping, a line separator, a quote and a backslash.
	generation := uuid.NewString()
	lease := vmlease.Lease{
		ID:           vmlease.LeaseID(seed.leaseID),
		Subject:      vmlease.Subject{Kind: vmlease.SubjectUser, ID: "subject-typed", OrgID: seed.tenantID},
		Resource:     vmlease.ResourceRef{ProviderID: "centron", EngineVMID: "engine-7", SimulationID: `sim "quoted" \\ <&>`, VMID: "\u00a0 vm\u2028x\t"},
		DesiredState: vmlease.DesiredStateRunning,
		Metadata:     map[string]string{vmleases.MetadataKeyResourceGenerationID: generation},
	}
	seed.oldLeaseDigest = forwardNamesOldLeaseDigest(t, lease)
	lease.Metadata[vmleases.MetadataKeyDecommissionClaimDigest] = seed.oldLeaseDigest
	leaseJSON, err := json.Marshal(lease)
	if err != nil {
		t.Fatal(err)
	}
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO techstack_vm_leases
		(id, tenant_id, subject_id, org_id, provider_id, engine_vm_id, desired_state, resource_generation_id, lease_json)
		VALUES ($1, $2, 'subject-typed', $2, 'centron', 'engine-7', 'running', $3::uuid, $4::jsonb)`,
		seed.leaseID, seed.tenantID, generation, string(leaseJSON))
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO techstack_vm_lease_operation_journal
		(tenant_id, lease_id, event_type, status, resource_generation_digest)
		VALUES ($1, $2, 'decommission', 'decommissioned', $3)`, seed.tenantID, seed.leaseID, seed.oldLeaseDigest)
	pinExecInTenant(t, ctx, admin, seed.tenantID, `INSERT INTO jobs (id, tenant_id, type, state, payload_json, result_json)
		VALUES ($2, $1, 'deploy', 'completed', $3::jsonb, $4::jsonb)`, seed.tenantID, seed.jobID,
		`{"techstack_enrollment":{"worker_id":"worker-forward"},"resource_generation_digest":"`+seed.oldLeaseDigest+`"}`,
		`{"schema_version":"techstack.stackkit-lifecycle-result/v1","techstack_id":"stack-forward","service_action_receipt":{"schema_version":"techstack.service-action-receipt/v1","techstack_id":"stack-forward"},"kept":"techstack.provider-control-operation/v1","note":"the old id \"techstack.wizard-intent/v1\" inside a sentence stays","techstack_id_note":"techstack_id"}`)
	return seed
}

func applyForwardNamesMigration(ctx context.Context, target *DB) error {
	body, err := migrationsFS.ReadFile(path.Join("migrations", forwardNamesMigration))
	if err != nil {
		return err
	}
	tx, err := target.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := executePendingMigration(ctx, tx, forwardNamesMigration, body); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(version) VALUES($1)", forwardNamesMigration); err != nil {
		return err
	}
	return tx.Commit()
}

// Migration 223 (platform-liod5u) failed the 2026-12-10 06:45 delivery: the
// body named about 60 hot tables, every one became an ACCESS EXCLUSIVE prelock
// and the locks never drained under live Guard traffic. The rewritten body
// creates only new objects, so the prelock set over it holds no existing
// table, and the real runner commits it on its first attempt while
// heartbeat-like writers, readers and short held transactions keep running
// without waiting on it.
func TestIntegrationForwardBatch223TakesNoExistingTableUnderLoad(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	batch, err := DeliveryForwardBatch()
	if err != nil {
		t.Fatal(err)
	}
	// The case applies the newest pending migration under load; 223 was the
	// first one it was written for.
	last := batch[len(batch)-1].Version
	target, load, name := newForwardBatchDatabase(t, ctx, dsn)
	prepareForwardNamesRoles(t, ctx, load)
	for _, role := range []string{"homelab_application", "techstack_runtime_system", "homelab_runtime_system"} {
		var exists bool
		if err := load.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)`, role).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if !exists {
			pinExec(t, ctx, load, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS NOINHERIT")
			t.Cleanup(func() {
				cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
				defer stop()
				_, _ = load.ExecContext(cleanup, "DROP OWNED BY "+role)
				_, _ = load.ExecContext(cleanup, "DROP ROLE "+role)
			})
		}
	}
	pinApplyMigrationsBefore(t, ctx, target, last)

	// The prelock set over the pending body: no existing table, unless the
	// migration declares its locks in a budget header. Then none of them is a
	// table the live traffic below writes, except techstack_tenants: 251 needs it
	// alone and briefly, so the traffic below writes it as a sign-in does.
	tx, err := target.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	bodies, err := forwardBatchBodies(batch)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := forwardBatchPrefix(ctx, tx, batch)
	if err != nil || prefix != len(batch)-1 {
		_ = tx.Rollback()
		t.Fatalf("only %s is pending: prefix %d of %d (%v)", last, prefix, len(batch), err)
	}
	tables, _, err := forwardLockSet(ctx, tx, bodies[prefix:])
	_ = tx.Rollback()
	declared := forwardBudgetHeader.Match(forwardLeadingComments(bodies[prefix]))
	hot := slices.ContainsFunc(tables, func(table string) bool {
		return slices.Contains([]string{"stacks", "workers", "servers", "jobs", "services", "nodes"}, strings.TrimPrefix(table, "public."))
	})
	hot = hot || slices.Contains(tables, "public.techstack_tenants") && len(tables) > 1
	if err != nil || hot || len(tables) != 0 && !declared {
		t.Fatalf("the %s body must name no hot or undeclared table outside function bodies, prelocks %v (%v)", last, tables, err)
	}

	// Live-like load on the hottest tables.
	for _, statement := range []string{
		`INSERT INTO techstack_tenants (id, display_name) VALUES ('load-t', 'load-t')`,
		`INSERT INTO stacks (id, tenant_id, name, owner_subject_id) VALUES ('load-s', 'load-t', 'load', 'load-owner')`,
		`INSERT INTO workers (id, tenant_id, hostname, owner_subject_id, stack_id, approved, status) VALUES ('load-w', 'load-t', 'h', 'load-owner', 'load-s', true, 'online')`,
		`INSERT INTO servers (id, tenant_id, owner_subject_id, name, stack_id, worker_id) VALUES ('load-v', 'load-t', 'load-owner', 'v', 'load-s', 'load-w')`,
		`INSERT INTO jobs (id, tenant_id, type, stack_id, state) VALUES ('load-j', 'load-t', 'deploy', 'load-s', 'completed')`,
	} {
		pinExecInTenant(t, ctx, target.DB, "load-t", statement)
	}
	type sample struct{ worst atomic.Int64 }
	var worst sample
	var rounds atomic.Int64
	loadCtx, stopLoad := context.WithCancel(ctx)
	var wg sync.WaitGroup
	operation := func(statement string, hold time.Duration) {
		defer wg.Done()
		for loadCtx.Err() == nil {
			started := time.Now()
			tx, err := load.BeginTx(loadCtx, nil)
			if err != nil {
				continue
			}
			_, err = tx.ExecContext(loadCtx, `SELECT set_config('app.tenant_id', 'load-t', true)`)
			if err == nil {
				_, err = tx.ExecContext(loadCtx, statement)
			}
			if hold > 0 {
				time.Sleep(hold)
			}
			if err == nil {
				err = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
			if err == nil {
				if waited := time.Since(started) - hold; waited.Nanoseconds() > worst.worst.Load() {
					worst.worst.Store(waited.Nanoseconds())
				}
				rounds.Add(1)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	for _, op := range []struct {
		statement string
		hold      time.Duration
	}{
		{`UPDATE servers SET last_heartbeat_at = now(), connection_state = 'connected' WHERE id = 'load-v'`, 0},
		{`UPDATE workers SET last_seen_at = now() WHERE id = 'load-w'`, 0},
		{`UPDATE jobs SET progress = (progress + 1) % 100 WHERE id = 'load-j'`, 0},
		{`SELECT count(*) FROM stacks, servers, workers`, 0},
		{`SELECT count(*) FROM services, nodes, jobs`, 0},
		{`UPDATE servers SET last_heartbeat_at = now() WHERE id = 'load-v'`, 300 * time.Millisecond},
		{`INSERT INTO techstack_tenants (id, display_name) VALUES ('load-t', 'load-t') ON CONFLICT (id) DO UPDATE SET updated_at = now()`, 0},
		{`SELECT count(*) FROM techstack_tenants`, 300 * time.Millisecond},
	} {
		wg.Add(1)
		go operation(op.statement, op.hold)
	}
	time.Sleep(500 * time.Millisecond)
	worst.worst.Store(0)

	var system string
	if err := target.QueryRowContext(ctx, "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&system); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvDatabaseMigrationMode, "apply")
	t.Setenv(EnvAllowDBGenesis, "false")
	t.Setenv(EnvExpectedDatabaseIdentity, name+"@"+system)
	retryLog := forwardRetryLog
	t.Cleanup(func() { forwardRetryLog = retryLog })
	var log strings.Builder
	forwardRetryLog = &log
	before := rounds.Load()
	started := time.Now()
	err = target.MigrateForwardBatch(ctx, batch, func(context.Context, *sql.Tx) error { return nil })
	took := time.Since(started)
	time.Sleep(300 * time.Millisecond)
	stopLoad()
	wg.Wait()
	if err != nil {
		t.Fatalf("%s must commit under the load: %v\n%s", last, err, log.String())
	}
	attempts := 1 + strings.Count(log.String(), "rolled back")
	maxWait := time.Duration(worst.worst.Load())
	t.Logf("%s committed in %s after %d attempt(s); load ran %d operations during the window, the slowest waited %s", last,
		took.Round(time.Millisecond), attempts, rounds.Load()-before, maxWait.Round(time.Millisecond))
	if attempts != 1 || maxWait > time.Second || rounds.Load() == before {
		t.Fatalf("attempts %d, slowest load operation %s, rounds %d", attempts, maxWait, rounds.Load()-before)
	}
	if state, err := target.InspectForwardBatch(ctx, batch); err != nil || len(state.Pending) != 0 {
		t.Fatalf("the ledger must hold %s: %+v %v", last, state, err)
	}
}

// A routine body names tables without locking them; a DO block runs and keeps
// every name; a routine with a quoted-string body keeps its header text only
// up to its own semicolon (platform-liod5u).
func TestForwardLockTargetsSkipRoutineBodies(t *testing.T) {
	registryHistory, err := migrationsFS.ReadFile("migrations/229_tenant_move_registry_history.sql")
	if err != nil {
		t.Fatal(err)
	}
	if names, _ := forwardLockTargets([][]byte{registryHistory}); len(names) != 0 {
		t.Fatalf("registry-history routine replacement must not prelock hot tables: %v", names)
	}
	// platform-liod5u: names inside routine bodies are never prelocked. With the
	// statement-aware prelock (kombify-StackKits-uk0u) a DO block names nothing
	// either: it takes its own locks when it runs, under the 800 ms lock timeout.
	body := []byte(`
CREATE OR REPLACE FUNCTION f_one() RETURNS int LANGUAGE sql AS $$ SELECT count(*)::int FROM stacks $$;
CREATE FUNCTION f_two() RETURNS trigger LANGUAGE plpgsql AS $body$ BEGIN UPDATE workers SET id = id; RETURN NEW; END $body$;
CREATE PROCEDURE p_one() LANGUAGE sql AS 'SELECT 1';
DO $tag$ BEGIN PERFORM 1 FROM servers; END $tag$;
UPDATE jobs SET id = id;
CREATE TRIGGER t AFTER UPDATE ON nodes FOR EACH ROW EXECUTE FUNCTION f_two();`)
	names, modes := forwardLockTargets([][]byte{body})
	want := map[string]forwardLockMode{"jobs": forwardLockRowExclusive, "nodes": forwardLockShareRowExclusive}
	if len(names) != len(want) {
		t.Fatalf("candidates = %v, want only jobs and nodes", names)
	}
	for name, mode := range want {
		if modes[name] != mode {
			t.Fatalf("%s mode = %v, want %v (all: %v)", name, modes[name], mode, modes)
		}
	}
}

func TestForwardAttemptRequiresConfirmedRollback(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rollback error
		retry    bool
	}{
		{"acknowledged rollback", nil, true},
		{"lost rollback response", errors.New("connection lost"), false},
		{"transaction already closed", sql.ErrTxDone, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer sqlDB.Close()
			mock.ExpectBegin()
			mock.ExpectExec("SELECT pg_catalog.set_config").WithArgs("120000ms").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec("SELECT pg_catalog.set_config").WithArgs("800ms").WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectExec("LOCK TABLE schema_migrations").WillReturnError(&pgconn.PgError{Code: "55P03"})
			rollback := mock.ExpectRollback()
			if tc.rollback != nil {
				rollback.WillReturnError(tc.rollback)
			}
			conn, err := sqlDB.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			_, err = applyForwardBatchAttempt(t.Context(), conn, nil, nil, nil, nil, &forwardMigration{})
			if retryableForwardLock(err) != tc.retry {
				t.Fatalf("retry=%v: %v", tc.retry, err)
			}
			if errors.Is(err, ErrForwardOutcomeUnknown) == tc.retry {
				t.Fatalf("outcome classification: %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
	for _, err := range []error{
		&pgconn.PgError{Code: "55P03"},
		forwardRolledBackError{&pgconn.PgError{Code: "57014"}},
		forwardRolledBackError{forwardCommitError{&pgconn.PgError{Code: "40P01"}}},
		forwardRolledBackError{errForwardPreLockLimit},
		errors.Join(ErrForwardOutcomeUnknown, forwardRolledBackError{&pgconn.PgError{Code: "55P03"}}),
	} {
		if retryableForwardLock(err) {
			t.Fatalf("unsafe retry: %v", err)
		}
	}
}

// The runtime erasure login cannot see household_projection_bindings, and the
// account tables have no owner_subject_id. Migration 242 has to count the
// bindings anyway and delete only this tenant's account rows.
func TestDatasubjectAccountCoverage(t *testing.T) {
	dsn := forwardNamesDSN(t)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	target, admin, databaseName := newForwardBatchDatabase(t, ctx, dsn)
	prepareForwardNamesRoles(t, ctx, admin)
	var migrationOwner string
	if err := target.QueryRowContext(ctx, `SELECT current_user`).Scan(&migrationOwner); err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"homelab_application", "techstack_runtime_system", "homelab_runtime_system"} {
		var exists bool
		if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)`, role).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			continue
		}
		pinExec(t, ctx, admin, "CREATE ROLE "+role+" NOLOGIN NOSUPERUSER NOBYPASSRLS NOINHERIT")
		t.Cleanup(func() {
			cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
			defer stop()
			_, _ = admin.ExecContext(cleanup, "DROP OWNED BY "+role)
			_, _ = admin.ExecContext(cleanup, "DROP ROLE "+role)
		})
	}
	// The calls run as techstack_runtime_system. SET LOCAL ROLE needs SET on
	// the membership; INHERIT stays off so the migration owner's own
	// statements do not gain that role's privileges.
	pinExec(t, ctx, admin, "GRANT techstack_runtime_system TO "+migrationOwner+" WITH ADMIN FALSE, INHERIT FALSE, SET TRUE")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, _ = admin.ExecContext(cleanup, "REVOKE techstack_runtime_system FROM "+migrationOwner)
	})
	pinApplyMigrationsBefore(t, ctx, target, "999_")

	var runtimeExec, homelabExec, applicationExec, publicExec bool
	var nologin, bypass bool
	var policyDDL, protectedDelete int
	var searchPath, ownerName string
	if err := target.QueryRowContext(ctx, `SELECT
		has_function_privilege('techstack_runtime_system', 'public.homelab_datasubject_coverage_inventory(text,text)', 'EXECUTE'),
		has_function_privilege('homelab_runtime_system', 'public.homelab_datasubject_account_erase(text,text,boolean)', 'EXECUTE'),
		EXISTS (
			SELECT 1 FROM pg_proc f
			JOIN pg_namespace n ON n.oid = f.pronamespace
			CROSS JOIN LATERAL aclexplode(COALESCE(f.proacl, acldefault('f', f.proowner))) acl
			WHERE n.nspname = 'public' AND f.proname = 'homelab_datasubject_account_erase'
			  AND acl.grantee = 0 AND acl.privilege_type = 'EXECUTE'
		),
		COALESCE((SELECT replace(configuration, ' ', '') FROM pg_proc f JOIN pg_namespace n ON n.oid = f.pronamespace
			CROSS JOIN LATERAL unnest(f.proconfig) configuration
			WHERE n.nspname = 'public' AND f.proname = 'homelab_datasubject_coverage_inventory' AND configuration LIKE 'search_path=%'), ''),
		CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'techstack_application')
			THEN has_function_privilege('techstack_application', 'public.homelab_datasubject_account_erase(text,text,boolean)', 'EXECUTE')
			ELSE false END,
		(SELECT r.rolname FROM pg_proc f
			JOIN pg_namespace n ON n.oid = f.pronamespace
			JOIN pg_roles r ON r.oid = f.proowner
			WHERE n.nspname = 'public' AND f.proname = 'homelab_datasubject_account_erase'),
		(SELECT NOT r.rolcanlogin AND NOT r.rolinherit AND NOT r.rolsuper FROM pg_roles r WHERE r.rolname = 'homelab_datasubject_definer'),
		(SELECT r.rolbypassrls FROM pg_roles r WHERE r.rolname = 'homelab_datasubject_definer'),
		(SELECT count(*) FROM pg_proc f
			JOIN pg_namespace n ON n.oid = f.pronamespace
			WHERE n.nspname = 'public'
			  AND f.proname IN ('homelab_datasubject_coverage_inventory', 'homelab_datasubject_account_erase')
			  AND (position('CREATE POLICY' IN f.prosrc) > 0 OR position('DROP POLICY' IN f.prosrc) > 0)),
		(SELECT count(*) FROM unnest(ARRAY[
			'household_projection_bindings', 'servers', 'techstack_vm_leases', 'managed_runtime_support_replacements',
			'managed_runtime_capacity_reservations', 'managed_runtime_server_slots',
			'provider_stale_capacity_recovery_candidates', 'homelab_identity_mutation_receipts'
		]) AS protected(relname)
			WHERE has_table_privilege('homelab_datasubject_definer', format('public.%I', protected.relname)::regclass, 'DELETE'))
		`).Scan(&runtimeExec, &homelabExec, &publicExec, &searchPath, &applicationExec, &ownerName, &nologin, &bypass, &policyDDL, &protectedDelete); err != nil {
		t.Fatal(err)
	}
	if !runtimeExec || !homelabExec || publicExec || applicationExec || searchPath != "search_path=pg_catalog,public,pg_temp" ||
		ownerName != "homelab_datasubject_definer" || !nologin || bypass || policyDDL != 0 || protectedDelete != 0 {
		t.Fatalf("coverage posture runtime=%v homelab=%v public=%v application=%v search_path=%q owner=%q nologin=%v bypass=%v policyDDL=%d protectedDelete=%d",
			runtimeExec, homelabExec, publicExec, applicationExec, searchPath, ownerName, nologin, bypass, policyDDL, protectedDelete)
	}

	const (
		tenantA = "tenant-a"
		tenantB = "tenant-b"
		tenantP = "tenant-p"
		subject = "auth0|covered"
		shared  = "auth0|shared"
		prov    = "auth0|provider"
	)
	for _, tenant := range []string{tenantA, tenantB, tenantP} {
		pinExecInTenant(t, ctx, target.DB, tenant, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, tenant)
	}
	pinExec(t, ctx, target.DB, `INSERT INTO techstack_users(id) VALUES ($1), ($2), ($3)`, subject, shared, prov)
	pinExecInTenant(t, ctx, target.DB, tenantA, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-a', $1, $2, 'owner', $2)`, tenantA, subject)
	pinExecInTenant(t, ctx, target.DB, tenantA, `INSERT INTO audit_events(tenant_id, actor_subject_id, action, resource_type) VALUES ($1, $2, 'login', 'session')`, tenantA, subject)
	pinExecInTenant(t, ctx, target.DB, tenantB, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-b', $1, $2, 'owner', $2)`, tenantB, shared)
	pinExecInTenant(t, ctx, target.DB, tenantA, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-shared-a', $1, $2, 'owner', $2)`, tenantA, shared)
	pinExecInTenant(t, ctx, target.DB, tenantP, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-p', $1, $2, 'owner', $2)`, tenantP, prov)
	seedHouseholdBinding(t, ctx, target.DB, tenantA, subject)

	visible := countInTenant(t, ctx, target.DB, tenantA, `SELECT count(*) FROM household_projection_bindings WHERE tenant_id = $1 AND owner_subject_id = $2`, tenantA, subject)
	if visible != 0 {
		t.Fatalf("owner read of household bindings = %d, want 0 under FORCE RLS", visible)
	}
	live, tomb := coverageHousehold(t, ctx, target.DB, tenantA, subject)
	if live != 1 || tomb != 0 {
		t.Fatalf("household inventory live=%d tomb=%d", live, tomb)
	}
	blocked := eraseOutcomes(t, ctx, target.DB, tenantA, subject)
	if blocked["household_projection_bindings"] != "blocked:live_binding" {
		t.Fatalf("erase with a live binding = %v", blocked)
	}
	if n := countInTenant(t, ctx, target.DB, tenantA, `SELECT count(*) FROM techstack_memberships WHERE subject_id = $1`, subject); n != 1 {
		t.Fatalf("blocked erase removed the membership: %d", n)
	}

	clearHouseholdBinding(t, ctx, target.DB, tenantA, subject)
	deleted := eraseOutcomes(t, ctx, target.DB, tenantA, subject)
	if deleted["techstack_memberships"] != "deleted" || deleted["audit_events"] != "deleted" || deleted["techstack_users"] != "deleted" {
		t.Fatalf("account erase = %v", deleted)
	}
	if _, keptUser := deleted["techstack_users"]; !keptUser {
		t.Fatal("sole user was not deleted")
	}
	if n := countInTenant(t, ctx, target.DB, tenantA, `SELECT count(*) FROM techstack_users WHERE id = $1`, subject); n != 0 {
		t.Fatalf("subject user remains: %d", n)
	}
	// The shared user still anchors tenant B, so tenant A's erase must keep the row.
	sharedErase := eraseOutcomes(t, ctx, target.DB, tenantA, shared)
	if sharedErase["techstack_memberships"] != "deleted" {
		t.Fatalf("shared membership erase = %v", sharedErase)
	}
	if _, deletedUser := sharedErase["techstack_users"]; deletedUser {
		t.Fatal("user with another tenant was deleted")
	}
	if n := countInTenant(t, ctx, target.DB, tenantB, `SELECT count(*) FROM techstack_users WHERE id = $1`, shared); n != 1 {
		t.Fatalf("shared user missing after the first tenant erase: %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantB, `SELECT count(*) FROM techstack_memberships WHERE user_id = $1`, shared); n != 1 {
		t.Fatalf("other tenant membership = %d", n)
	}
	second := eraseOutcomes(t, ctx, target.DB, tenantB, shared)
	if second["techstack_users"] != "deleted" {
		t.Fatalf("last anchor erase = %v", second)
	}

	pinExecInTenant(t, ctx, target.DB, tenantP, `INSERT INTO servers(id, tenant_id, owner_subject_id, name) VALUES ('srv-p', $1, $2, 'p')`, tenantP, prov)
	providerBlocked := eraseOutcomes(t, ctx, target.DB, tenantP, prov)
	if providerBlocked["servers"] != "blocked:no_delete_privilege" {
		t.Fatalf("provider erase = %v", providerBlocked)
	}
	if n := countInTenant(t, ctx, target.DB, tenantP, `SELECT count(*) FROM techstack_memberships WHERE subject_id = $1`, prov); n != 1 {
		t.Fatalf("provider block removed the membership: %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantP, `SELECT count(*) FROM servers WHERE id = 'srv-p'`); n != 1 {
		t.Fatalf("provider row = %d", n)
	}

	// Member B's provider row must not block member A, and it must not report
	// kept:tenant_container while B still occupies the tenant. The account
	// routine deletes A's membership and user and leaves A's directory row.
	// The store forgets that row only when no owner-scoped row remains.
	const (
		tenantM = "tenant-m"
		memberA = "auth0|member-a"
		memberB = "auth0|member-b"
	)
	pinExecInTenant(t, ctx, target.DB, tenantM, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, tenantM)
	pinExec(t, ctx, target.DB, `INSERT INTO techstack_users(id) VALUES ($1), ($2)`, memberA, memberB)
	pinExecInTenant(t, ctx, target.DB, tenantM, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-ma', $1, $2, 'owner', $2)`, tenantM, memberA)
	pinExecInTenant(t, ctx, target.DB, tenantM, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-mb', $1, $2, 'member', $2)`, tenantM, memberB)
	pinExecInTenant(t, ctx, target.DB, tenantM, `INSERT INTO servers(id, tenant_id, owner_subject_id, name) VALUES ('srv-b', $1, $2, 'b')`, tenantM, memberB)
	memberErase := eraseOutcomes(t, ctx, target.DB, tenantM, memberA)
	if memberErase["techstack_memberships"] != "deleted" || memberErase["techstack_users"] != "deleted" {
		t.Fatalf("member A erase = %v", memberErase)
	}
	if outcome, reported := memberErase["techstack_tenants"]; reported {
		t.Fatalf("shared tenant reported %s for member A, want no kept:tenant_container: %v", outcome, memberErase)
	}
	if _, blocked := memberErase["servers"]; blocked {
		t.Fatalf("member B server blocked member A: %v", memberErase)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_memberships WHERE subject_id = $1`, memberA); n != 0 {
		t.Fatalf("member A membership remains: %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_users WHERE id = $1`, memberA); n != 0 {
		t.Fatalf("member A user remains: %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_memberships WHERE subject_id = $1`, memberB); n != 1 {
		t.Fatalf("member B membership = %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_users WHERE id = $1`, memberB); n != 1 {
		t.Fatalf("member B user = %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_tenants WHERE id = $1`, tenantM); n != 1 {
		t.Fatalf("shared tenant = %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM servers WHERE id = 'srv-b' AND owner_subject_id = $1`, memberB); n != 1 {
		t.Fatalf("member B server = %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_subject_directory WHERE tenant_id = $1 AND owner_subject_id = $2`, tenantM, memberA); n != 1 {
		t.Fatalf("account erase forgot member A directory on its own: %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_subject_directory WHERE tenant_id = $1 AND owner_subject_id = $2`, tenantM, memberB); n != 1 {
		t.Fatalf("member B directory = %d", n)
	}

	// The runtime login cannot see or delete the directory table. sqlstore
	// forgets the row only after its own remaining-row count is zero.
	root := prepareErasureLogin(t, ctx, dsn, databaseName, target.DB)
	runtimeDB := openRuntimeSystemDB(t, ctx, target.DB)
	if SubjectStoreErase == nil {
		t.Fatal("datasubject store erase bridge is not linked")
	}
	if err := SubjectStoreErase(ctx, runtimeDB, tenantM, memberA); err != nil {
		t.Fatalf("store erase with no remaining rows: %v", err)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_subject_directory WHERE tenant_id = $1 AND owner_subject_id = $2`, tenantM, memberA); n != 0 {
		t.Fatalf("store erase left member A directory: %d", n)
	}

	// A retained evidence row keeps the directory so a later erasure still
	// finds this tenant. provider_stale_capacity_recovery_candidates is the
	// same retained class as managed_runtime_capacity_reservations.
	const memberKept = "auth0|member-kept"
	pinExec(t, ctx, target.DB, `INSERT INTO techstack_users(id) VALUES ($1)`, memberKept)
	pinExecInTenant(t, ctx, target.DB, tenantM, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-kept', $1, $2, 'member', $2)`, tenantM, memberKept)
	pinExecInTenant(t, ctx, target.DB, tenantM, `INSERT INTO provider_stale_capacity_recovery_candidates (tenant_id, lease_id, owner_subject_id, stack_id) VALUES ($1, 'lease-kept', $2, 'stack-kept')`, tenantM, memberKept)
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_subject_directory WHERE tenant_id = $1 AND owner_subject_id = $2`, tenantM, memberKept); n != 1 {
		t.Fatalf("member with evidence directory = %d", n)
	}
	pinExec(t, ctx, target.DB, `GRANT SELECT ON TABLE public.provider_stale_capacity_recovery_candidates TO techstack_runtime_system`)
	if err := SubjectStoreErase(ctx, runtimeDB, tenantM, memberKept); err != nil {
		t.Fatalf("store erase with retained evidence: %v", err)
	}
	pinExec(t, ctx, target.DB, `REVOKE SELECT ON TABLE public.provider_stale_capacity_recovery_candidates FROM techstack_runtime_system`)
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM techstack_subject_directory WHERE tenant_id = $1 AND owner_subject_id = $2`, tenantM, memberKept); n != 1 {
		t.Fatalf("retained evidence dropped the directory: %d", n)
	}
	if n := countInTenant(t, ctx, target.DB, tenantM, `SELECT count(*) FROM provider_stale_capacity_recovery_candidates WHERE tenant_id = $1 AND owner_subject_id = $2`, tenantM, memberKept); n != 1 {
		t.Fatalf("retained evidence row = %d", n)
	}

	assertProviderErase(t, ctx, root, target.DB, runtimeDB)
	assertModernLinkErase(t, ctx, root, target.DB, runtimeDB)
	assertTenantAnswer(t, ctx, root, target.DB, runtimeDB)
}

// erasureRuntime is one managed runtime of an erased subject. Every id carries
// the marker, so a snapshot finds each row that belongs to it.
type erasureRuntime struct {
	desiredState, lifecycle, authority string
	// released and absent record the provider's proof for the generation.
	absent, released, retired bool
	// reprovisioned adds an earlier generation that nothing proves absent.
	reprovisioned bool
	// also holds statements for rows only this case has. With bare they are all
	// the case has next to its homelab and stack.
	also []string
	bare bool
}

// prepareErasureLogin gives the runtime login what the release preparation
// gives it, no more. It returns a superuser connection for the fixtures.
func prepareErasureLogin(t *testing.T, ctx context.Context, dsn, databaseName string, owner *sql.DB) *sql.DB {
	t.Helper()
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.Database = databaseName
	root := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = root.Close() })
	executors := func() (roles string) {
		t.Helper()
		if err := root.QueryRowContext(ctx, `SELECT COALESCE(string_agg(COALESCE(r.rolname, 'public'), ',' ORDER BY r.rolname), '')
			FROM pg_proc f CROSS JOIN LATERAL aclexplode(COALESCE(f.proacl, acldefault('f', f.proowner))) acl LEFT JOIN pg_roles r ON r.oid = acl.grantee
			WHERE f.oid = 'public.homelab_datasubject_provider_erase(text,text,boolean)'::regprocedure AND acl.grantee <> f.proowner`).Scan(&roles); err != nil {
			t.Fatal(err)
		}
		return roles
	}
	// The migration alone changes no login: the release still running would
	// refuse to start with a capability it does not know.
	if roles := executors(); roles != "" {
		t.Fatalf("migration 245 lets %s execute the provider erase", roles)
	}
	principal := ApplicationPrincipal{Role: RuntimeSystemRole}
	if principal.AuthorityOwner, err = ApplicationAuthorityOwner(ctx, owner); err != nil {
		t.Fatal(err)
	}
	pinExec(t, ctx, root, `ALTER ROLE techstack_runtime_system LOGIN`)
	pinExec(t, ctx, root, `REVOKE ALL ON DATABASE `+databaseName+` FROM PUBLIC`)
	pinExec(t, ctx, root, `REVOKE CREATE ON SCHEMA public FROM PUBLIC`)
	pinExec(t, ctx, root, `REVOKE EXECUTE ON ALL FUNCTIONS IN SCHEMA public FROM PUBLIC`)
	pinExec(t, ctx, root, `REVOKE ALL ON ALL TABLES IN SCHEMA public FROM techstack_runtime_system`)
	pinExec(t, ctx, root, `REVOKE ALL ON FUNCTION techstack_forget_subject_directory(text, text) FROM techstack_runtime_system`)
	var pin ExpectedDatabaseIdentity
	if err := root.QueryRowContext(ctx, `SELECT current_database(), system_identifier::text FROM pg_control_system()`).Scan(&pin.DatabaseName, &pin.SystemIdentifier); err != nil {
		t.Fatal(err)
	}
	prepare, err := owner.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = prepare.Rollback() }()
	if err := InstallApplicationCapabilitiesWithIdentity(ctx, prepare, principal, pin); err != nil {
		t.Fatalf("prepare the runtime login: %v", err)
	}
	if err := prepare.Commit(); err != nil {
		t.Fatal(err)
	}
	if roles := executors(); roles != RuntimeSystemRole {
		t.Fatalf("provider erase is executable by %s", roles)
	}
	return root
}

// assertProviderErase covers migration 245: provider rows of an erased subject
// go exactly when provider absence is proven, and never another member's.
func assertProviderErase(t *testing.T, ctx context.Context, root, owner, runtimeDB *sql.DB) {
	t.Helper()
	// Every table that keeps a server or lease from being deleted, directly or
	// through another table, has to be part of the routine. A table that holds
	// back a row the server's delete cascades to counts too.
	var uncovered sql.NullString
	if err := root.QueryRowContext(ctx, `
		WITH RECURSIVE graph(oid) AS (
			SELECT unnest(ARRAY['public.servers'::regclass, 'public.techstack_vm_leases'::regclass]::oid[])
			UNION
			SELECT c.conrelid FROM pg_constraint c JOIN graph g ON g.oid = c.confrelid
			WHERE c.contype = 'f'
		)
		SELECT string_agg(r.relname, ',' ORDER BY r.relname) FROM graph g JOIN pg_class r ON r.oid = g.oid
		WHERE EXISTS (SELECT 1 FROM pg_constraint c JOIN graph parent ON parent.oid = c.confrelid
			WHERE c.contype = 'f' AND c.conrelid = g.oid AND c.confdeltype IN ('r', 'a'))
		AND NOT EXISTS (SELECT 1 FROM pg_proc f WHERE f.oid = 'public.homelab_datasubject_provider_erase(text,text,boolean)'::regprocedure
			AND (strpos(f.prosrc, quote_literal(r.relname)) > 0 OR strpos(f.prosrc, 'DELETE FROM public.' || r.relname || ' ') > 0))`).Scan(&uncovered); err != nil {
		t.Fatal(err)
	}
	if uncovered.Valid {
		t.Fatalf("tables reference servers or leases outside the provider erase: %s", uncovered.String)
	}
	const tenant, soleTenant, lastTenant = "tenant-rt", "tenant-sole", "tenant-last"
	var ownerRole string
	if err := owner.QueryRowContext(ctx, `SELECT current_user`).Scan(&ownerRole); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{tenant, soleTenant, lastTenant} {
		pinExecInTenant(t, ctx, owner, id, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, id)
	}
	terminal := erasureRuntime{desiredState: "absent", lifecycle: "decommissioned", authority: "homelab_provider_control", absent: true, released: true}
	seed := func(tenant, marker string, runtime erasureRuntime) string {
		t.Helper()
		subject := "auth0|" + marker
		pinExec(t, ctx, owner, `INSERT INTO techstack_users(id) VALUES ($1)`, subject)
		pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ($1, $2, $3, 'member', $3)`, "m-"+marker, tenant, subject)
		seedErasureRuntime(t, ctx, root, tenant, marker, subject, runtime)
		return subject
	}

	// operation is one more operation of the case's lease.
	operation := func(id, kind, generation, status, phase string) string {
		revision := "NULL"
		if kind == "provision" {
			revision = "1"
		}
		return `INSERT INTO provider_operations (tenant_id, operation_id, lease_id, operation, idempotency_key, adapter_id, command_digest, command_json,
			ledger_revision, desired_spec_revision, status, phase, head_sequence, head_receipt_digest, requested_at, created_at, updated_at, provision_dispatch_mode)
			VALUES (:tenant, '` + id + `-{m}', 'lease-{m}', '` + kind + `', '` + id + `-{m}', 'ionos', :sha, jsonb_build_object('command', jsonb_build_object('resource_generation_id', ` + generation + `)),
			1, ` + revision + `, '` + status + `', '` + phase + `', 1, :sha, now(), now(), now(), 'blocked')`
	}
	with := func(runtime erasureRuntime, also ...string) erasureRuntime {
		runtime.also = also
		return runtime
	}
	ownerless := `INSERT INTO stacks(id, tenant_id, name) VALUES ('ownerless-{m}', :tenant, '{m}')`
	ownerlessService := `INSERT INTO services(id, tenant_id, stack_id, server_id, target_kind, service_key, name) VALUES ('ownerless-{m}', :tenant, 'ownerless-{m}', 'server-{m}', 'server', 'web', '{m}')`
	replacement := func(owner, source, destination, slot string) string {
		return `INSERT INTO managed_runtime_support_replacements(tenant_id, replacement_id, owner_subject_id, stack_id, runtime_slot_id, source_lease_id, source_server_id,
			source_resource_generation_id, source_generation_ordinal, source_product_slug, source_execution_profile, case_ref, reason, authorized_by, evidence_ref,
			idempotency_key, request_digest, destination_server_id, phase)
			VALUES (:tenant, 'replacement-{m}', '` + owner + `', 'gone-{m}', '` + slot + `', 'gone-{m}', '` + source + `', 'gone-{m}', 1, 'p', 'p', '{m}', '{m}', 'staff', '{m}', '{m}', :sha, '` + destination + `', 'completed')`
	}

	bystander := seed(tenant, "rt-bystander", terminal)
	seed(tenant, "rt-neighbour", terminal)
	bystanderRows := markedRows(t, ctx, root, "rt-bystander")
	for _, tc := range []struct {
		marker  string
		runtime erasureRuntime
		live    int64
		blocked string
	}{
		{"rt-live", erasureRuntime{desiredState: "running", lifecycle: "active", authority: "homelab_provider_control"}, 2, "servers:blocked:live_resource,techstack_vm_leases:blocked:live_resource"},
		{"rt-pending", erasureRuntime{desiredState: "absent", lifecycle: "decommissioning", authority: "homelab_provider_control"}, 1, "provider_operations:blocked:operation_in_flight_decommission,servers:blocked:live_resource,techstack_vm_leases:blocked:absence_unproven"},
		{"rt-reprovisioned", erasureRuntime{desiredState: "absent", lifecycle: "decommissioned", authority: "homelab_provider_control", absent: true, released: true, reprovisioned: true}, 0, "techstack_vm_leases:blocked:absence_unproven"},
		{"rt-legacy", erasureRuntime{desiredState: "running", lifecycle: "active", authority: "legacy_simulate"}, 2, "servers:blocked:live_resource,techstack_vm_leases:blocked:live_resource"},
		// A live lease that only names its owner.
		{"rt-owneronly", with(erasureRuntime{desiredState: "running", lifecycle: "active", authority: "homelab_provider_control"},
			`UPDATE techstack_vm_leases SET subject_id = NULL WHERE id = 'lease-{m}'`), 2, "servers:blocked:live_resource,techstack_vm_leases:blocked:live_resource"},
		// A pre-ledger lease without any custody resolution.
		{"rt-unresolved", erasureRuntime{desiredState: "absent", lifecycle: "decommissioned", authority: "legacy_simulate"}, 0, "techstack_vm_leases:blocked:absence_unproven"},
		// The retirement covers one generation, not the earlier one.
		{"rt-halfretired", erasureRuntime{desiredState: "running", lifecycle: "active", authority: "legacy_simulate", retired: true, reprovisioned: true}, 0, "techstack_vm_leases:blocked:absence_unproven"},
		// Everything is proven, but the ledger still works on the lease.
		{"rt-inflight", with(terminal, operation("again", "decommission", ":generation", "pending", "absence_pending")), 0, "provider_operations:blocked:operation_in_flight_decommission"},
		// The only trace of the earlier generation is a failed teardown.
		{"rt-teardownfailed", with(terminal, operation("again", "decommission", ":earlier", "failed", "failed")), 0, "techstack_vm_leases:blocked:absence_unproven"},
		// The remaining cases hang rows of somebody else, or of nobody known,
		// on the runtime.
		{"rt-ownerless", with(terminal, ownerless, ownerlessService), 0, "servers:blocked:foreign_reference"},
		{"rt-appliedstate", with(terminal, `INSERT INTO stack_applied_states(tenant_id, stack_id, node_ref, server_id, generation, status, source_job_id, source_operation, observed_at)
			VALUES (:tenant, 'stack-rt-neighbour', '{m}', 'server-{m}', 1, 'unverified', '{m}', 'apply', now())`), 0, "servers:blocked:foreign_reference"},
		{"rt-foreignhome", with(terminal, `UPDATE home_assistant_owner_bindings SET lease_id = 'lease-rt-neighbour' WHERE binding_ref = 'home-{m}'`), 0, "servers:blocked:foreign_reference"},
		{"rt-foreignslot", with(terminal, `UPDATE managed_runtime_server_slots SET stack_id = 'stack-rt-neighbour', slot_key = '{m}' WHERE slot_id = 'slot-{m}'`), 0, "servers:blocked:foreign_reference"},
		{"rt-substrate", with(terminal, `INSERT INTO substrate_bindings(tenant_id, server_id, worker_id, node, revision, config_json) VALUES (:tenant, 'server-{m}', 'worker-rt-neighbour', 'pve', 1, '{}')`), 0, "servers:blocked:foreign_reference"},
		{"rt-replacementout", with(terminal, replacement("auth0|{m}", "server-{m}", "server-rt-neighbour", "slot-{m}")), 0, "servers:blocked:foreign_reference"},
		{"rt-replacementin", with(terminal, replacement("auth0|rt-neighbour", "gone-{m}", "server-{m}", "slot-rt-neighbour")), 0, "servers:blocked:foreign_reference"},
		{"rt-replacementslot", with(terminal, replacement("auth0|rt-neighbour", "gone-{m}", "gone-{m}", "slot-{m}")), 0, "servers:blocked:foreign_reference"},
	} {
		subject := seed(tenant, tc.marker, tc.runtime)
		before := markedRows(t, ctx, root, tc.marker)
		if err := SubjectStoreErase(ctx, runtimeDB, tenant, subject); err == nil {
			t.Fatalf("%s was erased", tc.marker)
		}
		var outcomes string
		erase := pinBeginInTenant(t, ctx, runtimeDB, tenant)
		if err := erase.QueryRowContext(ctx, `SELECT string_agg(table_name || ':' || outcome, ',' ORDER BY table_name, outcome) FROM homelab_datasubject_provider_erase($1, $2, true)`, tenant, subject).Scan(&outcomes); err != nil {
			t.Fatal(err)
		}
		if err := erase.Commit(); err != nil {
			t.Fatal(err)
		}
		if outcomes != tc.blocked {
			t.Fatalf("%s provider erase = %s, want %s", tc.marker, outcomes, tc.blocked)
		}
		if after := markedRows(t, ctx, root, tc.marker); !maps.Equal(before, after) {
			t.Fatalf("%s blocked erase changed rows: %v -> %v", tc.marker, before, after)
		}
		if live, datasets, err := SubjectStoreInventory(ctx, runtimeDB, tenant, subject); err != nil || live != tc.live || len(slices.Compact(slices.Clone(datasets))) != len(datasets) {
			t.Fatalf("%s live resources = %d in %v %v, want %d", tc.marker, live, datasets, err, tc.live)
		}
	}

	evidence := []string{"managed_runtime_capacity_release_facts", "managed_runtime_capacity_reservations", "managed_runtime_server_slots", "provider_absence_observations"}
	for _, tc := range []struct {
		marker   string
		runtime  erasureRuntime
		archived []string
		// tenant is the shared one unless set; kept names other tables.
		tenant string
		kept   []string
	}{
		{marker: "rt-terminal", runtime: terminal, archived: evidence},
		{marker: "rt-retired", runtime: erasureRuntime{desiredState: "running", lifecycle: "active", authority: "legacy_simulate", retired: true},
			archived: []string{"managed_runtime_capacity_quarantine_retirements", "managed_runtime_capacity_reservations"}},
		// The person has only a server that never had a lease, or only a lease
		// that never had a server.
		{marker: "rt-serveralone", runtime: erasureRuntime{bare: true, also: []string{`INSERT INTO servers(id, tenant_id, stack_id, owner_subject_id, name, lifecycle_state, desired_state) VALUES ('server-{m}', :tenant, 'stack-{m}', :subject, '{m}', 'planned', 'running')`}}},
		{marker: "rt-leasealone", runtime: erasureRuntime{bare: true, also: []string{`INSERT INTO techstack_vm_leases(id, tenant_id, subject_id, owner_subject_id, resource_generation_id, desired_state, lease_json)
			VALUES ('lease-{m}', :tenant, :subject, :subject, :generation, 'absent', jsonb_build_object('metadata', jsonb_build_object('resource_generation_id', :generation, 'custody_resolution_status', 'resolved')))`}}},
		{marker: "rt-ports", runtime: with(terminal,
			`INSERT INTO server_port_claim_generations(tenant_id, server_id, server_generation, stack_id, resolved_plan_hash, claim_set_digest) VALUES (:tenant, 'server-{m}', 1, 'stack-{m}', '{m}', :sha)`,
			`INSERT INTO server_port_reservations(id, tenant_id, server_id, server_generation, transport, bind_address, port, sharing) VALUES ('port-{m}', :tenant, 'server-{m}', 1, 'tcp', '0.0.0.0', 443, 'exclusive')`,
			`INSERT INTO server_port_reservation_claims(id, tenant_id, reservation_id, server_id, server_generation, stack_id, resolved_plan_hash, requirement_id, exposure, claim_digest)
				VALUES ('claim-{m}', :tenant, 'port-{m}', 'server-{m}', 1, 'stack-{m}', '{m}', 'web', 'public', :sha)`), archived: evidence},
		// The ledger keeps a provision that never got a resource pending for
		// good; its terminalization is the proof.
		{marker: "rt-terminalized", runtime: with(terminal, operation("again", "provision", ":earlier", "pending", "requested"),
			`INSERT INTO provider_operation_resource_free_terminalizations(tenant_id, operation_id, lease_id, lease_revision, server_id, server_generation, resource_generation_id, head_sequence, head_receipt_digest, authority, terminalized_at)
				VALUES (:tenant, 'again-{m}', 'lease-{m}', 1, 'server-{m}', 1, :earlier, 1, :sha, 'no_dispatch_custody', now())`), archived: evidence},
		// The only person of a tenant also owns the service on a stack without
		// an owner. The stack itself names nobody and stays.
		{marker: "rt-sole", runtime: with(terminal, ownerless, ownerlessService), archived: evidence, tenant: soleTenant, kept: []string{"stacks"}},
		// The only person of a tenant with nothing else in it: the tenant goes.
		// The archived evidence still names it, so the directory entry stays.
		{marker: "rt-last", runtime: terminal, archived: evidence, tenant: lastTenant},
	} {
		tenant := cmp.Or(tc.tenant, tenant)
		subject := seed(tenant, tc.marker, tc.runtime)
		if live, datasets, err := SubjectStoreInventory(ctx, runtimeDB, tenant, subject); err != nil || live != 0 {
			t.Fatalf("%s live resources = %d in %v %v", tc.marker, live, datasets, err)
		}
		if err := SubjectStoreErase(ctx, runtimeDB, tenant, subject); err != nil {
			t.Fatalf("%s erase: %v", tc.marker, err)
		}
		erased := markedRows(t, ctx, root, tc.marker)
		remain := tc.kept
		if len(tc.archived) > 0 {
			remain = append([]string{"erased_provider_evidence", "techstack_subject_directory"}, remain...)
		}
		slices.Sort(remain)
		if tables := slices.Sorted(maps.Keys(erased)); !slices.Equal(tables, remain) {
			t.Fatalf("%s rows remain in %v", tc.marker, tables)
		}
		var archived string
		if err := root.QueryRowContext(ctx, `SELECT COALESCE(string_agg(source_table, ',' ORDER BY source_table), '') FROM techstack_archive.erased_provider_evidence WHERE tenant_id = $1 AND subject_id = $2`, tenant, subject).Scan(&archived); err != nil {
			t.Fatal(err)
		}
		if archived != strings.Join(tc.archived, ",") {
			t.Fatalf("%s archived evidence = %s", tc.marker, archived)
		}
		if err := SubjectStoreErase(ctx, runtimeDB, tenant, subject); err != nil {
			t.Fatalf("%s second erase: %v", tc.marker, err)
		}
		if again := markedRows(t, ctx, root, tc.marker); !maps.Equal(erased, again) {
			t.Fatalf("%s second erase changed rows: %v -> %v", tc.marker, erased, again)
		}
	}
	if left := markedRows(t, ctx, root, lastTenant); left["techstack_tenants"] != "" || left["stack_tenant_directory"] != "" {
		t.Fatalf("the tenant of an erased sole person remains: %v", left)
	}
	if after := markedRows(t, ctx, root, "rt-bystander"); !maps.Equal(bystanderRows, after) {
		t.Fatalf("another member's rows changed: %v -> %v", bystanderRows, after)
	}

	// A single-login install runs the erasure as the owner, who can read the
	// directories without row level security. The person's entries in another
	// tenant stay.
	pinExec(t, ctx, root, `GRANT EXECUTE ON FUNCTION homelab_datasubject_coverage_inventory(text, text), homelab_datasubject_account_erase(text, text, boolean) TO `+pgx.Identifier{ownerRole}.Sanitize())
	single := seed(tenant, "rt-single", terminal)
	pinExec(t, ctx, root, `INSERT INTO techstack_subject_directory(tenant_id, owner_subject_id) VALUES ($1, $2)`, soleTenant, single)
	pinExec(t, ctx, root, `INSERT INTO provider_managed_lease_renewal_directory(tenant_id, lease_id, owner_subject_id, provider_id, resource_generation_id, valid_until) VALUES ($1, 'lease-elsewhere', $2, 'ionos', $3, now())`, soleTenant, single, uuid.NewString())
	if err := SubjectStoreErase(ctx, owner, tenant, single); err != nil {
		t.Fatalf("single-login erase: %v", err)
	}
	var elsewhere int
	if err := root.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM techstack_subject_directory WHERE tenant_id = $1 AND owner_subject_id = $2)
		+ (SELECT count(*) FROM provider_managed_lease_renewal_directory WHERE tenant_id = $1 AND owner_subject_id = $2)`, soleTenant, single).Scan(&elsewhere); err != nil || elsewhere != 2 {
		t.Fatalf("single-login erase left %d of 2 directory entries of another tenant: %v", elsewhere, err)
	}

	// The setting alone opens no guard: the runtime login does not own the
	// table, and the owner without the setting stays refused.
	for name, database := range map[string]*sql.DB{"runtime": runtimeDB, "owner": owner} {
		tx := pinBeginInTenant(t, ctx, database, tenant)
		if name == "runtime" {
			if _, err := tx.ExecContext(ctx, `SELECT set_config('homelab.datasubject_provider_erase', $1, true)`, tenant); err != nil {
				t.Fatal(err)
			}
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM techstack_vm_lease_operation_journal WHERE lease_id = 'lease-rt-bystander'`)
		_ = tx.Rollback()
		if err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%s deleted the append-only journal: %v", name, err)
		}
	}
	// Another tenant's scope reaches nothing.
	tx := pinBeginInTenant(t, ctx, runtimeDB, "tenant-m")
	_, err := tx.ExecContext(ctx, `SELECT * FROM homelab_datasubject_provider_erase($1, $2, true)`, tenant, bystander)
	_ = tx.Rollback()
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "42501" {
		t.Fatalf("erase outside the tenant scope = %v", err)
	}
}

// assertTenantAnswer covers migration 248: the erasure of the only person of a
// tenant deletes the tenant or says why it stays, whatever tables exist. The
// first case runs on the complete schema, so it also fails when a new tenant
// table is unreadable for homelab_datasubject_definer.
func assertTenantAnswer(t *testing.T, ctx context.Context, root, owner, runtimeDB *sql.DB) {
	t.Helper()
	const (
		table       = `CREATE TABLE public.answer_probe(tenant_id text NOT NULL)`
		grant       = `GRANT SELECT ON public.answer_probe TO homelab_datasubject_definer`
		rowSecurity = `ALTER TABLE public.answer_probe ENABLE ROW LEVEL SECURITY, FORCE ROW LEVEL SECURITY`
		toPublic    = `CREATE POLICY tenant_isolation ON public.answer_probe USING (tenant_id = current_setting('app.tenant_id', true))`
		restrictive = `CREATE POLICY somebody_else ON public.answer_probe AS RESTRICTIVE USING (session_user = 'nobody')`
		member      = `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('other-{t}', '{t}', 'auth0|other-{t}', 'member', 'auth0|other-{t}')`
		server      = `INSERT INTO servers(id, tenant_id, owner_subject_id, name) VALUES ('other-{t}', '{t}', 'auth0|other-{t}', 'other')`
		gone        = "auth_config:deleted,techstack_memberships:deleted,techstack_tenants:deleted,techstack_users:deleted"
		kept        = ",techstack_tenants:kept:tenant_container,techstack_users:deleted"
		// Rows of the erased person, and all that the writers of the two tables
		// record when no person acted.
		logs = `INSERT INTO audit_events(tenant_id, actor_subject_id, action, resource_type, resource_id) VALUES
			('{t}', 'auth0|{t}', 'security_update_policy.set', 'server', 's'),
			('{t}', NULL, 'ril.workflow.run.created', 'ril_workflow_run', 'run-1'), ('{t}', '', 'sweep', 'stack', NULL),
			('{t}', '{t}', 'ril.workflow.step.created', 'ril_workflow_run', 'provider-incident-1'),
			('{t}', 'homelab-preview', 'execution.gateway.bound', 'native_gateway_admission', 'g'),
			('{t}', 'homelab-preview', 'execution.gateway.created', 'native_gateway_admission', 'g'),
			('{t}', 'homelab-preview', 'execution.request.admitted', 'native_execution_request', 'r')`
		moreLogs = `INSERT INTO activity_log(id, tenant_id, actor_subject_id, action) VALUES
			('own-{t}', '{t}', 'auth0|{t}', 'drift'), ('null-{t}', '{t}', NULL, 'drift'), ('empty-{t}', '{t}', '', 'drift')`
		ownLogs = "activity_log:deleted,audit_events:deleted,"
		// The rows already deleted come back with the caller's rollback.
		unreadable   = "answer_probe:blocked:unreadable,techstack_memberships:deleted,techstack_users:deleted"
		auditKept    = "activity_log:deleted,audit_events:deleted,audit_events:kept:tenant_container,techstack_memberships:deleted" + kept
		activityKept = "activity_log:deleted,activity_log:kept:tenant_container,audit_events:deleted,techstack_memberships:deleted" + kept
	)
	const (
		origin     = `SET LOCAL session_replication_role = origin`
		otherUser  = `INSERT INTO techstack_users(id) VALUES ('auth0|other-{t}')`
		preference = `INSERT INTO failure_telemetry_preferences(tenant_id, subject_id, enabled) VALUES ('{t}', 'nobody', false)`
		splitGone  = "auth_sessions:deleted,identity_subject_links:deleted,techstack_memberships:deleted,techstack_users:deleted"
	)
	split := []string{origin, `INSERT INTO techstack_users(id) VALUES ('user-{t}')`, `UPDATE techstack_memberships SET user_id = 'user-{t}' WHERE id = 'm-{t}'`,
		`INSERT INTO auth_sessions(id, tenant_id, user_id, subject_id, provider_key, session_hash, expires_at) VALUES
			('s1-{t}', '{t}', 'user-{t}', 'auth0|{t}', 'p', 'h1', now()), ('s2-{t}', '{t}', NULL, 'user-{t}', 'p', 'h2', now())`,
		`INSERT INTO identity_providers(provider_key, provider_type, display_name) VALUES ('answer', 'generic_oidc', 'answer') ON CONFLICT DO NOTHING`,
		`INSERT INTO identity_subject_links(id, tenant_id, provider_key, subject_id) VALUES ('l-{t}', '{t}', 'answer', 'user-{t}')`}
	provider := `INSERT INTO identity_providers(provider_key, provider_type, display_name) VALUES ('answer', 'generic_oidc', 'answer') ON CONFLICT DO NOTHING`
	// Somebody else signed in here without a membership of this tenant.
	otherSignedIn := []string{origin, otherUser, provider,
		`INSERT INTO auth_sessions(id, tenant_id, user_id, subject_id, provider_key, session_hash, expires_at) VALUES
			('own-{t}', '{t}', 'auth0|other-{t}', 'auth0|other-{t}', 'p', 'h1', now()), ('cross-{t}', '{t}', 'auth0|other-{t}', 'auth0|{t}', 'p', 'h2', now())`,
		`INSERT INTO local_auth_identities(id, tenant_id, user_id, email, password_hash) VALUES ('i-{t}', '{t}', 'auth0|other-{t}', '{t}@example.test', 'x')`,
		`INSERT INTO identity_subject_links(id, tenant_id, provider_key, subject_id) VALUES ('l-{t}', '{t}', 'answer', 'auth0|other-{t}')`,
		`INSERT INTO audit_events(tenant_id, actor_subject_id, action, resource_type) VALUES ('{t}', 'auth0|other-{t}', 'login', 'session')`,
		`INSERT INTO activity_log(id, tenant_id, actor_subject_id, action) VALUES ('other-{t}', '{t}', 'auth0|other-{t}', 'drift')`}
	// The other person's own tenant. Its id names the person, as a personal tenant does.
	elsewhere := []string{`INSERT INTO techstack_tenants(id, display_name) VALUES ('auth0|other-{t}', 'elsewhere')`,
		`INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('elsewhere-{t}', 'auth0|other-{t}', 'auth0|other-{t}', 'owner', 'auth0|other-{t}')`}
	crossSession := `INSERT INTO auth_sessions(id, tenant_id, user_id, subject_id, provider_key, session_hash, expires_at) VALUES ('s-{t}', '{t}', 'auth0|other-{t}', 'auth0|{t}', 'p', 'h', now())`
	audit := func(values string) string {
		return `INSERT INTO audit_events(tenant_id, actor_subject_id, action, resource_type, resource_id) VALUES ('{t}', ` + values + `)`
	}
	// What the person set for themselves, and a message addressed to them.
	settings := func(tenant, id string) []string {
		values := `('` + tenant + `-` + id + `', '` + tenant + `', '` + id + `', `
		return []string{`INSERT INTO feature_preferences(id, tenant_id, subject_id, feature_key) VALUES ` + values + `'f')`,
			`INSERT INTO feature_consents(id, tenant_id, subject_id, feature_key) VALUES ` + values + `'f')`,
			`INSERT INTO failure_telemetry_preferences(tenant_id, subject_id, enabled) VALUES ('` + tenant + `', '` + id + `', false)`,
			`INSERT INTO techstack_notification_outbox(idempotency_key, tenant_id, auth0_user_id, topic_slug) VALUES ` + values + `'t')`}
	}
	const settingsGone = "failure_telemetry_preferences:deleted,feature_consents:deleted,feature_preferences:deleted,"
	settingsRows := []string{"failure_telemetry_preferences:1", "feature_consents:1", "feature_preferences:1", "techstack_notification_outbox:1"}
	// Records of what the person did, one in each of the two columns of the
	// support replacement, and one row that only a machine wrote.
	records := []string{`INSERT INTO ril_commands(id, tenant_id, actor_subject_id, command_class) VALUES ('r1-{t}', '{t}', 'auth0|{t}', 'c'), ('r2-{t}', '{t}', 'auth0|{t}', 'c')`,
		`INSERT INTO guard_repair_policies(tenant_id, worker_id, approved_by) VALUES ('{t}', 'w', 'auth0|{t}'), ('{t}', 'w2', 'guard-local-policy:p')`,
		`INSERT INTO provider_credential_handles(tenant_id, handle_id, handle_version, provider_id, credential_mode, subject_kind, subject_id, grant_id, credential_scope, custody_ref, connection_ref)
			VALUES ('{t}', 'h', 1, 'hetzner', 'byok', 'user', 'auth0|{t}', 'g', 's', 'custody://h', 'provider-connection://h')`,
		`INSERT INTO household_projection_bindings(tenant_id, owner_subject_id, cloud_subject, revision, action, effect_digest, username) VALUES ('{t}', 'auth0|other-{t}', 'auth0|{t}', 1, 'add', repeat('ab', 32), 'member')`,
		`INSERT INTO stack_backup_schedules(tenant_id, stack_id, owner_id, cadence, next_due_at) VALUES ('{t}', 's', 'auth0|{t}', 'daily', now())`}
	recordRows := []string{"guard_repair_policies:1", "household_projection_bindings:1", "provider_credential_handles:1", "ril_commands:2", "stack_backup_schedules:1"}
	// An app workload at Fly and one in the IONOS pool, each with its command and slot.
	fly := func(id, subject, ended string) string {
		return `INSERT INTO fly_machine_generations(tenant_id, generation_id, subject_id, app_id, fly_app, custody_hash, spec, released, absence_evidence_ref)
			VALUES ('{t}', 'fly-` + id + `-{t}', '` + subject + `', 'a', 'f', repeat('a', 64), '{"region":"fra","isolation_class":"firecracker","memory_mb":256}', ` + ended + `, 'e')`
	}
	flyCommand := func(id, subject string) string {
		return `INSERT INTO fly_machine_commands(tenant_id, command_id, fly_app, generation_id, subject_id, app_id, action, request_digest, claim_until) VALUES ('{t}', '` + id + `', 'f', 'fly-` + id + `-{t}', '` + subject + `', 'a', 'provision', repeat('a', 64), now())`
	}
	pool := func(ended string) []string {
		return []string{`INSERT INTO ionos_pool_generations(tenant_id, generation_id, node_id, spec, memory_mb, released, absence_evidence_ref)
			VALUES ('{t}', 'pool-{t}', 'n', jsonb_build_object('node_id', 'n', 'workload', jsonb_build_object('tenant_id', '{t}', 'handle', 'pool-{t}', 'memory_mb', 128)), 128, ` + ended + `, 'e')`,
			`INSERT INTO ionos_pool_commands(tenant_id, command_id, node_id, generation_id, subject_id, app_id, action, request_digest, claim_until) VALUES ('{t}', 'c', 'n', 'pool-{t}', 'auth0|{t}', 'a', 'provision', repeat('a', 64), now())`}
	}
	slot := func(state, released, evidence string) string {
		return `INSERT INTO managed_app_slot_reservations(tenant_id, generation_id, account_id, subject_id, app_id, placement, allowance_limit, allowance_until, state, released_at, absence_evidence_ref)
			VALUES ('{t}', 'slot-{t}', 'account', 'auth0|{t}', 'a', 'fly', 1, now(), '` + state + `', ` + released + `, '` + evidence + `')`
	}
	ended := append(pool("true"), fly("own", "auth0|{t}", "true"), flyCommand("own", "auth0|{t}"), slot("released", "now()", "e"))
	const live = "homelab_live_provider_resources"
	activity := func(actor string) string {
		return `INSERT INTO activity_log(id, tenant_id, actor_subject_id, action) VALUES ('other-{t}', '{t}', '` + actor + `', 'drift')`
	}
	for _, tc := range []struct {
		name  string
		setup []string
		want  string
		// blocks: nothing changes and the store names this.
		// stays: the tenant and its auth_config are still there afterwards.
		blocks string
		stays  bool
		// holders is what the log names when nobody else is known in the tenant.
		holders string
		// receipt lists this as deleted, besides the tenant.
		receipt []string
		// listed is the tenant's directory after a kept tenant.
		listed string
		// release removes what keeps the tenant; the next erasure ends it.
		release string
		// namesake is a user no row refers to; it must still be there.
		namesake string
		// records are the retained rows per table the receipt lists.
		records []string
	}{
		{name: "sole", want: gone},
		{name: "no-using", setup: []string{table, grant, rowSecurity, `CREATE POLICY p ON public.answer_probe WITH CHECK (tenant_id = current_setting('app.tenant_id', true))`}, want: unreadable, blocks: "answer_probe:unreadable"},
		{name: "further-condition", setup: []string{table, grant, rowSecurity, `CREATE POLICY p ON public.answer_probe USING (tenant_id = current_setting('app.tenant_id', true) AND session_user = 'nobody')`}, want: unreadable, blocks: "answer_probe:unreadable"},
		{name: "restrictive-condition", setup: []string{table, grant, rowSecurity, toPublic, `CREATE POLICY r ON public.answer_probe AS RESTRICTIVE USING (session_user <> 'nobody' AND current_user = 'nobody')`}, want: unreadable, blocks: "answer_probe:unreadable"},
		// The person has a user id besides the subject.
		{name: "split", setup: append(slices.Clone(split), audit("'user-{t}', 'security_update_policy.changed', 'server', 's'")), want: "audit_events:deleted,auth_config:deleted,auth_sessions:deleted,identity_subject_links:deleted,techstack_memberships:deleted,techstack_tenants:deleted,techstack_users:deleted",
			receipt: []string{"techstack_users:2", "auth_sessions:2", "identity_subject_links:1", "audit_events:1"}},
		{name: "split-asked-by-user-id", setup: []string{origin, `UPDATE techstack_memberships SET subject_id = 'subject-{t}' WHERE id = 'm-{t}'`}, want: gone},
		{name: "split-kept", setup: append([]string{preference}, split...), want: "auth_sessions:deleted,failure_telemetry_preferences:kept:tenant_container,identity_subject_links:deleted,techstack_memberships:deleted" + kept,
			stays: true, holders: "failure_telemetry_preferences:unowned_rows", listed: "auth0|{t},user-{t}", release: `DELETE FROM failure_telemetry_preferences WHERE tenant_id = '{t}'`},
		{name: "split-shared", setup: append(slices.Clone(split), otherUser, member), want: splitGone, stays: true, listed: "auth0|other-{t}"},
		// A pair that something contradicts blocks: another membership or a
		// session also names one of the two ids, here or in another tenant.
		{name: "split-used-by-member", setup: append(slices.Clone(split), otherUser, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('other-{t}', '{t}', 'auth0|other-{t}', 'member', 'user-{t}')`),
			want: "techstack_memberships:blocked:ambiguous_identity", blocks: "techstack_memberships:ambiguous_identity"},
		{name: "split-used-elsewhere", setup: append(slices.Clone(split), otherUser, elsewhere[0], `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('elsewhere-{t}', 'auth0|other-{t}', 'user-{t}', 'owner', 'auth0|other-{t}')`),
			want: "techstack_memberships:blocked:ambiguous_identity", blocks: "techstack_memberships:ambiguous_identity"},
		{name: "split-used-by-session", setup: append(slices.Clone(split), otherUser, elsewhere[0], `INSERT INTO auth_sessions(id, tenant_id, user_id, subject_id, provider_key, session_hash, expires_at) VALUES ('s3-{t}', 'auth0|other-{t}', 'user-{t}', 'auth0|other-{t}', 'p', 'h3', now())`),
			want: "auth_sessions:blocked:ambiguous_identity", blocks: "auth_sessions:ambiguous_identity"},
		{name: "shared-subject", setup: []string{origin, otherUser, `INSERT INTO techstack_users(id) VALUES ('user-{t}')`, `UPDATE techstack_memberships SET user_id = 'user-{t}', provider_key = 'one' WHERE id = 'm-{t}'`,
			`INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, provider_key, subject_id) VALUES ('other-{t}', '{t}', 'auth0|other-{t}', 'member', 'two', 'auth0|{t}')`},
			want: "techstack_memberships:blocked:ambiguous_identity", blocks: "techstack_memberships:ambiguous_identity"},
		// A session proves nothing. It goes, and nothing else of the other person.
		{name: "session-with-member", setup: []string{origin, otherUser, member, crossSession},
			want: "auth_sessions:deleted,techstack_memberships:deleted,techstack_users:deleted", stays: true, listed: "auth0|other-{t}"},
		{name: "session-with-local-user", setup: otherSignedIn,
			want: "auth_sessions:deleted,techstack_memberships:deleted,techstack_users:deleted", stays: true, listed: "auth0|other-{t}"},
		{name: "session-with-member-elsewhere", setup: append(slices.Clone(otherSignedIn), elsewhere...),
			want: "auth_sessions:deleted,techstack_memberships:deleted,techstack_users:deleted", stays: true, listed: "auth0|other-{t}"},
		{name: "session-with-breakglass", setup: append(slices.Clone(otherSignedIn), `INSERT INTO breakglass_admin(id, tenant_id, user_id, email, password_hash) VALUES ('b-{t}', 'operator-{t}', 'auth0|other-{t}', 'b@example.test', 'x')`),
			want: "auth_sessions:deleted,techstack_memberships:deleted,techstack_users:deleted", stays: true, listed: "auth0|other-{t}"},
		{name: "session-only", setup: append([]string{origin, otherUser, crossSession}, elsewhere...),
			want: "auth_config:deleted,auth_sessions:deleted,techstack_memberships:deleted,techstack_tenants:deleted,techstack_users:deleted"},
		// Ids are compared trimmed, but a user row goes only by its exact id.
		{name: "padded-user", setup: []string{origin, `INSERT INTO techstack_users(id) VALUES (' user-{t}'), ('user-{t}')`, `UPDATE techstack_memberships SET user_id = ' user-{t}' WHERE id = 'm-{t}'`},
			want: gone, namesake: "user-{t}"},
		{name: "padded-household", setup: []string{`INSERT INTO household_projection_bindings(tenant_id, owner_subject_id, cloud_subject, revision, action, effect_digest, username) VALUES ('{t}', ' auth0|{t}', 'c-{t}', 1, 'add', repeat('ab', 32), 'member')`},
			want: "household_projection_bindings:blocked:live_binding", blocks: "household_projection_bindings:live_binding"},
		{name: "padded-owned-row", setup: []string{otherUser, member, `INSERT INTO stacks(id, tenant_id, owner_subject_id, name) VALUES ('padded-{t}', '{t}', ' auth0|{t}', 'one')`},
			want: "stacks:blocked:linked_id_rows,techstack_memberships:deleted,techstack_users:deleted", blocks: "stacks:linked_id_rows"},
		{name: "split-owned-rows", setup: append([]string{`INSERT INTO stacks(id, tenant_id, owner_subject_id, name) VALUES ('linked-{t}', '{t}', 'user-{t}', 'one')`}, split...),
			want: "auth_sessions:deleted,identity_subject_links:deleted,stacks:blocked:linked_id_rows,techstack_memberships:deleted,techstack_users:deleted", blocks: "stacks:linked_id_rows"},
		{name: "split-household", setup: append(slices.Clone(split), `INSERT INTO household_projection_bindings(tenant_id, owner_subject_id, cloud_subject, revision, action, effect_digest, username) VALUES ('{t}', 'user-{t}', 'c-{t}', 1, 'add', repeat('ab', 32), 'member')`),
			want: "household_projection_bindings:blocked:live_binding", blocks: "household_projection_bindings:live_binding"},
		// Only a row names somebody else: an entry outlives its rows.
		{name: "entry-without-rows", setup: []string{`INSERT INTO techstack_subject_directory(tenant_id, owner_subject_id) VALUES ('{t}', 'auth0|left-{t}')`}, want: gone},
		{name: "entry-with-rows", setup: []string{server, `INSERT INTO techstack_subject_directory(tenant_id, owner_subject_id) VALUES ('{t}', 'auth0|other-{t}')`},
			want: "techstack_memberships:deleted,techstack_users:deleted", stays: true, listed: "auth0|other-{t}"},
		{name: "session-of-nobody", setup: []string{`INSERT INTO auth_sessions(id, tenant_id, subject_id, provider_key, session_hash, expires_at) VALUES ('s-{t}', '{t}', '', 'p', 'h', now())`},
			want: "auth_sessions:kept:tenant_container,techstack_memberships:deleted" + kept, stays: true, holders: "auth_sessions:unowned_rows"},
		{name: "own-row-hidden", setup: []string{`INSERT INTO auth_sessions(id, tenant_id, subject_id, provider_key, session_hash, expires_at) VALUES ('s-{t}', '{t}', 'auth0|{t}', 'p', 'h', now())`,
			`CREATE POLICY answer_hidden ON auth_sessions AS RESTRICTIVE FOR DELETE USING (false)`},
			want: "auth_sessions:blocked:own_rows_remain,techstack_memberships:deleted,techstack_users:deleted", blocks: "auth_sessions:own_rows_remain"},
		{name: "append-only", setup: []string{`CREATE TABLE public.answer_probe(shell text REFERENCES techstack_tenants(id) ON DELETE CASCADE)`, `INSERT INTO answer_probe VALUES ('{t}')`,
			`CREATE FUNCTION public.answer_keep() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'append-only' USING ERRCODE = '55000'; END $$`,
			`CREATE TRIGGER keep BEFORE DELETE ON answer_probe FOR EACH ROW EXECUTE FUNCTION answer_keep()`},
			want: "techstack_memberships:deleted,techstack_tenants:blocked:sqlstate_55000,techstack_users:deleted", blocks: "techstack_tenants:sqlstate_55000"},
		{name: "public-permissive", setup: []string{table, grant, rowSecurity, toPublic}, want: gone},
		{name: "public-restrictive", setup: []string{table, grant, rowSecurity, toPublic, restrictive, logs, moreLogs}, want: "activity_log:deleted,answer_probe:blocked:unreadable,audit_events:deleted,techstack_memberships:deleted,techstack_users:deleted", blocks: "answer_probe:unreadable"},
		{name: "no-policy", setup: []string{table, grant, rowSecurity}, want: unreadable, blocks: "answer_probe:unreadable"},
		{name: "no-grant", setup: []string{table}, want: unreadable, blocks: "answer_probe:unreadable"},
		{name: "unreadable-other-member", setup: []string{table, member, logs, moreLogs}, want: ownLogs + "techstack_memberships:deleted,techstack_users:deleted", stays: true},
		{name: "unreadable-other-server", setup: []string{table, server}, want: "answer_probe:kept:tenant_container,servers:kept:tenant_container,techstack_memberships:deleted" + kept,
			stays: true, holders: "servers:other_owner,answer_probe:unreadable"},
		{name: "logs", setup: []string{logs, moreLogs}, want: "activity_log:deleted,activity_log:deleted,audit_events:deleted,audit_events:deleted," + gone,
			receipt: []string{"activity_log:3", "audit_events:7"}},
		{name: "logs-only-unnamed", setup: []string{`INSERT INTO audit_events(tenant_id, action, resource_type) VALUES ('{t}', 'sweep', 'stack')`}, want: "audit_events:deleted," + gone,
			receipt: []string{"audit_events:1"}},
		{name: "referenced", setup: []string{logs, moreLogs, `CREATE TABLE public.answer_probe(shell text REFERENCES techstack_tenants(id))`, `INSERT INTO answer_probe VALUES ('{t}')`},
			want: ownLogs + "techstack_memberships:deleted,techstack_tenants:blocked:sqlstate_23503,techstack_users:deleted", blocks: "techstack_tenants:sqlstate_23503"},
		{name: "evidence", setup: []string{`INSERT INTO ionos_pool_generations(tenant_id, generation_id, node_id, spec, memory_mb, released, absence_evidence_ref)
			VALUES ('{t}', 'g-{t}', 'n', jsonb_build_object('node_id', 'n', 'workload', jsonb_build_object('tenant_id', '{t}', 'handle', 'g-{t}', 'memory_mb', 128)), 128, true, 'e')`,
			logs, moreLogs, `INSERT INTO failure_telemetry_preferences(tenant_id, subject_id, enabled) VALUES ('{t}', 'nobody', false)`},
			want:  ownLogs + "failure_telemetry_preferences:kept:tenant_container,ionos_pool_generations:kept:tenant_container,techstack_memberships:deleted" + kept,
			stays: true, holders: "failure_telemetry_preferences:unowned_rows,ionos_pool_generations:provider_evidence"},
		{name: "household-attempt", setup: []string{`INSERT INTO household_projection_attempts(tenant_id, projection_key, projection_revision, command_id, agent_id, stackkit_instance_id, command_json)
			VALUES ('{t}', repeat('a', 64), 1, 'c-{t}', 'a', 'i', '{}')`}, want: "household_projection_attempts:kept:tenant_container,techstack_memberships:deleted" + kept,
			stays: true, holders: "household_projection_attempts:unowned_rows"},
		// Any actor that no writer proves to be a machine is another person.
		{name: "actor-person", setup: []string{logs, moreLogs, audit("'auth0|other-{t}', 'security_update_policy.set', 'server', 's'")}, want: auditKept, stays: true, holders: "audit_events:unowned_rows"},
		{name: "actor-unknown", setup: []string{logs, moreLogs, audit("'service:homelab', 'sweep', 'stack', NULL")}, want: auditKept, stays: true, holders: "audit_events:unowned_rows"},
		{name: "actor-blank", setup: []string{logs, moreLogs, audit("' ', 'sweep', 'stack', NULL")}, want: auditKept, stays: true, holders: "audit_events:unowned_rows"},
		{name: "actor-caller-elsewhere", setup: []string{logs, moreLogs, audit("'homelab-preview', 'execution.request.admitted', 'stack', 'r'")}, want: auditKept, stays: true, holders: "audit_events:unowned_rows"},
		{name: "actor-person-as-caller", setup: []string{logs, moreLogs, audit("'auth0|other-{t}', 'execution.request.admitted', 'native_execution_request', 'r'")}, want: auditKept, stays: true, holders: "audit_events:unowned_rows"},
		{name: "actor-tenant-elsewhere", setup: []string{logs, moreLogs, audit("'{t}', 'ril.workflow.run.created', 'ril_workflow_run', NULL")}, want: auditKept, stays: true, holders: "audit_events:unowned_rows"},
		{name: "activity-person", setup: []string{logs, moreLogs, activity("auth0|other-{t}")}, want: activityKept, stays: true, holders: "activity_log:unowned_rows"},
		{name: "activity-unknown", setup: []string{logs, moreLogs, activity("homelab-preview")}, want: activityKept, stays: true, holders: "activity_log:unowned_rows"},
		// The person's settings go; the other member's and those of another tenant stay.
		{name: "settings-sole", setup: append(settings("{t}", "auth0|{t}"), settings("auth0|other-{t}", "auth0|{t}")...),
			want:    "auth_config:deleted," + settingsGone + "techstack_memberships:deleted,techstack_notification_outbox:deleted,techstack_tenants:deleted,techstack_users:deleted",
			receipt: settingsRows},
		{name: "settings-linked", setup: append(append([]string{}, split...), settings("{t}", " user-{t}")...),
			want:    "auth_config:deleted,auth_sessions:deleted," + settingsGone + "identity_subject_links:deleted,techstack_memberships:deleted,techstack_notification_outbox:deleted,techstack_tenants:deleted,techstack_users:deleted",
			receipt: settingsRows},
		{name: "settings-hidden", setup: append(settings("{t}", "auth0|{t}"), `CREATE POLICY answer_hidden ON feature_consents AS RESTRICTIVE FOR DELETE USING (false)`),
			want:   "failure_telemetry_preferences:deleted,feature_consents:blocked:own_rows_remain,feature_preferences:deleted,techstack_memberships:deleted,techstack_notification_outbox:deleted,techstack_users:deleted",
			blocks: "feature_consents:own_rows_remain"},
		{name: "records-shared", setup: slices.Concat([]string{otherUser, member}, settings("{t}", "auth0|{t}"), settings("{t}", "auth0|other-{t}"), settings("auth0|other-{t}", "auth0|{t}"), records),
			want:  settingsGone + "techstack_memberships:deleted,techstack_notification_outbox:deleted,techstack_users:deleted",
			stays: true, receipt: settingsRows, records: recordRows},
		{name: "records-linked", setup: slices.Concat(split, []string{otherUser, member, `INSERT INTO ril_commands(id, tenant_id, actor_subject_id, command_class) VALUES ('r-{t}', '{t}', 'user-{t}', 'c')`}),
			want: splitGone, stays: true, listed: "auth0|other-{t}", records: []string{"ril_commands:1"}},
		// A workload that is not proven gone keeps the erasure open. The other
		// member's workload does not.
		{name: "workload-ended-shared", setup: slices.Concat([]string{otherUser, member, fly("other", "auth0|other-{t}", "false"), flyCommand("other", "auth0|other-{t}")}, ended),
			want: "techstack_memberships:deleted,techstack_users:deleted", stays: true,
			records: []string{"fly_machine_commands:1", "fly_machine_generations:1", "ionos_pool_commands:1", "managed_app_slot_reservations:1"}},
		{name: "workload-ended-sole", setup: ended,
			want:  "fly_machine_commands:kept:tenant_container,fly_machine_generations:kept:tenant_container,ionos_pool_commands:kept:tenant_container,ionos_pool_generations:kept:tenant_container,managed_app_slot_reservations:kept:tenant_container,techstack_memberships:deleted" + kept,
			stays: true, holders: "fly_machine_commands:provider_evidence,fly_machine_generations:provider_evidence,ionos_pool_commands:provider_evidence,ionos_pool_generations:provider_evidence,managed_app_slot_reservations:provider_evidence"},
		{name: "workload-live-shared", setup: []string{otherUser, member, fly("own", "auth0|{t}", "false"), flyCommand("own", "auth0|{t}")},
			want: "fly_machine_commands:blocked:live_resource,fly_machine_generations:blocked:live_resource", blocks: live},
		{name: "workload-live-pool", setup: pool("false"), want: "ionos_pool_commands:blocked:live_resource", blocks: live},
		{name: "workload-live-slot", setup: []string{slot("held", "NULL", "")}, want: "managed_app_slot_reservations:blocked:live_resource", blocks: live},
		{name: "workload-live-linked", setup: append(slices.Clone(split), fly("own", " user-{t}", "false")), want: "fly_machine_generations:blocked:live_resource", blocks: live},
		// A live app of a second id that is not proven to be the person's counts for
		// neither: the erasure stops at the pair and a reset is not blocked.
		{name: "workload-pair-used-elsewhere", setup: append(slices.Clone(split[:3]), otherUser, elsewhere[0], `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('elsewhere-{t}', 'auth0|other-{t}', 'user-{t}', 'owner', 'auth0|other-{t}')`,
			fly("own", "user-{t}", "false")), want: "techstack_memberships:blocked:ambiguous_identity", blocks: "techstack_memberships:ambiguous_identity"},
		{name: "workload-pair-used-by-session", setup: append(slices.Clone(split[:3]), otherUser, `INSERT INTO auth_sessions(id, tenant_id, user_id, subject_id, provider_key, session_hash, expires_at) VALUES ('s-{t}', '{t}', 'user-{t}', 'auth0|other-{t}', 'p', 'h', now())`,
			fly("own", "user-{t}", "false")), want: "auth_sessions:blocked:ambiguous_identity", blocks: "auth_sessions:ambiguous_identity"},
		// Nothing proves what became of a command without its generation.
		{name: "workload-unknown", setup: []string{flyCommand("own", "auth0|{t}")}, want: "fly_machine_commands:blocked:live_resource", blocks: live},
		{name: "activity-tenant", setup: []string{logs, moreLogs, activity("{t}")}, want: activityKept, stays: true, holders: "activity_log:unowned_rows"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant := "answer-" + tc.name
			subject := "auth0|" + tenant
			defer pinExec(t, ctx, root, `DROP FUNCTION IF EXISTS public.answer_keep()`)
			defer pinExec(t, ctx, root, `DROP TABLE IF EXISTS public.answer_probe`)
			defer pinExec(t, ctx, root, `DROP POLICY IF EXISTS answer_hidden ON auth_sessions; DROP POLICY IF EXISTS answer_hidden ON feature_consents`)
			pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, tenant)
			pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO auth_config(id, tenant_id) VALUES ('config-' || $1, $1)`, tenant)
			pinExec(t, ctx, owner, `INSERT INTO techstack_users(id) VALUES ($1)`, subject)
			pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-' || $1, $1, $2, 'owner', $2)`, tenant, subject)
			// A stack leaves the tenant's wake row behind when it goes.
			pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO stacks(id, tenant_id, owner_subject_id, name) VALUES ('stack-' || $1, $1, $2, 'one')`, tenant, subject)
			pinExecInTenant(t, ctx, owner, tenant, `DELETE FROM stacks WHERE id = 'stack-' || $1`, tenant)
			seed, err := root.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = seed.Rollback() }()
			for _, statement := range append([]string{`SET LOCAL session_replication_role = replica`}, tc.setup...) {
				if _, err := seed.ExecContext(ctx, strings.ReplaceAll(statement, "{t}", tenant)); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			if err := seed.Commit(); err != nil {
				t.Fatal(err)
			}
			before := markedRows(t, ctx, root, tenant)
			// Every row of another person, except one that also names the subject.
			other := "auth0|other-" + tenant
			othersRows := markedRows(t, ctx, root, other, subject)
			for _, wanted := range []string{"auth_config", "stack_tenant_directory", "techstack_subject_directory", "techstack_tenants"} {
				if before[wanted] == "" {
					t.Fatalf("the case has no row in %s", wanted)
				}
			}
			// Every audit and activity row that is not the person's own.
			notOwn := func() (rows string) {
				if err := root.QueryRowContext(ctx, `SELECT COALESCE(string_agg(body, '|' ORDER BY body), '') FROM (
					SELECT a::text AS body FROM audit_events a WHERE tenant_id = $1 AND actor_subject_id IS DISTINCT FROM $2
					UNION ALL SELECT l::text FROM activity_log l WHERE tenant_id = $1 AND actor_subject_id IS DISTINCT FROM $2) r`, tenant, subject).Scan(&rows); err != nil {
					t.Fatal(err)
				}
				return rows
			}
			logRows := notOwn()
			// members are the memberships that do not name the person, directory
			// the ids the tenant lists.
			state := func() (members, directory string) {
				if err := root.QueryRowContext(ctx, `SELECT COALESCE((SELECT string_agg(m::text, '|' ORDER BY id) FROM techstack_memberships m WHERE tenant_id = $1 AND $2 NOT IN (user_id, subject_id)), ''),
					COALESCE((SELECT string_agg(owner_subject_id, ',' ORDER BY owner_subject_id COLLATE "C") FROM techstack_subject_directory WHERE tenant_id = $1), '')`, tenant, subject).Scan(&members, &directory); err != nil {
					t.Fatal(err)
				}
				return members, directory
			}
			members, _ := state()
			// The same person's settings in another tenant.
			elsewhereRows := func() (rows string) {
				if err := root.QueryRowContext(ctx, `SELECT COALESCE(string_agg(r.body, '|' ORDER BY r.body), '') FROM (SELECT p::text AS body FROM feature_preferences p WHERE tenant_id <> $1
					UNION ALL SELECT c::text FROM feature_consents c WHERE tenant_id <> $1 UNION ALL SELECT f::text FROM failure_telemetry_preferences f WHERE tenant_id <> $1
					UNION ALL SELECT o::text FROM techstack_notification_outbox o WHERE tenant_id <> $1) r`, tenant).Scan(&rows); err != nil {
					t.Fatal(err)
				}
				return rows
			}
			elsewhereBefore := elsewhereRows()
			answer := func(reset bool) (outcomes string) {
				tx := pinBeginInTenant(t, ctx, runtimeDB, tenant)
				defer func() { _ = tx.Rollback() }()
				if err := tx.QueryRowContext(ctx, `SELECT COALESCE(string_agg(table_name || ':' || outcome, ',' ORDER BY table_name COLLATE "C", outcome COLLATE "C"), '') FROM homelab_datasubject_account_erase($1, $2, $3)`, tenant, subject, reset).Scan(&outcomes); err != nil {
					t.Fatal(err)
				}
				return outcomes
			}
			if got := answer(true); got != "" {
				t.Errorf("reset = %s", got)
			}
			if got := answer(false); got != tc.want {
				t.Errorf("erase = %s, want %s", got, tc.want)
			}
			var log strings.Builder
			defaultLog := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(defaultLog)
			deleted, retained, err := SubjectErase(ctx, runtimeDB, subject, "request-1")
			if got := markedRows(t, ctx, root, other, subject); !maps.Equal(got, othersRows) {
				t.Errorf("rows of another person changed: %v -> %v", othersRows, got)
			}
			if tc.namesake != "" {
				if result, err := root.ExecContext(ctx, `DELETE FROM techstack_users WHERE id = $1`, strings.ReplaceAll(tc.namesake, "{t}", tenant)); err != nil {
					t.Fatal(err)
				} else if n, _ := result.RowsAffected(); n != 1 {
					t.Error("a user that no row refers to was deleted")
				}
			}
			if got := elsewhereRows(); got != elsewhereBefore {
				t.Errorf("settings in another tenant changed: %s -> %s", elsewhereBefore, got)
			}
			after := markedRows(t, ctx, root, tenant)
			for _, record := range tc.records {
				table, _, _ := strings.Cut(record, ":")
				if !slices.Contains(retained, record) || !slices.Contains(retained, table+":shared_tenant_record") {
					t.Errorf("receipt retains %v, want %s", retained, record)
				}
				if before[table] == "" || after[table] != before[table] {
					t.Errorf("records of %s changed: %s -> %s", table, before[table], after[table])
				}
			}
			if n := strings.Count(strings.Join(retained, ","), ":shared_tenant_record"); n != len(tc.records) {
				t.Errorf("receipt retains %v, want the records %v", retained, tc.records)
			}
			switch {
			case tc.blocks != "":
				if err == nil || !strings.Contains(err.Error(), tc.blocks) {
					t.Errorf("store erase = %v", err)
				}
				if !maps.Equal(before, after) {
					t.Errorf("blocked erase changed rows: %v -> %v", before, after)
				}
				if tc.blocks != live && !strings.Contains(tc.blocks, "ambiguous_identity") {
					break
				}
				// A reset is blocked by a live app and by nothing about the pair.
				if err := SubjectStoreReset(ctx, runtimeDB, tenant, subject); (err == nil) == (tc.blocks == live) || (err != nil && !strings.Contains(err.Error(), live)) {
					t.Errorf("store reset = %v", err)
				}
				if got := markedRows(t, ctx, root, tenant); !maps.Equal(before, got) {
					t.Errorf("reset changed rows: %v -> %v", before, got)
				}
			case err != nil:
				t.Errorf("store erase: %v", err)
			case tc.stays:
				for _, wanted := range tc.receipt {
					if !slices.Contains(deleted, wanted) {
						t.Errorf("receipt deletes %v, want %s", deleted, wanted)
					}
				}
				if after["techstack_tenants"] != before["techstack_tenants"] || after["auth_config"] != before["auth_config"] {
					t.Errorf("tenant was not kept: %v", after)
				}
				if got := notOwn(); got != logRows {
					t.Errorf("a kept tenant lost audit or activity rows: %s -> %s", logRows, got)
				}
				membersAfter, directory := state()
				if membersAfter != members {
					t.Errorf("memberships of others changed: %s -> %s", members, membersAfter)
				}
				if listed := strings.ReplaceAll(tc.listed, "{t}", tenant); listed != "" && directory != listed {
					t.Errorf("directory lists %s, want %s", directory, listed)
				}
				// The person's own entry stays exactly when nobody else is left.
				var listed bool
				if err := root.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM techstack_subject_directory WHERE tenant_id = $1 AND owner_subject_id = $2)`, tenant, subject).Scan(&listed); err != nil {
					t.Fatal(err)
				}
				if listed != (tc.holders != "") {
					t.Errorf("directory entry listed = %v", listed)
				}
				if reported := slices.Contains(retained, "techstack_tenants:tenant_still_referenced"); reported != (tc.holders != "") {
					t.Errorf("receipt retains %v", retained)
				}
				if tc.holders == "" {
					break
				}
				// A second request finds nothing to delete and says the same.
				deleted, retained, err = SubjectErase(ctx, runtimeDB, subject, "request-2")
				if len(deleted) != 0 || !slices.Contains(retained, "techstack_tenants:tenant_still_referenced") {
					t.Errorf("second erase deleted %v, retained %v: %v", deleted, retained, err)
				}
				if n := strings.Count(log.String(), `msg=datasubject_erase_tenant_kept`); n != 2 || strings.Count(log.String(), `tables="`+tc.holders+`"`)+strings.Count(log.String(), `tables=`+tc.holders+"\n") != 2 {
					t.Errorf("log = %s, want the holders %s twice", log.String(), tc.holders)
				}
				if tc.release == "" {
					break
				}
				pinExec(t, ctx, root, strings.ReplaceAll(tc.release, "{t}", tenant))
				if deleted, _, err = SubjectErase(ctx, runtimeDB, subject, "request-3"); err != nil || !slices.Contains(deleted, "techstack_tenants:1") {
					t.Errorf("released erase deleted %v: %v", deleted, err)
				}
				if left := markedRows(t, ctx, root, tenant); len(left) > 0 {
					t.Errorf("rows remain after the release: %v", left)
				}
			case len(markedRows(t, ctx, root, tenant, other)) > 0:
				t.Errorf("rows remain: %v", after)
			default:
				for _, wanted := range append([]string{"techstack_tenants:1", "auth_config:1"}, tc.receipt...) {
					if !slices.Contains(deleted, wanted) {
						t.Errorf("receipt deletes %v, want %s", deleted, wanted)
					}
				}
			}
			if strings.Contains(log.String(), tenant) {
				t.Errorf("the log names the tenant or the subject: %s", log.String())
			}
		})
	}
	assertPersonColumnsClassified(t, ctx, root)
	assertTenantDeleteRace(t, ctx, root, owner, runtimeDB)
	assertSubjectWriteRace(t, ctx, root, runtimeDB)
	var writes sql.NullString
	if err := root.QueryRowContext(ctx, `SELECT string_agg(relname, ',') FROM unnest(ARRAY['ionos_pool_generations', 'ionos_pool_commands', 'managed_app_slot_reservations',
		'fly_machine_generations', 'fly_machine_commands', 'household_projection_attempts', 'stack_tenant_directory']) AS relname
		WHERE has_table_privilege('homelab_datasubject_definer', format('public.%I', relname)::regclass, 'INSERT, UPDATE, DELETE, TRUNCATE')`).Scan(&writes); err != nil {
		t.Fatal(err)
	}
	if writes.Valid {
		t.Fatalf("the definer may write %s", writes.String)
	}
	// Only the definer may remove wake rows, and not while the tenant exists.
	tx := pinBeginInTenant(t, ctx, runtimeDB, "answer-evidence")
	_, err := tx.ExecContext(ctx, `SELECT homelab_tenant_wake_rows_erase()`)
	_ = tx.Rollback()
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "42501" {
		t.Fatalf("runtime login removed wake rows: %v", err)
	}
	tx = pinBeginInTenant(t, ctx, root, "answer-evidence")
	_, err = tx.ExecContext(ctx, `SELECT homelab_tenant_wake_rows_erase()`)
	_ = tx.Rollback()
	if !errors.As(err, &refused) || refused.Code != "42501" {
		t.Fatalf("wake rows of an existing tenant were removed: %v", err)
	}
}

// assertPersonColumnsClassified fails for a column that can name a person and has
// no class in docs/CONFIGURATION.md "Person columns", or whose class the account
// routine does not know.
func assertPersonColumnsClassified(t *testing.T, ctx context.Context, root *sql.DB) {
	t.Helper()
	document, err := os.ReadFile("../../docs/CONFIGURATION.md")
	if err != nil {
		t.Fatal(err)
	}
	var routine, columns string
	if err := root.QueryRowContext(ctx, `SELECT pg_get_functiondef('homelab_datasubject_account_erase(text,text,boolean)'::regprocedure), string_agg(c.table_name || '.' || c.column_name, ',')
		FROM information_schema.columns c JOIN information_schema.columns t ON t.table_schema = c.table_schema AND t.table_name = c.table_name AND t.column_name = 'tenant_id'
		WHERE c.table_schema = 'public' AND c.data_type IN ('text', 'character varying') AND c.column_name <> 'owner_subject_id'
		  AND c.column_name ~ '(subject|user|owner|actor|member|operator|person|principal|account)(_id|_ref)?$|_by(_.*)?$'`).Scan(&routine, &columns); err != nil {
		t.Fatal(err)
	}
	for column := range strings.SplitSeq(columns, ",") {
		class := ""
		for line := range strings.Lines(string(document)) {
			if strings.HasPrefix(line, "| ") && strings.Contains(line, "`"+column+"`") {
				class = line
			}
		}
		table, name, _ := strings.Cut(column, ".")
		switch {
		case class == "":
			t.Errorf("%s can name a person and has no class in docs/CONFIGURATION.md", column)
		case strings.HasPrefix(class, "| No person ") || strings.HasPrefix(class, "| Account "):
		case !regexp.MustCompile(`\['` + table + `', [^]]*'` + name + `'`).MatchString(routine):
			t.Errorf("the account routine does not list %s", column)
		}
	}
}

// assertTenantDeleteRace lets another person join the tenant while its only
// person is erased. The tenant's delete cascades, so it must never take a
// membership somebody committed meanwhile.
func assertTenantDeleteRace(t *testing.T, ctx context.Context, root, owner, runtimeDB *sql.DB) {
	t.Helper()
	waiting := func(t *testing.T, n int) {
		t.Helper()
		lockWaits(t, ctx, root, n)
	}
	for _, joinsFirst := range []bool{true, false} {
		name := map[bool]string{true: "join-before-lock", false: "join-after-lock"}[joinsFirst]
		t.Run(name, func(t *testing.T) {
			tenant, subject, other := "race-"+name, "auth0|race-"+name, "auth0|other-"+name
			pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, tenant)
			pinExec(t, ctx, owner, `INSERT INTO techstack_users(id) VALUES ($1), ($2)`, subject, other)
			const insert = `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ($2, $1, $2, 'member', $2)`
			pinExecInTenant(t, ctx, owner, tenant, insert, tenant, subject)
			// The erase stops at this table, after it locked the tenant and
			// counted the members, for as long as the gate is held.
			pinExec(t, ctx, root, `CREATE TABLE public.answer_probe(tenant_id text NOT NULL)`)
			defer pinExec(t, ctx, root, `DROP TABLE IF EXISTS public.answer_probe`)
			pinExec(t, ctx, root, `GRANT SELECT ON public.answer_probe TO homelab_datasubject_definer`)
			gate, err := root.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gate.Rollback() }()
			join := pinBeginInTenant(t, ctx, owner, tenant)
			defer func() { _ = join.Rollback() }()
			erased, joined := make(chan error, 1), make(chan error, 1)
			erase := func() { erased <- SubjectStoreErase(ctx, runtimeDB, tenant, subject) }
			commit := func() error {
				if _, err := join.ExecContext(ctx, insert, tenant, other); err != nil {
					return err
				}
				return join.Commit()
			}
			if joinsFirst {
				if _, err := join.ExecContext(ctx, insert, tenant, other); err != nil {
					t.Fatal(err)
				}
				go erase()
				waiting(t, 1)
				joined <- join.Commit()
			} else {
				if _, err := gate.ExecContext(ctx, `LOCK TABLE public.answer_probe IN ACCESS EXCLUSIVE MODE`); err != nil {
					t.Fatal(err)
				}
				go erase()
				waiting(t, 1)
				go func() { joined <- commit() }()
				waiting(t, 2)
				if err := gate.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if err := <-erased; err != nil {
				t.Errorf("erase: %v", err)
			}
			joinErr := <-joined
			var tenants, others, own int
			if err := root.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM techstack_tenants WHERE id = $1), (SELECT count(*) FROM techstack_memberships WHERE tenant_id = $1 AND subject_id = $2),
				(SELECT count(*) FROM techstack_memberships WHERE tenant_id = $1 AND subject_id = $3)`, tenant, other, subject).Scan(&tenants, &others, &own); err != nil {
				t.Fatal(err)
			}
			if joinErr == nil && (tenants != 1 || others != 1) {
				t.Errorf("a committed membership is lost: %d tenants, %d memberships", tenants, others)
			}
			// Who joins too late is refused: the tenant is gone.
			var refused *pgconn.PgError
			if !joinsFirst && (!errors.As(joinErr, &refused) || refused.Code != "23503" || tenants != 0) {
				t.Errorf("late join = %v with %d tenants", joinErr, tenants)
			}
			if joinsFirst && joinErr != nil || own != 0 {
				t.Errorf("join = %v, %d memberships of the erased person", joinErr, own)
			}
		})
	}
}

// lockWaits returns once n sessions of this database wait for a lock.
func lockWaits(t *testing.T, ctx context.Context, root *sql.DB, n int) {
	t.Helper()
	var found int
	for deadline := time.Now().Add(1500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if err := root.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&found); err != nil {
			t.Fatal(err)
		}
		if found == n {
			return
		}
	}
	t.Errorf("%d sessions wait for a lock, want %d", found, n)
}

// assertSubjectWriteRace writes a row while the only person of a tenant is
// erased. The row must go with the tenant, be refused, or block the erasure, and
// the two sessions must not deadlock. The next erasure then leaves nothing.
func assertSubjectWriteRace(t *testing.T, ctx context.Context, root, runtimeDB *sql.DB) {
	t.Helper()
	const (
		link    = `INSERT INTO identity_subject_links(id, tenant_id, provider_key, subject_id) VALUES ('l-' || $1, $1, 'answer', $2)`
		session = `INSERT INTO auth_sessions(id, tenant_id, subject_id, provider_key, session_hash, expires_at) VALUES ('s-' || $1, $1, $2, 'p', 'h', now())`
		// The foreign keys of this row are the tenant, then the person's user row.
		userSession = `INSERT INTO auth_sessions(id, tenant_id, user_id, subject_id, provider_key, session_hash, expires_at) VALUES ('s-' || $1, $1, $2, $2, 'p', 'h', now())`
		membership  = `SELECT 1 FROM techstack_memberships WHERE tenant_id = $1 FOR UPDATE`
		activity    = `SELECT 1 FROM activity_log WHERE tenant_id = $1 FOR UPDATE`
	)
	for _, tc := range []struct {
		name, insert string
		// gate is the row the erasure stops at while the insert starts. Without
		// it the insert is open before the erasure starts.
		gate    string
		refused bool
		// then is written in the same transaction while the erasure waits.
		then string
		// blocks: the write does not wait, and the erasure finds the row.
		blocks string
	}{
		{name: "own-link-late", insert: link, gate: membership, blocks: "identity_subject_links:own_rows_remain"},
		{name: "own-link-after-session", insert: session, then: link},
		{name: "own-session-open", insert: session},
		{name: "own-session-late", insert: session, gate: membership, refused: true},
		{name: "lock-order", insert: userSession, gate: activity, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant := "write-" + tc.name
			subject := "auth0|" + tenant
			pinExec(t, ctx, root, `INSERT INTO identity_providers(provider_key, provider_type, display_name) VALUES ('answer', 'generic_oidc', 'answer') ON CONFLICT DO NOTHING`)
			pinExec(t, ctx, root, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, tenant)
			pinExec(t, ctx, root, `INSERT INTO techstack_users(id) VALUES ($1)`, subject)
			pinExec(t, ctx, root, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-' || $1, $1, $2, 'owner', $2)`, tenant, subject)
			pinExec(t, ctx, root, `INSERT INTO activity_log(id, tenant_id, actor_subject_id, action) VALUES ('a-' || $1, $1, $2, 'drift')`, tenant, subject)
			begin := func() *sql.Tx {
				tx, err := root.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				return tx
			}
			gate, writer := begin(), begin()
			defer func() { _ = gate.Rollback(); _ = writer.Rollback() }()
			erased, written := make(chan error, 1), make(chan error, 1)
			erase := func() { erased <- SubjectStoreErase(ctx, runtimeDB, tenant, subject) }
			if tc.gate == "" {
				if _, err := writer.ExecContext(ctx, tc.insert, tenant, subject); err != nil {
					t.Fatal(err)
				}
				go erase()
				lockWaits(t, ctx, root, 1)
				if tc.then != "" {
					if _, err := writer.ExecContext(ctx, tc.then, tenant, subject); err != nil {
						t.Errorf("second write: %v", err)
					}
				}
				written <- writer.Commit()
			} else {
				if _, err := gate.ExecContext(ctx, tc.gate, tenant); err != nil {
					t.Fatal(err)
				}
				go erase()
				lockWaits(t, ctx, root, 1)
				write := func() {
					_, err := writer.ExecContext(ctx, tc.insert, tenant, subject)
					if err == nil {
						err = writer.Commit()
					}
					written <- err
				}
				if tc.blocks != "" {
					write()
				} else {
					go write()
					lockWaits(t, ctx, root, 2)
				}
				if err := gate.Rollback(); err != nil {
					t.Fatal(err)
				}
			}
			if err := <-erased; tc.blocks == "" && err != nil || tc.blocks != "" && (err == nil || !strings.Contains(err.Error(), tc.blocks)) {
				t.Errorf("erase: %v", err)
			}
			err := <-written
			var refused *pgconn.PgError
			if tc.refused != (errors.As(err, &refused) && refused.Code == "23503") || !tc.refused && err != nil {
				t.Errorf("write = %v", err)
			}
			if tc.blocks != "" {
				if _, _, err := SubjectErase(ctx, runtimeDB, subject, "request-2"); err != nil {
					t.Errorf("second erase: %v", err)
				}
			}
			if left := markedRows(t, ctx, root, tenant); len(left) > 0 {
				t.Errorf("rows remain: %v", left)
			}
			// A link has no foreign key to the tenant. One written after the
			// erasure stays, and lists the person for the next one.
			pinExec(t, ctx, root, link, tenant, subject)
			if _, _, err := SubjectErase(ctx, runtimeDB, subject, "request-3"); err != nil {
				t.Errorf("erase after a later link: %v", err)
			}
			if left := markedRows(t, ctx, root, tenant); len(left) > 0 {
				t.Errorf("rows remain: %v", left)
			}
		})
	}
	t.Run("two-tenants", func(t *testing.T) {
		for _, tenant := range []string{"two-first", "two-second"} {
			pinExec(t, ctx, root, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, tenant)
			pinExec(t, ctx, root, `INSERT INTO techstack_users(id) VALUES ('auth0|' || $1)`, tenant)
			pinExec(t, ctx, root, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ('m-' || $1, $1, 'auth0|' || $1, 'owner', 'auth0|' || $1)`, tenant)
		}
		gate, err := root.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = gate.Rollback() }()
		if _, err := gate.ExecContext(ctx, membership, "two-first"); err != nil {
			t.Fatal(err)
		}
		erased := make(chan error, 1)
		go func() { erased <- SubjectStoreErase(ctx, runtimeDB, "two-first", "auth0|two-first") }()
		lockWaits(t, ctx, root, 1)
		// The first erasure holds all its locks and is not finished.
		if err := SubjectStoreErase(ctx, runtimeDB, "two-second", "auth0|two-second"); err != nil {
			t.Errorf("erase in another tenant: %v", err)
		}
		lockWaits(t, ctx, root, 1)
		if err := gate.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-erased; err != nil {
			t.Errorf("erase: %v", err)
		}
		if left := markedRows(t, ctx, root, "two-"); len(left) > 0 {
			t.Errorf("rows remain: %v", left)
		}
	})
}

// seedErasureRuntime writes the rows a managed runtime leaves behind. The
// ledger's insert triggers need a full provider run, so they are off here;
// CHECK constraints still apply, and the erasure runs with every guard on.
func seedErasureRuntime(t *testing.T, ctx context.Context, root *sql.DB, tenant, marker, subject string, runtime erasureRuntime) {
	t.Helper()
	tx, err := root.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	native := runtime.authority == "homelab_provider_control"
	values := strings.NewReplacer(
		":tenant", "'"+tenant+"'", ":subject", "'"+subject+"'", "{m}", marker, ":generation", "'"+uuid.NewString()+"'",
		":earlier", "'"+uuid.NewString()+"'", ":desired", "'"+runtime.desiredState+"'", ":lifecycle", "'"+runtime.lifecycle+"'",
		":authority", "'"+runtime.authority+"'", ":sha", "'sha256:"+strings.Repeat("c", 64)+"'", ":hex", "'"+strings.Repeat("c", 64)+"'")
	seed := func(when bool, statement string) {
		t.Helper()
		if !when {
			return
		}
		statement = values.Replace(statement)
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			t.Fatalf("%s: %v", strings.Join(strings.Fields(statement), " "), err)
		}
	}
	operation := func(when bool, id, kind, generation, status, phase string) {
		t.Helper()
		seed(when, `INSERT INTO provider_operations (tenant_id, operation_id, lease_id, operation, idempotency_key, adapter_id, command_digest, command_json,
			ledger_revision, desired_spec_revision, status, phase, head_sequence, head_receipt_digest, requested_at, created_at, updated_at, provision_dispatch_mode)
			VALUES (:tenant, '`+id+`-{m}', 'lease-{m}', '`+kind+`', '`+id+`-{m}', 'ionos', :sha, jsonb_build_object('command', jsonb_build_object('resource_generation_id', `+generation+`)),
			1, CASE WHEN '`+kind+`' = 'provision' THEN 1 END, '`+status+`', '`+phase+`', 1, :sha, now(), now(), now(), 'blocked')`)
		seed(when, `INSERT INTO provider_operation_receipts (tenant_id, operation_id, sequence, receipt_digest, status, phase, receipt_json, issued_at)
			VALUES (:tenant, '`+id+`-{m}', 1, :sha, 'pending', 'requested', '{}', now())`)
	}
	seed(true, `SET LOCAL session_replication_role = replica`)
	seed(true, `INSERT INTO homelabs(id, tenant_id, owner_subject_id, name) VALUES ('homelab-{m}', :tenant, :subject, '{m}')`)
	seed(true, `INSERT INTO stacks(id, tenant_id, homelab_id, owner_subject_id, name) VALUES ('stack-{m}', :tenant, 'homelab-{m}', :subject, '{m}')`)
	also := func() {
		t.Helper()
		for _, statement := range runtime.also {
			seed(true, statement)
		}
	}
	if runtime.bare {
		also()
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return
	}
	seed(true, `INSERT INTO techstack_vm_leases(id, tenant_id, subject_id, owner_subject_id, server_id, resource_generation_id, desired_state, lease_json)
		VALUES ('lease-{m}', :tenant, :subject, :subject, 'server-{m}', :generation, :desired, jsonb_build_object('metadata', jsonb_build_object('resource_generation_id', :generation)))`)
	seed(true, `INSERT INTO servers(id, tenant_id, stack_id, owner_subject_id, lease_id, name, lifecycle_state, desired_state, decommissioned_at, provider_ref)
		VALUES ('server-{m}', :tenant, 'stack-{m}', :subject, 'lease-{m}', '{m}', :lifecycle, :desired, CASE WHEN :lifecycle = 'decommissioned' THEN now() END,
		        CASE WHEN :authority <> 'legacy_simulate' THEN 'provider-{m}' END)`)
	seed(true, `INSERT INTO services(id, tenant_id, stack_id, server_id, target_kind, service_key, name) VALUES ('service-{m}', :tenant, 'stack-{m}', 'server-{m}', 'server', 'web', '{m}')`)
	seed(true, `INSERT INTO workers(id, tenant_id, owner_subject_id, hostname) VALUES ('worker-{m}', :tenant, :subject, '{m}')`)
	seed(true, `INSERT INTO home_assistant_owner_bindings(tenant_id, binding_ref, stack_id, runtime_agent_id, plan_hash, origin, management_scope, request_json)
		VALUES (:tenant, 'home-{m}', 'stack-{m}', 'worker-{m}', :sha, 'new', 'managed', '{}')`)
	seed(true, `INSERT INTO techstack_vm_lease_operation_journal(tenant_id, lease_id, event_type, status) VALUES (:tenant, 'lease-{m}', 'create', 'accepted')`)
	seed(true, `INSERT INTO runtime_lease_execution_authorities(tenant_id, lease_id, execution_authority, bound_at, evidence_resource_generation_id, evidence_json)
		VALUES (:tenant, 'lease-{m}', :authority, now(), CASE WHEN :authority = 'legacy_simulate' THEN :generation END, CASE WHEN :authority = 'legacy_simulate' THEN '{}'::jsonb END)`)
	seed(true, `INSERT INTO runtime_lease_idempotency_records(tenant_id, operation_scope, idempotency_key, request_digest, lease_id)
		VALUES (:tenant, 'vmlease.create', 'idem-{m}', decode(:hex, 'hex'), 'lease-{m}')`)
	seed(true, `INSERT INTO managed_runtime_capacity_reservations(tenant_id, owner_subject_id, provider_id, lease_id, resource_generation_id, operation_id, admission_idempotency_key, reservation_mode, policy_source, policy_digest, reservation_origin)
		SELECT :tenant, :subject, 'ionos', 'lease-{m}', :generation, r.* FROM (VALUES
			('provision-{m}', 'idem-{m}', 'unlimited', 'static_release_manifest:selfhost-oss', :sha, 'native_admission'),
			(NULL, NULL, 'quarantine', 'migration_quarantine:managed-runtime-capacity/v1', :sha, 'migration_quarantine')
		) AS r(operation_id, idempotency_key, mode, source, digest, origin)
		WHERE (r.origin = 'native_admission') = (:authority <> 'legacy_simulate')`)
	seed(native, `INSERT INTO provider_desired_spec_revisions(tenant_id, lease_id, revision, spec_ref, spec_digest, spec_json, created_at) VALUES (:tenant, 'lease-{m}', 1, 'spec-{m}', :sha, '{}', now())`)
	operation(runtime.reprovisioned, "earlier", "provision", ":earlier", "failed", "failed")
	operation(native, "provision", "provision", ":generation", "succeeded", "present")
	seed(native, `INSERT INTO provider_operation_resources(tenant_id, operation_id, binding_id, kind, native_ref, ownership_hash, disposition, observation, cleanup_state, first_receipt_sequence, last_receipt_sequence)
		VALUES (:tenant, 'provision-{m}', 'server', 'server', 'native-{m}', :sha, 'delete', 'present', 'required', 1, 1)`)
	seed(native, `INSERT INTO provider_operation_evidence(tenant_id, operation_id, binding_id, evidence_ref, evidence_digest, attestation_ref, attestation_digest, observation, source, definitive, collected_at, first_receipt_sequence, evidence_json)
		VALUES (:tenant, 'provision-{m}', 'server', 'provider-evidence://{m}', :sha, 'provider-attestation://{m}', :sha, 'present', 'provider_api', true, now(), 1, '{}')`)
	seed(native, `INSERT INTO server_provider_resource_bindings(tenant_id, server_id, server_generation, lease_id, operation_id, binding_id, resource_generation_id)
		VALUES (:tenant, 'server-{m}', 1, 'lease-{m}', 'provision-{m}', 'server', :generation)`)
	seed(native, `INSERT INTO managed_runtime_server_slots(tenant_id, stack_id, slot_key, slot_id, owner_subject_id, created_at) VALUES (:tenant, 'stack-{m}', 'main', 'slot-{m}', :subject, now())`)
	seed(native, `INSERT INTO managed_runtime_server_slot_generations(tenant_id, slot_id, provider_id, lease_id, runtime_server_id, resource_generation_id, generation_ordinal, provision_operation_id, intent_digest, state, created_at)
		VALUES (:tenant, 'slot-{m}', 'ionos', 'lease-{m}', 'server-{m}', :generation, 1, 'provision-{m}', :sha, 'active', now())`)
	if runtime.absent {
		operation(true, "decommission", "decommission", ":generation", "succeeded", "absent")
		seed(true, `INSERT INTO provider_absence_observations(tenant_id, operation_id, binding_id, provider_id, evidence_ref, evidence_digest, attestation_ref, attestation_digest, observation, source, subject_hash, native_ref_hash, collected_at, document_json)
			VALUES (:tenant, 'decommission-{m}', 'server', 'ionos', 'provider-evidence://{m}', :sha, 'provider-attestation://{m}', :sha, 'absent', 'provider_api', :sha, :sha, now(), '{}')`)
	} else {
		operation(native && runtime.desiredState == "absent", "decommission", "decommission", ":generation", "pending", "absence_pending")
	}
	seed(runtime.released, `INSERT INTO managed_runtime_capacity_release_facts(tenant_id, lease_id, resource_generation_id, server_id, server_generation, release_operation_id, release_authority, receipt_sequence, receipt_digest, released_at)
		VALUES (:tenant, 'lease-{m}', :generation, 'server-{m}', 1, 'decommission-{m}', 'provider_absence', 1, :sha, now())`)
	seed(runtime.retired, `INSERT INTO managed_runtime_capacity_quarantine_retirements(tenant_id, lease_id, resource_generation_id, provider_id, retirement_authority, simulate_provider_id, simulate_node_lifecycle, scenario_id, evidence_digest, retired_at)
		VALUES (:tenant, 'lease-{m}', :generation, 'ionos', 'legacy_simulate_no_provider_dispatch', 'ionos-managed', 'pvm', 'scenario-{m}', :sha, now())`)
	also()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// markedRows is a digest per table of every row that names the marker and none
// of the others.
func markedRows(t *testing.T, ctx context.Context, root *sql.DB, marker string, without ...string) map[string]string {
	t.Helper()
	rows, err := root.QueryContext(ctx, `SELECT format('%I.%I', n.nspname, c.relname), c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('public', 'techstack_archive') AND c.relkind IN ('r', 'p')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	tables := map[string]string{}
	for rows.Next() {
		var qualified, name string
		if err := rows.Scan(&qualified, &name); err != nil {
			t.Fatal(err)
		}
		tables[qualified] = name
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for qualified, name := range tables {
		var digest sql.NullString
		if err := root.QueryRowContext(ctx, `SELECT count(*) || ':' || md5(string_agg(r.body, '|' ORDER BY r.body)) FROM (SELECT t::text AS body FROM `+qualified+` t) r WHERE strpos(r.body, $1) > 0 AND NOT EXISTS (SELECT 1 FROM unnest($2::text[]) other WHERE strpos(r.body, other) > 0)`, marker, without).Scan(&digest); err != nil {
			t.Fatal(err)
		}
		if digest.Valid {
			out[name] = digest.String
		}
	}
	return out
}

func coverageHousehold(t *testing.T, ctx context.Context, database *sql.DB, tenant, subject string) (live, tomb int) {
	t.Helper()
	tx := pinBeginInTenant(t, ctx, database, tenant)
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE techstack_runtime_system`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT kind, row_count FROM homelab_datasubject_coverage_inventory($1, $2) WHERE table_name = 'household_projection_bindings'`, tenant, subject)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			t.Fatal(err)
		}
		switch kind {
		case "household_live":
			live = n
		case "household_tombstone":
			tomb = n
		default:
			t.Fatalf("household kind %s", kind)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return live, tomb
}

func openRuntimeSystemDB(t *testing.T, ctx context.Context, owner *sql.DB) *sql.DB {
	t.Helper()
	conn, err := owner.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cfg *pgx.ConnConfig
	rawErr := conn.Raw(func(raw any) error {
		std, ok := raw.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("owner connection is %T", raw)
		}
		cfg = std.Conn().Config()
		return nil
	})
	conn.Close()
	if rawErr != nil {
		t.Fatal(rawErr)
	}
	runtime := stdlib.OpenDB(*cfg, stdlib.OptionAfterConnect(func(ctx context.Context, pgxConn *pgx.Conn) error {
		_, err := pgxConn.Exec(ctx, "SET ROLE techstack_runtime_system")
		return err
	}))
	runtime.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = runtime.Close() })
	return runtime
}

func eraseOutcomes(t *testing.T, ctx context.Context, database *sql.DB, tenant, subject string) map[string]string {
	t.Helper()
	tx := pinBeginInTenant(t, ctx, database, tenant)
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE techstack_runtime_system`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT table_name, outcome FROM homelab_datasubject_account_erase($1, $2, false)`, tenant, subject)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var table, outcome string
		if err := rows.Scan(&table, &outcome); err != nil {
			t.Fatal(err)
		}
		out[table] = outcome
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	return out
}

func countInTenant(t *testing.T, ctx context.Context, database *sql.DB, tenant, query string, args ...any) int {
	t.Helper()
	tx := pinBeginInTenant(t, ctx, database, tenant)
	defer func() { _ = tx.Rollback() }()
	var n int
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func seedHouseholdBinding(t *testing.T, ctx context.Context, database *sql.DB, tenant, subject string) {
	t.Helper()
	tx := pinBeginInTenant(t, ctx, database, tenant)
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `CREATE POLICY homelab_datasubject_test_seed ON household_projection_bindings FOR INSERT TO current_user WITH CHECK (true)`); err != nil {
		t.Fatal(err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO household_projection_bindings
		(tenant_id, owner_subject_id, cloud_subject, revision, action, effect_digest, username)
		VALUES ($1, $2, $3, 1, 'add', repeat('ab', 32), 'member')`, tenant, subject, subject+"-cloud")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `DROP POLICY homelab_datasubject_test_seed ON household_projection_bindings`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func clearHouseholdBinding(t *testing.T, ctx context.Context, database *sql.DB, tenant, subject string) {
	t.Helper()
	tx := pinBeginInTenant(t, ctx, database, tenant)
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `ALTER TABLE household_projection_bindings DISABLE TRIGGER household_projection_binding_monotonic`); err != nil {
		t.Fatal(err)
	}
	// DELETE still has to see the row. A DELETE-only policy does not, under
	// FORCE RLS, so the fixture opens every command for this owner only.
	if _, err := tx.ExecContext(ctx, `CREATE POLICY homelab_datasubject_test_seed ON household_projection_bindings FOR ALL TO current_user USING (true) WITH CHECK (true)`); err != nil {
		t.Fatal(err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM household_projection_bindings WHERE tenant_id = $1 AND owner_subject_id = $2`, tenant, subject)
	if err != nil {
		t.Fatal(err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("cleared %d household bindings, want 1", n)
	}
	if _, err := tx.ExecContext(ctx, `DROP POLICY homelab_datasubject_test_seed ON household_projection_bindings`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE household_projection_bindings ENABLE TRIGGER household_projection_binding_monotonic`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestForwardRollbackLedgerRefusesReplay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		present bool
		readErr error
		retry   bool
		unknown bool
	}{
		{name: "absent ledger", retry: true},
		{name: "ledger survived", present: true},
		{name: "ledger read disconnected", readErr: errors.New("connection lost"), unknown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer sqlDB.Close()
			q := mock.ExpectQuery("SELECT EXISTS").WithArgs("candidate.sql")
			if tc.readErr != nil {
				q.WillReturnError(tc.readErr)
			} else {
				q.WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(tc.present))
			}
			conn, err := sqlDB.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			err = forwardAttemptOutcome(t.Context(), conn, []ForwardMigrationArtifact{{Version: "candidate.sql"}}, &pgconn.PgError{Code: "55P03"}, nil)
			if retryableForwardLock(err) != tc.retry || errors.Is(err, ErrForwardOutcomeUnknown) != tc.unknown {
				t.Fatalf("outcome %v", err)
			}
			if tc.present && !errors.Is(err, ErrForwardLedgerSurvivedRollback) {
				t.Fatalf("missing ledger refusal: %v", err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// assertModernLinkErase covers migrations 246 and 247 through the store's
// erasure. The account routine reads stack_federation_links as
// homelab_datasubject_definer before it may delete the tenant, and a link row
// goes with its stack, which the store deletes as the subject's row under
// forced row security, with the runtime login or, on a single-login install,
// as the migration owner.
func assertModernLinkErase(t *testing.T, ctx context.Context, root, owner, runtimeDB *sql.DB) {
	t.Helper()
	link := func(tenant, stack, state string) {
		t.Helper()
		pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO stack_federation_links (tenant_id, stack_id, fabric_ref, binding_hash, spec_stack_id,
			home_node_ref, cloud_node_ref, plan_hash, home_spec_path, home_server_id, cloud_server_id, home_agent_id, cloud_agent_id,
			cloud_address, lease_issued_at, lease_not_after, observed_at, state, source_job_id, source_at)
			VALUES ($1, $2, 'federation-link-fabric://sha256/' || repeat('a', 64), 'b', $2, 'home-main', 'cloud-edge', 'p', 'spec.yaml',
			's-home', 's-cloud', 'a-home', 'a-cloud', '203.0.113.7', now(), now() + interval '1 day', now(), $3, 'deploy-1', now())`, tenant, stack, state)
	}
	seed := func(marker string) (tenant, subject, stack string) {
		t.Helper()
		tenant, subject, stack = "tenant-"+marker, "auth0|"+marker, "stack-"+marker
		pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_tenants(id, display_name) VALUES ($1, $1)`, tenant)
		pinExec(t, ctx, owner, `INSERT INTO techstack_users(id) VALUES ($1)`, subject)
		pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO techstack_memberships(id, tenant_id, user_id, role_key, subject_id) VALUES ($1, $2, $3, 'owner', $3)`, "m-"+marker, tenant, subject)
		pinExecInTenant(t, ctx, owner, tenant, `INSERT INTO stacks(id, tenant_id, name, owner_subject_id) VALUES ($1, $2, $1, $3)`, stack, tenant, subject)
		return tenant, subject, stack
	}
	erased := func(marker, tenant, subject string) {
		t.Helper()
		var links, stacks, members int
		if err := root.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM stack_federation_links WHERE tenant_id = $1),
			(SELECT count(*) FROM stacks WHERE tenant_id = $1), (SELECT count(*) FROM techstack_memberships WHERE tenant_id = $1 AND subject_id = $2)`,
			tenant, subject).Scan(&links, &stacks, &members); err != nil {
			t.Fatal(err)
		}
		if links != 0 || stacks != 0 || members != 0 {
			t.Fatalf("%s: %d link rows, %d stacks, %d memberships after the erase, want none", marker, links, stacks, members)
		}
	}
	// definerReads counts a tenant's link rows as homelab_datasubject_definer
	// under its row policy, the read the account routine makes.
	definerReads := func(tenant string) (int, error) {
		tx := pinBeginInTenant(t, ctx, root, tenant)
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `SET LOCAL ROLE homelab_datasubject_definer`); err != nil {
			t.Fatal(err)
		}
		var n int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM public.stack_federation_links WHERE tenant_id = $1`, tenant).Scan(&n)
		return n, err
	}

	// Another tenant's active link row stays through every erase.
	bystanderTenant, _, bystanderStack := seed("link-bystander")
	link(bystanderTenant, bystanderStack, "active")

	// The grant: the definer reads the row under its policy; without the
	// grant the read is refused, which the routine counts as an occupied
	// tenant.
	if n, err := definerReads(bystanderTenant); err != nil || n != 1 {
		t.Fatalf("definer read of the link table = %d, %v; want 1", n, err)
	}
	pinExec(t, ctx, root, `REVOKE SELECT ON TABLE public.stack_federation_links FROM homelab_datasubject_definer`)
	var refused *pgconn.PgError
	if _, err := definerReads(bystanderTenant); !errors.As(err, &refused) || refused.Code != "42501" {
		t.Fatalf("definer read without the grant = %v, want 42501", err)
	}
	pinExec(t, ctx, root, `GRANT SELECT ON TABLE public.stack_federation_links TO homelab_datasubject_definer`)

	// (a) No link row, (b) a deleted Modern Homelab whose row the deletion
	// marked removed, (c) an active link: the store's erase with the runtime
	// login. (d) An active link on a single-login install, where the store
	// deletes the stack as the migration owner.
	for _, tc := range []struct {
		marker, state string
		database      *sql.DB
	}{{"link-none", "", runtimeDB}, {"link-removed", "removed", runtimeDB}, {"link-active", "active", runtimeDB}, {"link-single", "active", owner}} {
		tenant, subject, stack := seed(tc.marker)
		if tc.state != "" {
			link(tenant, stack, tc.state)
		}
		if tc.state == "removed" {
			pinExecInTenant(t, ctx, owner, tenant, `UPDATE stacks SET deleted_at = now() WHERE id = $1`, stack)
		}
		if err := SubjectStoreErase(ctx, tc.database, tenant, subject); err != nil {
			t.Fatalf("%s erase: %v", tc.marker, err)
		}
		erased(tc.marker, tenant, subject)
	}
	if n, err := definerReads(bystanderTenant); err != nil || n != 1 {
		t.Fatalf("another tenant's link row = %d, %v; want 1", n, err)
	}
}
