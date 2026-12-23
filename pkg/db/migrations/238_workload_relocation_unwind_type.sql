-- Admit the workload relocation unwind job type and fence the outcome state
-- destination_activated_unconfirmed (homelab/docs/APPLICATION-MOVE-UNWIND.md,
-- sections 3.1 and 9). Nothing creates the type and no running revision
-- writes that state yet; previous revisions keep every admitted job type.
-- source_resume_required, which running revisions already write after an
-- in-run abort, stays unfenced: it joins the fence with the owner's unwind
-- action, so a paused source never fences both servers with no way out.
-- Only public.jobs is named: the job type check and the backup worker's
-- conflict projection. CREATE OR REPLACE keeps the function's owner and its
-- EXECUTE grant to the backup worker; the body differs from migration 206
-- only in the fenced outcome states.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

ALTER TABLE jobs DROP CONSTRAINT IF EXISTS jobs_type_check;
ALTER TABLE jobs ADD CONSTRAINT jobs_type_check CHECK (type IN (
    'provision', 'destroy', 'update', 'restart', 'deploy', 'drift_check',
    'drift_resolve', 'stackkit_lifecycle', 'remote_enrollment', 'backup',
    'workload_relocation', 'support_ionos_memory_replacement', 'agent-terminal.ssh',
    'workload_relocation_unwind'
));

CREATE OR REPLACE FUNCTION public.techstack_backup_execution_conflicts(p_tenant text, p_job text)
RETURNS TABLE(id text, stack_id text, type text, targets_json jsonb)
LANGUAGE plpgsql STABLE SECURITY DEFINER
SET search_path = pg_catalog, public, pg_temp AS $$
BEGIN
    IF session_user NOT IN ('techstack_backup_worker', 'homelab_backup_worker')
        OR p_tenant IS NULL OR p_tenant = ''
        OR p_tenant IS DISTINCT FROM current_setting('app.tenant_id',true)
        OR p_job IS NULL OR p_job = '' THEN
        RAISE EXCEPTION 'backup conflict projection requires its exact worker and tenant' USING ERRCODE='42501';
    END IF;
    IF (SELECT count(*) FROM public.jobs j WHERE j.tenant_id=p_tenant AND j.id<>p_job
        AND (j.state='running' OR (j.type='workload_relocation' AND j.result_json->'workload_relocation'->>'state'
            IN ('transferring','destination_verification_required','transfer_receipt_incomplete',
                'destination_activated_unconfirmed')))) > 500 THEN
        RAISE EXCEPTION 'backup conflict projection exceeds its bounded execution set' USING ERRCODE='54000';
    END IF;
    RETURN QUERY SELECT j.id,COALESCE(j.stack_id,''),j.type,
        jsonb_build_object('agent_id',j.payload_json->'agent_id',
            'execution_targets',CASE WHEN jsonb_typeof(j.payload_json->'execution_targets')='array' THEN
                (SELECT jsonb_agg(jsonb_build_object('stack_id',target->'stack_id','agent_id',target->'agent_id'))
                    FROM jsonb_array_elements(j.payload_json->'execution_targets') target) ELSE NULL END,
            'workload_relocation',jsonb_build_object(
                'source',jsonb_build_object('stack_id',j.payload_json#>'{workload_relocation,source,stack_id}',
                    'agent_id',j.payload_json#>'{workload_relocation,source,agent_id}'),
                'destination',jsonb_build_object('stack_id',j.payload_json#>'{workload_relocation,destination,stack_id}',
                    'agent_id',j.payload_json#>'{workload_relocation,destination,agent_id}')))
        FROM public.jobs j WHERE j.tenant_id=p_tenant AND j.id<>p_job
        AND (j.state='running' OR (j.type='workload_relocation' AND j.result_json->'workload_relocation'->>'state'
            IN ('transferring','destination_verification_required','transfer_receipt_incomplete',
                'destination_activated_unconfirmed')));
END $$;
REVOKE ALL ON FUNCTION public.techstack_backup_execution_conflicts(text, text) FROM PUBLIC;
