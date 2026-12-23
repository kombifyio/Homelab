package datasubject

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	contract "github.com/kombifyio/stackkits/contracts/datasubject"
)

// Blocked reasons of the executor. They are stable: Cloud shows them to the
// operator and the person.
const (
	// ReasonLiveResources: an active lease, a provisioned server or an app
	// workload at a provider still exists.
	// Homelab decommissions provider resources first (an erase admits the
	// governed decommission of the subject's managed leases and stays blocked
	// until provider absence is proven); erasure never deletes the rows that
	// track them.
	ReasonLiveResources = "homelab_live_provider_resources"
	// ReasonEraseIncomplete: rows remained after the deletion passes.
	ReasonEraseIncomplete = "homelab_erase_incomplete"
	// ReasonEvidenceRetention: the provider-evidence retention is a legal
	// decision, so erasure waits until it is configured.
	ReasonEvidenceRetention = "homelab_evidence_retention_unset"
	// ReasonDirectoryUnwired: the subject directory is absent (not configured or
	// its migration is not applied), so refs cannot be resolved and Homelab
	// refuses to claim that it holds nothing.
	ReasonDirectoryUnwired = "homelab_subject_directory_unwired"
)

// reasonTenantReferenced is the retained reason of a tenant that other rows
// still need although nobody else is known in it.
const reasonTenantReferenced = "tenant_still_referenced"

// reasonTenantRecord is the retained reason of records in a tenant of others
// that name the person as who acted, for example who approved a change. They
// are the tenant's history. datasetRetained reports how many there are, because
// contract.Retained has no count.
const (
	reasonTenantRecord = "shared_tenant_record"
	datasetRetained    = "retained"
)

const (
	refPrefix = "sr1_"
	refSalt   = "kombify:subject:v1:"

	// Backups and PITR age out within 35 days, logs and error telemetry within
	// their 90-day retention (data-sovereignty decision, section 3).
	backupRetention = 35 * 24 * time.Hour
	logRetention    = 90 * 24 * time.Hour
)

// SubjectRefFor is the opaque SubjectRef of an account: Cloud and Homelab
// derive it from the Auth0 subject the same way, so no mapping table, e-mail
// address or shared secret is needed. Homelab resolves a ref by hashing the
// subjects of its own directory and never inverts it.
func SubjectRefFor(sub string) string {
	sum := sha256.Sum256([]byte(refSalt + sub))
	return refPrefix + base64.RawURLEncoding.EncodeToString(sum[:])
}

// IncompleteError is a blocked erasure (ReasonEraseIncomplete) that names each
// table still holding the subject's rows and why, as "<table>:<cause>". It
// carries no row value, tenant or subject, so it may be logged and reported.
type IncompleteError struct{ Tables []string }

func (e *IncompleteError) Error() string {
	return "datasubject: blocked: " + ReasonEraseIncomplete + " (" + strings.Join(e.Tables, ",") + ")"
}

// Unwrap makes errors.As find the BlockedError, so the receipt stays blocked.
func (e *IncompleteError) Unwrap() error { return BlockedError{Reason: ReasonEraseIncomplete} }

// Execution stages, reported with a failure so the receipt and the log name
// where it happened.
const (
	stageProcessorBinding = "processor_binding"
	stageSubjectLookup    = "subject_lookup"
	stageInventory        = "inventory"
	stageDelete           = "delete"
	stageReset            = "reset"
)

// stageError records the stage of an executor error. It unwraps, so
// ErrNothingHeld and BlockedError keep their meaning.
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

func atStage(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &stageError{stage: stage, err: err}
}

// Principal is one tenant-scoped holder of a subject's data.
type Principal struct {
	TenantID string
	Subject  string
}

// Directory resolves an opaque subject ref to the principals Homelab holds
// data for. Row-level security scopes every table to one tenant, so the
// directory is the only cross-tenant view and is migration-owned.
type Directory interface {
	Lookup(ctx context.Context, subjectRef string) ([]Principal, error)
}

// TableRows is the row count of one table for one principal.
type TableRows struct {
	Table string
	Rows  int64
	// Evidence marks provider execution evidence that is retained, not erased.
	Evidence bool
	// Binding marks account binding and audit rows that a reset keeps. Household
	// projection bindings are binding too: a reset keeps them, and an erase
	// blocks while any live row or tombstone remains (the store returns
	// IncompleteError rather than reporting them erased).
	Binding bool
}

// Inventory is what the store holds for one principal.
type Inventory struct {
	Tables []TableRows
	// LiveResources counts active leases, provisioned servers, app workloads at
	// a provider and the stores of lost servers that are not emptied yet.
	LiveResources int64
}

// Erased is what one finished erasure did.
type Erased struct {
	// Deleted holds the deleted rows per table.
	Deleted map[string]int64
	// TenantKept is set when nobody else is known in the tenant but it had to
	// stay. TenantHolders names every table that keeps it and why, as
	// "<table>:<cause>" without any row value.
	TenantKept    bool
	TenantHolders []string
	// Records holds, per table, how many records of a tenant with other people
	// still name the person. They stay unchanged. Zero is a table that could not
	// be read.
	Records map[string]int64
}

// Store is the Postgres seam of the executor.
type Store interface {
	Inventory(ctx context.Context, p Principal) (Inventory, error)
	// Erase deletes every non-evidence row of the principal in one
	// transaction. It returns an *IncompleteError (a
	// BlockedError{ReasonEraseIncomplete}) naming the tables and deletes
	// nothing when rows remain.
	Erase(ctx context.Context, p Principal) (Erased, error)
	// Reset deletes every row of the principal except evidence and account
	// binding rows and keeps the subject directory entry.
	Reset(ctx context.Context, p Principal) (map[string]int64, error)
}

// SubjectDecommissioner admits the governed decommission of the managed leases
// an erased subject still owns in one tenant and returns the admitted lease
// ids. Provider teardown completes asynchronously; the erasure stays blocked
// until the store no longer counts a live resource.
type SubjectDecommissioner interface {
	DecommissionErasedSubject(ctx context.Context, p Principal, requestID string) ([]string, error)
}

// StoreExecutor implements Executor over a Directory and a Store.
type StoreExecutor struct {
	Directory Directory
	Store     Store
	// Decommissioner removes the subject's managed provider resources when an
	// erase finds them live. Without it an erase only reports them blocked.
	Decommissioner SubjectDecommissioner
	// EvidenceRetention is how long provider execution evidence (capacity
	// reservations, recovery candidates, mutation receipts) is kept after an
	// erasure. Erasure is blocked until it is configured.
	EvidenceRetention time.Duration
	Now               func() time.Time
}

func (e *StoreExecutor) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

type processorInventoryKind struct{}

func (e *StoreExecutor) resolve(ctx context.Context, ref string) ([]Principal, error) {
	if e.Directory == nil || e.Store == nil {
		return nil, BlockedError{Reason: ReasonDirectoryUnwired}
	}
	for _, adapter := range []any{e.Directory, e.Store} {
		if binding, ok := adapter.(interface{ processorBinding(context.Context) error }); ok {
			if err := binding.processorBinding(ctx); err != nil {
				return nil, atStage(stageProcessorBinding, err)
			}
		}
	}
	all, err := e.Directory.Lookup(ctx, ref)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == pgUndefinedFunction {
			return nil, BlockedError{Reason: ReasonDirectoryUnwired}
		}
		return nil, atStage(stageSubjectLookup, fmt.Errorf("subject directory: %w", err))
	}
	var out []Principal
	for _, p := range all {
		if SubjectRefFor(p.Subject) == ref {
			out = append(out, p)
		}
	}
	return out, nil
}

// Export checks whether Homelab holds data for the subject.
func (e *StoreExecutor) Export(ctx context.Context, subjectRef string) (Outcome, error) {
	ctx = context.WithValue(ctx, processorInventoryKind{}, true)
	principals, err := e.resolve(ctx, subjectRef)
	if err != nil {
		return Outcome{}, err
	}
	var held bool
	for _, p := range principals {
		inv, err := e.Store.Inventory(ctx, p)
		if err != nil {
			return Outcome{}, atStage(stageInventory, err)
		}
		for _, t := range inv.Tables {
			if t.Rows > 0 {
				held = true
			}
		}
	}
	if !held {
		return Outcome{}, ErrNothingHeld
	}
	return Outcome{}, BlockedError{Reason: "homelab_export_delivery_unavailable"}
}

// Erase deletes the subject's control-plane rows. Live provider resources block
// it before anything is deleted: the erase first admits the governed
// decommission of the subject's managed leases, then answers blocked until
// provider absence is proven, and Cloud redelivers. Backups, logs and provider
// evidence are reported as retained with retained_until, never as erased.
// Redelivery is safe: a finished erasure leaves no erasable row and resolves
// to nothing held, and a lease already handed to provider control is not
// admitted again. A tenant that stays although nobody else is known in it is
// reported as retained, because the id of a personal tenant embeds the subject,
// and the log names the tables that keep it. Records of a tenant with other
// people are reported as retained, with their number as a dataset.
func (e *StoreExecutor) Erase(ctx context.Context, subjectRef, requestID string) (Outcome, error) {
	if e.EvidenceRetention <= 0 {
		return Outcome{}, BlockedError{Reason: ReasonEvidenceRetention}
	}
	principals, err := e.resolve(ctx, subjectRef)
	if err != nil {
		return Outcome{}, err
	}
	type held struct {
		p   Principal
		inv Inventory
	}
	var all []held
	var live []Principal
	for _, p := range principals {
		inv, err := e.Store.Inventory(ctx, p)
		if err != nil {
			return Outcome{}, atStage(stageInventory, err)
		}
		if inv.LiveResources > 0 {
			live = append(live, p)
			continue
		}
		all = append(all, held{p, inv})
	}
	if len(live) > 0 {
		e.decommissionLive(ctx, live, requestID)
		return Outcome{}, BlockedError{Reason: ReasonLiveResources}
	}

	var out Outcome
	now := e.now().UTC()
	evidence := map[string]bool{}
	for _, h := range all {
		for _, t := range h.inv.Tables {
			if t.Evidence {
				evidence[t.Table] = true
			}
		}
	}
	// Also without a row in the inventory: the directory entry that led here
	// says the tenant may still have to go, or why it stays.
	tenantKept := false
	records := map[string]int64{}
	for i, h := range all {
		erased, err := e.Store.Erase(ctx, h.p)
		if err != nil {
			return Outcome{}, atStage(stageDelete, err)
		}
		if erased.TenantKept {
			tenantKept = true
			// As in decommissionLive: never the tenant id.
			slog.Warn("datasubject_erase_tenant_kept",
				"request_id", requestID, "principal", i, "tables", strings.Join(erased.TenantHolders, ","))
		}
		for table, n := range erased.Records {
			records[table] += n
		}
		// Not only the tables of the inventory: a deleted tenant takes rows
		// along that do not name the subject.
		for _, table := range slices.Sorted(maps.Keys(erased.Deleted)) {
			if n := erased.Deleted[table]; n > 0 {
				out.Datasets = append(out.Datasets, contract.Dataset{ID: table, Action: "deleted", Rows: n, Store: "postgres:kombify_runtime"})
			}
		}
	}
	for table := range evidence {
		out.Retained = append(out.Retained, contract.Retained{
			ID: table, Reason: "provider_execution_evidence", RetainedUntil: now.Add(e.EvidenceRetention),
		})
	}
	if tenantKept {
		// The contract needs an instant, and no other end is known than that of
		// the provider evidence. Nothing deletes the tenant by itself then: its
		// directory entry stays, so the next erasure request takes it up again.
		out.Retained = append(out.Retained, contract.Retained{
			ID: tenantTable, Reason: reasonTenantReferenced, RetainedUntil: now.Add(e.EvidenceRetention),
		})
	}
	didDelete := len(out.Datasets) > 0
	for _, table := range slices.Sorted(maps.Keys(records)) {
		out.Datasets = append(out.Datasets, contract.Dataset{ID: table, Action: datasetRetained, Rows: records[table], Store: "postgres:kombify_runtime"})
		// The contract needs an instant. As for the tenant above, nothing
		// deletes these records by itself then.
		out.Retained = append(out.Retained, contract.Retained{
			ID: table, Reason: reasonTenantRecord, RetainedUntil: now.Add(e.EvidenceRetention),
		})
	}
	sort.Slice(out.Retained, func(i, j int) bool { return out.Retained[i].ID < out.Retained[j].ID })
	if len(out.Datasets) == 0 && len(out.Retained) == 0 {
		return Outcome{}, ErrNothingHeld
	}
	// Backups and logs hold copies until they age out; they are retained, not erased.
	out.Retained = append(out.Retained,
		contract.Retained{ID: "postgres_backups", Reason: "backup_aging", RetainedUntil: now.Add(backupRetention)},
		contract.Retained{ID: "logs_and_error_telemetry", Reason: "log_retention", RetainedUntil: now.Add(logRetention)},
	)
	if !didDelete {
		return out, ErrNothingHeld
	}
	return out, nil
}

// decommissionLive admits the governed decommission for every principal that
// still holds live resources. Refusals are logged and leave the erasure
// blocked; the next redelivery tries again.
func (e *StoreExecutor) decommissionLive(ctx context.Context, live []Principal, requestID string) {
	if e.Decommissioner == nil {
		return
	}
	for i, p := range live {
		admitted, err := e.Decommissioner.DecommissionErasedSubject(ctx, p, requestID)
		if err != nil {
			// The tenant id of a personal tenant embeds the subject, so it is
			// never logged; the request id and the principal's position in
			// the directory order correlate.
			slog.Error("datasubject_erase_decommission_refused",
				"request_id", requestID, "principal", i, "admitted", len(admitted),
				"refusals", refusalReasons(err), "error_class", failureClass(err))
			continue
		}
		slog.Info("datasubject_erase_decommission_admitted",
			"request_id", requestID, "principal", i, "admitted", len(admitted))
	}
}

// Reset deletes the subject's Homelab content and keeps the account: the
// binding, ownership and audit rows (accountBindingTables) and the provider
// evidence an erase keeps too. Live provider resources block it exactly as
// they block an erase, including the governed decommission admission. Kept
// binding rows are reported as datasets with action "kept"; evidence and
// backup/log copies are reported as retained. Redelivery is safe: a finished
// reset leaves nothing deletable and resolves to nothing held.
func (e *StoreExecutor) Reset(ctx context.Context, subjectRef, requestID string) (Outcome, error) {
	if e.EvidenceRetention <= 0 {
		return Outcome{}, BlockedError{Reason: ReasonEvidenceRetention}
	}
	principals, err := e.resolve(ctx, subjectRef)
	if err != nil {
		return Outcome{}, err
	}
	type held struct {
		p   Principal
		inv Inventory
	}
	var all []held
	var live []Principal
	for _, p := range principals {
		inv, err := e.Store.Inventory(ctx, p)
		if err != nil {
			return Outcome{}, atStage(stageInventory, err)
		}
		if inv.LiveResources > 0 {
			live = append(live, p)
			continue
		}
		all = append(all, held{p, inv})
	}
	if len(live) > 0 {
		e.decommissionLive(ctx, live, requestID)
		return Outcome{}, BlockedError{Reason: ReasonLiveResources}
	}
	if len(all) == 0 {
		return Outcome{}, ErrNothingHeld
	}

	var out Outcome
	now := e.now().UTC()
	evidence := map[string]bool{}
	kept := map[string]int64{}
	deletable := false
	for _, h := range all {
		for _, t := range h.inv.Tables {
			switch {
			case t.Evidence:
				evidence[t.Table] = true
			case t.Binding:
				kept[t.Table] += t.Rows
			default:
				deletable = true
			}
		}
	}
	if deletable {
		for _, h := range all {
			deleted, err := e.Store.Reset(ctx, h.p)
			if err != nil {
				return Outcome{}, atStage(stageReset, err)
			}
			for _, t := range h.inv.Tables {
				if n := deleted[t.Table]; n > 0 {
					out.Datasets = append(out.Datasets, contract.Dataset{ID: t.Table, Action: "deleted", Rows: n, Store: "postgres:kombify_runtime"})
				}
			}
		}
	}
	didDelete := len(out.Datasets) > 0
	for table, rows := range kept {
		out.Datasets = append(out.Datasets, contract.Dataset{ID: table, Action: contract.DatasetKept, Rows: rows, Store: "postgres:kombify_runtime"})
	}
	sort.Slice(out.Datasets, func(i, j int) bool { return out.Datasets[i].ID < out.Datasets[j].ID })
	for table := range evidence {
		out.Retained = append(out.Retained, contract.Retained{
			ID: table, Reason: "provider_execution_evidence", RetainedUntil: now.Add(e.EvidenceRetention),
		})
	}
	sort.Slice(out.Retained, func(i, j int) bool { return out.Retained[i].ID < out.Retained[j].ID })
	if !didDelete {
		return out, ErrNothingHeld
	}
	out.Retained = append(out.Retained,
		contract.Retained{ID: "postgres_backups", Reason: "backup_aging", RetainedUntil: now.Add(backupRetention)},
		contract.Retained{ID: "logs_and_error_telemetry", Reason: "log_retention", RetainedUntil: now.Add(logRetention)},
	)
	return out, nil
}
