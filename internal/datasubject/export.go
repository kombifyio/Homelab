package datasubject

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/kombifyio/homelab/pkg/db/tenantcontext"
)

// ExportSchema names the answer of AccountExporter.Write.
const ExportSchema = "kombify.homelab.account-data/v1"

// Limits of one answer. The rows of a table come newest first, and every table
// says how many there are, so a history that does not fit is never cut silently.
// Histories come last: they never take the room of what the person set up.
const (
	exportRowsPerTable  = 10_000
	exportBytesPerTable = 4 << 20
	exportBytesTotal    = 16 << 20
	// exportSkippedRows ends a table that is full: so many of its rows did not fit.
	exportSkippedRows = 100
	exportTimeout     = 90 * time.Second
)

// Reasons a table of the person is named without its rows.
const (
	// notIncludedTechnical: ledgers of the machinery behind a server. They may
	// hold bootstrap material and say nothing the person entered.
	notIncludedTechnical = "technical_record"
	// notIncludedSealed: keys and access secrets this service may not read.
	notIncludedSealed = "sealed_custody"
	// notIncludedShared: records of a homelab with other people that name neither
	// the person nor anything of theirs.
	notIncludedShared = "shared_without_reference"
)

// exportTechnicalTables are counted and named, never read out.
var exportTechnicalTables = map[string]bool{
	"server_registry_outbox":            true,
	"ril_signal_outbox":                 true,
	"runtime_lease_idempotency_records": true,
	"worker_proof_jtis":                 true,
	"guard_telemetry_cursors":           true,
	"stack_routing_idempotency":         true,
	"techstack_ril_lease_expiry_index":  true,
	"techstack_ril_queue_expiry_index":  true,
	householdBindingTable:               true,
}

func exportTechnical(table string) bool {
	return exportTechnicalTables[table] || strings.HasPrefix(table, "provider_")
}

// exportSealedTables hold keys. The export never reads them, so the person is
// told that they exist instead of an account that looks complete.
var exportSealedTables = map[string]bool{
	"guard_key_custody":            true,
	"home_assistant_operations":    true,
	"home_assistant_recovery_keys": true,
}

// exportHistoryTables grow with time. They come after everything else.
var exportHistoryTables = []string{
	"jobs", "agent_commands", "typed_agent_commands", "typed_agent_command_revisions",
	"ril_commands", "ril_action_execution_ledger", "ril_action_transition_audit", "ril_execution_lease_audit",
	"ril_heal_events", "ril_workflow_runs", "ril_workflow_steps", "ril_workflow_timers",
	"activity_log", "audit_events", "feature_audit", "failure_occurrences", "failure_resolution_outcomes",
	"guard_command_round_trips", "guard_drive_health_outbox", "guard_posture_repairs",
	"service_state_transitions", "server_state_transitions", "techstack_vm_lease_operation_journal",
	"techstack_notification_outbox", "user_notice_admissions", "household_projection_attempts",
	"server_port_runtime_facts", "server_port_runtime_observations", "server_inventory_snapshots",
	"server_metric_samples",
}

// exportPersonColumns name the person in a record of a homelab with other people.
var exportPersonColumns = []string{
	"owner_subject_id", "owner_id", "subject_id", "user_id", "auth0_user_id", "cloud_subject", "actor_subject_id", "actor_id",
	"issued_by_subject_id", "requested_by", "requested_by_subject_id", "approved_by", "confirmed_by", "recorded_by", "set_by",
}

// exportResourceColumns name something of the person: its value is one of their
// homes, servers, leases or workers.
var exportResourceColumns = []struct{ column, ids string }{
	{"stack_id", "stacks"}, {"server_id", "servers"}, {"lease_id", "leases"}, {"worker_id", "workers"}, {"agent_id", "workers"},
}

// exportParents reach a record that names only its parent.
var exportParents = []struct{ column, table, key, parent string }{
	{"run_id", "ril_workflow_steps", "run_id", "ril_workflow_runs"},
	{"run_id", "ril_workflow_timers", "run_id", "ril_workflow_runs"},
	{"command_id", "typed_agent_command_revisions", "command_id", "typed_agent_commands"},
	{"service_id", "service_state_transitions", "id", "services"},
	{"action_card_id", "ril_action_transition_audit", "id", "ril_action_cards"},
}

// exportTimeColumns is the order in which a table's own time is looked for.
var exportTimeColumns = []string{
	"created_at", "created", "bucket_start", "occurred_at", "observed_at", "requested_at", "opened_at", "registered_at",
	"recorded_at", "enrolled_at", "archived_at", "admitted_at", "acknowledged_at", "issued_at", "updated_at",
}

type exportTable struct {
	name  string
	where string
	time  string
	// file: the content column holds a sealed file, named by this column.
	file string
	// reason is set for a table that is named without its rows.
	reason string
}

// AccountExporter writes what Homelab keeps for a person. It serves only the
// person themselves: the caller has verified who asks.
type AccountExporter struct {
	DB *sql.DB
	// Open opens a sealed file of a homelab.
	Open func(stored []byte) ([]byte, error)
}

// Principals returns every homelab account that holds data of the subject.
func (e *AccountExporter) Principals(ctx context.Context, subject string) ([]Principal, error) {
	exec := &StoreExecutor{Directory: &SQLDirectory{DB: e.DB}, Store: &SQLStore{DB: e.DB}}
	return exec.resolve(ctx, SubjectRefFor(subject))
}

// Write streams the person's data as one JSON document. An error leaves the
// document unfinished, so it never reads as a complete one.
func (e *AccountExporter) Write(ctx context.Context, principals []Principal, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	out := &exportWriter{w: w, open: e.Open, room: exportBytesTotal, cleaner: exportCleaner{withheld: map[string]bool{}}}
	out.raw(`{"schema":`)
	out.value(ExportSchema)
	out.raw(`,"created_at":`)
	out.value(time.Now().UTC())
	out.raw(`,"accounts":[`)
	for i, p := range principals {
		if i > 0 {
			out.raw(",")
		}
		if err := e.writeAccount(ctx, p, out); err != nil {
			return err
		}
	}
	out.raw(`],"withheld":`)
	out.value(append([]string{}, slices.Sorted(maps.Keys(out.cleaner.withheld))...))
	out.raw(`,"complete":true}`)
	return out.err
}

func (e *AccountExporter) writeAccount(ctx context.Context, p Principal, out *exportWriter) error {
	out.cleaner.subject = p.Subject
	tx, err := tenantcontext.Begin(ctx, e.DB, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true}, p.TenantID)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	scope, tables, err := exportPlan(ctx, tx, p)
	if err != nil {
		return err
	}
	out.raw(`{"id":`)
	// The id of a personal account is the account id of its owner.
	out.value(out.cleaner.others(p.TenantID))
	out.raw(`,"shared":`)
	out.value(!scope.sole)
	out.raw(`,"tables":[`)
	first := true
	type named struct {
		Table  string `json:"table"`
		Rows   int64  `json:"rows,omitempty"`
		Reason string `json:"reason"`
	}
	notIncluded := []named{}
	for _, table := range tables {
		if table.reason == notIncludedSealed {
			notIncluded = append(notIncluded, named{Table: table.name, Reason: table.reason})
			continue
		}
		total := scope.bindings
		if table.name != householdBindingTable {
			if total, err = scope.count(ctx, tx, table); err != nil {
				return err
			}
		}
		if total == 0 {
			continue
		}
		if table.reason != "" {
			notIncluded = append(notIncluded, named{Table: table.name, Rows: total, Reason: table.reason})
			continue
		}
		if !first {
			out.raw(",")
		}
		first = false
		if err := scope.write(ctx, tx, table, total, out); err != nil {
			return err
		}
	}
	out.raw(`],"not_included":`)
	out.value(notIncluded)
	out.raw(`}`)
	return out.err
}

// exportScope is what belongs to the person in one homelab account.
type exportScope struct {
	p Principal
	// sole: nobody else is known in the account, so everything in it is theirs.
	sole   bool
	owned  ownedResources
	leases []string
	// bindings: only the account routine sees who was added to a household.
	bindings int64
	// guest: the person has no account rows, homes, servers or leases here, for
	// example a member of the owner's household. They get the rows that name them
	// and nothing about the rest of the account.
	guest bool
}

// exportIDs names each parameter once, so every statement has all of them.
const exportIDs = `WITH ids AS (SELECT $1::text AS tenant, $2::text AS subject, $3::text[] AS stacks,
	$4::text[] AS servers, $5::text[] AS workers, $6::text[] AS leases) `

func (s exportScope) args() []any {
	return []any{s.p.TenantID, s.p.Subject, pq.Array(s.owned.stacks), pq.Array(s.owned.servers), pq.Array(s.owned.workers), pq.Array(s.leases)}
}

func (s exportScope) count(ctx context.Context, tx *sql.Tx, table exportTable) (int64, error) {
	var n int64
	err := tx.QueryRowContext(ctx, exportIDs+`SELECT count(*) FROM `+ident("public", table.name)+` t, ids WHERE `+table.where, s.args()...).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", table.name, err)
	}
	return n, nil
}

func (s exportScope) write(ctx context.Context, tx *sql.Tx, table exportTable, total int64, out *exportWriter) error {
	query := exportIDs + `SELECT to_jsonb(t)::text, NULL::bytea FROM `
	if table.file != "" {
		query = exportIDs + `SELECT (to_jsonb(t) - 'content')::text, t.content FROM `
	}
	query += ident("public", table.name) + ` t, ids WHERE ` + table.where
	if table.time != "" {
		query += ` ORDER BY t.` + ident(table.time) + ` DESC NULLS LAST`
	}
	query += fmt.Sprintf(` LIMIT %d`, exportRowsPerTable)
	rows, err := tx.QueryContext(ctx, query, s.args()...)
	if err != nil {
		return fmt.Errorf("%s: %w", table.name, err)
	}
	defer rows.Close()
	out.raw(`{"table":`)
	out.value(table.name)
	out.raw(`,"total":`)
	out.value(total)
	out.raw(`,"rows":[`)
	left, first, skipped := exportBytesPerTable, true, 0
	for skipped < exportSkippedRows && rows.Next() {
		var text string
		var content []byte
		if err := rows.Scan(&text, &content); err != nil {
			return fmt.Errorf("%s: %w", table.name, err)
		}
		row, err := out.row(table, text, content)
		if err != nil {
			return fmt.Errorf("%s: %w", table.name, err)
		}
		if len(row) > left || len(row) > out.room {
			skipped++
			continue
		}
		if !first {
			out.raw(",")
		}
		first = false
		out.raw(string(row))
		left, out.room = left-len(row), out.room-len(row)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("%s: %w", table.name, err)
	}
	out.raw(`]}`)
	return out.err
}

// ExportRows counts what Write would answer for one principal, per table. It is
// the count of the signed receipt.
func (s *SQLStore) ExportRows(ctx context.Context, p Principal) (map[string]int64, error) {
	route, err := sqlProcessorRoute(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	tx, err := s.tx(ctx, p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	scope, tables, err := exportPlan(ctx, tx, p)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	for _, table := range tables {
		if table.reason != "" {
			continue
		}
		n, err := scope.count(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		recordProcessor(ctx, route, processorExportInventoryRead, "")
		if n > 0 {
			out[table.name] = n
		}
	}
	return out, nil
}

// exportPlan decides for every table with a tenant whether its rows are the
// person's. A new table is covered without touching this code: in the account of
// one person all of it, in an account with other people what names the person or
// something of theirs, and otherwise it is named as not included.
func exportPlan(ctx context.Context, tx *sql.Tx, p Principal) (exportScope, []exportTable, error) {
	scope := exportScope{p: p}
	coverage, err := coverageInventory(ctx, tx, p)
	if err != nil {
		return scope, nil, err
	}
	scope.sole = slices.ContainsFunc(coverage, func(row coverageRow) bool {
		return row.table == tenantTable && row.kind == "account" && row.rows > 0
	})
	for _, row := range coverage {
		if row.table == householdBindingTable {
			scope.bindings += row.rows
		}
	}
	if scope.owned, err = collectDependents(ctx, tx, p); err != nil {
		return scope, nil, err
	}
	if scope.leases, err = stringColumn(ctx, tx, `SELECT id FROM techstack_vm_leases WHERE tenant_id = $2 AND `+
		ownerTable{name: "techstack_vm_leases"}.owned(), p.Subject, p.TenantID); err != nil {
		return scope, nil, err
	}
	scope.guest = !scope.sole && len(coverage) == 0 && len(scope.leases)+len(scope.owned.stacks)+len(scope.owned.servers)+len(scope.owned.workers) == 0
	rows, err := tx.QueryContext(ctx, `SELECT c.relname,
			COALESCE((SELECT array_agg(a.attname::text) FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped), '{}'),
			has_table_privilege(c.oid, 'SELECT')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition ORDER BY c.relname`)
	if err != nil {
		return scope, nil, err
	}
	defer rows.Close()
	var tables []exportTable
	for rows.Next() {
		var name string
		var columns []string
		var readable bool
		if err := rows.Scan(&name, pq.Array(&columns), &readable); err != nil {
			return scope, nil, err
		}
		if table, ok := scope.table(name, columns, readable); ok {
			tables = append(tables, table)
		}
	}
	if err := rows.Err(); err != nil {
		return scope, nil, err
	}
	slices.SortStableFunc(tables, func(a, b exportTable) int {
		return slices.Index(exportHistoryTables, a.name) - slices.Index(exportHistoryTables, b.name)
	})
	return scope, tables, nil
}

func (s exportScope) table(name string, columns []string, readable bool) (exportTable, bool) {
	out := exportTable{name: name}
	for _, column := range exportTimeColumns {
		if slices.Contains(columns, column) {
			out.time = column
			break
		}
	}
	switch name {
	case tenantTable:
		out.where = `t.id = ids.tenant`
		return out, readable && !s.guest
	case "techstack_users":
		out.where = `t.id = ids.subject`
		return out, readable
	}
	if !slices.Contains(columns, "tenant_id") {
		return out, false
	}
	if exportSealedTables[name] {
		out.reason = notIncludedSealed
		return out, !s.guest
	}
	// Work queues over every account that a background loop refreshes: they
	// repeat a time of a record that is exported itself.
	if !readable || slices.Contains(directoryTables, name) || strings.HasSuffix(name, "_tenants") && name != tenantTable {
		return out, false
	}
	switch name {
	case "stack_spec_files":
		out.file = "filename"
	case "stack_disk_archive":
		out.file = "relative_path"
	}
	out.where = `t.tenant_id = ids.tenant`
	if exportTechnical(name) {
		out.reason = notIncludedTechnical
	}
	if s.sole {
		return out, true
	}
	var any []string
	for _, column := range exportPersonColumns {
		if slices.Contains(columns, column) {
			any = append(any, `t.`+ident(column)+`::text = ids.subject`)
		}
	}
	for _, resource := range exportResourceColumns {
		if slices.Contains(columns, resource.column) {
			any = append(any, `t.`+ident(resource.column)+`::text = ANY(ids.`+resource.ids+`)`)
		}
	}
	for _, parent := range exportParents {
		if parent.table == name {
			any = append(any, `t.`+ident(parent.column)+` IN (SELECT q.`+ident(parent.key)+` FROM `+ident("public", parent.parent)+` q
				WHERE q.tenant_id = ids.tenant AND (`+exportParentScope[parent.parent]+`))`)
		}
	}
	if len(any) == 0 {
		if out.reason == "" {
			out.reason = notIncludedShared
		}
		return out, !s.guest
	}
	out.where += ` AND (` + strings.Join(any, ` OR `) + `)`
	return out, true
}

// exportParentScope is the person's part of a parent table.
var exportParentScope = map[string]string{
	"ril_workflow_runs":    `q.server_id = ANY(ids.servers) OR q.owner_id = ids.subject`,
	"typed_agent_commands": `q.agent_id = ANY(ids.workers)`,
	"services":             `q.stack_id = ANY(ids.stacks) OR q.server_id = ANY(ids.servers)`,
	"ril_action_cards":     `q.owner_subject_id = ids.subject OR q.server_id = ANY(ids.servers) OR q.stack_id = ANY(ids.stacks)`,
}

type exportWriter struct {
	w       io.Writer
	open    func([]byte) ([]byte, error)
	room    int
	cleaner exportCleaner
	err     error
}

func (o *exportWriter) raw(text string) {
	if o.err == nil {
		_, o.err = io.WriteString(o.w, text)
	}
}

func (o *exportWriter) value(v any) {
	encoded, err := json.Marshal(v)
	if err != nil {
		o.err = errors.Join(o.err, err)
		return
	}
	o.raw(string(encoded))
}

func (o *exportWriter) row(table exportTable, text string, content []byte) ([]byte, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var row map[string]any
	if err := decoder.Decode(&row); err != nil {
		return nil, err
	}
	clean, _ := o.cleaner.clean(table.name, row).(map[string]any)
	if table.file != "" {
		name, _ := row[table.file].(string)
		plain, reason := o.file(name, content)
		if reason == "" {
			clean["content"] = plain
		} else {
			clean["content_withheld"] = reason
		}
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(clean); err != nil {
		return nil, err
	}
	return bytes.TrimRight(encoded.Bytes(), "\n"), nil
}
