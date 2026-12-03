package localdb

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"

	"github.com/kombifyio/homelab/pkg/db"
)

// Regression (platform-ng749y): the qualification dial runs before the
// embedded server listens; a refused loopback dial must read as "not ready"
// on every platform (WSAECONNREFUSED on Windows), never as an auth failure.
func TestConnectionRefusedRecognizesAClosedLoopbackPort(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	_ = listener.Close()
	_, err = pgx.Connect(t.Context(), fmt.Sprintf("postgres://probe:probe@127.0.0.1:%d/probe?sslmode=disable", port))
	if err == nil || !connectionRefused(err) {
		t.Fatalf("closed loopback port not recognized as refused: %v", err)
	}
}

// Regression (platform-ng749y): a store the bootstrap superuser migrated with
// the old public credential (runtimes before 2026-10-18) is adopted under its
// physical pin, its objects move to the migration owner and its data stays.
func TestLegacyBootstrapStoreIsAdoptedWithItsData(t *testing.T) {
	dataDir := legacyTestEnvironment(t)
	identity := createLegacyStore(t, dataDir, `
CREATE TABLE public.legacy_stacks (id bigserial PRIMARY KEY, tenant_id text NOT NULL);
INSERT INTO public.legacy_stacks (tenant_id) VALUES ('retained');
CREATE SEQUENCE public.legacy_counter;
CREATE VIEW public.legacy_stack_view AS SELECT tenant_id FROM public.legacy_stacks;
CREATE TYPE public.legacy_state AS ENUM ('ready');
CREATE FUNCTION public.legacy_probe() RETURNS integer LANGUAGE sql AS 'SELECT 1';
CREATE SCHEMA legacy_extra;
CREATE TABLE legacy_extra.notes (body text);`)

	adopted, err := StartEmbeddedPostgresWithAdoption(dataDir, identity)
	if err != nil {
		t.Fatalf("legacy adoption: %v", err)
	}
	if adopted.PhysicalIdentity() != identity {
		t.Fatalf("physical identity %q, want %q", adopted.PhysicalIdentity(), identity)
	}
	var retained, foreign int
	owner := connect(t, adopted.DSN())
	if err := owner.QueryRow(t.Context(), "SELECT count(*) FROM public.legacy_stacks WHERE tenant_id='retained'").Scan(&retained); err != nil {
		t.Fatal(err)
	}
	if err := owner.QueryRow(t.Context(), `WITH `+userObjectOwnersSQL+`
		SELECT count(*) FROM object_owners WHERE pg_catalog.pg_get_userbyid(owner) <> $1`, embeddedRuntimeOwner).Scan(&foreign); err != nil {
		t.Fatal(err)
	}
	if retained != 1 || foreign != 0 {
		t.Fatalf("adopted store: retained rows=%d, objects not owned by the migration owner=%d", retained, foreign)
	}
	cfg, err := pgx.ParseConfig(adopted.BootstrapDSN())
	if err != nil {
		t.Fatal(err)
	}
	if conn, err := pgx.Connect(t.Context(), legacyDSN(cfg.Port)); err == nil {
		_ = conn.Close(context.Background())
		t.Fatal("old public credential still signs in after adoption")
	}
	if err := adopted.Stop(); err != nil {
		t.Fatal(err)
	}
	if state := operatorState(t, dataDir); state != "active" {
		t.Fatalf("operator record state %q after adoption, want active", state)
	}

	restarted, err := StartEmbeddedPostgres(dataDir)
	if err != nil {
		t.Fatalf("ordinary start after adoption: %v", err)
	}
	if err := restarted.Stop(); err != nil {
		t.Fatal(err)
	}
}

// A legacy store holding an object of any other role is not the recognized
// installation: nothing is rotated or re-owned and its data stays as it was.
func TestLegacyStoreWithForeignOwnerIsRefusedUnchanged(t *testing.T) {
	dataDir := legacyTestEnvironment(t)
	// The refused qualification leaves the server waiting for the new
	// credential until the start timeout; keep that wait short here.
	t.Setenv(EnvEmbeddedPostgresStartTimeoutSecs, "20")
	identity := createLegacyStore(t, dataDir, `
CREATE TABLE public.legacy_stacks (tenant_id text NOT NULL);
INSERT INTO public.legacy_stacks VALUES ('retained');
CREATE ROLE legacy_stranger NOLOGIN;
CREATE TABLE public.stranger_notes (body text);
ALTER TABLE public.stranger_notes OWNER TO legacy_stranger;`)

	if pg, err := StartEmbeddedPostgresWithAdoption(dataDir, identity); err == nil {
		_ = pg.Stop()
		t.Fatal("adoption accepted a store with a foreign-owned object")
	} else if !strings.Contains(err.Error(), "not the recognized native owner installation") {
		t.Fatalf("unexpected refusal: %v", err)
	}

	legacy, dsn := startLegacyServer(t, dataDir, embeddedDatabase, embeddedPassword)
	defer func() {
		if err := legacy.Stop(); err != nil {
			t.Error(err)
		}
	}()
	var owner, stranger string
	var retained int
	conn := connect(t, dsn)
	if err := conn.QueryRow(t.Context(), `SELECT pg_get_userbyid(c1.relowner), pg_get_userbyid(c2.relowner),
		(SELECT count(*) FROM public.legacy_stacks WHERE tenant_id='retained')
		FROM pg_class c1, pg_class c2 WHERE c1.oid='public.legacy_stacks'::regclass AND c2.oid='public.stranger_notes'::regclass`).Scan(&owner, &stranger, &retained); err != nil {
		t.Fatal(err)
	}
	if owner != embeddedUsername || stranger != "legacy_stranger" || retained != 1 {
		t.Fatalf("refused store changed: owner=%s stranger=%s rows=%d", owner, stranger, retained)
	}
}

func TestOctoberStoreMigratesIdentityAndRecoversPrivateIntent(t *testing.T) {
	dataDir := legacyTestEnvironment(t)
	legacy, dsn := startLegacyServer(t, dataDir, legacyDatabase, "techstack-local")
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	var system string
	if _, err := conn.Exec(t.Context(), "CREATE TABLE public.retained (value text); INSERT INTO public.retained VALUES ('october')"); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(t.Context(), "SELECT system_identifier::text FROM pg_control_system()").Scan(&system); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close(context.Background())
	if err := legacy.Stop(); err != nil {
		t.Fatal(err)
	}
	oldIdentity := legacyDatabase + "@" + system
	pg, err := StartEmbeddedPostgresWithAdoption(dataDir, oldIdentity)
	if err != nil {
		t.Fatal(err)
	}
	verify := func(pg *EmbeddedPostgres) {
		t.Helper()
		conn, err := pgx.Connect(t.Context(), pg.BootstrapDSN())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(context.Background())
		var value string
		var oldLogin, oldPasswordAbsent bool
		if err := conn.QueryRow(t.Context(), "SELECT value FROM public.retained").Scan(&value); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRow(t.Context(), "SELECT rolcanlogin, rolpassword IS NULL FROM pg_authid WHERE rolname='techstack'").Scan(&oldLogin, &oldPasswordAbsent); err != nil {
			t.Fatal(err)
		}
		if value != "october" || oldLogin || !oldPasswordAbsent || pg.PhysicalIdentity() != embeddedDatabase+"@"+system {
			t.Fatal("old data, identity or retired login posture is wrong")
		}
	}
	verify(pg)
	if err := pg.Stop(); err != nil {
		t.Fatal(err)
	}
	// SQL committed, but the process died before replacing the private record.
	path := filepath.Join(dataDir, "postgres", "operator", operatorRecordName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var record operatorRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	record.PhysicalIdentity, record.IdentityMigration = oldIdentity, true
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	pg, err = StartEmbeddedPostgres(dataDir)
	if err != nil {
		t.Fatalf("recover rename intent: %v", err)
	}
	verify(pg)
	if err := pg.Stop(); err != nil {
		t.Fatal(err)
	}
	pg, err = StartEmbeddedPostgres(dataDir)
	if err != nil {
		t.Fatalf("ordinary canonical restart: %v", err)
	}
	verify(pg)
	if err := pg.Stop(); err != nil {
		t.Fatal(err)
	}
}

func legacyTestEnvironment(t *testing.T) string {
	t.Helper()
	dataDir := t.TempDir()
	t.Setenv(EnvEmbeddedPostgresStartTimeoutSecs, "12")
	t.Setenv(EnvEmbeddedPostgresDir, filepath.Join(dataDir, "postgres"))
	t.Setenv(EnvEmbeddedPostgresPort, "")
	for _, name := range []string{db.EnvExpectedDatabaseIdentity, db.EnvDatabaseMigrationMode} {
		t.Setenv(name, "")
	}
	return dataDir
}

// createLegacyStore initializes a store the way runtimes before 2026-10-18
// did (bootstrap superuser, old public credential, no operator record), runs
// setupSQL as that superuser and returns the store's physical identity.
func createLegacyStore(t *testing.T, dataDir, setupSQL string) string {
	t.Helper()
	legacy, dsn := startLegacyServer(t, dataDir, embeddedDatabase, embeddedPassword)
	conn, err := pgx.Connect(t.Context(), dsn)
	if err != nil {
		_ = legacy.Stop()
		t.Fatal(err)
	}
	var system string
	_, execErr := conn.Exec(t.Context(), setupSQL)
	readErr := conn.QueryRow(t.Context(), "SELECT system_identifier::text FROM pg_catalog.pg_control_system()").Scan(&system)
	_ = conn.Close(context.Background())
	if err := legacy.Stop(); err != nil {
		t.Fatal(err)
	}
	if execErr != nil || readErr != nil {
		t.Fatalf("legacy setup: %v %v", execErr, readErr)
	}
	return embeddedDatabase + "@" + system
}

func startLegacyServer(t *testing.T, dataDir, database, password string) (*embeddedpostgres.EmbeddedPostgres, string) {
	t.Helper()
	port, err := embeddedPostgresPort()
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dataDir, "postgres")
	cfg := embeddedpostgres.DefaultConfig().Version(embeddedpostgres.V16).
		Username(database).Password(password).Database(database).Port(port).
		RuntimePath(filepath.Join(base, "runtime")).DataPath(filepath.Join(base, "data")).
		Logger(os.Stderr)
	if bundle := strings.TrimSpace(os.Getenv(EnvEmbeddedPostgresBundleDir)); bundle != "" {
		cfg = cfg.CachePath(bundle)
	} else {
		cfg = cfg.CachePath(filepath.Join(base, "cache"))
	}
	legacy := embeddedpostgres.NewDatabase(cfg)
	if err := legacy.Start(); err != nil {
		t.Fatal(err)
	}
	return legacy, fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/%s?sslmode=disable", database, password, port, database)
}

func legacyDSN(port uint16) string {
	return fmt.Sprintf("postgres://%s:%s@127.0.0.1:%d/%s?sslmode=disable", embeddedUsername, embeddedPassword, port, embeddedDatabase)
}

func operatorState(t *testing.T, dataDir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataDir, "postgres", "operator", operatorRecordName))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	return record.State
}
