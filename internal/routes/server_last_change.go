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

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
)

// The last verified change of a server, and undoing exactly that one. The server
// goes back to the state StackKits recorded before the change, and the
// homelab's saved setup goes back with it. The caller names the change it read;
// it never names a state to go back to. The server's owner and an agent that
// acts for them may do this without a further question (decision 5 of the
// agent equipment record): what is not known to be safe, and what would leave
// the owner a decision, is refused before anything starts, for every caller. An
// agent also needs a recent restore point, as for an OS update.

// ServerLastChanges judges and undoes the last change of a server.
// *orchestrator.Orchestrator implements it.
type ServerLastChanges interface {
	ChangeUndoBlocker(ctx context.Context, change orchestrator.LastChange) (string, error)
	StartedChangeUndo(ctx context.Context, change orchestrator.LastChange, jobID string) (*orchestrator.ChangeUndo, error)
	UndoLastChange(ctx context.Context, change orchestrator.LastChange, jobID, requestedBy string) (*orchestrator.ChangeUndo, error)
}

// ServerLastChangeRouteConfig backs the last change of one server.
type ServerLastChangeRouteConfig struct {
	// Changes is nil on an installation that cannot run a rollback.
	Changes ServerLastChanges
	// ActionCards names a governed action that runs on the server's stack.
	ActionCards *ServiceActionCards
}

const (
	lastChangeReasonUnavailable = "change_undo_unavailable"
	lastChangeReasonNotStarted  = "change_undo_not_started"
	// lastChangeIDField names the change that is the last one now.
	lastChangeIDField = "last_change_id"
	maxChangeIDLength = 128
)

type serverLastChange struct {
	ServerID string               `json:"server_id"`
	Change   *serverLastChangeRef `json:"change,omitempty"`
	Undo     serverLastChangeUndo `json:"undo"`
	// RestorePoint and AgentRestorePoint are the same two the maintenance impact
	// shows: only an agent needs one.
	RestorePoint      serverRestorePoint           `json:"restore_point"`
	AgentRestorePoint agentRestorePointRequirement `json:"agent_restore_point"`
}

// serverLastChangeRef is the change set that made what the server runs.
type serverLastChangeRef struct {
	ChangeID         string     `json:"change_id"`
	AppliedAt        *time.Time `json:"applied_at,omitempty"`
	RecordedAt       *time.Time `json:"recorded_at,omitempty"`
	StackKitsVersion string     `json:"stackkits_version,omitempty"`
}

// serverLastChangeUndo says whether the change can be undone now.
type serverLastChangeUndo struct {
	Available  bool   `json:"available"`
	ReasonCode string `json:"reason_code,omitempty"`
	Message    string `json:"message,omitempty"`
}

type serverLastChangeUndoAccepted struct {
	ServerID string `json:"server_id"`
	ChangeID string `json:"change_id"`
	JobID    string `json:"job_id"`
	Status   string `json:"status"`
}

// changeUndoRefusals say why a change is not undone.
var changeUndoRefusals = map[string]string{
	lastChangeReasonUnavailable:     "This Homelab cannot undo a change",
	jobs.ChangeUndoNone:             "No verified change is on record as the last thing that happened to this server, so there is nothing to undo",
	jobs.ChangeUndoNotLast:          "This is not the last change of the server",
	jobs.ChangeUndoRunning:          "A change of this server is running",
	jobs.ChangeUndoServerChanged:    "Something else changed this server after that change",
	jobs.ChangeUndoTooOld:           "The change is older than 24 hours, so Homelab no longer knows everything that happened on the server since",
	jobs.ChangeUndoServerUnknown:    "Homelab cannot tell what happened on this server since the change",
	jobs.ChangeUndoSetupUnknown:     "The setup from before the change is not on record",
	jobs.ChangeUndoStackKitsChanged: "The change also updated StackKits and the applications with it, and an older version may not read the data the newer one wrote",
	jobs.ChangeUndoStackKitsUnknown: "The change does not say which StackKits version ran before, so it is not known whether the earlier applications can read the data",
	jobs.ChangeUndoAppVersion:       "The change moved an application to another version, and the earlier one may not read the data the newer one wrote",
	jobs.ChangeUndoAppSettings:      "The change altered the settings of an application that stays, and it is not known whether the earlier settings fit its data",
	jobs.ChangeUndoAccess:           "Undoing the change would also change who can reach an application that stays",
	jobs.ChangeUndoSettings:         "The change also altered settings of the whole server",
	jobs.ChangeUndoSetupUndecided:   "An earlier rollback waits for the owner to decide about the saved setup",
	jobs.ChangeUndoServiceLocked:    "The owner locked a service of this homelab",
	jobs.ChangeUndoKeyReused:        "This Idempotency-Key started another undo",
	jobs.SavedSetupChangedMeanwhile: "The saved setup of this homelab was changed after that change, so undoing it would leave the owner a decision",
	jobs.SavedSetupChangeOpen:       "Another change of this homelab is still open",
	jobs.SavedSetupAddressChanged:   "The homelab had another address before the change, so undoing it would leave the owner a decision",
	jobs.SavedSetupSeveralServers:   "The saved setup covers several servers, and undoing takes back only one, so it would leave the owner a decision",
	maintenanceReasonRestorePoint:   "An agent needs a restore point of this server that is at most 24 hours old before it undoes a change; make one with create_server_restore_point and follow its action card until it is completed",
	maintenanceReasonNightlyBackup:  "An agent needs a nightly backup of this server that is at most 24 hours old before it undoes a change; the server makes it by itself",
}

func changeUndoRefusal(reason string) string {
	return firstNonEmpty(changeUndoRefusals[reason], "The last change of this server cannot be undone")
}

// lastServerChange reads which change made what the server runs, nil when that
// is not a verified change set, and the reason why it cannot be undone as far as
// the applied state says so.
func (h serverRuntimeHandlers) lastServerChange(ctx context.Context, server controlplane.ServerRuntime) (*serverLastChangeRef, string, error) {
	state, err := resolveServerAppliedState(ctx, h.appliedStates, h.store, server, h.now().UTC())
	if err != nil {
		return nil, "", err
	}
	switch state.Status {
	case appliedStateCurrent, appliedStateStale, appliedStateChanging:
	default:
		return nil, jobs.ChangeUndoNone, nil
	}
	reason := ""
	if state.Status == appliedStateChanging {
		reason = jobs.ChangeUndoRunning
	}
	if state.Source == nil || state.Source.Operation != jobs.StackKitLifecycleAdvancedChangeSet {
		return nil, firstNonEmpty(reason, jobs.ChangeUndoNone), nil
	}
	change := &serverLastChangeRef{ChangeID: state.Source.JobID, AppliedAt: state.AppliedAt, RecordedAt: state.RecordedAt}
	if state.Release != nil {
		change.StackKitsVersion = state.Release.Version
	}
	return change, reason, nil
}

func lastChangeOf(server controlplane.ServerRuntime, ownerID, changeID string) orchestrator.LastChange {
	return orchestrator.LastChange{TenantID: server.TenantID, OwnerID: ownerID, StackID: server.StackID, ServerID: server.ID, ChangeID: changeID}
}

// lastChangeRead names the last verified change of an owned server and says
// whether it can be undone. It sends nothing to the server.
func (h serverRuntimeHandlers) lastChangeRead(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.last-change.read")
	if err != nil || server == nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	ctx := e.Request.Context()
	unavailable := func(stage string, err error) error {
		httpx.RecordDependencyFailure(e, stage, err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the last change of this server", nil)
	}
	change, reason, err := h.lastServerChange(ctx, *server)
	if err != nil {
		return unavailable("servers.last_change.applied_state", err)
	}
	switch {
	case h.lastChanges.Changes == nil:
		reason = lastChangeReasonUnavailable
	case reason == "":
		ownerID, _, _ := authenticatedUser(e)
		if reason, err = h.lastChanges.Changes.ChangeUndoBlocker(ctx, lastChangeOf(*server, ownerID, change.ChangeID)); err != nil {
			return unavailable("servers.last_change.judge", err)
		}
	}
	out := serverLastChange{ServerID: server.ID, Change: change, Undo: serverLastChangeUndo{Available: reason == "", ReasonCode: reason},
		RestorePoint: h.restorePointOf(ctx, *server)}
	if reason != "" {
		out.Undo.Message = changeUndoRefusal(reason)
	}
	out.AgentRestorePoint = agentRestorePoint(out.RestorePoint)
	return httpx.Success(e, http.StatusOK, out)
}

// changeUndoJobID is the job of one request: the same Idempotency-Key for the
// same server is the same undo.
func changeUndoJobID(tenantID, ownerID, serverID, idempotencyKey string) string {
	scope := strings.Join([]string{"server-last-change-undo/v1", tenantID, ownerID, serverID, idempotencyKey}, "\x00")
	return "job-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(scope)).String()
}

// lastChangeUndo undoes the change the caller names, when it is still the last
// one. Who may start it is what the restore drill asks. An agent is refused
// before, while the owner turned changes by agents off (AgentActionGate).
func (h serverRuntimeHandlers) lastChangeUndo(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.last-change.undo")
	if err != nil || server == nil {
		return err
	}
	ownerID, _, _ := authenticatedUser(e)
	ctx, tenantID := e.Request.Context(), server.TenantID
	if authErr := authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, inventoryScope{tenantID: tenantID, ownerID: ownerID}, server.ID); authErr != nil {
		return writeInventoryHTTPError(e, authErr)
	}
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return httpx.BadRequest(e, "A bounded Idempotency-Key is required", nil)
	}
	changeID, ok := changeToUndo(e)
	if !ok {
		return httpx.BadRequest(e, "change_id must name the change that get_server_last_change shows", nil)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	refuse := func(reason string, details map[string]any) error {
		body := map[string]any{inventoryReasonCodeField: reason}
		for key, value := range details {
			body[key] = value
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, changeUndoRefusal(reason), body)
	}
	unavailable := func(stage string, err error, reason string) error {
		if err != nil {
			httpx.RecordDependencyFailure(e, stage, err)
		}
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The change was not undone", map[string]any{inventoryReasonCodeField: reason})
	}
	if h.lastChanges.Changes == nil {
		return unavailable("", nil, lastChangeReasonUnavailable)
	}
	accepted := func(undo orchestrator.ChangeUndo) error {
		return httpx.Success(e, http.StatusAccepted, serverLastChangeUndoAccepted{ServerID: server.ID, ChangeID: changeID, JobID: undo.JobID, Status: undo.State})
	}
	failed := func(err error) error {
		var refused *jobs.ChangeUndoRefusedError
		if errors.As(err, &refused) {
			return refuse(refused.Reason, nil)
		}
		if refusal := tenantguard.ExecutionRefusal(err); refusal != nil {
			return refusal
		}
		return unavailable("servers.last_change.undo", err, lastChangeReasonNotStarted)
	}
	change := lastChangeOf(*server, ownerID, changeID)
	jobID := changeUndoJobID(tenantID, ownerID, server.ID, idempotencyKey)
	// A lost answer: the first request's job, whatever the server did since.
	if started, err := h.lastChanges.Changes.StartedChangeUndo(ctx, change, jobID); err != nil {
		return failed(err)
	} else if started != nil {
		return accepted(*started)
	}
	if maintenanceErr := refuseDuringServerMaintenance(e, h.store, tenantID, controlplane.ServerMaintenanceScope{ServerID: server.ID, AgentID: server.WorkerID}); maintenanceErr != nil {
		return maintenanceErr
	}
	if cards := h.lastChanges.ActionCards; server.StackID != "" && cards != nil && cards.Authority != nil {
		conflict, conflictErr := cards.mutationConflict(ctx, tenantID, server.StackID, server.ID, "", "")
		if conflictErr != nil {
			return unavailable("servers.last_change.action_cards", conflictErr, lastChangeReasonNotStarted)
		}
		if conflict.CardID != "" {
			return mutationConflictError(e, conflict, "Another governed action of this server's stack is running")
		}
	}
	last, reason, err := h.lastServerChange(ctx, *server)
	switch {
	case err != nil:
		return unavailable("servers.last_change.applied_state", err, lastChangeReasonNotStarted)
	case reason != "":
		return refuse(reason, nil)
	case last.ChangeID != changeID:
		return refuse(jobs.ChangeUndoNotLast, map[string]any{lastChangeIDField: last.ChangeID})
	}
	// What makes the undo impossible comes before the restore point: nobody
	// should stop the applications for a backup that helps nothing.
	if reason, err = h.lastChanges.Changes.ChangeUndoBlocker(ctx, change); err != nil {
		return failed(err)
	} else if reason != "" {
		return refuse(reason, nil)
	}
	if agentOriginated(ctx) {
		point := h.restorePointOf(ctx, *server)
		if requirement := agentRestorePoint(point); !requirement.Met {
			return refuse(requirement.ReasonCode, map[string]any{"restore_point": point, "max_age_seconds": requirement.MaxAgeSeconds})
		}
	}
	principal := restoreDrillRequester(ctx, ownerID)
	undo, err := h.lastChanges.Changes.UndoLastChange(ctx, change, jobID, principal)
	if err != nil {
		return failed(err)
	}
	slog.InfoContext(ctx, "server_last_change_undo_requested", "server_id", server.ID, "tenant_id", tenantID, "owner_subject_id", ownerID,
		"requested_by", principal, "change_id", changeID, "job_id", undo.JobID)
	return accepted(*undo)
}

// changeToUndo reads the one field of the request, strictly.
func changeToUndo(e *httpx.Event) (string, bool) {
	raw, err := io.ReadAll(io.LimitReader(e.Request.Body, 1025))
	var request struct {
		ChangeID string `json:"change_id"`
	}
	if err != nil || len(raw) > 1024 || !exactJSONObjectKeys(raw, map[string]bool{"change_id": true}) || json.Unmarshal(raw, &request) != nil {
		return "", false
	}
	changeID := strings.TrimSpace(request.ChangeID)
	return changeID, changeID != "" && len(changeID) <= maxChangeIDLength
}
