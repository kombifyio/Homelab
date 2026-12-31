package routes

import (
	"context"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kombifyio/homelab/internal/protection"
	"github.com/kombifyio/homelab/internal/storagerisk"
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

// runtimeBackupRemoteCopy is the copy of the home's backup in the store that
// comes with its owner's plan. State is not_included, pending, running,
// present, paused or ending. Only a finished copy counts: before it, state is
// pending or running and no copy is named.
type runtimeBackupRemoteCopy struct {
	State          string     `json:"state"`
	Cadence        string     `json:"cadence,omitempty"`
	PhotosIncluded bool       `json:"photos_included"`
	FirstCopyAt    *time.Time `json:"first_copy_at,omitempty"`
	LastCopyAt     *time.Time `json:"last_copy_at,omitempty"`
	SizeBytes      *int64     `json:"size_bytes,omitempty"`
	// HomeRecordAt is the newest copy a lost home can come back from.
	HomeRecordAt *time.Time `json:"home_record_at,omitempty"`
	// NextCopyAt is the next try, present while the plan includes the copy.
	NextCopyAt *time.Time `json:"next_copy_at,omitempty"`
	// LastFailureAt is present while the newest try failed; the reason is
	// server_unreachable or failed.
	LastFailureAt     *time.Time `json:"last_failure_at,omitempty"`
	LastFailureReason string     `json:"last_failure_reason,omitempty"`
	// WaitingForUpdate: the copies start with the server's next update.
	WaitingForUpdate bool `json:"waiting_for_update"`
	// KeptUntil is when the copies of an ended plan are deleted.
	KeptUntil *time.Time `json:"kept_until,omitempty"`
	// OwnHardware: the copies are encrypted with the server's own key.
	// RecoveryKeyMissing then says that only that server can open them.
	OwnHardware        bool                       `json:"own_hardware"`
	RecoveryKeyMissing bool                       `json:"recovery_key_missing"`
	Photos             []runtimeBackupRemotePhoto `json:"photos"`
}

// runtimeBackupRemotePhoto is the copy of one photo library. State is
// succeeded, running, failed or waiting-for-first-copy.
type runtimeBackupRemotePhoto struct {
	App        string     `json:"app"`
	Component  string     `json:"component"`
	State      string     `json:"state"`
	LastCopyAt *time.Time `json:"last_copy_at,omitempty"`
	SizeBytes  int64      `json:"size_bytes"`
}

func runtimeBackupRemoteCopyFrom(fact *controlplane.RemoteCopyFact) *runtimeBackupRemoteCopy {
	if fact == nil {
		return nil
	}
	out := &runtimeBackupRemoteCopy{
		State: fact.State, Cadence: fact.Cadence, PhotosIncluded: fact.Photos,
		FirstCopyAt: fact.FirstCopyAt, LastCopyAt: fact.LastCopyAt, SizeBytes: fact.SizeBytes, HomeRecordAt: fact.HomeRecordAt, NextCopyAt: fact.NextCopyAt,
		LastFailureAt: fact.FailedAt, LastFailureReason: fact.FailureReason, WaitingForUpdate: fact.WaitingForUpdate, KeptUntil: fact.KeptUntil,
		OwnHardware: fact.OwnHardware, RecoveryKeyMissing: fact.RecoveryKeyMissing, Photos: []runtimeBackupRemotePhoto{},
	}
	for _, library := range fact.PhotoCopies {
		out.Photos = append(out.Photos, runtimeBackupRemotePhoto{App: safeLabel(library.App, 128), Component: safeLabel(library.Component, 128),
			State: safeState(library.State, "unknown"), LastCopyAt: library.LastCopyAt, SizeBytes: library.SizeBytes})
	}
	return out
}

// runtimeBackupSchedule is the rhythm of the remote copies while the plan
// includes them; each one also takes a backup on the server. The server's own
// nightly backup is not part of it. NextRunAt is the slot dispatched next; a
// time in the past means that slot is due and not yet dispatched.
type runtimeBackupSchedule struct {
	Cadence   string     `json:"cadence"`
	Enabled   bool       `json:"enabled"`
	LastRunAt *time.Time `json:"last_run_at,omitempty"`
	NextRunAt *time.Time `json:"next_run_at,omitempty"`
	// RemoteCopyDeniedAt is the newest slot when admission refused it: no
	// remote copy was made then, and LastRunAt did not move.
	RemoteCopyDeniedAt     *time.Time `json:"remote_copy_denied_at,omitempty"`
	RemoteCopyDeniedReason string     `json:"remote_copy_denied_reason,omitempty"`
}

type runtimeBackupServer struct {
	PhotoProtection []guardposture.PhotoProtection `json:"photo_protection"`
	ServerID        string                         `json:"server_id"`
	// State is the Guard-observed freshness of the newest snapshot: fresh,
	// stale or unknown. A fresh snapshot never proves a restore works; the
	// restore drill says that.
	State          string              `json:"state"`
	ReasonCode     string              `json:"reason_code,omitempty"`
	LastSnapshotAt *time.Time          `json:"last_snapshot_at,omitempty"`
	PolicyMaxAge   string              `json:"policy_max_age,omitempty"`
	RestoreDrill   *runtimeBackupDrill `json:"restore_drill,omitempty"`
	// RemoteCopy is absent while nothing is known about the home's plan.
	RemoteCopy *runtimeBackupRemoteCopy `json:"remote_copy,omitempty"`
	// OffsiteConfigured is true once a finished remote copy exists that can
	// still be read. OffsiteStoredBytes is the measured size of the whole
	// store, not of one copy. RemoteCopyMaxBytes is the fixed size the plan's
	// remote copy may reach, the limit that size is admitted against; it is
	// absent without a fixed limit.
	OffsiteConfigured  bool                   `json:"offsite_configured"`
	OffsiteStoredBytes *int64                 `json:"offsite_stored_bytes,omitempty"`
	OffsiteMeasuredAt  *time.Time             `json:"offsite_measured_at,omitempty"`
	RemoteCopyMaxBytes *int64                 `json:"remote_copy_max_bytes,omitempty"`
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
	ApplyHash  string `json:"apply_result_hash,omitempty"`
	workloads  map[string]bool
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
	// Homes is the verdict about each whole home, made for its owner only. It is
	// absent when none could be made and when the read names one server: a home
	// without a verdict is never to be taken for a protected one.
	Homes []protection.Verdict `json:"homes,omitempty"`
	// StorageRisks is what is at risk on the storage of those homes, the most
	// urgent first (storagerisk.Fact). It is absent when Homes is: an absent
	// list is never to be taken for storage without a risk.
	StorageRisks []storagerisk.Fact    `json:"storage_risks,omitzero"`
	Servers      []runtimeBackupServer `json:"servers"`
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
		server.PhotoProtection = server.VerifiedApply.photos(views[strings.TrimSpace(fact.WorkerID)], scope.ownerID, fact.ServerID)
		response.Servers = append(response.Servers, server)
	}
	if serverID == "" {
		response.Homes, response.StorageRisks = h.homeVerdicts(ctx, app, scope, facts, response.Servers, views, postureReadable, storageDisks(ctx, reader, readScope, now))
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

func (a runtimeBackupApply) photos(v guardposture.View, owner, server string) []guardposture.PhotoProtection {
	var verified time.Time
	if a.Status == appliedStateCurrent && a.VerifiedAt != nil {
		verified = *a.VerifiedAt
	}
	return v.OwnerPhotos(owner, server, a.PlanHash, a.ApplyHash, verified, a.workloads)
}

func runtimeBackupApplyFrom(state serverAppliedStateResponse, lastSnapshotAt *time.Time) runtimeBackupApply {
	apply := runtimeBackupApply{Status: state.Status, ReasonCode: state.ReasonCode}
	if state.VerifiedAt == nil {
		return apply
	}
	apply.ApplyHash = state.ApplyResultHash
	apply.workloads = map[string]bool{}
	for _, workload := range state.Workloads {
		if workload.State == "applied" {
			apply.workloads[workload.WorkloadRef] = true
		}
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
		RemoteCopy: runtimeBackupRemoteCopyFrom(fact.RemoteCopy), Recent: []runtimeBackupDay{},
	}
	if limit := fact.RemoteCopyMaxBytes; limit != nil && *limit > 0 {
		server.RemoteCopyMaxBytes = limit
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
			RemoteCopyDeniedAt:     fact.Schedule.RemoteCopyDeniedAt,
			RemoteCopyDeniedReason: safeLabel(fact.Schedule.RemoteCopyDeniedReason, 128),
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
