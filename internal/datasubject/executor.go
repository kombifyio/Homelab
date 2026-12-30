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
	// ReasonLiveResources: an active lease, a provisioned server, an app
	// workload at a provider or an off-site copy of a home still exists.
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
	// ReasonNotWithdrawn: a public address or a certificate of the person's homes
	// is not taken back yet. Only their rows say what to take back, so nothing is
	// deleted before.
	ReasonNotWithdrawn = "homelab_addresses_not_withdrawn"
)

// datasetRetained is what stays without a known end: a tenant that other rows
// still need although nobody else is known in it, and records in a tenant of
// others that name the person as who acted, for example who approved a change.
// contract.Retained needs an end date, and nothing ends these at a date, so they
// are datasets with their number of rows and never appear there.
const (
	datasetRetained = "retained"
	datasetExported = "exported"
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
	// leaves them to the account routine.
	Binding bool
}

// Inventory is what the store holds for one principal.
type Inventory struct {
	Tables []TableRows
	// LiveResources counts active leases, provisioned servers, app workloads at
	// a provider and the off-site stores of homes that are not emptied yet.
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
// a subject still owns in one tenant and returns the admitted lease ids.
// Provider teardown completes asynchronously; the request stays blocked until
// the store no longer counts a live resource. accountEnds is true only for the
// confirmed erasure of the account. A Homelab product reset comes here with
// accountEnds false: it leaves backup stores and access alone, sets no
// reset-derived deadline, neither shortens nor extends any existing download
// window (confirmed home or contract end is a separate event), releases no Home
// Assistant copy, and never records an account_erasure proof in the lease
// journal.
type SubjectDecommissioner interface {
	DecommissionSubject(ctx context.Context, p Principal, requestID string, accountEnds bool) ([]string, error)
}

// SubjectWithdrawer takes back what a third party still publishes for the
// person's homes in one tenant: their public addresses and certificates. It is
// safe to repeat.
type SubjectWithdrawer interface {
	WithdrawErasedSubject(ctx context.Context, p Principal) error
}

// StoreExecutor implements Executor over a Directory and a Store.
type StoreExecutor struct {
	Directory Directory
	Store     Store
	// Decommissioner removes the subject's managed provider resources when an
	// erase finds them live. Without it an erase only reports them blocked.
	Decommissioner SubjectDecommissioner
	// Withdrawer takes back public addresses and certificates before the rows
	// that name them are deleted. Without it nothing is published for a person.
	Withdrawer SubjectWithdrawer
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

// ExportCounter counts the rows the account export answers with, per table.
type ExportCounter interface {
	ExportRows(ctx context.Context, p Principal) (map[string]int64, error)
}

// Export says what Homelab holds for the subject. The rows themselves do not
// travel in the receipt: Cloud reads them as the signed-in person
// (AccountExporter) and puts them into the one archive of the account.
func (e *StoreExecutor) Export(ctx context.Context, subjectRef string) (Outcome, error) {
	ctx = context.WithValue(ctx, processorInventoryKind{}, true)
	principals, err := e.resolve(ctx, subjectRef)
	if err != nil {
		return Outcome{}, err
	}
	counter, ok := e.Store.(ExportCounter)
	if !ok {
		return Outcome{}, BlockedError{Reason: "homelab_export_delivery_unavailable"}
	}
	held := map[string]int64{}
	for _, p := range principals {
		rows, err := counter.ExportRows(ctx, p)
		if err != nil {
			return Outcome{}, atStage(stageInventory, err)
		}
		for table, n := range rows {
			held[table] += n
		}
	}
	var out Outcome
	for _, table := range slices.Sorted(maps.Keys(held)) {
		out.Datasets = append(out.Datasets, contract.Dataset{ID: table, Action: datasetExported, Rows: held[table], Store: "postgres:kombify_runtime"})
	}
	if len(out.Datasets) == 0 {
		return Outcome{}, ErrNothingHeld
	}
	return out, nil
}

// Erase deletes the subject's control-plane rows. Live provider resources block
// it before anything is deleted: the erase first admits the governed
// decommission of the subject's managed leases, then answers blocked until
// provider absence is proven, and Cloud redelivers. Backups, logs and provider
// evidence are reported as retained with retained_until, never as erased.
// Redelivery is safe: a finished erasure leaves no erasable row and resolves
// to nothing held, and a lease already handed to provider control is not
// admitted again. A tenant that stays although nobody else is known in it is
// reported as a retained dataset, because the id of a personal tenant embeds the
// subject, and the log names the tables that keep it. So are the records of a
// tenant with other people. Neither has a retained_until.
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
		e.decommissionLive(ctx, live, requestID, true)
		return Outcome{}, BlockedError{Reason: ReasonLiveResources}
	}

	for i, h := range all {
		if err := e.withdraw(ctx, i, h.p, requestID); err != nil {
			return Outcome{}, err
		}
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
	tenantKept := int64(0)
	records := map[string]int64{}
	for i, h := range all {
		erased, err := e.Store.Erase(ctx, h.p)
		if err != nil {
			return Outcome{}, atStage(stageDelete, err)
		}
		if erased.TenantKept {
			tenantKept++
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
	didDelete := len(out.Datasets) > 0
	if tenantKept > 0 {
		// Nothing deletes the tenant by itself: its directory entry stays, so
		// the next erasure request takes it up again.
		records[tenantTable] += tenantKept
	}
	for _, table := range slices.Sorted(maps.Keys(records)) {
		out.Datasets = append(out.Datasets, contract.Dataset{ID: table, Action: datasetRetained, Rows: records[table], Store: "postgres:kombify_runtime"})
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
func (e *StoreExecutor) decommissionLive(ctx context.Context, live []Principal, requestID string, accountEnds bool) {
	if e.Decommissioner == nil {
		return
	}
	event := "datasubject_reset_decommission_"
	if accountEnds {
		event = "datasubject_erase_decommission_"
	}
	for i, p := range live {
		admitted, err := e.Decommissioner.DecommissionSubject(ctx, p, requestID, accountEnds)
		if err != nil {
			// The tenant id of a personal tenant embeds the subject, so it is
			// never logged; the request id and the principal's position in
			// the directory order correlate.
			slog.Error(event+"refused",
				"request_id", requestID, "principal", i, "admitted", len(admitted),
				"refusals", refusalReasons(err), "error_class", failureClass(err))
			continue
		}
		slog.Info(event+"admitted",
			"request_id", requestID, "principal", i, "admitted", len(admitted))
	}
}

// withdraw blocks the request while something is still published for the person.
func (e *StoreExecutor) withdraw(ctx context.Context, i int, p Principal, requestID string) error {
	if e.Withdrawer == nil {
		return nil
	}
	err := e.Withdrawer.WithdrawErasedSubject(ctx, p)
	if err == nil {
		return nil
	}
	// As in decommissionLive: never the tenant id, and not the error's text,
	// because it can name an address of the person.
	slog.Error("datasubject_erase_withdrawal_failed",
		"request_id", requestID, "principal", i, "refusals", refusalReasons(err), "error_class", failureClass(err))
	return BlockedError{Reason: ReasonNotWithdrawn}
}

// Reset deletes the subject's Homelab content and keeps the account: the
// binding, ownership and audit rows (accountBindingTables) and the provider
// evidence an erase keeps too. Live provider resources and unwiped backup
// stores block it until they are gone, admitting governed decommission with
// accountEnds false so a reset leaves backup stores and personal download
// access alone (confirmed home or contract end starts the 30-day window
// separately), releases no Home Assistant copy, and records product_reset
// instead of account_erasure in the lease journal. Kept binding rows are
// reported as datasets with action "kept"; evidence and backup/log copies are
// reported as retained. Redelivery is safe: a finished reset leaves nothing
// deletable and resolves to nothing held.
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
		e.decommissionLive(ctx, live, requestID, false)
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
		for i, h := range all {
			if err := e.withdraw(ctx, i, h.p, requestID); err != nil {
				return Outcome{}, err
			}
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
