package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/guardposture"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/jobs"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	rilaction "github.com/kombifyio/homelab/pkg/ril/actioncontract"
	"github.com/kombifyio/homelab/pkg/ril/actions"
	"github.com/kombifyio/homelab/pkg/ril/primitives"
	"github.com/kombifyio/homelab/pkg/serverregistry"
)

// A restore point is the newest backup snapshot a server recorded. A person or
// an agent reads it before an application or its data is changed, and makes
// one when it is missing or old. It covers the data of the applications in the
// backup, not the operating system, so it undoes no OS update and no restart.
// This file adds no backup engine: the read is the backup record the server's
// Guard last reported (the same record the server detail and get_backup_status
// show), and the operation is the governed run-backup card the managed service
// action `backup` already runs. Two other actions ask for a restore point when an
// agent starts them: an OS update and undoing the last change
// (agentRestorePoint).

// ServerRestorePointPosture reads the backup record one Guard last reported and
// judges its age. *guardposture.Service implements it.
type ServerRestorePointPosture interface {
	// Posture is the stored record, or nil when the Guard never reported.
	Posture(ctx context.Context, tenantID, workerID string) (*guardposture.Posture, error)
	View(posture *guardposture.Posture) guardposture.View
}

// ServerRestorePointRouteConfig backs the restore point of one server. A part
// that is missing leaves the read on unknown and the operation refused; it
// never turns into a restore point.
type ServerRestorePointRouteConfig struct {
	// Posture is nil in editions that run no Guard posture.
	Posture ServerRestorePointPosture
	// ActionCards is the governed action-card path of the managed service
	// actions. The operation creates the same run-backup card on it.
	ActionCards *ServiceActionCards
	// Stacks reads the stack a server runs.
	Stacks controlplane.StackStore
}

// States of the restore point read.
const (
	restorePointAvailable = "available"
	restorePointNone      = "none"
	restorePointUnknown   = "unknown"
)

// Stable reasons of the restore point routes.
const (
	restorePointReasonNoGuard            = "no_guard"
	restorePointReasonPostureUnavailable = "posture_unavailable"
	restorePointReasonUnavailable        = "restore_point_unavailable"
	restorePointReasonNoStack            = "restore_point_stack_unavailable"
	restorePointReasonNoPlan             = "restore_point_plan_unavailable"
	restorePointReasonManagedCustody     = "managed_backup_custody"
	// The server reported that its backup repository is not the configured
	// one or that its source policy drifted. StackKits still lists the
	// snapshots it recorded and refuses a new one.
	restorePointReasonNotReady = "backup_repository_not_ready"
	restorePointReasonRecent   = "restore_point_recent"
)

// restorePointWait is how long after a backup of a server no further restore
// point is made: after a backup card of the server ended, whatever its outcome,
// and after the snapshot the read shows. The Guard reports its backups every
// second observation, about every 30 minutes, so the read shows the last one
// before another is made. A backup stops the applications that write to the
// backed-up data, also one that fails afterwards. The server keeps one snapshot
// per day: a second one on the same day can replace the earlier one of that
// day.
const restorePointWait = 30 * time.Minute

// serverRestorePoint is the newest restore point of one server. It carries the
// time the snapshot was recorded and nothing that addresses or opens the
// backup: no snapshot id, repository, bucket or credential.
type serverRestorePoint struct {
	ServerID     string                   `json:"server_id"`
	State        string                   `json:"state"`
	ReasonCode   string                   `json:"reason_code,omitempty"`
	TakenAt      *time.Time               `json:"taken_at,omitempty"`
	AgeSeconds   *int64                   `json:"age_seconds,omitempty"`
	Freshness    string                   `json:"freshness,omitempty"`
	PolicyMaxAge string                   `json:"policy_max_age,omitempty"`
	ObservedAt   *time.Time               `json:"observed_at,omitempty"`
	Create       serverRestorePointCreate `json:"create"`
}

// serverRestorePointCreate says whether a restore point can be made by hand.
type serverRestorePointCreate struct {
	Available  bool   `json:"available"`
	ReasonCode string `json:"reason_code,omitempty"`
}

// serverRestorePointAccepted names the governed card of the backup.
type serverRestorePointAccepted struct {
	ServerID     string `json:"server_id"`
	ActionCardID string `json:"action_card_id"`
	// JobID is the card's execution identity, as for the managed service
	// actions; the result is the card's evidence (get_action_card).
	JobID  string `json:"job_id"`
	Status string `json:"status"`
}

// serverMaintenanceImpactView is the maintenance impact with the server's
// newest restore point beside it. The restore point is no part of the impact
// digest. It does not undo the update or the restart: it tells the person or
// agent whether the application data has a recent copy.
type serverMaintenanceImpactView struct {
	*controlplane.ServerMaintenanceImpact
	RestorePoint serverRestorePoint `json:"restore_point"`
	// AgentRestorePoint is set for an OS update only, whoever reads it.
	AgentRestorePoint *agentRestorePointRequirement `json:"agent_restore_point,omitempty"`
}

// agentRestorePointMaxAge is how old the newest restore point may be when an
// agent starts an OS update or undoes the last change.
const agentRestorePointMaxAge = 24 * time.Hour

// agentRestorePointRequirement says whether an agent may start an OS update or
// undo the last change now as far as the restore point goes. The read of each
// shows it and the action enforces it, so the two cannot drift apart.
type agentRestorePointRequirement struct {
	Met           bool   `json:"met"`
	MaxAgeSeconds int64  `json:"max_age_seconds"`
	ReasonCode    string `json:"reason_code,omitempty"`
}

// agentRestorePoint judges the restore point an agent needs before it starts an
// OS update or undoes the last change. Everything but a restore point known to be recent enough
// is a refusal, an unknown backup state included. A server that makes its own
// nightly backup has its own reason, because no agent can make one there.
func agentRestorePoint(point serverRestorePoint) agentRestorePointRequirement {
	out := agentRestorePointRequirement{MaxAgeSeconds: int64(agentRestorePointMaxAge / time.Second)}
	switch {
	case point.State == restorePointAvailable && point.AgeSeconds != nil && *point.AgeSeconds <= out.MaxAgeSeconds:
		out.Met = true
	case point.Create.ReasonCode == restorePointReasonManagedCustody:
		out.ReasonCode = maintenanceReasonNightlyBackup
	default:
		out.ReasonCode = maintenanceReasonRestorePoint
	}
	return out
}

// restorePointOf is the newest restore point of one server and whether one can
// be made by hand now.
func (h serverRuntimeHandlers) restorePointOf(ctx context.Context, server controlplane.ServerRuntime) serverRestorePoint {
	out, notReady := h.restorePointObserved(ctx, server)
	out.Create.ReasonCode = h.restorePointCreateReason(server)
	if out.Create.ReasonCode == "" && notReady {
		// StackKits refuses a snapshot into a repository that is not ready.
		out.Create.ReasonCode = restorePointReasonNotReady
	}
	out.Create.Available = out.Create.ReasonCode == ""
	return out
}

// restorePointObserved judges the newest restore point of one server from the
// backup record its Guard last reported. Only a snapshot that a current,
// readable report of this server names, from a repository the server calls
// ready, is available. A server that reported that it has recorded none for its
// current backup configuration has none; that does not prove that no older
// snapshot exists. Everything else is unknown with its reason: no Guard, no
// report, a report that is too old, a failed read of the backups (also when an
// older snapshot is known from before), a repository that is not ready and a store
// that cannot be read. notReady is true only when a current report says that
// the repository is not ready.
func (h serverRuntimeHandlers) restorePointObserved(ctx context.Context, server controlplane.ServerRuntime) (out serverRestorePoint, notReady bool) {
	out = serverRestorePoint{ServerID: server.ID, State: restorePointUnknown, ReasonCode: restorePointReasonPostureUnavailable}
	workerID := strings.TrimSpace(server.WorkerID)
	if workerID == "" {
		out.ReasonCode = restorePointReasonNoGuard
		return out, false
	}
	if h.restorePoints == nil || h.restorePoints.Posture == nil {
		return out, false
	}
	posture, err := h.restorePoints.Posture.Posture(ctx, server.TenantID, workerID)
	if err != nil {
		slog.WarnContext(ctx, "server_restore_point_read_failed", "server_id", server.ID, "error", err.Error())
		return out, false
	}
	if posture != nil && (posture.ServerID != server.ID || posture.OwnerSubjectID != server.OwnerSubjectID) {
		// The record is kept by worker. One that was reported for another
		// server or another owner says nothing about this server.
		posture = nil
	}
	backup := h.restorePoints.Posture.View(posture).Recovery.Backup
	out.PolicyMaxAge = backup.PolicyMaxAge
	if posture == nil || posture.Backup.Status == "" {
		out.ReasonCode = firstNonEmpty(backup.ReasonCode, guardposture.ReasonNotObserved)
		return out, false
	}
	if reported := posture.Backup.ReportedAt.UTC(); !reported.IsZero() {
		out.ObservedAt = &reported
	}
	if posture.Backup.Status != guardposture.ObservationObserved {
		// The server could not read its backups. A snapshot it named in an
		// earlier report is not read as current.
		out.ReasonCode = firstNonEmpty(backup.ReasonCode, guardposture.ReasonObservationFailed)
		return out, false
	}
	if backup.ReasonCode == guardposture.ReasonObservationStale {
		// A report that is too old decides nothing: neither a restore point nor
		// that there is none.
		out.ReasonCode = guardposture.ReasonObservationStale
		return out, false
	}
	if !posture.Backup.Ready {
		// StackKits lists the snapshots it recorded also for a repository that
		// is not the configured one or whose source policy drifted. Such a
		// snapshot is not read as a restore point.
		out.ReasonCode = restorePointReasonNotReady
		return out, true
	}
	switch backup.State {
	case guardposture.BackupFresh, guardposture.BackupStale:
		if backup.LastSnapshotAt == nil {
			out.ReasonCode = guardposture.ReasonNoReceipt
			return out, false
		}
		taken := backup.LastSnapshotAt.UTC()
		age := int64(h.now().UTC().Sub(taken) / time.Second)
		if age < 0 {
			// Within the clock tolerance of the posture policy.
			age = 0
		}
		out.State, out.ReasonCode, out.Freshness = restorePointAvailable, backup.ReasonCode, backup.State
		out.TakenAt, out.AgeSeconds = &taken, &age
	default:
		out.ReasonCode = firstNonEmpty(backup.ReasonCode, guardposture.ReasonNoReceipt)
		// "unverified" is StackKits' own word for no snapshot recorded under
		// the current backup configuration (repository, owner, policy and
		// backed-up sources). It also says so when older snapshots exist that
		// were taken under another configuration, and when it could not read
		// all of its records. So none is none for the current configuration.
		if posture.Backup.SnapshotState == "unverified" {
			out.State = restorePointNone
		}
	}
	return out, false
}

// restorePointCreateReason is why a restore point cannot be made by hand on
// this server now, or "". The read advertises it and the operation enforces
// it, so the two cannot drift apart. The orchestrator stays the authority for
// backup custody and refuses again when the card is created and when it begins.
func (h serverRuntimeHandlers) restorePointCreateReason(server controlplane.ServerRuntime) string {
	cfg := h.restorePoints
	if cfg == nil || cfg.Stacks == nil || cfg.ActionCards == nil || cfg.ActionCards.Authority == nil || cfg.ActionCards.Launcher == nil ||
		cfg.ActionCards.Lifecycle == nil || cfg.ActionCards.Background == nil {
		return restorePointReasonUnavailable
	}
	if cfg.ActionCards.ChannelUnsupported {
		return reasonCommandChannelUnsupported
	}
	if cfg.ActionCards.OwnerDecides {
		// A Homelab without a Gateway lets its owner decide a start, a stop and
		// a restart, nothing else. A backup card would wait for a Decision that
		// nobody can give, so none is created.
		return restorePointReasonUnavailable
	}
	// The stored connection lags a server that stopped answering. Judge it as
	// the server detail does: by the age of its last heartbeat.
	if connection, _, _, due := serverregistry.EffectiveDemotion(h.now().UTC(), server); due {
		server.ConnectionState = string(connection)
	}
	kit := strings.TrimSpace(stringFromAnyMap(server.Metadata, "stackkit"))
	switch {
	case strings.TrimSpace(server.WorkerID) == "":
		return restorePointReasonNoGuard
	case kit != "" && !serverKitHoldsBackupCustody(server):
		// The lasting reason comes first: such a server makes its backups
		// itself, connected or not.
		return restorePointReasonManagedCustody
	case serverregistry.LifecycleState(strings.TrimSpace(server.LifecycleState)) != serverregistry.LifecycleActive ||
		server.ConnectionState != string(serverregistry.ConnectionConnected):
		// Connected only, as the card's admission requires it
		// (executorBoundServer, and again under the server lock). A degraded
		// server would get a card that is refused when it begins.
		return hostOpsReasonNotConnected
	case strings.TrimSpace(server.StackID) == "" || !slices.Contains(serverStackActions(server), serverStackActionBackupStatus):
		return restorePointReasonNoStack
	case server.InventoryRevision < 1:
		// The governed backup requires a current inventory before admission.
		return serviceActionReasonChanged
	}
	return ""
}

// restorePointHeldBack says why no further backup of this server is started
// right now, as the details of the refusal, or nil. Two things hold one back
// for restorePointWait. A run-backup card of the server that ended, completed
// or failed: also a failed run may have stopped the applications, and a
// completed one made the snapshot. It counts the managed service action
// `backup` as well, because it is the same run. And the newest restore point
// the read shows: the server's own nightly backup creates no card. The cards
// are read as the governed action list reads them.
func (h serverRuntimeHandlers) restorePointHeldBack(ctx context.Context, cards *ServiceActionCards, server controlplane.ServerRuntime, ownerID string, point serverRestorePoint) (map[string]any, error) {
	owned, err := cards.Authority.List(ctx, server.TenantID, ownerID)
	if err != nil {
		return nil, err
	}
	now, primitive := h.now().UTC(), serviceActionPrimitive(serviceActionBackup).ID
	var newest *actions.GovernedCard
	for i := range owned {
		card := &owned[i]
		ended := card.Status == string(actions.StatusCompleted) || card.Status == string(actions.StatusFailed)
		if card.ServerID != server.ID || !ended || card.Template.Primitive.ID != primitive ||
			card.CompletedAt == nil || now.Sub(card.CompletedAt.UTC()) >= restorePointWait {
			continue
		}
		if newest == nil || card.CompletedAt.After(*newest.CompletedAt) {
			newest = card
		}
	}
	if newest != nil {
		return map[string]any{inventoryReasonCodeField: restorePointReasonRecent, "action_card_id": newest.ID, "status": newest.Status,
			"completed_at": newest.CompletedAt.UTC().Format(time.RFC3339)}, nil
	}
	if point.State == restorePointAvailable && point.TakenAt != nil && now.Sub(point.TakenAt.UTC()) < restorePointWait {
		return map[string]any{inventoryReasonCodeField: restorePointReasonRecent, "taken_at": point.TakenAt.UTC().Format(time.RFC3339)}, nil
	}
	return nil, nil
}

// restorePointRead answers the newest restore point of an owned server.
func (h serverRuntimeHandlers) restorePointRead(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.restore-point.read")
	if err != nil || server == nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	return httpx.Success(e, http.StatusOK, h.restorePointOf(e.Request.Context(), *server))
}

// restorePointDigest binds the card to its server, so the same
// Idempotency-Key for another server or another action is a conflict.
func restorePointDigest(serverID string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{"server-restore-point/v1", serverID}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// writeRestorePointRefusal answers a restore point that cannot be made now.
func writeRestorePointRefusal(e *httpx.Event, reason string) error {
	conflict := func(message string) error {
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, message, map[string]any{inventoryReasonCodeField: reason})
	}
	switch reason {
	case restorePointReasonManagedCustody:
		return managedBackupCustodyError(e)
	case reasonCommandChannelUnsupported:
		return refuseCommandChannel(e)
	case restorePointReasonUnavailable:
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "This Homelab cannot make a restore point on request", map[string]any{inventoryReasonCodeField: reason})
	case restorePointReasonNoGuard:
		return conflict("This server has no kombify Guard")
	case hostOpsReasonNotConnected:
		return conflict("This server is not connected")
	case restorePointReasonNoPlan:
		return conflict("The stack of this server has no applied plan to back up")
	case serviceActionReasonChanged:
		return writeGovernedActionError(e, actions.ErrInventoryRevisionStale)
	case restorePointReasonNotReady:
		return conflict("The backup repository of this server is not ready")
	default:
		return conflict("This server runs no stack that can be backed up")
	}
}

// restorePointCreate makes a restore point of an owned server now: one
// run-backup card of the stack the server runs, created idempotently, admitted
// (the Gateway Decision answered by the acting agent's equipment, the lease
// and the fenced admission) and run in the background through the same
// launcher as the managed service action `backup`. It is the only write path
// here; the node runs the existing typed backup run. Every request that would
// start a backup takes the same rules: a new card and a card that was created
// and never admitted. A card that already ran or is running returns itself.
func (h serverRuntimeHandlers) restorePointCreate(e *httpx.Event) error {
	server, err := h.ownedServer(e, "homelab.servers.restore-point.create")
	if err != nil || server == nil {
		return err
	}
	ownerID, _, _ := authenticatedUser(e)
	ctx := e.Request.Context()
	tenantID := server.TenantID
	if authErr := authorizeOwnerServerWithoutPlan(ctx, h.policy, h.store, inventoryScope{tenantID: tenantID, ownerID: ownerID}, server.ID); authErr != nil {
		return writeInventoryHTTPError(e, authErr)
	}
	idempotencyKey := strings.TrimSpace(e.Request.Header.Get("Idempotency-Key"))
	if idempotencyKey == "" || len(idempotencyKey) > 128 {
		return httpx.BadRequest(e, "A bounded Idempotency-Key is required", nil)
	}
	e.Response.Header().Set("Cache-Control", "private, no-store")
	// What the read shows: its reason for the operation, so the two cannot
	// drift apart, and the newest restore point for the wait.
	point := h.restorePointOf(ctx, *server)
	reason := point.Create.ReasonCode
	if reason == restorePointReasonUnavailable {
		return writeRestorePointRefusal(e, reason)
	}
	cards, profile := h.restorePoints.ActionCards, serviceActionPrimitive(serviceActionBackup)
	identity := serviceActionCardIdentityFor(tenantID, ownerID, idempotencyKey)
	digest := restorePointDigest(server.ID)
	input := identity.begin(tenantID, ownerID, h.now())
	accepted := func(status string) error {
		return httpx.Success(e, http.StatusAccepted, serverRestorePointAccepted{
			ServerID: server.ID, ActionCardID: identity.card, JobID: identity.execution, Status: status,
		})
	}
	// replay answers a request whose card exists and is not waiting to begin:
	// the key of another request, or an exact retry of a card that already ran
	// or is running. A still executing one resumes its run; it is never sent a
	// second time (the ledger reservation and the one-use claim).
	replay := func(card *actions.GovernedCard) (bool, error) {
		if card.Template.EvidenceSinkRef != serviceActionEvidenceSink(digest) || card.Template.Primitive.ID != profile.ID || card.ServerID != server.ID {
			return true, idempotencyKeyReused(e)
		}
		if card.Status == "denied" && card.ErrorCode == serviceActionReasonChanged {
			return true, writeGovernedActionError(e, actions.ErrInventoryRevisionStale)
		}
		if card.Status == "awaiting_approval" {
			return false, nil
		}
		if card.Status == "executing" || card.Status == "verifying" {
			cards.run(ctx, input)
		}
		return true, accepted(serviceActionCardStatus(card.Status))
	}
	// Replay before the server is judged: a retry after a lost answer returns
	// the card of the first attempt even if the server has gone away since.
	card, err := cards.Authority.Get(ctx, tenantID, ownerID, identity.card)
	switch {
	case errors.Is(err, actions.ErrCardNotFound):
		card = nil
	case err != nil:
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect restore point replay", nil)
	default:
		if done, answer := replay(card); done {
			return answer
		}
	}
	// From here the request starts a backup: with a new card, or with a card
	// that was created and never admitted (its Decision could not be reached).
	// Both take every rule. Otherwise a retry of such a card would start a
	// backup the rules refuse to a new request.
	if reason != "" {
		return writeRestorePointRefusal(e, reason)
	}
	stack, stackErr := h.restorePoints.Stacks.GetStack(ctx, tenantID, server.StackID)
	if stackErr != nil || stack == nil {
		return writeRestorePointRefusal(e, restorePointReasonNoStack)
	}
	// The orchestrator decides backup custody. A kit that backs itself up
	// is refused here with its guidance, before any card, Decision or
	// lease exists.
	if _, prepareErr := cards.Lifecycle.PrepareStackKitLifecycleCommand(ctx, jobs.StackKitLifecycleRequest{
		StackID: stack.ID, TenantID: tenantID, OwnerID: ownerID, AgentID: server.WorkerID, Operation: jobs.StackKitLifecycleBackupRun, OwnerApproved: true,
	}); errors.Is(prepareErr, orchestrator.ErrStackKitBackupCustodyManaged) {
		return managedBackupCustodyError(e)
	}
	if maintenanceErr := refuseDuringServerMaintenance(e, h.store, tenantID, controlplane.ServerMaintenanceScope{
		ServerID: server.ID, AgentID: server.WorkerID,
	}); maintenanceErr != nil {
		return maintenanceErr
	}
	// One governed action of a stack at a time: the action-card half of the
	// managed service guard. An application update that runs as a job is
	// not seen here, because jobs are looked up by service and a restore
	// point names none.
	if conflict, conflictErr := cards.mutationConflict(ctx, tenantID, stack.ID, server.ID, "", identity.card); conflictErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect active service actions", nil)
	} else if conflict.CardID != "" {
		return mutationConflictError(e, conflict, "Another governed action of this server's stack is running")
	}
	// No further backup right after one, whoever asks.
	if held, heldErr := h.restorePointHeldBack(ctx, cards, *server, ownerID, point); heldErr != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to inspect earlier restore points", nil)
	} else if held != nil {
		message := "The newest restore point of this server is less than 30 minutes old. Another backup on the same day can replace it."
		if _, ofCard := held["action_card_id"]; ofCard {
			message = "A backup of this server ended less than 30 minutes ago. Read that card before another one is started. Another backup on the same day can replace the restore point of the first."
		}
		return httpx.Error(e, http.StatusConflict, ksapi.ErrCodeConflict, message, held)
	}
	if card == nil {
		plan, planErr := cards.Lifecycle.AppliedPlanHash(ctx, stack, server.WorkerID)
		if planErr != nil {
			httpx.RecordDependencyFailure(e, "servers.restore_point.applied_plan", planErr)
			return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "Failed to read the plan this server runs", nil)
		}
		if !resolvedPlanHashPattern.MatchString(plan) {
			return writeRestorePointRefusal(e, restorePointReasonNoPlan)
		}
		slog.InfoContext(ctx, "server_restore_point_card",
			"server_id", server.ID, "tenant_id", tenantID, "owner_subject_id", ownerID, "primitive", profile.ID)
		card, err = cards.Authority.Create(ctx, actions.CreateGovernedCard{
			ID: identity.card, TenantID: tenantID, OwnerSubjectID: ownerID, ServerID: server.ID,
			// This bodyless request chooses the server's current inventory.
			// If it changes before admission, only a new request can proceed.
			ExpectedInventoryRevision: server.InventoryRevision,
			Title:                     fmt.Sprintf("restore point of %s", firstNonEmpty(server.DisplayName, server.Name, server.ID)), Severity: "info",
			Template: actions.ActionTemplate{
				StackID: stack.ID, Primitive: rilaction.PrimitiveBinding{ID: profile.ID, OperationClass: profile.OperationClass},
				ResolvedPlanHash: plan, Target: rilaction.TargetBinding{Scope: profile.TargetScope},
				Inputs:          []rilaction.Input{primitives.Input(primitives.InputBackupContractRef, stack.ID)},
				EvidenceSinkRef: serviceActionEvidenceSink(digest),
			},
		})
		if err != nil {
			// A concurrent exact retry may have created the same card.
			existing, getErr := cards.Authority.Get(ctx, tenantID, ownerID, identity.card)
			if getErr != nil {
				return refuseServiceAction(e, identity.card, err)
			}
			card = existing
		}
		if done, answer := replay(card); done {
			return answer
		}
	}
	admitted, _, err := cards.Launcher.Admit(ctx, input)
	if err != nil {
		return refuseServiceAction(e, identity.card, err)
	}
	if admitted.Status == "executing" || admitted.Status == "verifying" {
		cards.run(ctx, input)
	}
	return accepted(serviceActionCardStatus(admitted.Status))
}
