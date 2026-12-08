package localdb

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/jackc/pgx/v5"
)

const legacyDatabase = "techstack"

// migrateLegacyIdentity runs only for a physically pinned pre-Homelab store.
// The library waits for the canonical credential while this supervisor moves
// the persisted database identity. Intent survives a crash between SQL and
// private-record writes; a successful restart uses only the Homelab identity.
func (c *operatorCustody) migrateLegacyIdentity(ctx context.Context, canonicalDSN string, port uint32) error {
	_, system, _ := strings.Cut(c.record.PhysicalIdentity, "@")
	maintenance := func(user, password string) string {
		u, _ := url.Parse(canonicalDSN)
		u.User, u.Path = url.UserPassword(user, password), "/postgres"
		return u.String()
	}
	verify := func(conn *pgx.Conn) error {
		identity, err := c.clusterIdentity(ctx, conn)
		if err != nil || identity != "postgres@"+system {
			return errors.New("legacy identity migration is not this supervisor's pinned cluster")
		}
		if expected := strings.TrimSpace(os.Getenv("HOMELAB_EXPECTED_DATABASE_IDENTITY")); expected != "" && expected != c.record.PhysicalIdentity {
			return errors.New("legacy identity migration differs from the configured physical pin")
		}
		return nil
	}

	var canonical *pgx.Conn
	if c.record.IdentityMigration {
		var err error
		canonical, err = connectNativeOperator(ctx, maintenance(embeddedUsername, c.record.Password))
		if err != nil && sqlState(err) != "28P01" {
			return errors.New("legacy identity migration credential readback failed")
		}
	}
	if canonical == nil {
		oldDSN := maintenance(legacyDatabase, c.record.Password)
		old, err := connectNativeOperator(ctx, oldDSN)
		if err != nil && c.record.State == "legacy-pending" && sqlState(err) == "28P01" {
			oldDSN = maintenance(legacyDatabase, "techstack-local")
			old, err = pgx.Connect(ctx, oldDSN)
		}
		if err != nil {
			return fmt.Errorf("pinned pre-Homelab operator authentication failed (SQLSTATE %s)", sqlState(err))
		}
		defer old.Close(context.Background())
		if err := verify(old); err != nil {
			return err
		}
		var collision bool
		if err := old.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_roles WHERE rolname=$1)
		 OR EXISTS(SELECT 1 FROM pg_database WHERE datname=$1)`, embeddedDatabase).Scan(&collision); err != nil || collision {
			return errors.New("homelab role or database already exists; legacy identity was not changed")
		}
		u, _ := url.Parse(oldDSN)
		u.Path = "/" + legacyDatabase
		legacy, err := pgx.Connect(ctx, u.String())
		if err != nil {
			return errors.New("pinned pre-Homelab database is unavailable")
		}
		var recognized bool
		err = c.verifyIdentity(ctx, legacy)
		if err == nil {
			err = legacy.QueryRow(ctx, recognizedLegacyInstallationSQL, legacyDatabase, embeddedRuntimeOwner).Scan(&recognized)
		}
		_ = legacy.Close(context.Background())
		if err != nil || !recognized {
			return errors.New("legacy database is not the recognized native owner installation; nothing was renamed")
		}
		if _, err := ensureRuntimeOwner(ctx, u.String(), port); err != nil {
			return err
		}
		c.record.IdentityMigration = true
		if err := c.save(); err != nil {
			return err
		}
		verifier, err := scramVerifier(c.record.Password)
		if err != nil {
			return err
		}
		if _, err := old.Exec(ctx, "CREATE ROLE "+pgx.Identifier{embeddedUsername}.Sanitize()+" LOGIN SUPERUSER PASSWORD "+quoteLiteral(verifier)); err != nil {
			return fmt.Errorf("prepare canonical native operator (SQLSTATE %s)", sqlState(err))
		}
		canonical, err = pgx.Connect(ctx, maintenance(embeddedUsername, c.record.Password))
		if err != nil {
			return errors.New("canonical native operator credential readback failed")
		}
	}
	defer canonical.Close(context.Background())
	if err := verify(canonical); err != nil {
		return err
	}
	var oldExists, newExists bool
	if err := canonical.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname=$1),
	 EXISTS(SELECT 1 FROM pg_database WHERE datname=$2)`, legacyDatabase, embeddedDatabase).Scan(&oldExists, &newExists); err != nil {
		return err
	}
	if oldExists == newExists {
		return errors.New("legacy identity migration database state is ambiguous")
	}
	if oldExists {
		tx, err := canonical.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(context.Background())
		// PostgreSQL requires its bootstrap role to remain a superuser and
		// catalog owner. Remove its login and password; it is never used again.
		if _, err := tx.Exec(ctx, "ALTER DATABASE techstack RENAME TO homelab; ALTER ROLE techstack NOLOGIN PASSWORD NULL"); err != nil {
			return fmt.Errorf("migrate native database identity: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}
	c.record.PhysicalIdentity = embeddedDatabase + "@" + system
	c.record.State, c.record.IdentityMigration = "active", false
	return c.save()
}
