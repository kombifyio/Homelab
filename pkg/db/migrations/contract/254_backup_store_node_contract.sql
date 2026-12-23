-- kombify:contract objects=public.stack_backup_stores,public.stack_backup_schedules,public.stack_backup_usage,public.stack_backup_replacement_handoffs
-- Per-server backup stores (platform-zfxjx0.7, B1), contract step for expand
-- migration 254: drop the old (tenant, stack) primary keys in favour of the
-- (tenant, stack, node_ref) keys 254 added, so a second store and schedule
-- row per stack can exist (both servers of a Modern Homelab), and repoint
-- the replacement handoffs foreign key at the new store key. Held back by
-- the delivery until every live revision reports embedded_max >= 254; the
-- running program asks the catalog whether the old key still stands and
-- works either way, so no second release is needed for the code.
SET LOCAL lock_timeout = '5s';

DO $drop_handoff_fk$
DECLARE
    fk_name text;
BEGIN
    SELECT con.conname INTO fk_name
    FROM pg_catalog.pg_constraint con
    JOIN pg_catalog.pg_class rel ON rel.oid = con.conrelid
    JOIN pg_catalog.pg_class ref ON ref.oid = con.confrelid
    WHERE rel.relname = 'stack_backup_replacement_handoffs'
      AND ref.relname = 'stack_backup_stores'
      AND rel.relnamespace = (SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = pg_catalog.current_schema())
      AND ref.relnamespace = (SELECT oid FROM pg_catalog.pg_namespace WHERE nspname = pg_catalog.current_schema())
      AND con.contype = 'f';
    IF fk_name IS NOT NULL THEN
        EXECUTE format('ALTER TABLE stack_backup_replacement_handoffs DROP CONSTRAINT %I', fk_name);
    END IF;
END $drop_handoff_fk$;

ALTER TABLE stack_backup_stores DROP CONSTRAINT IF EXISTS stack_backup_stores_pkey;
ALTER TABLE stack_backup_stores ADD PRIMARY KEY USING INDEX stack_backup_stores_node_uidx;

ALTER TABLE stack_backup_schedules DROP CONSTRAINT IF EXISTS stack_backup_schedules_pkey;
ALTER TABLE stack_backup_schedules ADD PRIMARY KEY USING INDEX stack_backup_schedules_node_uidx;

ALTER TABLE stack_backup_usage DROP CONSTRAINT IF EXISTS stack_backup_usage_pkey;
ALTER TABLE stack_backup_usage ADD PRIMARY KEY USING INDEX stack_backup_usage_node_uidx;

ALTER TABLE stack_backup_replacement_handoffs
    ADD CONSTRAINT stack_backup_replacement_handoffs_store_node_fk
    FOREIGN KEY (tenant_id, stack_id, node_ref)
    REFERENCES stack_backup_stores (tenant_id, stack_id, node_ref)
    ON DELETE CASCADE;
