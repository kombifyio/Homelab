package systemdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

func denied() error {
	return errors.New("system database privileges differ from the exact migrated capability")
}

// drift collects the differing catalog objects of one verification, so the log
// of a refused start names what its release has to follow in one attempt. It
// holds catalog names and privilege verbs only.
type drift struct{ objects []string }

const driftLimit = 12

func (d *drift) add(object, privilege string, held, grantOption bool) {
	state := "missing"
	if grantOption {
		state = "with grant option"
	} else if held {
		state = "unexpected"
	}
	d.objects = append(d.objects, privilege+" on "+object+" "+state)
}

func (d *drift) err() error {
	if len(d.objects) == 0 {
		return nil
	}
	shown, more := d.objects, ""
	if len(shown) > driftLimit {
		shown, more = shown[:driftLimit], fmt.Sprintf("; and %d more", len(d.objects)-driftLimit)
	}
	return fmt.Errorf("%w: %s%s", denied(), strings.Join(shown, "; "), more)
}

// VerifyPrivileges checks the exact migration-owned table, column and routine capability.
func VerifyPrivileges(ctx context.Context, pool *sql.DB, tables, columns map[string]string, functions map[string]bool) error {
	if err := verifyRole(ctx, pool); err != nil {
		return err
	}
	found := &drift{}
	if err := verifyTables(ctx, pool, tables, found); err != nil {
		return err
	}
	// A differing table privilege repeats on each of its columns.
	if len(found.objects) == 0 {
		if err := verifyColumns(ctx, pool, tables, columns, found); err != nil {
			return err
		}
	}
	if err := verifyRoutines(ctx, pool, functions, found); err != nil {
		return err
	}
	if err := found.err(); err != nil {
		return err
	}
	return verifySequences(ctx, pool)
}

// A role an owning migration created carries PostgreSQL 16+'s implicit creator
// grant: bootstrap grantor, the database owner as member, ADMIN only. It gives
// the role no capability, so that exact row is admitted; any other membership
// still denies.
func verifyRole(ctx context.Context, pool *sql.DB) error {
	var safe bool
	err := pool.QueryRowContext(ctx, `SELECT NOT r.rolinherit AND NOT has_database_privilege(current_database(),'TEMP')
  AND NOT EXISTS(SELECT 1 FROM pg_auth_members m WHERE (m.roleid=r.oid OR m.member=r.oid) AND NOT
   (m.roleid=r.oid AND m.member=(SELECT datdba FROM pg_database WHERE datname=current_database()) AND m.grantor=10 AND m.admin_option AND NOT m.inherit_option AND NOT m.set_option))
  AND NOT EXISTS(SELECT 1 FROM pg_db_role_setting s CROSS JOIN LATERAL unnest(s.setconfig) v
   WHERE s.setrole IN(0,r.oid) AND s.setdatabase IN(0,(SELECT oid FROM pg_database WHERE datname=current_database()))
   AND (v LIKE 'app.%' OR v LIKE 'kombify.%' OR v LIKE 'role=%' OR v LIKE 'session_authorization=%'))
  FROM pg_roles r WHERE r.rolname=session_user`).Scan(&safe)
	if err != nil || !safe {
		return denied()
	}
	return nil
}
func verifyTables(ctx context.Context, pool *sql.DB, tables map[string]string, found *drift) error {
	rows, err := pool.QueryContext(ctx, `SELECT n.nspname||'.'||c.relname,v.p,has_table_privilege(c.oid,v.p),has_table_privilege(c.oid,v.p||' WITH GRANT OPTION'),c.relrowsecurity AND c.relforcerowsecurity
  FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
  CROSS JOIN(VALUES('SELECT'),('INSERT'),('UPDATE'),('DELETE'),('TRUNCATE'),('REFERENCES'),('TRIGGER'),('MAINTAIN'))v(p)
  WHERE n.nspname!~'^pg_' AND n.nspname<>'information_schema' AND c.relkind IN('r','p','v','m','f')`)
	if err != nil {
		return denied()
	}
	seen := map[string]bool{}
	for rows.Next() {
		var name, verb string
		var actual, grant, rls bool
		if rows.Scan(&name, &verb, &actual, &grant, &rls) != nil {
			_ = rows.Close()
			return denied()
		}
		assigned := tables[name] != ""
		expected := containsPrivilege(tables[name], verb)
		if grant || actual != expected {
			found.add(name, verb, actual, grant)
		}
		if assigned && requiresRLS(name) && !rls && !seen[name] {
			found.objects = append(found.objects, "forced row-level security on "+name+" missing")
		}
		if assigned {
			seen[name] = true
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return denied()
	}
	for name := range tables {
		if !seen[name] {
			found.objects = append(found.objects, "relation "+name+" missing")
		}
	}
	return nil
}
func verifyColumns(ctx context.Context, pool *sql.DB, tables, columns map[string]string, found *drift) error {
	rows, err := pool.QueryContext(ctx, `SELECT n.nspname||'.'||c.relname,a.attname,v.p,has_column_privilege(c.oid,a.attnum,v.p),has_column_privilege(c.oid,a.attnum,v.p||' WITH GRANT OPTION')
  FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
  CROSS JOIN(VALUES('SELECT'),('INSERT'),('UPDATE'),('REFERENCES'))v(p)
  WHERE n.nspname!~'^pg_' AND n.nspname<>'information_schema' AND c.relkind IN('r','p','v','m','f')`)
	if err != nil {
		return denied()
	}
	seenColumns := 0
	for rows.Next() {
		var name, column, verb string
		var actual, grant bool
		if rows.Scan(&name, &column, &verb, &actual, &grant) != nil {
			_ = rows.Close()
			return denied()
		}
		boundedColumn := verb == "SELECT" && containsPrivilege(columns[name], column)
		expected := containsPrivilege(tables[name], verb) || boundedColumn
		if grant || actual != expected {
			found.add(name+"."+column, verb, actual, grant)
		}
		if boundedColumn {
			seenColumns++
		}
	}
	err = rows.Err()
	_ = rows.Close()
	expectedColumns := 0
	for _, list := range columns {
		expectedColumns += len(strings.Split(list, ","))
	}
	if err != nil {
		return denied()
	}
	if seenColumns != expectedColumns {
		found.objects = append(found.objects, "a column of the capability missing")
	}
	return nil
}
func verifyRoutines(ctx context.Context, pool *sql.DB, functions map[string]bool, found *drift) error {
	oids := map[int64]bool{}
	for signature := range functions {
		var oid sql.NullInt64
		if pool.QueryRowContext(ctx, `SELECT to_regprocedure($1)::oid::bigint`, signature).Scan(&oid) != nil {
			return denied()
		}
		if !oid.Valid {
			found.objects = append(found.objects, "routine "+signature+" missing")
			continue
		}
		oids[oid.Int64] = true
	}
	// A SECURITY INVOKER routine in a trusted language runs with the caller's
	// own SQL privileges, so reaching one adds no capability; production keeps
	// PUBLIC EXECUTE on such trigger helpers and on the C functions of four
	// reviewed extensions. Any other C, internal or untrusted-language routine,
	// every SECURITY DEFINER routine and every expected routine stay exact, and
	// no routine may carry GRANT OPTION.
	rows, err := pool.QueryContext(ctx, `SELECT f.oid::bigint,f.oid::regprocedure::text,NOT f.prosecdef AND(
   EXISTS(SELECT 1 FROM pg_language l WHERE l.oid=f.prolang AND l.lanpltrusted)
   OR EXISTS(SELECT 1 FROM pg_depend d JOIN pg_extension e ON e.oid=d.refobjid WHERE d.classid='pg_proc'::regclass AND d.objid=f.oid AND d.refclassid='pg_extension'::regclass AND d.deptype='e' AND e.extname IN('vector','pgcrypto','pg_trgm','uuid-ossp'))),
  has_function_privilege(f.oid,'EXECUTE'),has_function_privilege(f.oid,'EXECUTE WITH GRANT OPTION') FROM pg_proc f JOIN pg_namespace n ON n.oid=f.pronamespace WHERE n.nspname!~'^pg_' AND n.nspname<>'information_schema'`)
	if err != nil {
		return denied()
	}
	for rows.Next() {
		var oid int64
		var signature string
		var harmless, actual, grant bool
		if rows.Scan(&oid, &signature, &harmless, &actual, &grant) != nil {
			_ = rows.Close()
			return denied()
		}
		if grant || (actual != oids[oid] && (oids[oid] || !harmless)) {
			found.add(signature, "EXECUTE", actual, grant)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return denied()
	}
	return nil
}
func verifySequences(ctx context.Context, pool *sql.DB) error {
	var safe bool
	err := pool.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname!~'^pg_' AND n.nspname<>'information_schema' AND CASE WHEN c.relkind='S' THEN has_sequence_privilege(c.oid,'USAGE,SELECT,UPDATE') ELSE false END)`).Scan(&safe)
	if err != nil || !safe {
		return denied()
	}
	return nil
}

func containsPrivilege(list, value string) bool {
	for _, entry := range strings.Split(list, ",") {
		if entry == value {
			return true
		}
	}
	return false
}

func requiresRLS(name string) bool {
	switch name {
	case "public.schema_migrations", "public.kombify_db_migrations", "kombify_ctx.role_class":
		return false
	}
	return true
}
