package routes

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kombifyio/homelab/internal/backupjobs"
	"github.com/kombifyio/homelab/internal/routes/stacks"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/middleware"
)

// A restore drill proves that the newest backup of a server restores: StackKits
// restores it into a staging directory of its own, verifies the copy, removes it
// and checks that the live applications are unchanged. Homelab repeats it for
// every home by itself (backupjobs.RestoreChecker); these routes start that same
// test for one server on request and say how it stands. The server's owner and an
// agent that acts for them may start it without a further question: it changes no
// live data and stops no application (D-2026-12-21-17, D-2026-11-20-06).

// ServerRestoreDrills runs the restore test of one server.
// *backupjobs.RestoreChecker implements it.
type ServerRestoreDrills interface {
	Status(ctx context.Context, tenantID, ownerID, stackID, serverID string) (backupjobs.RestoreCheckStatus, error)
	StartNow(ctx context.Context, req backupjobs.RestoreCheckRequest) (backupjobs.RestoreCheckRun, string, error)
}

// ServerRestoreDrillRouteConfig backs the restore drill of one server.
type ServerRestoreDrillRouteConfig struct {
	// Drills is nil on an installation that cannot run the drill: without the
	// issuer of its Advanced capability or without a database.
	Drills ServerRestoreDrills
	// ActionCards names a governed action that runs on the server's stack.
	ActionCards *ServiceActionCards
}

const (
	restoreDrillReasonUnavailable = "restore_drill_unavailable"
	restoreDrillReasonNotStarted  = "restore_drill_not_started"
	// actionCardIDField names the governed action that is in the way.
	actionCardIDField = "action_card_id"
)

type serverRestoreDrill struct {
	ServerID       string                 `json:"server_id"`
	ProvenAt       *time.Time             `json:"proven_at,omitempty"`
	NewestBackupAt *time.Time             `json:"newest_backup_at,omitempty"`
	NextAt         *time.Time             `json:"next_at,omitempty"`
	Last           *serverRestoreDrillRun `json:"last,omitempty"`
	Run            serverRestoreDrillCan  `json:"run"`
}

// serverRestoreDrillRun is one drill.
type serverRestoreDrillRun struct {
	JobID      string     `json:"job_id"`
	Status     string     `json:"status"`
	ReasonCode string     `json:"reason_code,omitempty"`
	EndedAt    *time.Time `json:"ended_at,omitempty"`
}

// serverRestoreDrillCan says whether a drill can start now.
type serverRestoreDrillCan struct {
	Available  bool   `json:"available"`
	ReasonCode string `json:"reason_code,omitempty"`
}

type serverRestoreDrillAccepted struct {
	ServerID   string `json:"server_id"`
	JobID      string `json:"job_id"`
	Status     string `json:"status"`
	ReasonCode string `json:"reason_code,omitempty"`
}

// restoreDrillRead answers how the restore drills of an owned server stand.
func (h serverRuntimeHandlers) restoreDrillRead(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.restore-drill.read")
	if err != nil || server == nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	out := serverRestoreDrill{ServerID: server.ID, Run: serverRestoreDrillCan{ReasonCode: restoreDrillReasonUnavailable}}
	if h.restoreDrills.Drills == nil {
		return httpx.Success(e, http.StatusOK, out)
	}
	ownerID, _, _ := authenticatedUser(e)
	status, err := h.restoreDrills.Drills.Status(e.Request.Context(), server.TenantID, ownerID, server.StackID, server.ID)
	if err != nil {
		httpx.RecordDependencyFailure(e, "servers.restore_drill.status", err)
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the restore drills of this server", nil)
	}
	out.ProvenAt, out.NewestBackupAt, out.NextAt = status.ProvenAt, status.NewestBackupAt, status.NextAt
	out.Run = serverRestoreDrillCan{Available: status.Blocker == "", ReasonCode: status.Blocker}
	if last := status.Last; last != nil {
		out.Last = &serverRestoreDrillRun{JobID: last.JobID, Status: last.State, ReasonCode: last.Code, EndedAt: last.EndedAt}
	}
	return httpx.Success(e, http.StatusOK, out)
}

// restoreDrillJobID is the job of one request: the same Idempotency-Key for the
// same server is the same drill.
func restoreDrillJobID(tenantID, ownerID, serverID, idempotencyKey string) string {
	scope := strings.Join([]string{"server-restore-drill/v1", tenantID, ownerID, serverID, idempotencyKey}, "\x00")
	return "job-" + uuid.NewSHA1(uuid.NameSpaceOID, []byte(scope)).String()
}

// restoreDrillRequester is who the job records as having asked for the drill: an
// attested agent, the owner in person, or delegated:<owner> for a token or tool
// key that acts for them and names no agent. It decides nothing.
func restoreDrillRequester(ctx context.Context, ownerID string) string {
	principal, err := stacks.ActingPrincipal(ctx, ownerID)
	_, signed := middleware.VerifiedStepUpFromContext(ctx)
	if err != nil || signed && strings.HasPrefix(principal, "person:") && !middleware.OwnerInPerson(ctx) {
		return "delegated:" + ownerID
	}
	return principal
}

// restoreDrillRefusals say why no drill starts. A code that is missing here
// means that the server is not ready for one.
var restoreDrillRefusals = map[string]string{
	backupjobs.RestoreCheckNoHome:      "This server is not the server of a set-up homelab, so it has no backup to test",
	backupjobs.RestoreCheckRunning:     "A restore drill of this server is running",
	backupjobs.RestoreCheckRecent:      "A restore drill of this server ended less than 30 minutes ago",
	backupjobs.RestoreCheckProven:      "The last restore drill already restored the newest backup of this server",
	backupjobs.RestoreCheckTooMany:     "Other restore drills are running",
	jobs.RestoreCheckServerOff:         "This server is not connected",
	jobs.RestoreCheckHomeOff:           "The home server has to approve this drill and is not connected",
	jobs.RestoreCheckServerUnconfirmed: "The home server has to approve this drill, and nobody confirmed this server there yet",
	jobs.RestoreCheckServerBusy:        "Another operation is running on this server",
	jobs.RestoreCheckNoBackup:          "This server has reported no backup to test",
	jobs.RestoreCheckNeedsUpdate:       "The StackKits release of this server cannot run the drill",
	jobs.RestoreCheckRoomUnknown:       "This server has not reported its free disk space just now",
}

// restoreDrillRun starts the restore drill of an owned server. Who may start it
// is what the restore point asks: the owner in person on every plan, everyone
// else with the right to operate this server. An agent is refused before, while
// the owner turned changes by agents off (AgentActionGate).
func (h serverRuntimeHandlers) restoreDrillRun(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.restore-drill.run")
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
	e.Response.Header().Set("Cache-Control", "private, no-store")
	refuse := func(status int, code ksapi.ErrorCode, message, reason string) error {
		return httpx.Error(e, status, code, message, map[string]any{inventoryReasonCodeField: reason})
	}
	if h.restoreDrills.Drills == nil {
		return refuse(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "This Homelab cannot run a restore drill", restoreDrillReasonUnavailable)
	}
	principal := restoreDrillRequester(ctx, ownerID)
	if maintenanceErr := refuseDuringServerMaintenance(e, h.store, tenantID, controlplane.ServerMaintenanceScope{ServerID: server.ID, AgentID: server.WorkerID}); maintenanceErr != nil {
		return maintenanceErr
	}
	if cards := h.restoreDrills.ActionCards; server.StackID != "" && cards != nil && cards.Authority != nil {
		conflictID, conflictErr := cards.activeMutationCard(ctx, tenantID, server.StackID, "", "")
		if conflictErr != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
		}
		if conflictID != "" {
			return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, "Another governed action of this server's stack is running",
				map[string]any{inventoryReasonCodeField: serviceActionReasonActive, actionCardIDField: conflictID})
		}
	}
	request := backupjobs.RestoreCheckRequest{TenantID: tenantID, OwnerID: ownerID, StackID: server.StackID, ServerID: server.ID,
		JobID: restoreDrillJobID(tenantID, ownerID, server.ID, idempotencyKey), RequestedBy: principal}
	run, blocker, err := h.restoreDrills.Drills.StartNow(ctx, request)
	if err != nil {
		httpx.RecordDependencyFailure(e, "servers.restore_drill.start", err)
		return refuse(http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "The restore drill could not be started", restoreDrillReasonNotStarted)
	}
	if blocker != "" {
		return refuse(http.StatusConflict, ksapi.ErrCodeConflict, firstNonEmpty(restoreDrillRefusals[blocker], "This server is not ready for a restore drill"), blocker)
	}
	slog.InfoContext(ctx, "server_restore_drill_requested", "server_id", server.ID, "tenant_id", tenantID, "owner_subject_id", ownerID,
		"requested_by", principal, "job_id", run.JobID)
	return httpx.Success(e, http.StatusAccepted, serverRestoreDrillAccepted{ServerID: server.ID, JobID: run.JobID, Status: run.State, ReasonCode: run.Code})
}
