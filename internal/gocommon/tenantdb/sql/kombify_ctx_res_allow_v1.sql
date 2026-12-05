CREATE OR REPLACE FUNCTION kombify_ctx.res_allow()
RETURNS text[]
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  token text := current_setting('kombify.ctx_token', true);
  claims jsonb;
  entries jsonb;
  allowed text[];
BEGIN
  IF (kombify_ctx.verified_context()).subject IS NULL THEN RETURN ARRAY[]::text[]; END IF;
  IF token LIKE 'local1.%' THEN
    IF to_regprocedure('kombify_ctx.local_claims()') IS NULL THEN RETURN ARRAY[]::text[]; END IF;
    EXECUTE 'SELECT kombify_ctx.local_claims()' INTO claims;
  ELSIF split_part(token, '.', 1) = 'v1' THEN
    claims := convert_from(kombify_ctx.b64url_decode(split_part(token, '.', 3)), 'UTF8')::jsonb;
  ELSE
    RETURN ARRAY[]::text[];
  END IF;
  IF jsonb_typeof(claims) IS DISTINCT FROM 'object' THEN RETURN ARRAY[]::text[]; END IF;
  IF NOT (claims ? 'res_allow') THEN RETURN NULL; END IF;
  entries := claims->'res_allow';
  IF jsonb_typeof(entries) IS DISTINCT FROM 'array' THEN RETURN ARRAY[]::text[]; END IF;
  IF jsonb_array_length(entries) NOT BETWEEN 1 AND 64 THEN RETURN ARRAY[]::text[]; END IF;
  IF EXISTS (SELECT 1 FROM jsonb_array_elements(entries) item
    WHERE jsonb_typeof(item) IS DISTINCT FROM 'string'
       OR (item #>> '{}') !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
       OR lower(item #>> '{}') = 'all') THEN RETURN ARRAY[]::text[]; END IF;
  SELECT array_agg(item #>> '{}' ORDER BY ordinality) INTO allowed
    FROM jsonb_array_elements(entries) WITH ORDINALITY AS elements(item, ordinality);
  IF (SELECT count(DISTINCT value) FROM unnest(allowed) AS ids(value)) <> cardinality(allowed)
    THEN RETURN ARRAY[]::text[]; END IF;
  RETURN allowed;
EXCEPTION WHEN others THEN RETURN ARRAY[]::text[];
END $$;

CREATE OR REPLACE FUNCTION kombify_ctx.res_allows(resource_id text)
RETURNS boolean
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  allowed text[];
BEGIN
  IF resource_id IS NULL OR resource_id !~ '^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$'
    OR lower(resource_id) = 'all' THEN RETURN false; END IF;
  allowed := kombify_ctx.res_allow();
  IF allowed IS NULL THEN RETURN true; END IF;
  RETURN coalesce(resource_id = ANY(allowed), false);
EXCEPTION WHEN others THEN RETURN false;
END $$;

REVOKE ALL ON FUNCTION kombify_ctx.res_allow() FROM PUBLIC;
REVOKE ALL ON FUNCTION kombify_ctx.res_allows(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION kombify_ctx.res_allow() TO PUBLIC;
GRANT EXECUTE ON FUNCTION kombify_ctx.res_allows(text) TO PUBLIC;
