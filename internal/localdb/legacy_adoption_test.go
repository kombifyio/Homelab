package localdb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/jackc/pgx/v5"

	"github.com/kombifyio/homelab/pkg/db"
)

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
