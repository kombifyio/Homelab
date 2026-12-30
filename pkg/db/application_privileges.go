package db

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

type PrivilegeQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type ApplicationPolicy struct {
	Tables        map[int64]map[string]bool
	TableNames    map[int64]string
	Sequences     map[int64]string
	Functions     map[int64]string
	ContextSchema bool
}

// Principal names are explicit purpose inputs, never a legacy DSN alias.
type ApplicationPrincipal struct {
	Role, AuthorityOwner string
	// IssuerKeyCustody adds the installation's Advanced signing key to the
	// login. A self-hosted installation serves through one login, and without
	// the key every rollout is refused. Hosted principals never hold it: their
	// signing key belongs to a login of its own.
	IssuerKeyCustody bool
}

// hosted reports a login of the hosted product. A self-hosted installation
// chooses its own login name.
func (p ApplicationPrincipal) hosted() bool {
	return p.Role == HostedApplicationRole || p.Role == RuntimeSystemRole || p.Role == BackupWorkerRole
}

func (p ApplicationPrincipal) validate() error {
	if strings.TrimSpace(p.Role) == "" || strings.TrimSpace(p.AuthorityOwner) == "" || p.Role == p.AuthorityOwner {
		return fmt.Errorf("distinct explicit application and authority principals required")
	}
	if p.IssuerKeyCustody && p.hosted() {
		return fmt.Errorf("a hosted login never holds the Advanced signing key")
	}
	return nil
}

// The invoker capacity trigger calls this pure digest while the application
// inserts a reservation (migration 055). It needs EXECUTE, never owner authority.
const applicationCapacityPolicyDigest = "managed_runtime_capacity_policy_digest(text,text,text,text,text,integer,text)"

// Migration 234 reads claims as the caller. Unlike the pure capacity digest,
// the predicate is a stable, null-aware boolean read with a fixed table path.
const applicationReleaseHold = "app_update_release_held(text,text,text,text,text,text)"

// Migrations 242 and 245. The runtime erasure login is the only caller. They
// are not application capabilities: techstack_application must not hold EXECUTE.
// The two routines of 242 are owned by homelab_datasubject_definer. The provider
// erase of 245 is owned by the migration role, which owns the provider tables.
const (
	DatasubjectDefinerRole   = "homelab_datasubject_definer"
	runtimeCoverageInventory = "homelab_datasubject_coverage_inventory(text,text)"
	runtimeAccountErase      = "homelab_datasubject_account_erase(text,text,boolean)"
	runtimeProviderErase     = "homelab_datasubject_provider_erase(text,text,boolean)"
)

var definerErasureFunctions = []string{runtimeCoverageInventory, runtimeAccountErase}

var runtimeErasureFunctions = append(slices.Clone(definerErasureFunctions), runtimeProviderErase)

var applicationCapabilityFunctions = []string{
	applicationReleaseHold,
	"techstack_list_due_ril_leases()",
	"techstack_list_due_ril_queue_proofs()",
	applicationCapacityPolicyDigest,
	"techstack_household_inventory_owner(text,text)", "techstack_household_inventory_server(text,text,text)",
	"techstack_lookup_subject_directory(text)", "techstack_forget_subject_directory(text,text)",
	"techstack_list_job_execution_reclaim_tenants(text,timestamp with time zone,integer)", "techstack_compact_job_execution_reclaim_tenant(text)",
	"techstack_list_pending_job_tenants(text,integer)", "techstack_compact_pending_job_tenant(text)",
	"techstack_list_drift_schedule_tenants(text,integer)", "techstack_compact_drift_schedule_tenant(text)",
	"techstack_list_ril_workflow_tenants(text,integer)", "provider_control_runtime_authority()", "provider_incident_list_tenant_ids()",
	// The tenant directory of the stacks table itself and digest-only archive
	// verification (migration 207). The disk-custody import learns which
	// tenants exist to map a stack directory on the disk to the tenant that
	// owns it, and verifies archived rows without reading content bytes.
	"techstack_list_stack_tenant_ids(text,integer)",
	"techstack_control_plane_disk_archive_digest(text,text)",
	"techstack_list_due_guard_reach(timestamp with time zone,text,text,integer)", "techstack_find_guard_reach_by_connect(text,text)",
	"techstack_list_due_backup_schedules(timestamp with time zone,text,text,integer)", "techstack_list_due_backup_wipes(timestamp with time zone,text,text,integer)",
	// The cross-tenant handoff key lookup (migration 170), called only after a
	// pairing proved possession of the key.
	"techstack_find_guard_key_custody(text,text)",
}

// These are the only callable functions in the canonical Common schema.
// Internal MAC/decode helpers and keys are not application capabilities.
var applicationContextFunctions = []string{
	"kombify_ctx.verified_context()", "kombify_ctx.subject()", "kombify_ctx.org_id()",
	"kombify_ctx.scopes()", "kombify_ctx.has_scope(text)",
}

// This is the single application capability selection used both by installation
// and effective runtime verification. Unlisted schemas, objects and privileges
// remain denied; an ACL left over from an earlier run is not an authority.
func LoadApplicationPolicy(ctx context.Context, q PrivilegeQuerier, requireFunctions bool) (ApplicationPolicy, error) {
	return loadApplicationPolicy(ctx, q, requireFunctions)
}

// appendIssuerKeyCustody lets a self-hosted login create the installation's
// signing key once and read it. The key row can be neither changed nor removed.
func appendIssuerKeyCustody(ctx context.Context, q PrivilegeQuerier, p ApplicationPolicy, required bool) (ApplicationPolicy, error) {
	var oid sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT to_regclass('public.advanced_issuer_keys')::oid::bigint`).Scan(&oid); err != nil {
		return p, err
	}
	if !oid.Valid {
		if required {
			return p, fmt.Errorf("assigned application authority is absent: advanced_issuer_keys")
		}
		return p, nil
	}
	p.Tables[oid.Int64] = map[string]bool{"SELECT": true, "INSERT": true}
	p.TableNames[oid.Int64] = "advanced_issuer_keys"
	return p, nil
}

// appendHomeAssistantJournal lets a self-hosted login keep the receipts and
// recovery keys of Home Assistant operations (migration 108). Only a self-hosted
// installation operates a Home Assistant. The tables have no row security, so a
// hosted login, which serves many tenants, never holds them. Neither can be
// removed, a key cannot be changed either.
func appendHomeAssistantJournal(ctx context.Context, q PrivilegeQuerier, p ApplicationPolicy, required bool) (ApplicationPolicy, error) {
	for name, privileges := range map[string]map[string]bool{
		"home_assistant_operations":    {"SELECT": true, "INSERT": true, "UPDATE": true},
		"home_assistant_recovery_keys": {"SELECT": true, "INSERT": true},
	} {
		var oid sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT to_regclass($1)::oid::bigint`, "public."+name).Scan(&oid); err != nil {
			return p, err
		}
		if !oid.Valid {
			if required {
				return p, fmt.Errorf("assigned application authority is absent: %s", name)
			}
			continue
		}
		p.Tables[oid.Int64] = privileges
		p.TableNames[oid.Int64] = name
	}
	return p, nil
}

func loadApplicationPolicy(ctx context.Context, q PrivilegeQuerier, requireFunctions bool) (ApplicationPolicy, error) {
	p := ApplicationPolicy{Tables: map[int64]map[string]bool{}, TableNames: map[int64]string{}, Sequences: map[int64]string{}, Functions: map[int64]string{}}
	rows, err := q.QueryContext(ctx, `SELECT c.oid::bigint,c.relname,c.relrowsecurity AND c.relforcerowsecurity,
	 EXISTS(SELECT 1 FROM pg_attribute a WHERE a.attrelid=c.oid AND a.attname='tenant_id' AND a.attnum>0 AND NOT a.attisdropped)
	 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname='public' AND c.relkind IN ('r','p')`)
	if err != nil {
		return p, err
	}
	provider := map[string]string{}
	for _, capability := range ProviderRuntimeTableGrants {
		provider[capability.Table] = capability.Privileges
	}
	// Non-RLS loop tables from migration 161. The same privileges are the exact
	// capability: preparation must not treat that grant as excess, and a role
	// created after the migration still receives them here. Registry directory
	// inserts stay on the SECURITY DEFINER triggers.
	global := map[string]string{
		"app_update_policy_claims":             "SELECT,INSERT,UPDATE",
		"app_update_tenant_breakers":           "SELECT,INSERT,UPDATE",
		"operator_self_disclosure_schema_mode": "SELECT",
		"app_releases_feed_watermarks":         "SELECT,INSERT,UPDATE",
		"managed_app_slot_reservations":        "SELECT,INSERT,UPDATE",
		"managed_runtime_support_replacements": "SELECT",
		"stack_backup_replacement_handoffs":    "SELECT,INSERT,UPDATE",
		"ionos_pool_generations":               "SELECT,INSERT,UPDATE", "ionos_pool_commands": "SELECT,INSERT,UPDATE", "ionos_pool_capacity": "SELECT",
		"fly_machine_generations": "SELECT,INSERT,UPDATE", "fly_machine_commands": "SELECT,INSERT,UPDATE",
		"schema_migrations": "SELECT", "techstack_users": "SELECT,INSERT,UPDATE", "techstack_tenants": "SELECT,INSERT,UPDATE",
		"identity_providers": "SELECT", "feature_rollouts": "SELECT", "provider_catalog_versions": "SELECT",
		"provider_catalog_profiles": "SELECT", "guard_reach_cursors": "SELECT,INSERT,UPDATE",
		"techstack_notification_outbox": "SELECT,INSERT,UPDATE", "ril_signal_delivery_tenants": "SELECT,INSERT,UPDATE,DELETE",
		"server_maintenance_tenants": "SELECT,INSERT,UPDATE,DELETE", "guard_drive_health_tenants": "SELECT,INSERT,UPDATE",
		"server_registry_sweep_tenants": "SELECT,UPDATE,DELETE", "server_registry_outbox_prune_tenants": "SELECT,UPDATE,DELETE",
		// Migrations 174, 207 and 209: pins are added and read; archive rows
		// are INSERT-only, verified through the bounded digest routine.
		"runtime_host_key_pins": "SELECT,INSERT", "control_plane_disk_archive": "INSERT",
		// Migration 176: a pin retires only through the provider-absence
		// trigger; the runtime reads the record to drop a retired file pin.
		"runtime_host_key_pin_retirements": "SELECT",
		// Migration 129: the native Windows login. The attempt rows exist
		// before anyone is signed in, so they have no tenant and no row
		// security; the handlers insert, answer and consume one attempt and
		// delete expired ones. Without this entry the application role has no
		// privilege on the table and POST /api/v2/auth/native/start answers 503.
		"native_login_handoffs": "SELECT,INSERT,UPDATE,DELETE",
		// Migration 237: the pre-identity replay ledger has no tenant.
		"homelab_edge_nonces": "SELECT,INSERT,UPDATE (expires_at),DELETE",
		// Migration 224: Journey D's correlated server read. The rows hold only
		// opaque references and the product step receipt, so they carry no row
		// security; the application role binds, snapshots, reads and prunes them.
		"journey_d_observations": "SELECT,INSERT,UPDATE,DELETE",
		// Migration 225: Journey D's fresh-tenant Guard admission. Same shape and
		// same reason: opaque references and closed admission facts, no row
		// security, written inside the person's own tenant transaction.
		"journey_d_guard_admissions": "SELECT,INSERT,UPDATE,DELETE",
	}
	for rows.Next() {
		var oid int64
		var name string
		var rls, tenant bool
		if err := rows.Scan(&oid, &name, &rls, &tenant); err != nil {
			rows.Close()
			return p, err
		}
		privileges := global[name]
		if privileges == "" && rls && tenant {
			if strings.HasPrefix(name, "provider_") {
				privileges = provider[name]
			} else {
				privileges = "SELECT,INSERT,UPDATE,DELETE"
			}
		}
		if privileges == "" {
			continue
		}
		allowed := map[string]bool{}
		for _, privilege := range strings.Split(privileges, ",") {
			allowed[privilege] = true
		}
		p.Tables[oid] = allowed
		p.TableNames[oid] = name
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return p, err
	}
	rows.Close()
	// The owned sequences of every insertable table in one round trip: release
	// preparation loads this policy several times across the fixed database
	// egress (about 180 ms per round trip), once per table cost minutes.
	var insertOIDs []int64
	var insertNames []string
	for oid, privileges := range p.Tables {
		if privileges["INSERT"] {
			insertOIDs = append(insertOIDs, oid)
			insertNames = append(insertNames, p.TableNames[oid])
		}
	}
	if len(insertOIDs) > 0 {
		sequences, err := q.QueryContext(ctx, `SELECT DISTINCT s.oid::bigint,s.relname
		 FROM unnest($1::bigint[],$2::text[]) AS t(oid,name)
		 JOIN pg_attribute a ON a.attrelid=t.oid AND a.attnum>0 AND NOT a.attisdropped
		 CROSS JOIN LATERAL (SELECT to_regclass(pg_get_serial_sequence(format('public.%I',t.name),a.attname)) AS oid) owned
		 JOIN pg_class s ON s.oid=owned.oid`, insertOIDs, insertNames)
		if err != nil {
			return p, err
		}
		for sequences.Next() {
			var sequenceOID int64
			var name string
			if err := sequences.Scan(&sequenceOID, &name); err != nil {
				sequences.Close()
				return p, err
			}
			p.Sequences[sequenceOID] = name
		}
		if err := sequences.Err(); err != nil {
			sequences.Close()
			return p, err
		}
		sequences.Close()
	}
	for _, signature := range applicationCapabilityFunctions {
		var oid sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT to_regprocedure($1)::oid::bigint`, "public."+signature).Scan(&oid); err != nil {
			return p, err
		}
		if !oid.Valid {
			if requireFunctions {
				return p, fmt.Errorf("assigned application authority is absent: %s", signature)
			}
			continue
		}
		p.Functions[oid.Int64] = signature
	}
	var contextSchema sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT to_regnamespace('kombify_ctx')::oid::bigint`).Scan(&contextSchema); err != nil {
		return p, err
	}
	if !contextSchema.Valid {
		if requireFunctions {
			return p, fmt.Errorf("assigned Common context schema is absent")
		}
		return p, nil
	}
	p.ContextSchema = true
	var roleClass sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT to_regclass('kombify_ctx.role_class')::oid::bigint`).Scan(&roleClass); err != nil {
		return p, err
	}
	if !roleClass.Valid {
		return p, fmt.Errorf("assigned Common role classification is absent")
	}
	p.Tables[roleClass.Int64] = map[string]bool{"SELECT": true}
	p.TableNames[roleClass.Int64] = "kombify_ctx.role_class"
	for _, signature := range applicationContextFunctions {
		var oid sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT to_regprocedure($1)::oid::bigint`, signature).Scan(&oid); err != nil {
			return p, err
		}
		if !oid.Valid {
			return p, fmt.Errorf("assigned Common verifier is absent: %s", signature)
		}
		p.Functions[oid.Int64] = signature
	}
	return p, nil
}

// Runtime erasure reads account tables and household bindings the application
// login must not enumerate, and deletes provider rows it must not delete itself.
// The functions are added only for that principal, and only once migrations 242
// and 245 have created them.
func appendRuntimeErasureCapabilities(ctx context.Context, q PrivilegeQuerier, p ApplicationPolicy, required bool) (ApplicationPolicy, error) {
	for _, signature := range runtimeErasureFunctions {
		var oid sql.NullInt64
		if err := q.QueryRowContext(ctx, `SELECT to_regprocedure($1)::oid::bigint`, "public."+signature).Scan(&oid); err != nil {
			return p, err
		}
		if !oid.Valid {
			if required {
				return p, fmt.Errorf("assigned application authority is absent: %s", signature)
			}
			continue
		}
		p.Functions[oid.Int64] = signature
	}
	if err := verifyDatasubjectDefinerPrivileges(ctx, q); err != nil {
		return p, err
	}
	return p, nil
}

// homelab_datasubject_definer owns the two erasure routines. It cannot log in,
// bypass row security, or delete household, provider or evidence rows.
func verifyDatasubjectDefinerPrivileges(ctx context.Context, q PrivilegeQuerier) error {
	var present bool
	if err := q.QueryRowContext(ctx, `SELECT to_regprocedure('public.homelab_datasubject_coverage_inventory(text,text)') IS NOT NULL
		AND to_regprocedure('public.homelab_datasubject_account_erase(text,text,boolean)') IS NOT NULL`).Scan(&present); err != nil {
		return err
	}
	if !present {
		return nil
	}
	var safe bool
	err := q.QueryRowContext(ctx, `SELECT NOT r.rolcanlogin AND NOT r.rolinherit AND NOT r.rolsuper
	 AND NOT r.rolbypassrls AND NOT r.rolreplication AND NOT r.rolcreatedb AND NOT r.rolcreaterole
	 AND NOT EXISTS (
	   SELECT 1 FROM pg_class c
	   JOIN pg_namespace n ON n.oid = c.relnamespace
	   WHERE n.nspname = 'public'
	     AND c.relname IN (
	       'household_projection_bindings', 'servers', 'techstack_vm_leases',
	       'managed_runtime_support_replacements', 'managed_runtime_capacity_reservations',
	       'managed_runtime_server_slots', 'provider_stale_capacity_recovery_candidates',
	       'homelab_identity_mutation_receipts')
	     AND has_table_privilege(r.oid, c.oid, 'DELETE'))
	 AND NOT EXISTS (
	   SELECT 1 FROM pg_auth_members m
	   WHERE m.roleid = r.oid AND (m.inherit_option OR m.set_option))
	 AND NOT EXISTS (
	   SELECT 1 FROM pg_auth_members m WHERE m.member = r.oid)
	 AND (SELECT count(*) FROM pg_proc f
	      JOIN pg_namespace n ON n.oid = f.pronamespace
	      WHERE n.nspname = 'public'
	        AND f.proname IN ('homelab_datasubject_coverage_inventory', 'homelab_datasubject_account_erase')
	        AND f.proowner = r.oid) = 2
	 FROM pg_roles r WHERE r.rolname = $1`, DatasubjectDefinerRole).Scan(&safe)
	if err != nil || !safe {
		return fmt.Errorf("homelab_datasubject_definer is absent, can log in, bypasses RLS, can be assumed, or holds DELETE on provider, household or evidence tables")
	}
	return nil
}

// VerifyApplicationPrivileges inspects effective privileges, including PUBLIC,
// column ACLs and grant options, across every application schema.
func VerifyApplicationPrivileges(ctx context.Context, q PrivilegeQuerier, principal ApplicationPrincipal, requireCapabilities bool) error {
	return verifyApplicationPrivileges(ctx, q, principal, requireCapabilities)
}

func verifyApplicationPrivileges(ctx context.Context, q PrivilegeQuerier, principal ApplicationPrincipal, requireCapabilities bool) error {
	if err := principal.validate(); err != nil {
		return err
	}
	if err := VerifyApplicationPrincipalPosture(ctx, q, principal); err != nil {
		return err
	}
	p, err := loadPrincipalPolicy(ctx, q, principal, requireCapabilities)
	if err != nil {
		return err
	}
	var unsafe bool
	if err := q.QueryRowContext(ctx, `SELECT has_database_privilege($1,current_database(),'CREATE') OR has_database_privilege($1,current_database(),'TEMP')
	 OR has_database_privilege($1,current_database(),'CONNECT WITH GRANT OPTION')
	 OR EXISTS(SELECT 1 FROM pg_namespace n WHERE n.nspname<>'information_schema' AND n.nspname NOT LIKE 'pg_%'
	 AND (has_schema_privilege($1,n.oid,'CREATE') OR has_schema_privilege($1,n.oid,'USAGE WITH GRANT OPTION')
	 OR (n.nspname<>'public' AND NOT ($2 AND n.nspname='kombify_ctx')
	 AND has_schema_privilege($1,n.oid,'USAGE'))))`, principal.Role, p.ContextSchema).Scan(&unsafe); err != nil {
		return err
	}
	if !unsafe {
		unsafe, err = applicationHasOtherDatabaseAuthority(ctx, q, principal.Role)
		if err != nil {
			return err
		}
	}
	if unsafe {
		return fmt.Errorf("managed test app has excess database/schema authority")
	}
	if p.ContextSchema {
		if err := verifyApplicationContextSchema(ctx, q, principal, requireCapabilities); err != nil {
			return err
		}
	}
	if requireCapabilities {
		var connected bool
		if err := q.QueryRowContext(ctx, `SELECT has_database_privilege($1,current_database(),'CONNECT') AND has_schema_privilege($1,'public','USAGE')`, principal.Role).Scan(&connected); err != nil {
			return err
		}
		if !connected {
			return fmt.Errorf("managed test app lacks assigned database/schema access")
		}
	}
	// MAINTAIN was introduced in PostgreSQL17. The native product ships16;
	// asking16 about an unknown privilege makes a safe principal unverifiable.
	tableRows, err := q.QueryContext(ctx, `SELECT c.oid::bigint,format('%I.%I',n.nspname,c.relname),v.privilege,has_table_privilege($1,c.oid,v.privilege),has_table_privilege($1,c.oid,v.privilege||' WITH GRANT OPTION')
	 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace CROSS JOIN
	 (SELECT privilege FROM (VALUES('SELECT'),('INSERT'),('UPDATE'),('DELETE'),('TRUNCATE'),('REFERENCES'),('TRIGGER')) base(privilege)
	 UNION ALL SELECT 'MAINTAIN' WHERE current_setting('server_version_num')::integer>=170000) v
	 WHERE n.nspname<>'information_schema' AND n.nspname NOT LIKE 'pg_%' AND c.relkind IN ('r','p','v','m','f')`, principal.Role)
	if err != nil {
		return err
	}
	for tableRows.Next() {
		var oid int64
		var name, privilege string
		var actual, grant bool
		if err := tableRows.Scan(&oid, &name, &privilege, &actual, &grant); err != nil {
			tableRows.Close()
			return err
		}
		expected := p.Tables[oid][privilege]
		if grant || (actual && !expected) || (requireCapabilities && expected && !actual) {
			tableRows.Close()
			return fmt.Errorf("managed test app table authority differs from its exact capability: %s %s %s", name, privilege, authorityDifference(grant, actual, expected))
		}
	}
	if err := tableRows.Err(); err != nil {
		tableRows.Close()
		return err
	}
	tableRows.Close()
	columnRows, err := q.QueryContext(ctx, `SELECT c.oid::bigint,format('%I.%I.%I',n.nspname,c.relname,a.attname),v.privilege,has_column_privilege($1,c.oid,a.attnum,v.privilege),has_column_privilege($1,c.oid,a.attnum,v.privilege||' WITH GRANT OPTION')
	 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
	 CROSS JOIN (VALUES('SELECT'),('INSERT'),('UPDATE'),('REFERENCES')) v(privilege)
	 WHERE n.nspname<>'information_schema' AND n.nspname NOT LIKE 'pg_%' AND c.relkind IN ('r','p','v','m','f')`, principal.Role)
	if err != nil {
		return err
	}
	for columnRows.Next() {
		var oid int64
		var name, privilege string
		var actual, grant bool
		if err := columnRows.Scan(&oid, &name, &privilege, &actual, &grant); err != nil {
			columnRows.Close()
			return err
		}
		expected := p.Tables[oid][privilege]
		if privilege == "UPDATE" && name == "public.homelab_edge_nonces.expires_at" {
			expected = p.Tables[oid]["UPDATE (expires_at)"]
		}
		if grant || (actual && !expected) || (requireCapabilities && expected && !actual) {
			columnRows.Close()
			return fmt.Errorf("managed test app column authority differs from its exact capability: %s %s %s", name, privilege, authorityDifference(grant, actual, expected))
		}
	}
	if err := columnRows.Err(); err != nil {
		columnRows.Close()
		return err
	}
	columnRows.Close()
	sequenceRows, err := q.QueryContext(ctx, `SELECT c.oid::bigint,format('%I.%I',n.nspname,c.relname),v.privilege,has_sequence_privilege($1,c.oid,v.privilege),has_sequence_privilege($1,c.oid,v.privilege||' WITH GRANT OPTION')
	 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace CROSS JOIN (VALUES('USAGE'),('SELECT'),('UPDATE')) v(privilege)
	 WHERE n.nspname<>'information_schema' AND n.nspname NOT LIKE 'pg_%' AND c.relkind='S'`, principal.Role)
	if err != nil {
		return err
	}
	for sequenceRows.Next() {
		var oid int64
		var name, privilege string
		var actual, grant bool
		if err := sequenceRows.Scan(&oid, &name, &privilege, &actual, &grant); err != nil {
			sequenceRows.Close()
			return err
		}
		_, allowed := p.Sequences[oid]
		expected := allowed && privilege == "USAGE"
		if grant || (actual && !expected) || (requireCapabilities && expected && !actual) {
			sequenceRows.Close()
			return fmt.Errorf("managed test app sequence authority differs from its exact capability: %s %s %s", name, privilege, authorityDifference(grant, actual, expected))
		}
	}
	if err := sequenceRows.Err(); err != nil {
		sequenceRows.Close()
		return err
	}
	sequenceRows.Close()
	functionRows, err := q.QueryContext(ctx, `SELECT f.oid::bigint,f.oid::regprocedure::text,has_function_privilege($1,f.oid,'EXECUTE'),has_function_privilege($1,f.oid,'EXECUTE WITH GRANT OPTION')
	 FROM pg_proc f JOIN pg_namespace n ON n.oid=f.pronamespace WHERE n.nspname<>'information_schema' AND n.nspname NOT LIKE 'pg_%'`, principal.Role)
	if err != nil {
		return err
	}
	for functionRows.Next() {
		var oid int64
		var name string
		var actual, grant bool
		if err := functionRows.Scan(&oid, &name, &actual, &grant); err != nil {
			functionRows.Close()
			return err
		}
		_, expected := p.Functions[oid]
		if grant || (actual && !expected) || (requireCapabilities && expected && !actual) {
			functionRows.Close()
			return fmt.Errorf("managed test app routine authority differs from its exact capability: %s EXECUTE %s", name, authorityDifference(grant, actual, expected))
		}
	}
	if err := functionRows.Err(); err != nil {
		functionRows.Close()
		return err
	}
	functionRows.Close()
	for oid, signature := range p.Functions {
		if strings.HasPrefix(signature, "kombify_ctx.") {
			if err := verifyApplicationContextFunction(ctx, q, principal, oid, signature); err != nil {
				return err
			}
			continue
		}
		var safe bool
		// Migration authority may provision roles; it never becomes an app login.
		// Definers remain exact, non-super/non-bypass, with fixed search path.
		hold := signature == applicationReleaseHold
		definer := signature != applicationCapacityPolicyDigest && !hold
		searchPath := "search_path=pg_catalog,public,pg_temp"
		ownerName := principal.AuthorityOwner
		definerRole := false
		if signature == applicationCapacityPolicyDigest {
			searchPath = "search_path=pg_catalog"
		}
		if slices.Contains(definerErasureFunctions, signature) {
			ownerName = DatasubjectDefinerRole
			definerRole = true
		}
		if err := q.QueryRowContext(ctx, `SELECT f.prosecdef=$3 AND owner.rolname=$2
		 AND NOT(owner.rolsuper OR owner.rolbypassrls OR owner.rolreplication)
		 AND (NOT $6 OR (NOT owner.rolcanlogin AND NOT owner.rolinherit))
		 AND EXISTS(SELECT 1 FROM unnest(f.proconfig) configuration
		 WHERE replace(configuration,' ','')=$4)
		 AND ($3 OR ((
          ($5 AND f.provolatile='s' AND NOT f.proisstrict AND f.prorettype='boolean'::regtype)
          OR (NOT $5 AND f.provolatile='i' AND f.proisstrict AND f.prorettype='text'::regtype))
		 AND f.prolang=(SELECT oid FROM pg_language WHERE lanname='sql')
		 AND NOT EXISTS(SELECT 1 FROM aclexplode(COALESCE(f.proacl,acldefault('f',f.proowner))) acl
		 WHERE acl.grantee=0 AND acl.privilege_type='EXECUTE')))
		 FROM pg_proc f JOIN pg_roles owner ON owner.oid=f.proowner WHERE f.oid=$1`, oid, ownerName, definer, searchPath, hold, definerRole).Scan(&safe); err != nil {
			return err
		}
		if !safe {
			return fmt.Errorf("application routine %s has an unexpected owner or execution policy", signature)
		}
	}
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_default_acl d JOIN pg_roles r ON r.oid=d.defaclrole
	 CROSS JOIN LATERAL aclexplode(d.defaclacl) acl WHERE r.rolname=$1
	 AND acl.grantee IN (0,(SELECT oid FROM pg_roles WHERE rolname=$2)))
	 OR EXISTS(SELECT 1 FROM pg_roles owner
	 CROSS JOIN LATERAL aclexplode(COALESCE(
	   (SELECT d.defaclacl FROM pg_default_acl d WHERE d.defaclrole=owner.oid
	    AND d.defaclnamespace=0 AND d.defaclobjtype='f'),acldefault('f',owner.oid))) acl
	 WHERE owner.rolname=$1 AND acl.grantee=0 AND acl.privilege_type='EXECUTE')`, principal.AuthorityOwner, principal.Role).Scan(&unsafe); err != nil {
		return err
	}
	if unsafe {
		return fmt.Errorf("managed test app has unassigned future-object default authority")
	}
	return nil
}

// Only the newly installed Common namespace is admitted outside public.
// Check its protected ownership and closed PUBLIC surface as well as the exact
// per-application ACLs checked by the ordinary table/column/function loops.
func verifyApplicationContextSchema(ctx context.Context, q PrivilegeQuerier, principal ApplicationPrincipal, requireCapabilities bool) error {
	var safe bool
	class := "runtime"
	if principal.Role == BackupWorkerRole || principal.Role == RuntimeSystemRole {
		class = "system"
	}
	err := q.QueryRowContext(ctx, `SELECT n.nspowner=(SELECT oid FROM pg_roles WHERE rolname=$2)
	 AND NOT EXISTS(SELECT 1 FROM aclexplode(COALESCE(n.nspacl,acldefault('n',n.nspowner))) a WHERE a.grantee=0)
	 AND (SELECT count(*)=2 AND bool_and(c.relkind='r' AND c.relowner=n.nspowner)
	      FROM pg_class c WHERE c.oid IN (to_regclass('kombify_ctx.keys'),to_regclass('kombify_ctx.role_class')))
	 AND NOT EXISTS(SELECT 1 FROM pg_class c
	      CROSS JOIN LATERAL aclexplode(COALESCE(c.relacl,acldefault('r',c.relowner))) a
	      WHERE c.relnamespace=n.oid AND a.grantee=0)
	 AND NOT EXISTS(SELECT 1 FROM pg_proc f
	      CROSS JOIN LATERAL aclexplode(COALESCE(f.proacl,acldefault('f',f.proowner))) a
	      WHERE f.pronamespace=n.oid AND a.grantee=0)
	 AND NOT EXISTS(SELECT 1 FROM kombify_ctx.role_class WHERE role_name=$1 AND class<>$4)
	 AND (NOT $3 OR has_schema_privilege($1,n.oid,'USAGE'))
	 AND ($1 NOT IN ('techstack_application','techstack_backup_worker') OR EXISTS(SELECT 1 FROM kombify_ctx.role_class WHERE role_name=$1 AND class=$4))
	 AND ($1<>$5 OR EXISTS(SELECT 1 FROM kombify_ctx.role_class WHERE role_name=$1 AND class='system'))
	 FROM pg_namespace n WHERE n.nspname='kombify_ctx'`, principal.Role, principal.AuthorityOwner, requireCapabilities, class, RuntimeSystemRole).Scan(&safe)
	if err != nil || !safe {
		return fmt.Errorf("common context namespace ownership, classification or PUBLIC authority is unsafe")
	}
	return nil
}

func verifyApplicationContextFunction(ctx context.Context, q PrivilegeQuerier, principal ApplicationPrincipal, oid int64, signature string) error {
	definer := signature == "kombify_ctx.verified_context()" || signature == "kombify_ctx.scopes()"
	language, result := "sql", "text"
	if definer {
		language = "plpgsql"
		result = "kombify_ctx.context"
		if signature == "kombify_ctx.scopes()" {
			result = "text[]"
		}
	}
	if signature == "kombify_ctx.has_scope(text)" {
		result = "boolean"
	}
	var safe bool
	err := q.QueryRowContext(ctx, `SELECT f.prosecdef=$3 AND owner.rolname=$2
	 AND NOT(owner.rolsuper OR owner.rolbypassrls OR owner.rolreplication)
	 AND f.provolatile='s' AND NOT f.proisstrict AND f.prorettype=to_regtype($5)
	 AND f.prolang=(SELECT oid FROM pg_language WHERE lanname=$4)
	 AND EXISTS(SELECT 1 FROM unnest(f.proconfig) configuration
	            WHERE replace(configuration,' ','')='search_path=pg_catalog,pg_temp')
	 AND NOT EXISTS(SELECT 1 FROM aclexplode(COALESCE(f.proacl,acldefault('f',f.proowner))) a WHERE a.grantee=0)
	 FROM pg_proc f JOIN pg_roles owner ON owner.oid=f.proowner
	 WHERE f.oid=$1 AND f.pronamespace=to_regnamespace('kombify_ctx')`, oid, principal.AuthorityOwner, definer, language, result).Scan(&safe)
	if err != nil || !safe {
		return fmt.Errorf("common context verifier owner/execution posture is unsafe")
	}
	return nil
}

// authorityDifference names how an effective privilege differs from the
// capability. Object and privilege names are catalog facts, never custody, so
// a refused preparation or pre-deploy says which grant to reconcile.
func authorityDifference(grant, actual, expected bool) string {
	switch {
	case grant:
		return "held with grant option"
	case actual && !expected:
		return "held but not in the capability"
	default:
		return "in the capability but not held"
	}
}

// This audit works through an owner preparation transaction or the actual app
// login. Both use the same explicit principal and deny all inherited authority.
func VerifyApplicationPrincipalPosture(ctx context.Context, q PrivilegeQuerier, principal ApplicationPrincipal) error {
	if err := principal.validate(); err != nil {
		return err
	}
	var unsafe bool
	err := q.QueryRowContext(ctx, `SELECT NOT r.rolcanlogin OR r.rolsuper OR r.rolcreatedb OR r.rolcreaterole
 OR r.rolreplication OR r.rolbypassrls OR r.rolinherit OR COALESCE(array_length(r.rolconfig,1),0)>0
 OR EXISTS(SELECT 1 FROM pg_catalog.pg_auth_members WHERE member=r.oid)
 OR EXISTS(SELECT 1 FROM pg_catalog.pg_database WHERE datdba=r.oid)
 OR EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspowner=r.oid)
 OR EXISTS(SELECT 1 FROM pg_catalog.pg_class WHERE relowner=r.oid)
 OR EXISTS(SELECT 1 FROM pg_catalog.pg_proc WHERE proowner=r.oid)
 FROM pg_catalog.pg_roles r WHERE rolname=$1`, principal.Role).Scan(&unsafe)
	if err != nil || unsafe {
		return fmt.Errorf("application principal is absent or carries ownership, membership or administrative authority")
	}
	var owner string
	if err = q.QueryRowContext(ctx, "SELECT pg_get_userbyid(nspowner) FROM pg_catalog.pg_namespace WHERE nspname='public'").Scan(&owner); err != nil || owner != principal.AuthorityOwner {
		return fmt.Errorf("application authority differs from the existing public schema owner")
	}
	return nil
}

// Resolve object authority as metadata; never authenticate or SET ROLE as it.
func ApplicationAuthorityOwner(ctx context.Context, q PrivilegeQuerier) (string, error) {
	var owner string
	err := q.QueryRowContext(ctx, "SELECT pg_get_userbyid(nspowner) FROM pg_catalog.pg_namespace WHERE nspname='public'").Scan(&owner)
	return owner, err
}

func applicationHasOtherDatabaseAuthority(ctx context.Context, q PrivilegeQuerier, role string) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT d.datname,COALESCE(a.privilege_type,''),owner.rolsuper,
	 COALESCE(a.is_grantable,false) AND (a.grantee=0 OR pg_has_role($1,a.grantee,'MEMBER')),
	 pg_has_role($1,d.datdba,'MEMBER'), COALESCE(a.grantee=0,false),
	 COALESCE(a.grantee<>0 AND pg_has_role($1,a.grantee,'MEMBER'),false)
	 FROM pg_database d JOIN pg_roles owner ON owner.oid=d.datdba
	 LEFT JOIN LATERAL aclexplode(COALESCE(d.datacl,acldefault('d',d.datdba))) a
	 ON a.privilege_type IN ('CONNECT','TEMPORARY','CREATE')
	 WHERE d.datallowconn AND d.datname<>current_database()`, role)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var grants []otherDatabaseGrant
	for rows.Next() {
		var grant otherDatabaseGrant
		if err := rows.Scan(&grant.Database, &grant.Privilege, &grant.ProviderOwner, &grant.Grantable,
			&grant.OwnedByRole, &grant.PublicGrantee, &grant.RoleGrantee); err != nil {
			return false, err
		}
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return otherDatabaseAuthorityExcess(grants), nil
}
