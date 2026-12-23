-- An operation that a teardown overtook no longer holds an erasure back.
--
-- A start or stop that is still converging when the owner decommissions the
-- server stays 'pending' in the operation ledger for good: the lease fence and
-- the receipt and claim triggers refuse every further step, and the reconciler
-- no longer lists it (PostgresLedger.ListRunnableOperations). Migration 245
-- counted it as open work, so the erasure of that person never finished.
--
-- The rule here is the ledger's own: an operation other than provision or
-- decommission is over once the server of its lease is decommissioned. Every
-- other check stays, among them the proof that each provider resource is gone
-- and the refusal while somebody holds a claim on an operation.
--
-- What still blocks now names the kind of operation, so the log shows it.
--
-- Only the function body changes. Owner and grants stay, no table is locked.
SET LOCAL lock_timeout = '5s';
SET LOCAL search_path = pg_catalog, public;

DO $superseded_operation$
DECLARE
    definition text := pg_catalog.pg_get_functiondef('public.homelab_datasubject_provider_erase(text,text,boolean)'::regprocedure);
    part text[];
    parts constant text[] := ARRAY[
        [$old$        SELECT pg_catalog.count(*) INTO n FROM public.provider_operations o
         WHERE o.tenant_id = scoped AND o.operation_id = ANY(operations)
$old$,
         $new$        -- A teardown ends every other operation of its lease: once the server is
        -- decommissioned such an operation can never take another step.
        FOR outcome, row_count IN
        SELECT 'blocked:operation_in_flight_' || o.operation, pg_catalog.count(*) FROM public.provider_operations o
         WHERE o.tenant_id = scoped AND o.operation_id = ANY(operations)
           AND NOT (o.operation NOT IN ('provision', 'decommission')
                AND o.operation_id = ANY(locked_operations)
                AND EXISTS (
                    SELECT 1 FROM public.techstack_vm_leases l
                    JOIN public.servers s ON s.tenant_id = l.tenant_id AND s.id = l.server_id
                    WHERE l.tenant_id = scoped AND l.id = o.lease_id
                      AND (s.lifecycle_state = 'decommissioned' OR s.decommissioned_at IS NOT NULL)))
$new$],
        [$old$                      AND f.head_sequence = o.head_sequence AND f.head_receipt_digest = o.head_receipt_digest)));
        IF n > 0 THEN
            blocked := true;
            table_name := 'provider_operations'; row_count := n; outcome := 'blocked:operation_in_flight'; RETURN NEXT;
        END IF;
$old$,
         $new$                      AND f.head_sequence = o.head_sequence AND f.head_receipt_digest = o.head_receipt_digest)))
         GROUP BY o.operation ORDER BY o.operation
        LOOP
            blocked := true;
            table_name := 'provider_operations'; RETURN NEXT;
        END LOOP;
$new$]
    ];
BEGIN
    FOREACH part SLICE 1 IN ARRAY parts LOOP
        IF length(definition) - length(replace(definition, part[1], '')) IS DISTINCT FROM length(part[1]) THEN
            RAISE EXCEPTION 'datasubject provider erase is not at the expected version: %', part[1] USING ERRCODE = '55000';
        END IF;
        definition := replace(definition, part[1], part[2]);
    END LOOP;
    EXECUTE definition;
END $superseded_operation$;
