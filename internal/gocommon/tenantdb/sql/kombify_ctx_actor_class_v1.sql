CREATE OR REPLACE FUNCTION kombify_ctx.actor_class()
RETURNS text
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
DECLARE
  token text := current_setting('kombify.ctx_token', true);
  claims jsonb;
  actor_class text;
BEGIN
  IF (kombify_ctx.verified_context()).subject IS NULL THEN RETURN NULL; END IF;
  IF token LIKE 'local1.%' THEN
    IF to_regprocedure('kombify_ctx.local_claims()') IS NULL THEN RETURN NULL; END IF;
    EXECUTE 'SELECT kombify_ctx.local_claims()->>''credential_class''' INTO actor_class;
    RETURN CASE actor_class
      WHEN 'owner' THEN 'human'
      WHEN 'readonly' THEN 'human'
      WHEN 'mcp' THEN 'delegated'
      WHEN 'background' THEN 'automation'
      ELSE NULL END;
  END IF;
  IF split_part(token, '.', 1) <> 'v1' THEN RETURN NULL; END IF;
  claims := convert_from(kombify_ctx.b64url_decode(split_part(token, '.', 3)), 'UTF8')::jsonb;
  IF jsonb_typeof(claims->'actor_class') IS DISTINCT FROM 'string' THEN RETURN NULL; END IF;
  actor_class := claims->>'actor_class';
  IF actor_class NOT IN ('human', 'delegated', 'machine', 'automation') THEN RETURN NULL; END IF;
  IF claims ? 'act' AND actor_class = 'human' THEN RETURN NULL; END IF;
  RETURN actor_class;
EXCEPTION WHEN others THEN RETURN NULL;
END $$;

REVOKE ALL ON FUNCTION kombify_ctx.actor_class() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION kombify_ctx.actor_class() TO PUBLIC;
