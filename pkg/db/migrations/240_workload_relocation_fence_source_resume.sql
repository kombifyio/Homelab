-- source_resume_required joins the fence (homelab/docs/APPLICATION-MOVE-UNWIND.md,
-- sections 3.1, 9 and 16): the owner can now unwind such a move, so its two
-- servers stay held until the unwind ends it. The backup worker's conflict
-- projection fences every state of FENCE_STATES. Only the function changes:
-- CREATE OR REPLACE keeps its owner and the backup worker's EXECUTE grant,
-- and the body differs from migration 238 only in the fenced outcome states.
-- public.jobs is named only inside the function body, so the forward runner
-- prelocks no table; previous revisions read the function as before.
SET LOCAL lock_timeout = '5s';
SET LOCAL statement_timeout = '2min';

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
                'source_resume_required','destination_activated_unconfirmed')))) > 500 THEN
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
                'source_resume_required','destination_activated_unconfirmed')));
END $$;
REVOKE ALL ON FUNCTION public.techstack_backup_execution_conflicts(text, text) FROM PUBLIC;
