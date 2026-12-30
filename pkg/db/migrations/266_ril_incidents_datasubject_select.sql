-- 266_ril_incidents_datasubject_select.sql
--
-- Account erasure counts the rows of every table with a tenant_id column and
-- stops at one it cannot read. Migration 265 left its table out, so the tenant
-- of a person who was alone in it could not be erased.
SET LOCAL lock_timeout = '5s';

GRANT SELECT ON TABLE public.ril_incidents TO homelab_datasubject_definer;
