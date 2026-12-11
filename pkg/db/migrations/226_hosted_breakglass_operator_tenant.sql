-- The operator scope holds only break-glass custody, never a customer tenant
-- anchor or membership. Move only the already-claimed SaaS singleton; a local
-- installation and an unclaimed bootstrap credential remain untouched.
-- These temporary policies admit only this migration role, in this transaction.
CREATE POLICY breakglass_operator_cutover ON breakglass_admin
    TO CURRENT_USER USING (true) WITH CHECK (true);
CREATE POLICY breakglass_operator_tenant_lookup ON techstack_tenants
    TO CURRENT_USER USING (true);

UPDATE breakglass_admin AS admin
SET tenant_id = 'ops:break-glass', user_id = NULL,
    metadata_json = admin.metadata_json - 'show_password' - 'show_until',
    updated_at = now()
WHERE admin.id = 'breakglassroot0'
  AND admin.tenant_id <> 'ops:break-glass'
  AND admin.metadata_json ->> 'claimed' = 'true'
  AND EXISTS (
      SELECT 1 FROM techstack_tenants AS tenant
      WHERE tenant.id = admin.tenant_id AND tenant.kind = 'saas'
  );

DROP POLICY breakglass_operator_tenant_lookup ON techstack_tenants;
DROP POLICY breakglass_operator_cutover ON breakglass_admin;
