-- Keep this a bounded invoker read. Resolve the claims relation in public
-- before the caller's temporary schema. No role receives additional rights.
ALTER FUNCTION public.app_update_release_held(text,text,text,text,text,text)
    SET search_path = pg_catalog, public, pg_temp;
