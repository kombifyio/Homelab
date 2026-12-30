package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kombifyio/homelab/internal/routes/stacks"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// Restoring the newest backup of a server over the live data of its
// applications, and undoing that. What was written since the backup is gone from
// the applications afterwards, so StackKits makes a snapshot of the live data
// first and restores nothing without it; undoing the restore puts that snapshot
// back. The server's owner and an agent that acts for them may do both without a
// further question (decision 5 of the agent equipment record). The caller names
// the backup it read, or the restore it undoes, and never any other state.

// ServerRestores judges, starts and undoes the restore of a server.
// *orchestrator.Orchestrator implements it.
type ServerRestores interface {
	ServerRestoreStatus(ctx context.Context, target orchestrator.ServerRestoreTarget, takenAt *time.Time) (orchestrator.ServerRestoreStatus, error)
	StartedServerRestore(ctx context.Context, request orchestrator.ServerRestoreRequest) (*orchestrator.ServerRestoreRun, error)
	StartServerRestore(ctx context.Context, request orchestrator.ServerRestoreRequest) (*orchestrator.ServerRestoreRun, error)
}

// ServerRestoreRouteConfig backs the restore of one server.
type ServerRestoreRouteConfig struct {
	// Restores is nil on an installation that cannot restore a server.
	Restores ServerRestores
	// ActionCards names a governed action that runs on the server's stack.
	ActionCards *ServiceActionCards
	// Features reads stackkit_decision_receipt. While it is on for the owner, a
	// restore waits for their signed answer, as one of their own does.
	Features stacks.DecisionReceiptFeatures
}

const (
	serverRestoreReasonUnavailable = "server_restore_unavailable"
	serverRestoreReasonNotStarted  = "server_restore_not_started"
	serverRestoreReasonNoBackup    = "backup_not_known"
	serverRestoreReasonPrincipal   = "stackkit_decision_principal_unknown"
	serverRestoreDecisionRequired  = "required"
	// serverRestoreScope is what a restore covers.
	serverRestoreScope = "all_application_data"
)

type serverRestore struct {
	ServerID string              `json:"server_id"`
	Backup   serverRestoreBackup `json:"backup"`
	Restore  serverRestoreCan    `json:"restore"`
	Last     *serverRestoreRun   `json:"last,omitempty"`
	Undo     serverRestoreUndo   `json:"undo"`
}

// serverRestoreBackup is the backup a restore would put back.
type serverRestoreBackup struct {
	State      string     `json:"state"`
	ReasonCode string     `json:"reason_code,omitempty"`
	TakenAt    *time.Time `json:"taken_at,omitempty"`
	AgeSeconds *int64     `json:"age_seconds,omitempty"`
	Scope      string     `json:"scope"`
}

// serverRestoreCan says whether something can start now.
type serverRestoreCan struct {
	Available  bool   `json:"available"`
	ReasonCode string `json:"reason_code,omitempty"`
	Message    string `json:"message,omitempty"`
}

// serverRestoreUndo names the restore that can be undone.
type serverRestoreUndo struct {
	Available  bool   `json:"available"`
	RestoreID  string `json:"restore_id,omitempty"`
	ReasonCode string `json:"reason_code,omitempty"`
	Message    string `json:"message,omitempty"`
}

// serverRestoreRun is one restore. RestoreID is its job.
type serverRestoreRun struct {
	RestoreID       string     `json:"restore_id"`
	Status          string     `json:"status"`
	ReasonCode      string     `json:"reason_code,omitempty"`
	Message         string     `json:"message,omitempty"`
	BackupTakenAt   *time.Time `json:"backup_taken_at,omitempty"`
	UndoneRestoreID string     `json:"undone_restore_id,omitempty"`
	StartedAt       *time.Time `json:"started_at,omitempty"`
	EndedAt         *time.Time `json:"ended_at,omitempty"`
}

type serverRestoreAccepted struct {
	ServerID        string     `json:"server_id"`
	JobID           string     `json:"job_id"`
	Status          string     `json:"status"`
	BackupTakenAt   *time.Time `json:"backup_taken_at,omitempty"`
	UndoneRestoreID string     `json:"undone_restore_id,omitempty"`
	// Decision is "required" while the job waits for the owner's signed answer.
	Decision string `json:"decision_receipt,omitempty"`
}

// serverRestoreRefusals say why a server is not restored.
var serverRestoreRefusals = map[string]string{
	serverRestoreReasonUnavailable:     "This Homelab cannot restore a server",
	serverRestoreReasonNoBackup:        "Homelab does not know the newest backup of this server",
	jobs.ServerRestoreKitUnsupported:   "StackKits can put a backup back over live data only on a Basement Kit",
	jobs.ServerRestoreRunning:          "A restore of this server is running",
	jobs.ServerRestoreChangeRunning:    "Another change of this homelab is running or still open",
	jobs.ServerRestoreUnresolved:       "Nobody can confirm how the last restore of this server ended, and its applications may be stopped. The owner can let the server finish it or take it back with the operation backup_restore_recover of the stack; the result of the restore's job holds the values it takes under backup",
	jobs.ServerRestoreBackupChanged:    "This server has another newest backup by now",
	jobs.ServerRestoreSafetyCopy:       "The newest backup is the copy the last restore made of the data that was live before it, so restoring it would only take that restore back",
	jobs.ServerRestoreNone:             "No restore replaced the data of this server, so there is nothing to undo",
	jobs.ServerRestoreNotLast:          "This is not the last restore of the server",
	jobs.ServerRestoreServerChanged:    "Something else changed this server after that restore",
	jobs.ServerRestoreTooOld:           "The restore is older than 24 hours, so Homelab no longer knows everything that happened on the server since",
	jobs.ServerRestoreServerUnknown:    "Homelab cannot tell what happens on this server",
	jobs.ServerRestoreServiceLocked:    "The owner locked a service of this homelab",
	jobs.ServerRestoreKeyReused:        "This Idempotency-Key started another restore",
	jobs.ServerRestoreNotStaged:        "The server could not read the backup or did not finish copying it in time; its live data is unchanged",
	jobs.ServerRestoreNotStarted:       "The restore ended before it touched live data",
	jobs.ServerRestoreRolledBack:       "The restore failed, and the server put the data back that was live before. It changed nothing, so nothing of it can be undone",
	jobs.RestoreCheckServerOff:         "This server is not connected",
	jobs.RestoreCheckServerBusy:        "Another operation is running on this server",
	jobs.RestoreCheckNoBackup:          "This server has no backup of its present setup yet",
	jobs.RestoreCheckNeedsUpdate:       "The StackKits release of this server cannot be restored from here",
	jobs.RestoreCheckRoomUnknown:       "This server has not reported its free disk space just now",
	jobs.RestoreCheckNoRoom:            "The disk of this server has no room for the copies a restore needs",
	jobs.RestoreCheckServerUnconfirmed: "Nobody confirmed this server yet",
}

func serverRestoreRefusal(reason string) string {
	return firstNonEmpty(serverRestoreRefusals[reason], "This server cannot be restored now")
}

func restoreTargetOf(server controlplane.ServerRuntime, ownerID string) orchestrator.ServerRestoreTarget {
	return orchestrator.ServerRestoreTarget{TenantID: server.TenantID, OwnerID: ownerID, StackID: server.StackID, ServerID: server.ID}
}

// serverRestoreRead says what a restore of an owned server would put back,
// whether it can start, how the last one stands and whether that one can be
// undone. It sends nothing to the server.
func (h serverRuntimeHandlers) serverRestoreRead(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.restore.read")
	if err != nil || server == nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	ctx := e.Request.Context()
	point := h.restorePointOf(ctx, *server)
	out := serverRestore{ServerID: server.ID, Backup: serverRestoreBackup{State: point.State, ReasonCode: point.ReasonCode, TakenAt: point.TakenAt, AgeSeconds: point.AgeSeconds, Scope: serverRestoreScope}}
	status := orchestrator.ServerRestoreStatus{RestoreBlocker: serverRestoreReasonUnavailable, UndoBlocker: serverRestoreReasonUnavailable}
	if h.restores.Restores != nil {
		ownerID, _, _ := authenticatedUser(e)
		if status, err = h.restores.Restores.ServerRestoreStatus(ctx, restoreTargetOf(*server, ownerID), point.TakenAt); err != nil {
			httpx.RecordDependencyFailure(e, "servers.restore.status", err)
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the restore of this server", nil)
		}
	}
	if status.RestoreBlocker == jobs.RestoreCheckNoBackup && point.State == restorePointUnknown {
		status.RestoreBlocker = serverRestoreReasonNoBackup
	}
	out.Restore = serverRestoreCan{Available: status.RestoreBlocker == "", ReasonCode: status.RestoreBlocker}
	out.Undo = serverRestoreUndo{Available: status.UndoBlocker == "", ReasonCode: status.UndoBlocker}
	if status.RestoreBlocker != "" {
		out.Restore.Message = serverRestoreRefusal(status.RestoreBlocker)
	}
	if status.UndoBlocker != "" {
		out.Undo.Message = serverRestoreRefusal(status.UndoBlocker)
	} else {
		out.Undo.RestoreID = status.UndoRestoreID
	}
	if last := status.Last; last != nil {
		out.Last = &serverRestoreRun{RestoreID: last.JobID, Status: last.State, ReasonCode: last.Reason, BackupTakenAt: last.BackupTakenAt,
			UndoneRestoreID: last.UndoneRestoreID, StartedAt: last.StartedAt, EndedAt: last.EndedAt}
		if last.Reason != "" {
			out.Last.Message = serverRestoreRefusal(last.Reason)
		}
	}
	return httpx.Success(e, http.StatusOK, out)
}

// serverRestoreRun puts the newest backup back over the live data, when it is
// still the one the caller read.
func (h serverRuntimeHandlers) serverRestoreRun(e *httpx.Event) error {
	return h.startServerRestore(e, "homelab.servers.restore.run", "backup_taken_at", "backup_taken_at must be the backup.taken_at that get_server_restore shows",
		func(value string, request *orchestrator.ServerRestoreRequest) bool {
			at, err := time.Parse(time.RFC3339Nano, value)
			request.BackupTakenAt = at.UTC()
			return err == nil && !at.IsZero()
		})
}

// serverRestoreUndo puts the data back that the last restore replaced.
func (h serverRuntimeHandlers) serverRestoreUndo(e *httpx.Event) error {
	return h.startServerRestore(e, "homelab.servers.restore.undo", "restore_id", "restore_id must name the restore that get_server_restore shows",
		func(value string, request *orchestrator.ServerRestoreRequest) bool {
			request.RestoreID = value
			return len(value) <= maxChangeIDLength
		})
}

// startServerRestore starts a restore or its undo. Who may start it is what the
// restore drill asks. An agent is refused before, while the owner turned changes
// by agents off (AgentActionGate).
func (h serverRuntimeHandlers) startServerRestore(e *httpx.Event, action, field, usage string, read func(string, *orchestrator.ServerRestoreRequest) bool) error {
	server, err := h.ownedServer(e, action)
	if err != nil || server == nil {
		return err
	}
	ownerID, _, _ := authenticatedUser(e)
	ctx := e.Request.Context()
	if authErr := authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, inventoryScope{tenantID: server.TenantID, ownerID: ownerID}, server.ID); authErr != nil {
		return writeInventoryHTTPError(e, authErr)
	}
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return httpx.BadRequest(e, "A bounded Idempotency-Key is required", nil)
	}
	request := orchestrator.ServerRestoreRequest{ServerRestoreTarget: restoreTargetOf(*server, ownerID), IdempotencyKey: idempotencyKey, RequestedBy: restoreDrillRequester(ctx, ownerID)}
	if value := oneStringField(e, field); value == "" || !read(value, &request) {
		return httpx.BadRequest(e, usage, nil)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	if h.restores.Restores == nil {
		return serverRestoreUnavailable(e, "", nil, serverRestoreReasonUnavailable)
	}
	request.DecisionPrincipal, err = stacks.DecisionReceiptPrincipal(ctx, h.restores.Features, ownerID)
	if errors.Is(err, stacks.ErrDecisionFlagUnavailable) {
		return serverRestoreUnavailable(e, "servers.restore.decision_flag", err, stacks.ReasonDecisionFlagUnavailable)
	}
	if err != nil {
		return httpx.Error(e, http.StatusForbidden, ksapi.ErrCodeForbidden, "The acting principal of this restore is unknown", map[string]any{inventoryReasonCodeField: serverRestoreReasonPrincipal})
	}
	// A lost answer: the first request's job, whatever the server did since.
	run, err := h.restores.Restores.StartedServerRestore(ctx, request)
	if err != nil {
		return serverRestoreFailed(e, err)
	}
	if run == nil {
		if refusal := h.refuseServerRestore(e, *server, request); refusal != nil {
			return refusal
		}
		if run, err = h.restores.Restores.StartServerRestore(ctx, request); err != nil {
			return serverRestoreFailed(e, err)
		}
		slog.InfoContext(ctx, "server_restore_requested", "server_id", server.ID, "tenant_id", server.TenantID, "owner_subject_id", ownerID,
			"requested_by", request.RequestedBy, "backup_taken_at", request.BackupTakenAt, "undone_restore_id", request.RestoreID, "job_id", run.JobID)
	}
	return httpx.Success(e, http.StatusAccepted, acceptedServerRestore(request, *run))
}

func acceptedServerRestore(request orchestrator.ServerRestoreRequest, run orchestrator.ServerRestoreRun) serverRestoreAccepted {
	out := serverRestoreAccepted{ServerID: request.ServerID, JobID: run.JobID, Status: run.State, UndoneRestoreID: request.RestoreID}
	if request.RestoreID == "" {
		out.BackupTakenAt = &request.BackupTakenAt
	}
	if request.DecisionPrincipal != "" {
		out.Decision = serverRestoreDecisionRequired
	}
	return out
}

// refuseServerRestore refuses a new restore during maintenance, while a governed
// action runs or its outcome is unsettled on this server, and when the newest
// backup is not the one that is named.
// It returns nil when none of them stands in the way.
func (h serverRuntimeHandlers) refuseServerRestore(e *httpx.Event, server controlplane.ServerRuntime, request orchestrator.ServerRestoreRequest) error {
	ctx := e.Request.Context()
	if err := refuseDuringServerMaintenance(e, h.store, server.TenantID, controlplane.ServerMaintenanceScope{ServerID: server.ID, AgentID: server.WorkerID}); err != nil {
		return err
	}
	if cards := h.restores.ActionCards; server.StackID != "" && cards != nil && cards.Authority != nil {
		conflict, err := cards.mutationConflict(ctx, server.TenantID, server.StackID, server.ID, "", "")
		if err != nil {
			return serverRestoreUnavailable(e, "servers.restore.action_cards", err, serverRestoreReasonNotStarted)
		}
		if conflict.CardID != "" {
			// A successful write of the shared 409 response returns nil.
			// This guard must also stop the caller from starting a restore.
			if err := mutationConflictError(e, conflict, "Another governed action of this server's stack is running"); err != nil {
				return err
			}
			return httpx.ErrResponseWritten
		}
	}
	if request.RestoreID != "" {
		return nil
	}
	point := h.restorePointOf(ctx, server)
	switch {
	case point.State == restorePointNone:
		return serverRestoreRefused(e, jobs.RestoreCheckNoBackup, nil)
	case point.State != restorePointAvailable || point.TakenAt == nil:
		return serverRestoreRefused(e, serverRestoreReasonNoBackup, nil)
	case !point.TakenAt.Equal(request.BackupTakenAt):
		return serverRestoreRefused(e, jobs.ServerRestoreBackupChanged, map[string]any{"newest_backup_taken_at": point.TakenAt})
	}
	return nil
}

func serverRestoreRefused(e *httpx.Event, reason string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	details[inventoryReasonCodeField] = reason
	return httpx.Reject(e, http.StatusConflict, ksapi.ErrCodeConflict, serverRestoreRefusal(reason), details)
}

func serverRestoreUnavailable(e *httpx.Event, stage string, err error, reason string) error {
	if err != nil {
		httpx.RecordDependencyFailure(e, stage, err)
	}
	return httpx.Reject(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The restore was not started; the live data of the server is unchanged", map[string]any{inventoryReasonCodeField: reason})
}

func serverRestoreFailed(e *httpx.Event, err error) error {
	var refused *jobs.ServerRestoreRefusedError
	if errors.As(err, &refused) {
		return serverRestoreRefused(e, refused.Reason, nil)
	}
	if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
		return refusal
	}
	return serverRestoreUnavailable(e, "servers.restore.start", err, serverRestoreReasonNotStarted)
}

// oneStringField reads a body that has exactly this one field, "" otherwise.
func oneStringField(e *httpx.Event, field string) string {
	raw, err := io.ReadAll(io.LimitReader(e.Request.Body, 1025))
	request := map[string]string{}
	if err != nil || len(raw) > 1024 || !exactJSONObjectKeys(raw, map[string]bool{field: true}) || json.Unmarshal(raw, &request) != nil {
		return ""
	}
	return strings.TrimSpace(request[field])
}
