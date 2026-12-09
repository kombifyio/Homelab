package routes

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/secrets"
)

// ---------------------------------------------------------------------------
// GET /api/v1/internal/runtime/backups
// ---------------------------------------------------------------------------

type runtimeBackupDay struct {
	Date  string `json:"date"`
	State string `json:"state"`
}

type runtimeBackupDrill struct {
	State      string     `json:"state"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
}

// runtimeBackupSchedule is the server's stack backup cadence. NextRunAt is
// the slot the backup scheduler dispatches next, present only while the
// schedule is enabled; a time in the past means that slot is due and not yet
// dispatched. It is the scheduler's own slot, never derived from the cadence.
type runtimeBackupSchedule struct {
	Cadence   string     `json:"cadence"`
	Enabled   bool       `json:"enabled"`
	LastRunAt *time.Time `json:"last_run_at,omitempty"`
	NextRunAt *time.Time `json:"next_run_at,omitempty"`
}

type runtimeBackupServer struct {
	ServerID string `json:"server_id"`
	// State is the Guard-observed freshness of the newest snapshot: fresh,
	// stale or unknown. A fresh snapshot never proves a restore works; the
	// restore drill says that.
	State          string              `json:"state"`
	ReasonCode     string              `json:"reason_code,omitempty"`
	LastSnapshotAt *time.Time          `json:"last_snapshot_at,omitempty"`
	PolicyMaxAge   string              `json:"policy_max_age,omitempty"`
	RestoreDrill   *runtimeBackupDrill `json:"restore_drill,omitempty"`
	// OffsiteConfigured is true when a managed off-site store is bound to the
	// server's stack. OffsiteStoredBytes is the measured size of that whole
	// repository, not of one run.
	OffsiteConfigured  bool                   `json:"offsite_configured"`
	OffsiteStoredBytes *int64                 `json:"offsite_stored_bytes,omitempty"`
	OffsiteMeasuredAt  *time.Time             `json:"offsite_measured_at,omitempty"`
	Schedule           *runtimeBackupSchedule `json:"schedule,omitempty"`
	// Recent is the outcome of the newest backup run per UTC day, newest first,
	// for the last days that had a run. A day without a run has no entry.
	Recent []runtimeBackupDay `json:"recent"`
	// LastRun is the newest finished backup job in the summary window.
	LastRun *runtimeBackupRun `json:"last_run,omitempty"`
	// LastFailure is the newest failed backup job in the summary window with
	// the step it stopped in and the error it recorded: the cause an owner
	// asks for when a backup fails. Absent when no run failed in the window.
	LastFailure *runtimeBackupRun `json:"last_failure,omitempty"`
	// VerifiedApply names the last verified Apply of the server the backup
	// observation belongs to.
	VerifiedApply runtimeBackupApply `json:"verified_apply"`
}

// runtimeBackupApply names the last verified Apply of a server: the same
// record and status rules as GET /api/v1/servers/{serverId}/applied-state
// (resolveServerAppliedState), so a reader can bind a backup observation to
// that Apply with an independent read. Only `status=current` may be relied
// on; every other status says why not, and the Apply's identity is present
// only when a verified Apply of this server is on record.
type runtimeBackupApply struct {
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code,omitempty"`
	// JobID identifies the Apply: the job whose verified result is on record
	// (the applied-state read's `source.job_id`), with its operation.
	JobID      string     `json:"job_id,omitempty"`
	Operation  string     `json:"operation,omitempty"`
	Generation *int64     `json:"apply_generation,omitempty"`
	PlanHash   string     `json:"plan_hash,omitempty"`
	VerifiedAt *time.Time `json:"verified_at,omitempty"`
	// SnapshotAfterApply is true when the newest snapshot the Guard observed
	// (`last_snapshot_at`) was taken at or after the Apply was verified, so it
	// belongs to this Apply and not to an earlier one.
	SnapshotAfterApply bool `json:"snapshot_after_apply"`
}

// backupApplyStore is the canonical server store's applied-state side the
// backup read names the Apply from.
type backupApplyStore interface {
	controlplane.AppliedStateReader
	appliedStateServers
	GetServerRuntime(ctx context.Context, tenantID, serverID string) (*controlplane.ServerRuntime, error)
}

// runtimeBackupRun names one finished backup job. Error is the bounded,
// single-line error the job recorded; it never carries secret material, which
// no stored command, log or receipt holds.
type runtimeBackupRun struct {
	JobID      string    `json:"job_id"`
	State      string    `json:"state"`
	FinishedAt time.Time `json:"finished_at"`
	Step       string    `json:"step,omitempty"`
	Error      string    `json:"error,omitempty"`
}

type runtimeBackups struct {
	runtimeMonitoringEnvelope
	Servers []runtimeBackupServer `json:"servers"`
}

func (h inventoryHandlers) httpInternalRuntimeBackups(e *httpx.Event) error {
	return h.serveCloudRead(e, runtimeBackupsSurface, h.serveRuntimeBackups)
}

func (h inventoryHandlers) serveRuntimeBackups(e *httpx.Event, ctx context.Context, scope inventoryScope) {
	app, reader, readScope, ok := h.monitoringReader(e, ctx, runtimeBackupsSurface, scope)
	if !ok {
		return
	}
	response, err := h.runtimeBackupsFor(ctx, app, reader, readScope, scope, "")
	if err != nil {
		h.writeCloudReadError(e, runtimeBackupsSurface, err)
		return
	}
	_ = e.JSON(http.StatusOK, response)
}

// runtimeBackupsFor is the one backup projection the private Cloud read and the
// owner/agent read (GET /api/v1/inventory/backups) serve. A non-empty serverID
// (already authorized by the caller) narrows it to that server.
func (h inventoryHandlers) runtimeBackupsFor(ctx context.Context, app *inventoryApplication, reader controlplane.InventoryMonitoringReader, readScope controlplane.InventoryReadScope, scope inventoryScope, serverID string) (runtimeBackups, error) {
	now := app.now().UTC()
	facts, err := reader.ListInventoryBackupFacts(ctx, readScope, serverID, now)
	if err != nil {
		return runtimeBackups{}, inventoryStoreError(err)
	}
	var views map[string]guardposture.View
	postureReadable := false
	if h.posture != nil {
		if read, readErr := h.posture.Views(ctx, scope.tenantID); readErr == nil {
			views, postureReadable = read, true
		}
	}
	response := runtimeBackups{runtimeMonitoringEnvelope: newRuntimeMonitoringEnvelope(now), Servers: make([]runtimeBackupServer, 0, len(facts))}
	applyStore, _ := app.read.(backupApplyStore)
	for _, fact := range facts {
		server := h.runtimeBackupServerFrom(fact, views, postureReadable)
		server.VerifiedApply = runtimeBackupApplyFor(ctx, applyStore, readScope.TenantID(), scope.ownerID, fact.ServerID, server.LastSnapshotAt, now)
		response.Servers = append(response.Servers, server)
	}
	return response, nil
}

// runtimeBackupApplyFor reads the server's last verified Apply. It names the
// Apply only to the server's owner, the same audience as the applied-state
// read (GET /api/v1/servers/{serverId}/applied-state); a household member or
// another delegated reader of the backup facts gets `owner_only`. A failed
// read leaves the Apply unavailable for that server and never fails the
// backup read, so the backup facts stay readable on their own.
func runtimeBackupApplyFor(ctx context.Context, store backupApplyStore, tenantID, readerID, serverID string, lastSnapshotAt *time.Time, now time.Time) runtimeBackupApply {
	unavailable := runtimeBackupApply{Status: appliedStateUnavailable}
	if store == nil {
		unavailable.ReasonCode = "applied_state_not_provisioned"
		return unavailable
	}
	server, err := store.GetServerRuntime(ctx, tenantID, serverID)
	if err != nil || server == nil {
		unavailable.ReasonCode = "applied_state_read_failed"
		return unavailable
	}
	if !serverRuntimeOwnedBy(*server, readerID) {
		unavailable.ReasonCode = "owner_only"
		return unavailable
	}
	state, err := resolveServerAppliedState(ctx, store, store, *server, now)
	if err != nil {
		unavailable.ReasonCode = "applied_state_read_failed"
		return unavailable
	}
	return runtimeBackupApplyFrom(state, lastSnapshotAt)
}

func runtimeBackupApplyFrom(state serverAppliedStateResponse, lastSnapshotAt *time.Time) runtimeBackupApply {
	apply := runtimeBackupApply{Status: state.Status, ReasonCode: state.ReasonCode}
	if state.VerifiedAt == nil {
		return apply
	}
	verifiedAt := state.VerifiedAt.UTC()
	apply.Generation, apply.PlanHash, apply.VerifiedAt = state.ApplyGeneration, state.PlanHash, &verifiedAt
	if state.Source != nil {
		apply.JobID, apply.Operation = safeLabel(state.Source.JobID, 256), safeLabel(state.Source.Operation, 128)
	}
	apply.SnapshotAfterApply = lastSnapshotAt != nil && !lastSnapshotAt.Before(verifiedAt)
	return apply
}

func (h inventoryHandlers) runtimeBackupServerFrom(fact controlplane.InventoryBackupFacts, views map[string]guardposture.View, postureReadable bool) runtimeBackupServer {
	server := runtimeBackupServer{
		ServerID: fact.ServerID, State: guardposture.RecoveryUnknown, ReasonCode: "posture_unavailable",
		OffsiteConfigured: fact.OffsiteConfigured, OffsiteStoredBytes: fact.StoredBytes, OffsiteMeasuredAt: fact.UsageMeasuredAt,
		Recent: []runtimeBackupDay{},
	}
	switch {
	case !postureReadable:
	case strings.TrimSpace(fact.WorkerID) == "":
		server.ReasonCode = "no_guard"
	default:
		view, ok := views[strings.TrimSpace(fact.WorkerID)]
		if !ok {
			view = h.posture.View(nil)
		}
		backup, drill := view.Recovery.Backup, view.Recovery.RestoreDrill
		server.State, server.ReasonCode = backup.State, backup.ReasonCode
		server.LastSnapshotAt, server.PolicyMaxAge = backup.LastSnapshotAt, backup.PolicyMaxAge
		server.RestoreDrill = &runtimeBackupDrill{State: drill.State, VerifiedAt: drill.VerifiedAt}
	}
	if fact.Schedule != nil {
		server.Schedule = &runtimeBackupSchedule{
			Cadence: fact.Schedule.Cadence, Enabled: fact.Schedule.Enabled,
			LastRunAt: fact.Schedule.LastRunAt, NextRunAt: fact.Schedule.NextRunAt,
		}
	}
	for _, day := range controlplane.SummarizeBackupRuns(fact.Runs, controlplane.BackupRunWindow) {
		server.Recent = append(server.Recent, runtimeBackupDay{Date: day.Date, State: day.State})
	}
	server.LastRun, server.LastFailure = lastBackupRuns(fact.Runs)
	return server
}

// lastBackupRuns picks the newest finished run and the newest failed run.
func lastBackupRuns(runs []controlplane.BackupRunFact) (last, failure *runtimeBackupRun) {
	for _, run := range runs {
		if last == nil || run.At.After(last.FinishedAt) {
			last = backupRunFrom(run)
		}
		if run.State == "failed" && (failure == nil || run.At.After(failure.FinishedAt)) {
			failure = backupRunFrom(run)
		}
	}
	return last, failure
}

func backupRunFrom(run controlplane.BackupRunFact) *runtimeBackupRun {
	out := &runtimeBackupRun{JobID: safeLabel(run.JobID, 256), State: safeState(run.State, "unknown"), FinishedAt: run.At.UTC(), Step: safeLabel(run.Step, 128)}
	if run.State == "failed" {
		// Redacted before folding and bounding, like every other job read, so
		// no truncation can split a secret pattern out of the redactor's reach.
		out.Error = boundedSingleLine(secrets.Redact(run.Error), 512)
	}
	return out
}

// boundedSingleLine folds whitespace and control characters into single
// spaces and bounds the result, so a recorded multi-line error reads as one
// sentence in a card or a chat answer.
func boundedSingleLine(value string, limit int) string {
	value = strings.Join(strings.FieldsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if len(value) <= limit {
		return value
	}
	cut := value[:limit]
	for !utf8.ValidString(cut) && len(cut) > 0 {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}
