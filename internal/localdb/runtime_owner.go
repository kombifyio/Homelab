package localdb

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// embeddedRuntimeOwner is the private native migration login. It never serves
// HTTP. Migrations 153 to 155 refuse a superuser or BYPASSRLS migration owner,
// so the bootstrap superuser only prepares this role and the migration
// prerequisites (migrationSystemRolesSQL) and never serves the app.
const embeddedRuntimeOwner = "techstack_owner"

// ensureRuntimeOwner prepares the private NOSUPERUSER NOBYPASSRLS migration
// login. Fresh and exclusively bootstrap-owned stores transfer their user
// objects to this role. Mixed or foreign ownership is refused. Its random credential stays in the supervisor;
// SQL carries a SCRAM verifier, never the plaintext password.
func ensureRuntimeOwner(ctx context.Context, adminDSN string) (string, error) {
	// The owner reaches the same server the same way; only the login differs.
	ownerURL, err := url.Parse(adminDSN)
	if err != nil || ownerURL.Scheme == "" || ownerURL.Host == "" {
		return "", errors.New("local bootstrap connection must be a postgres:// URL")
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", fmt.Errorf("generate local runtime owner credential: %w", err)
	}
	password := hex.EncodeToString(secret)
	clear(secret)
	verifier, err := scramVerifier(password)
	if err != nil {
		return "", err
	}

	conn, err := pgx.Connect(ctx, adminDSN)
	if err != nil {
		return "", fmt.Errorf("connect embedded postgres bootstrap role: %w", redactConnectError(err))
	}
	defer conn.Close(context.Background())
	bootstrapRole, database := conn.Config().User, conn.Config().Database

	tx, err := conn.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin local runtime owner setup: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	role := pgx.Identifier{embeddedRuntimeOwner}.Sanitize()
	attributes := " LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEROLE NOCREATEDB NOREPLICATION INHERIT PASSWORD " + quoteLiteral(verifier)
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_roles WHERE rolname=$1)", embeddedRuntimeOwner).Scan(&exists); err != nil {
		return "", fmt.Errorf("inspect local runtime owner: %w", err)
	}
	statement := "CREATE ROLE " + role + attributes
	if exists {
		statement = "ALTER ROLE " + role + attributes
	}
	if _, err := tx.Exec(ctx, statement); err != nil {
		return "", fmt.Errorf("prepare local runtime owner role failed (SQLSTATE %s)", sqlState(err))
	}
	if _, err := tx.Exec(ctx, migrationSystemRolesSQL); err != nil {
		return "", fmt.Errorf("prepare local migration system roles failed (SQLSTATE %s)", sqlState(err))
	}
	// ADMIN alone lets migration 242 grant itself SET for the owner change of
	// its routines and revoke it again. INHERIT and SET stay off, so the login
	// neither holds the definer's rights nor can become it.
	if _, err := tx.Exec(ctx, "GRANT "+pgx.Identifier{datasubjectDefinerRole}.Sanitize()+" TO "+role+" WITH ADMIN TRUE, INHERIT FALSE, SET FALSE"); err != nil {
		return "", fmt.Errorf("grant local runtime owner the erasure definer administration failed (SQLSTATE %s)", sqlState(err))
	}
	if _, err := tx.Exec(ctx, "GRANT EXECUTE ON FUNCTION pg_catalog.pg_control_system() TO "+role+" WITH GRANT OPTION"); err != nil {
		return "", fmt.Errorf("grant local runtime owner the control-system identity read failed (SQLSTATE %s)", sqlState(err))
	}
	var databaseOwner, schemaOwner string
	var notBootstrapOwned, unsupported int
	if err := tx.QueryRow(ctx, storeOwnershipSQL, bootstrapRole).Scan(&databaseOwner, &schemaOwner, &notBootstrapOwned, &unsupported); err != nil {
		return "", err
	}
	switch {
	case databaseOwner == embeddedRuntimeOwner && schemaOwner == embeddedRuntimeOwner:
		// Prepared before; the posture check below refuses any other owner.
	case databaseOwner == bootstrapRole && (schemaOwner == "pg_database_owner" || schemaOwner == bootstrapRole) && notBootstrapOwned == 0 && unsupported == 0:
		// A fresh store, or one the bootstrap role migrated before the
		// migration owner existed: every user object is the installation's
		// own and moves to the owner. Foreign owners never reach this branch.
		if _, err := tx.Exec(ctx, "ALTER DATABASE "+pgx.Identifier{database}.Sanitize()+" OWNER TO "+role+"; ALTER SCHEMA public OWNER TO "+role); err != nil {
			return "", err
		}
		if _, err := tx.Exec(ctx, reownBootstrapObjectsSQL(bootstrapRole)); err != nil {
			return "", fmt.Errorf("transfer bootstrap-owned local objects failed (SQLSTATE %s)", sqlState(err))
		}
	default:
		return "", errors.New("native database ownership is not the recognized installation; foreign objects were not changed")
	}
	if err := verifyRuntimeOwnerPosture(ctx, tx); err != nil {
		return "", err
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit local runtime owner setup: %w", err)
	}

	ownerURL.User = url.UserPassword(embeddedRuntimeOwner, password)
	dsn := ownerURL.String()
	if err := verifyRuntimeOwnerLogin(ctx, dsn); err != nil {
		return "", err
	}
	return dsn, nil
}

// migrationSystemRolesSQL creates the NOLOGIN system roles that migrations 168,
// 173, 178 and 242 adopt but the NOCREATEROLE runtime owner cannot create, with the
// exact posture those migrations require. A managed instance has them before
// its migrations run; here the bootstrap superuser prepares them on every
// start, so a fresh store and one created before 168 both migrate. An existing
// role is left as it is: the migrations refuse a wrong posture or membership.
const migrationSystemRolesSQL = `DO $homelab_local_system_roles$
DECLARE
    system_role text;
BEGIN
    FOREACH system_role IN ARRAY ARRAY['techstack_household_worker','techstack_platform_projection_system','techstack_application','techstack_backup_worker','homelab_datasubject_definer'] LOOP
        IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = system_role) THEN
            EXECUTE format('CREATE ROLE %I NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION', system_role);
        END IF;
    END LOOP;
END $homelab_local_system_roles$`

// datasubjectDefinerRole owns the two erasure routines of migration 242.
const datasubjectDefinerRole = "homelab_datasubject_definer"

// verifyRuntimeOwnerPosture proves, before commit, the exact owner posture the
// migration guards check: no superuser or BYPASSRLS attribute, ownership of
// the database and the public schema, and no user object left to anyone else
// but the two erasure routines migration 242 gives to its own NOLOGIN role.
func verifyRuntimeOwnerPosture(ctx context.Context, tx pgx.Tx) error {
	var privileged, ownsDatabase, ownsPublic bool
	var foreignObjects int
	err := tx.QueryRow(ctx, `
WITH owner AS (SELECT oid, rolsuper, rolbypassrls FROM pg_catalog.pg_roles WHERE rolname = $1),
user_ns AS (SELECT oid FROM pg_catalog.pg_namespace
    WHERE nspname NOT IN ('pg_catalog','information_schema','pg_toast')
      AND nspname NOT LIKE 'pg\_temp\_%' AND nspname NOT LIKE 'pg\_toast\_temp\_%')
SELECT o.rolsuper OR o.rolbypassrls,
    EXISTS(SELECT 1 FROM pg_catalog.pg_database WHERE datname = current_database() AND datdba = o.oid),
    EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = 'public' AND nspowner = o.oid),
    (SELECT count(*) FROM pg_catalog.pg_namespace WHERE oid IN (SELECT oid FROM user_ns) AND nspowner <> o.oid)
    + (SELECT count(*) FROM pg_catalog.pg_class WHERE relnamespace IN (SELECT oid FROM user_ns) AND relowner <> o.oid)
    + (SELECT count(*) FROM pg_catalog.pg_proc WHERE pronamespace IN (SELECT oid FROM user_ns) AND proowner <> o.oid
        AND NOT (COALESCE(oid IN (to_regprocedure('public.homelab_datasubject_coverage_inventory(text,text)'),
                to_regprocedure('public.homelab_datasubject_account_erase(text,text,boolean)')), false)
            AND proowner = (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = $2)))
    + (SELECT count(*) FROM pg_catalog.pg_type WHERE typnamespace IN (SELECT oid FROM user_ns) AND typowner <> o.oid)
FROM owner o`, embeddedRuntimeOwner, datasubjectDefinerRole).Scan(&privileged, &ownsDatabase, &ownsPublic, &foreignObjects)
	if err != nil {
		return fmt.Errorf("verify local runtime owner posture: %w", err)
	}
	if privileged || !ownsDatabase || !ownsPublic || foreignObjects != 0 {
		return fmt.Errorf("local runtime owner posture is not the exact non-bypass migration owner (privileged=%t database=%t public=%t foreign_objects=%d)",
			privileged, ownsDatabase, ownsPublic, foreignObjects)
	}
	return nil
}

func verifyRuntimeOwnerLogin(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("local runtime owner cannot log in: %w", redactConnectError(err))
	}
	defer conn.Close(context.Background())
	var login string
	if err := conn.QueryRow(ctx, "SELECT current_user").Scan(&login); err != nil || login != embeddedRuntimeOwner {
		return fmt.Errorf("local runtime owner login resolved to an unexpected role")
	}
	return nil
}

// scramVerifier builds the PostgreSQL SCRAM-SHA-256 verifier for password so
// the plaintext never appears in a statement (or a server log line).
func scramVerifier(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate local runtime owner salt: %w", err)
	}
	const iterations = 4096
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return "", fmt.Errorf("derive local runtime owner verifier: %w", err)
	}
	defer clear(salted)
	clientMAC := hmac.New(sha256.New, salted)
	clientMAC.Write([]byte("Client Key"))
	clientKey := clientMAC.Sum(nil)
	defer clear(clientKey)
	storedKey := sha256.Sum256(clientKey)
	serverMAC := hmac.New(sha256.New, salted)
	serverMAC.Write([]byte("Server Key"))
	serverKey := serverMAC.Sum(nil)
	enc := base64.StdEncoding
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", iterations, enc.EncodeToString(salt),
		enc.EncodeToString(storedKey[:]), enc.EncodeToString(serverKey)), nil
}

// quoteLiteral quotes a value made only of base64/hex/identifier characters.
func quoteLiteral(value string) string {
	out := make([]byte, 0, len(value)+2)
	out = append(out, '\'')
	for i := 0; i < len(value); i++ {
		if value[i] == '\'' {
			out = append(out, '\'')
		}
		out = append(out, value[i])
	}
	return string(append(out, '\''))
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return "unknown"
}

// redactConnectError keeps only the failure class: a connect error can echo
// connection parameters.
func redactConnectError(err error) error {
	return fmt.Errorf("connect failed (SQLSTATE %s)", sqlState(err))
}

const runtimeOwnerSetupTimeout = 60 * time.Second
