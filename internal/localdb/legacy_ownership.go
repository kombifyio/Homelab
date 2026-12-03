package localdb

// Native stores have two recognized ownership shapes. Since 2026-10-18 the
// private migration owner (embeddedRuntimeOwner) owns the database, the public
// schema and every user object. Runtimes before that migrated as the bootstrap
// superuser (embeddedUsername), so such a store's user objects all belong to
// the bootstrap role. Any other owner is foreign and is never changed.

// userNamespacesSQL selects the non-system namespaces whose objects the
// migration owner must own.
const userNamespacesSQL = `SELECT oid, nspname, nspowner FROM pg_catalog.pg_namespace
    WHERE nspname NOT IN ('pg_catalog','information_schema','pg_toast')
      AND nspname NOT LIKE 'pg\_temp\_%' AND nspname NOT LIKE 'pg\_toast\_temp\_%'`

// userObjectOwnersSQL lists the owners of every user schema (public aside,
// whose owner is checked on its own) and every relation, routine and type in
// the user namespaces.
const userObjectOwnersSQL = `user_ns AS (` + userNamespacesSQL + `),
object_owners AS (
    SELECT nspowner AS owner FROM user_ns WHERE nspname <> 'public'
    UNION SELECT relowner FROM pg_catalog.pg_class WHERE relnamespace IN (SELECT oid FROM user_ns)
    UNION SELECT proowner FROM pg_catalog.pg_proc WHERE pronamespace IN (SELECT oid FROM user_ns)
    UNION SELECT typowner FROM pg_catalog.pg_type WHERE typnamespace IN (SELECT oid FROM user_ns))`

// unsupportedBootstrapObjectsSQL counts what the re-own cannot move object by
// object: extensions (pg_extension keeps its owner) and standalone base or
// shell types. The product's migrations create neither, so a bootstrap-owned
// store holding one is not the recognized installation.
const unsupportedBootstrapObjectsSQL = `(SELECT count(*) FROM pg_catalog.pg_extension WHERE extname <> 'plpgsql')
    + (SELECT count(*) FROM pg_catalog.pg_type t WHERE t.typnamespace IN (SELECT oid FROM user_ns)
        AND t.typtype IN ('b','p')
        AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_type e WHERE e.typarray = t.oid))`

// recognizedLegacyInstallationSQL ($1 bootstrap role, $2 migration owner)
// admits the legacy credential rotation only for the bootstrap superuser of a
// store in one of the two recognized ownership shapes.
const recognizedLegacyInstallationSQL = `WITH ` + userObjectOwnersSQL + `,
shape AS (
    SELECT (SELECT pg_catalog.pg_get_userbyid(datdba) FROM pg_catalog.pg_database WHERE datname = current_database()) AS database_owner,
           (SELECT pg_catalog.pg_get_userbyid(nspowner) FROM pg_catalog.pg_namespace WHERE nspname = 'public') AS public_owner)
SELECT current_user = $1 AND session_user = $1 AND r.rolsuper AND (
    (s.database_owner = $2 AND s.public_owner = $2
        AND NOT EXISTS (SELECT 1 FROM object_owners WHERE pg_catalog.pg_get_userbyid(owner) <> $2))
    OR (s.database_owner = $1 AND s.public_owner IN ($1, 'pg_database_owner')
        AND NOT EXISTS (SELECT 1 FROM object_owners WHERE pg_catalog.pg_get_userbyid(owner) <> $1)
        AND ` + unsupportedBootstrapObjectsSQL + ` = 0))
FROM pg_catalog.pg_roles r, shape s WHERE r.rolname = current_user`

// storeOwnershipSQL ($1 bootstrap role) reads the database and public schema
// owners, how many user objects belong to anyone but the bootstrap role, and
// how many objects the bootstrap re-own could not move.
const storeOwnershipSQL = `WITH ` + userObjectOwnersSQL + `
SELECT (SELECT pg_catalog.pg_get_userbyid(datdba) FROM pg_catalog.pg_database WHERE datname = current_database()),
    (SELECT pg_catalog.pg_get_userbyid(nspowner) FROM pg_catalog.pg_namespace WHERE nspname = 'public'),
    (SELECT count(*) FROM object_owners WHERE pg_catalog.pg_get_userbyid(owner) <> $1),
    ` + unsupportedBootstrapObjectsSQL

// reownBootstrapObjectsSQL moves exactly the user objects the bootstrap role
// owns to the migration owner. REASSIGN OWNED cannot run for the bootstrap
// superuser (it owns the system catalogs), so each object moves alone; owned
// sequences, row types and array types follow their table or type.
func reownBootstrapObjectsSQL(bootstrapRole string) string {
	return `DO $techstack_local_owner$
DECLARE
    source_oid oid := (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = ` + quoteLiteral(bootstrapRole) + `);
    target text := ` + quoteLiteral(embeddedRuntimeOwner) + `;
    item record;
BEGIN
    -- Resolve format() and the reg* casts against the catalog only.
    PERFORM pg_catalog.set_config('search_path', 'pg_catalog, pg_temp', true);
    FOR item IN SELECT n.nspname FROM (` + userNamespacesSQL + `) n WHERE n.nspowner = source_oid LOOP
        EXECUTE pg_catalog.format('ALTER SCHEMA %I OWNER TO %I', item.nspname, target);
    END LOOP;
    FOR item IN SELECT c.oid, c.relkind FROM pg_catalog.pg_class c
        JOIN (` + userNamespacesSQL + `) n ON n.oid = c.relnamespace
        WHERE c.relowner = source_oid AND c.relkind IN ('r','p','v','m','f','S')
          AND NOT (c.relkind = 'S' AND EXISTS (SELECT 1 FROM pg_catalog.pg_depend d
              WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid
                AND d.refclassid = 'pg_catalog.pg_class'::regclass AND d.deptype IN ('a','i'))) LOOP
        EXECUTE pg_catalog.format('ALTER %s %s OWNER TO %I',
            CASE item.relkind WHEN 'v' THEN 'VIEW' WHEN 'm' THEN 'MATERIALIZED VIEW'
                WHEN 'f' THEN 'FOREIGN TABLE' WHEN 'S' THEN 'SEQUENCE' ELSE 'TABLE' END,
            item.oid::regclass, target);
    END LOOP;
    FOR item IN SELECT p.oid, p.prokind FROM pg_catalog.pg_proc p
        JOIN (` + userNamespacesSQL + `) n ON n.oid = p.pronamespace
        WHERE p.proowner = source_oid LOOP
        EXECUTE pg_catalog.format('ALTER %s %s OWNER TO %I',
            CASE item.prokind WHEN 'a' THEN 'AGGREGATE' ELSE 'ROUTINE' END,
            item.oid::regprocedure, target);
    END LOOP;
    FOR item IN SELECT t.oid, t.typtype FROM pg_catalog.pg_type t
        JOIN (` + userNamespacesSQL + `) n ON n.oid = t.typnamespace
        WHERE t.typowner = source_oid AND t.typtype IN ('e','d','r','c')
          AND (t.typtype <> 'c' OR (SELECT c.relkind FROM pg_catalog.pg_class c WHERE c.oid = t.typrelid) = 'c') LOOP
        EXECUTE pg_catalog.format('ALTER %s %s OWNER TO %I',
            CASE item.typtype WHEN 'd' THEN 'DOMAIN' ELSE 'TYPE' END, item.oid::regtype, target);
    END LOOP;
END $techstack_local_owner$`
}
