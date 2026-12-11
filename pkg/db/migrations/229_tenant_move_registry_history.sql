-- Registry history must not block a governed tenant move (platform-qbt3sr).
-- Replace only migration 223's mistaken delivery check. CREATE OR REPLACE
-- preserves its owner, ACL and pinned search_path; no table DDL or data write
-- runs during migration delivery, so no hot table enters the prelock set.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';
DO $registry_history$
DECLARE
    definition text;
    obsolete constant text := $obsolete$        SELECT count(*) INTO row_count FROM server_registry_outbox AS entry
        WHERE entry.tenant_id = from_tenant AND entry.server_id = ANY (server_ids) AND entry.published_at IS NULL;
        IF row_count > 0 THEN
            subject_blocked := subject_blocked || jsonb_build_object('blocked_outbox_pending:server_registry_outbox', row_count);
        END IF;
$obsolete$;
    corrected constant text := $corrected$        -- Registry rows are retained revision history. The Cloud projector
        -- resends current aggregates and never consumes published_at. Move
        -- this history with its server through the governed graph rewrite.
$corrected$;
BEGIN
    SELECT pg_catalog.pg_get_functiondef(
        'homelab_default_tenant_move(text,text[],text[],boolean,text,text,text,text)'::regprocedure
    ) INTO definition;
    IF definition IS NULL
       OR (length(definition) - length(replace(definition, obsolete, ''))) <> length(obsolete)
       OR position(corrected IN definition) <> 0 THEN
        RAISE EXCEPTION 'registry history move predicate is not at the expected version';
    END IF;
    EXECUTE replace(definition, obsolete, corrected);
END
$registry_history$;
