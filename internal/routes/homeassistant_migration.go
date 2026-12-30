package routes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"github.com/kombifyio/homelab/internal/homeassistant"
	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	"github.com/kombifyio/homelab/internal/substrate"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/ril/workflow"
	"github.com/kombifyio/homelab/pkg/ril/workflows"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"
)

type HomeAssistantMigrationRoutes struct {
	Engine   *workflow.Engine
	Bindings map[string]*homeassistant.MigrationBinding
	Tenants  map[string]string
	// Services carries the owner's locks. Without it every change is refused.
	Services homeAssistantLockReader
}

const bothMayBeOffGuidance = " Possibly neither Home Assistant runs now. Do not start the original by hand while the target is not proven off."

// refuseLocked asks for the owner's lock and for open commands on either system
// before a move or a return is requested or confirmed. None is passed over, also
// not to finish a move that stopped halfway: the owner removes the lock as a
// step of its own and asks again. interrupted is asked only for a refusal.
func (c HomeAssistantMigrationRoutes) refuseLocked(ctx context.Context, tenant string, b *homeassistant.MigrationBinding, interrupted func() bool) error {
	scope := homeAssistantLockScope{TenantID: tenant, StackID: b.ProvisionRequest.StackID, AnyInStack: true, ServiceIDs: []string{b.SourceServiceID}}
	for _, core := range []*homeassistant.Client{b.SourceCore, b.TargetCore} {
		if core != nil {
			scope.Endpoints = append(scope.Endpoints, core.Endpoint())
		}
	}
	if docker, ok := b.Container.(*homeassistant.DockerSource); ok && docker != nil {
		scope.ContainerIDs = []string{docker.ContainerID()}
	}
	err := refuseLockedHomeAssistant(ctx, c.Services, scope)
	var refusal *httpx.APIError
	if !errors.As(err, &refusal) {
		return err
	}
	details := map[string]any{}
	if cause, ok := refusal.Details.(map[string]any); ok {
		maps.Copy(details, cause)
	}
	guidance := "Nothing was changed. "
	switch {
	case refusal.Status != http.StatusConflict:
		guidance += "Ask again once the state of the services can be read."
	case details["reason"] == "service_locked":
		guidance += "Remove the lock yourself, read the move again and then give your answer."
	default:
		guidance += "Wait until the open action has ended or was cleared up, then read the move again."
	}
	if interrupted() {
		details["both_may_be_off"] = true
		guidance += bothMayBeOffGuidance
	}
	details[consentGuidanceField] = guidance
	return httpx.NewAPIError(refusal.Status, refusal.Code, refusal.Message, details)
}

// refuseLockedRun asks for the exact binding a retained run was made with. That
// includes its authorization: every step refuses another one, so an answer taken
// for it would only end the run.
func (c HomeAssistantMigrationRoutes) refuseLockedRun(ctx context.Context, run *workflow.Run) error {
	target, _ := run.Input["target_binding_ref"].(string)
	b := c.Bindings[target]
	if b == nil || b.OwnerID != run.OwnerID || c.Tenants[target] != run.TenantID || run.Input["source_service_id"] != b.SourceServiceID || run.Input["authorization_ref"] != b.AuthorizationRef {
		details := map[string]any{}
		guidance := "Nothing was changed. This homelab has no approved connection for this move now; restore it and ask again."
		if c.interrupted(ctx, run) {
			details["both_may_be_off"] = true
			guidance += bothMayBeOffGuidance
		}
		details[consentGuidanceField] = guidance
		return httpx.NewAPIError(503, "migration_executor_unavailable", "An authorized native migration binding is required", details)
	}
	return c.refuseLocked(ctx, run.TenantID, b, func() bool { return c.interrupted(ctx, run) })
}

// interrupted says that a move began to stop the original and never confirmed
// the target, or that a return began to stop the target and did not complete.
// It is also true when that cannot be read.
func (c HomeAssistantMigrationRoutes) interrupted(ctx context.Context, run *workflow.Run) bool {
	ctx = workflow.WithTenant(ctx, run.TenantID)
	move := run
	if run.Type == workflows.TypeHomeAssistantRollback {
		id, _ := run.Input["migration_run_id"].(string)
		var err error
		move, err = c.Engine.GetRun(ctx, id)
		if err != nil || move.OwnerID != run.OwnerID || move.Type != workflows.TypeHomeAssistantMigration {
			return true
		}
	}
	if workflows.HomeAssistantStopSourceReached(move) && move.Context[workflows.ActHAVerifyTarget] == nil {
		target, _ := move.Input["target_binding_ref"].(string)
		if safe, err := c.Bindings[target].ProvenNoSourceShutdown(ctx, move); err != nil || !safe {
			return true
		}
	}
	returns, err := c.returns(ctx, move.RunID)
	return err != nil || slices.ContainsFunc(returns, func(earlier *workflow.Run) bool {
		return workflows.HomeAssistantStopTargetReached(earlier) && earlier.Status != workflow.RunCompleted
	})
}
func RegisterHomeAssistantMigrationRoutes(r *httpx.Router, c HomeAssistantMigrationRoutes) {
	r.POST("/api/v1/home-assistant/migrations", c.start)
	r.GET("/api/v1/home-assistant/migrations/{id}", c.get)
	r.POST("/api/v1/home-assistant/migrations/{id}/confirm", c.confirm)
	r.POST("/api/v1/home-assistant/migrations/{id}/rollback", c.rollback)
}
func (c HomeAssistantMigrationRoutes) scope(e *httpx.Event) (string, string, error) {
	owner, err := requireAuth(e)
	if err != nil {
		return "", "", err
	}
	tenant, err := requireRegistryRouteTenant(e, owner, "homelab.home_assistant.migrate")
	return owner, tenant, err
}
func (c HomeAssistantMigrationRoutes) start(e *httpx.Event) error {
	owner, tenant, err := c.scope(e)
	if err != nil {
		return err
	}
	if err = requireHouseholdOwner(e); err != nil {
		return err
	}
	var req struct {
		Source        string `json:"source_service_id"`
		Target        string `json:"target_binding_ref"`
		Authorization string `json:"authorization_ref"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 8192)).Decode(&req); err != nil {
		return httpx.BadRequest(e, "Invalid migration request", nil)
	}
	b := c.Bindings[req.Target]
	if c.Engine == nil || b == nil {
		return httpx.Error(e, 503, "migration_executor_unavailable", "An authorized native migration binding is required", map[string]any{consentGuidanceField: "Nothing was changed. This homelab has no approved connection for the move now."})
	}
	if b.OwnerID != owner || c.Tenants[req.Target] != tenant || b.SourceServiceID != req.Source || b.AuthorizationRef != req.Authorization {
		return httpx.Forbidden(e, "Migration binding does not authorize this owner, source or operation")
	}
	if refusal := tenantguard.RequireChangePlan(e.Request.Context(), tenant, owner); refusal != nil {
		return refusal
	}
	ctx := workflow.WithTenant(e.Request.Context(), tenant)
	attempts, err := c.Engine.ListRunsForTarget(ctx, workflows.TypeHomeAssistantMigration, req.Target)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Existing migration state could not be read", map[string]any{consentGuidanceField: "Nothing was changed. The move state could not be read; try again later."})
	}
	// A reassignment cannot erase an outstanding shutdown or make another
	// person's run visible. Keep the target closed across conflicting bindings.
	for _, earlier := range attempts {
		if earlier.OwnerID != owner || earlier.Input["source_service_id"] != req.Source {
			return httpx.Error(e, http.StatusConflict, "migration_not_restartable", "This target has a different migration binding", map[string]any{
				consentGuidanceField: "Nothing was changed. Verify the original migration binding and inspect both systems before taking action.",
			})
		}
	}
	var latest *workflow.Run
	if len(attempts) > 0 {
		latest = attempts[len(attempts)-1]
	}
	if err = c.refuseLocked(e.Request.Context(), tenant, b, func() bool {
		return latest != nil && c.interrupted(e.Request.Context(), latest)
	}); err != nil {
		return err
	}
	id := homeAssistantMoveAttemptID(tenant, req.Target, 1)
	if latest != nil {
		if !workflow.IsTerminal(latest.Status) {
			id = latest.RunID
		} else {
			safe, err := c.canStartFreshMove(e.Request.Context(), b, attempts)
			if err != nil {
				guidance := "Nothing was changed. The outcome of the earlier move could not be verified; try again later."
				details := map[string]any{"run_id": latest.RunID}
				if c.interrupted(e.Request.Context(), latest) {
					details["both_may_be_off"] = true
					guidance += bothMayBeOffGuidance
				}
				details[consentGuidanceField] = guidance
				return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Earlier migration outcome could not be verified", details)
			}
			if !safe {
				guidance := "Nothing was changed. The earlier move may have stopped or moved the original; inspect its retained run and both systems before taking action."
				details := map[string]any{"run_id": latest.RunID}
				if c.interrupted(e.Request.Context(), latest) {
					details["both_may_be_off"] = true
					guidance += bothMayBeOffGuidance
				}
				details[consentGuidanceField] = guidance
				return httpx.Error(e, http.StatusConflict, "migration_not_restartable", "Cannot start a new migration after a completed or post-cutover run", details)
			}
			if b.Runtime == nil {
				return httpx.Error(e, http.StatusServiceUnavailable, "migration_executor_unavailable", "An authorized native migration binding is required", map[string]any{"run_id": latest.RunID, consentGuidanceField: "Nothing was changed. This homelab has no approved connection for the move now."})
			}
			stopped, err := b.Runtime.SourceStopped(e.Request.Context())
			if err != nil {
				if errors.Is(err, substrate.ErrTransient) || errors.Is(err, homeassistant.ErrUnavailable) {
					return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Original Home Assistant state could not be observed", map[string]any{"run_id": latest.RunID, consentGuidanceField: "Nothing was changed. The original Home Assistant could not be observed; do not start a new move until it is confirmed running."})
				}
				return httpx.Error(e, http.StatusConflict, "migration_source_unproven", "Original Home Assistant could not be confirmed running under the current grant", map[string]any{"run_id": latest.RunID, consentGuidanceField: "Nothing was changed. The original Home Assistant could not be confirmed running under the current grant."})
			}
			if stopped {
				return httpx.Error(e, http.StatusConflict, "migration_source_stopped", "Original Home Assistant is not running", map[string]any{"run_id": latest.RunID, consentGuidanceField: "Nothing was changed. The original Home Assistant is not running; inspect both systems before taking action."})
			}
			// A worker can still be between its last check and the shutdown.
			// Seal its order before this attempt can send anything.
			sealed, err := b.SealFailedMove(ctx, latest)
			if err != nil {
				return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Earlier migration order could not be verified", nil)
			}
			if !sealed {
				return httpx.Error(e, http.StatusConflict, "migration_not_restartable", "The earlier migration order changed. Check both systems.", nil)
			}
			id = homeAssistantMoveAttemptID(tenant, req.Target, len(attempts)+1)
		}
	}
	run := &workflow.Run{TenantID: tenant, RunID: id, Type: workflows.TypeHomeAssistantMigration, OwnerID: owner, Input: map[string]any{"tenant_id": tenant, "source_service_id": req.Source, "target_binding_ref": req.Target, "authorization_ref": req.Authorization}}
	if _, err := c.Engine.StartOrResumeRun(ctx, run); err != nil {
		return httpx.Error(e, 409, "migration_not_advanced", "Migration did not advance. Read the move again.", nil)
	}
	return httpx.Success(e, http.StatusAccepted, map[string]any{"run_id": id})
}

// Bind the attempt number to the tenant and target, so even simultaneous
// requests through different owner configurations compete for one run.
func homeAssistantMoveAttemptID(tenant, target string, attempt int) string {
	hash := sha256.Sum256([]byte(tenant + "\x00" + target))
	return "ha-migration-" + hex.EncodeToString(hash[:]) + ":" + strconv.Itoa(attempt)
}

func (c HomeAssistantMigrationRoutes) latestMove(ctx context.Context, owner, target string) (*workflow.Run, error) {
	attempts, err := c.Engine.ListRunsForTarget(ctx, workflows.TypeHomeAssistantMigration, target)
	if err != nil || len(attempts) == 0 {
		return nil, err
	}
	latest := attempts[len(attempts)-1]
	if latest.OwnerID != owner {
		return nil, nil
	}
	return latest, nil
}

// canStartFreshMove returns true only when every prior move attempt for this
// target ended in a terminal failure/cancellation with positive proof that no
// shutdown or stop command was ever dispatched to the original and no return
// run exists.
func (c HomeAssistantMigrationRoutes) canStartFreshMove(ctx context.Context, b *homeassistant.MigrationBinding, attempts []*workflow.Run) (bool, error) {
	if len(attempts) == 0 {
		return true, nil
	}
	tenantCtx := workflow.WithTenant(ctx, attempts[0].TenantID)
	for _, attempt := range attempts {
		noShutdown, err := b.ProvenNoSourceShutdown(ctx, attempt)
		if err != nil {
			return false, err
		}
		if !noShutdown {
			return false, nil
		}
		returns, err := c.returns(tenantCtx, attempt.RunID)
		if err != nil {
			return false, err
		}
		if len(returns) > 0 {
			return false, nil
		}
	}
	return true, nil
}
func (c HomeAssistantMigrationRoutes) owned(e *httpx.Event) (*workflow.Run, error) {
	owner, tenant, err := c.scope(e)
	if err != nil {
		return nil, err
	}
	if c.Engine == nil {
		return nil, httpx.NewAPIError(404, "not_found", "Migration unavailable", nil)
	}
	run, err := c.Engine.GetRun(workflow.WithTenant(e.Request.Context(), tenant), e.Request.PathValue("id"))
	if err != nil {
		return nil, httpx.NewAPIError(404, "not_found", "Migration not found", nil)
	}
	if run.OwnerID != owner || run.TenantID != tenant || (run.Type != workflows.TypeHomeAssistantMigration && run.Type != workflows.TypeHomeAssistantRollback) {
		return nil, httpx.NewAPIError(404, "not_found", "Migration not found", nil)
	}
	return run, nil
}
func (c HomeAssistantMigrationRoutes) get(e *httpx.Event) error {
	run, err := c.owned(e)
	if err != nil {
		return err
	}
	steps, err := c.Engine.ListSteps(workflow.WithTenant(e.Request.Context(), run.TenantID), run.RunID)
	if err != nil {
		return httpx.NewInternalServerError("Migration steps unavailable", nil)
	}
	out := map[string]any{"run": run, "steps": steps}
	if asked := awaitedConfirmation(run); asked != nil {
		out["confirmation"] = asked
	}
	return httpx.Success(e, 200, out)
}

// homeAssistantConfirmation is what the owner is asked: which system goes off,
// which one controls the home afterwards and until when the answer counts.
type homeAssistantConfirmation struct {
	Direction string    `json:"direction"`
	Stops     string    `json:"stops"`
	Starts    string    `json:"starts"`
	ExpiresAt time.Time `json:"expires_at"`
}

func awaitedConfirmation(run *workflow.Run) *homeAssistantConfirmation {
	if run.Status != workflow.RunSuspended || run.AwaitingSignal != workflows.HomeAssistantConfirmationKey(run.RunID) {
		return nil
	}
	asked := &homeAssistantConfirmation{Direction: "cutover", Stops: "original", Starts: "target", ExpiresAt: run.Updated.Add(workflows.HomeAssistantConfirmationWindow)}
	if run.Type == workflows.TypeHomeAssistantRollback {
		asked.Direction, asked.Stops, asked.Starts = "return", "target", "original"
	}
	return asked
}
func (c HomeAssistantMigrationRoutes) confirm(e *httpx.Event) error {
	run, err := c.owned(e)
	if err != nil {
		return err
	}
	if err = requireHouseholdOwner(e); err != nil {
		return err
	}
	var body struct {
		Confirmed bool   `json:"confirmed"`
		Direction string `json:"direction"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(e.Response, e.Request.Body, 1024)).Decode(&body); err != nil || !body.Confirmed {
		return httpx.BadRequest(e, "Explicit confirmation required", nil)
	}
	asked := awaitedConfirmation(run)
	if asked == nil {
		return httpx.BadRequest(e, "Migration is not awaiting a confirmation", nil)
	}
	if body.Direction != asked.Direction {
		return httpx.Error(e, 409, "confirmation_direction_differs", "This run waits for another decision; read it again", map[string]any{"confirmation": asked})
	}
	// The timer may still be due, for example right after a restart.
	if !time.Now().Before(asked.ExpiresAt) {
		return httpx.Error(e, 409, "confirmation_expired", "The time to confirm this has run out; request it again", nil)
	}
	if err = c.refuseLockedRun(e.Request.Context(), run); err != nil {
		return err
	}
	ctx := workflow.WithTenant(e.Request.Context(), run.TenantID)
	target, _ := run.Input["target_binding_ref"].(string)
	latestMove, err := c.latestMove(ctx, run.OwnerID, target)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Migration state could not be read", nil)
	}
	if run.Type == workflows.TypeHomeAssistantMigration {
		if latestMove == nil || latestMove.RunID != run.RunID {
			return httpx.Error(e, http.StatusConflict, "confirmation_direction_differs", "A newer migration attempt exists; read it again before deciding", nil)
		}
	} else {
		moveID, _ := run.Input["migration_run_id"].(string)
		if latestMove == nil || latestMove.RunID != moveID {
			return httpx.Error(e, http.StatusConflict, "confirmation_direction_differs", "A newer migration attempt exists; read it again before deciding", nil)
		}
		latestRet, _, err := c.latestReturn(ctx, latestMove)
		if err != nil {
			return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Return runs unavailable", nil)
		}
		if latestRet == nil || latestRet.RunID != run.RunID {
			return httpx.Error(e, http.StatusConflict, "confirmation_direction_differs", "A newer return attempt exists; read it again before deciding", nil)
		}
	}
	if err := c.Engine.Deliver(ctx, workflow.Signal{Key: run.AwaitingSignal, Payload: map[string]any{"confirmed": true}}); err != nil {
		return httpx.Error(e, 409, "cutover_not_advanced", "Cutover did not advance; inspect the retained run", nil)
	}
	return httpx.Success(e, 202, map[string]any{"run_id": run.RunID})
}
func (c HomeAssistantMigrationRoutes) rollback(e *httpx.Event) error {
	original, err := c.owned(e)
	if err != nil {
		return err
	}
	if err = requireHouseholdOwner(e); err != nil {
		return err
	}
	if !returnable(original) {
		return httpx.BadRequest(e, "An owned completed or failed migration with a retained source archive is required for return", nil)
	}
	if err = c.refuseLockedRun(e.Request.Context(), original); err != nil {
		return err
	}
	ctx := workflow.WithTenant(e.Request.Context(), original.TenantID)
	target, _ := original.Input["target_binding_ref"].(string)
	latestMove, err := c.latestMove(ctx, original.OwnerID, target)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Migration state could not be read", nil)
	}
	if latestMove == nil || latestMove.RunID != original.RunID {
		details := map[string]any{}
		if latestMove != nil {
			details["run_id"] = latestMove.RunID
		}
		return httpx.Error(e, http.StatusConflict, "migration_superseded", "A newer migration attempt exists; inspect the current move before taking action", details)
	}
	b := c.Bindings[target]
	noShutdown, err := b.ProvenNoSourceShutdown(e.Request.Context(), original)
	if err != nil {
		return httpx.Error(e, http.StatusServiceUnavailable, "unavailable", "Migration shutdown state could not be read", nil)
	}
	if noShutdown {
		return httpx.BadRequest(e, "This migration ended before stopping the original and does not need a return", nil)
	}
	existingReturns, err := c.returns(ctx, original.RunID)
	if err != nil {
		return httpx.NewInternalServerError("Return runs unavailable", nil)
	}
	if failedBeforeSourceStop(original, len(existingReturns) > 0) && b.Runtime != nil {
		if stopped, err := b.Runtime.SourceStopped(e.Request.Context()); err == nil && !stopped {
			return httpx.Error(e, http.StatusConflict, "original_still_running", "The original Home Assistant is still running and cutover did not proceed; nothing was changed", nil)
		}
	}
	run, err := c.nextReturn(ctx, original)
	if err != nil {
		return httpx.NewInternalServerError("Return runs unavailable", nil)
	}
	if _, err := c.Engine.StartOrResumeRun(ctx, run); err != nil {
		return httpx.Error(e, 409, "rollback_not_advanced", "Return did not advance; inspect the retained run", map[string]any{"run_id": run.RunID})
	}
	return httpx.Success(e, 202, map[string]any{"run_id": run.RunID})
}

// returnable says that a move ended and kept the copy of its original.
func returnable(run *workflow.Run) bool {
	return run.Type == workflows.TypeHomeAssistantMigration && (run.Status == workflow.RunCompleted || run.Status == workflow.RunFailed) && run.Context[workflows.ActHASourceArchive] != nil
}
func returnEnded(run *workflow.Run) bool {
	return run.Status == workflow.RunFailed || run.Status == workflow.RunCancelled
}

// failedBeforeSourceStop says whether a move failed before source stop
// was acknowledged and has no earlier return. Only in that case does a freshly
// proven running original suppress requesting a return; completed cutovers,
// failures after stop acknowledgement and interrupted returns remain
// returnable so the target can be archived and secured.
func failedBeforeSourceStop(original *workflow.Run, hasEarlierReturn bool) bool {
	return original != nil && !hasEarlierReturn && original.Status == workflow.RunFailed && !workflows.HomeAssistantStopSourceCompleted(original)
}

// nextReturn is the open or completed return of a move, or a new one when
// every earlier one ended without success. A new one asks for its own
// confirmation and makes its own copy of the target.
func (c HomeAssistantMigrationRoutes) nextReturn(ctx context.Context, original *workflow.Run) (*workflow.Run, error) {
	latest, next, err := c.latestReturn(ctx, original)
	if err != nil {
		return nil, err
	}
	id := next
	if latest != nil && !returnEnded(latest) {
		id = latest.RunID
	}
	input := maps.Clone(original.Input)
	input["migration_run_id"] = original.RunID
	return &workflow.Run{TenantID: original.TenantID, RunID: id, Type: workflows.TypeHomeAssistantRollback, OwnerID: original.OwnerID, Input: input, Context: maps.Clone(original.Context)}, nil
}

// latestReturn reads the last return of a move, nil without one, and the name
// of the one after it.
func (c HomeAssistantMigrationRoutes) latestReturn(ctx context.Context, original *workflow.Run) (*workflow.Run, string, error) {
	returns, err := c.returns(ctx, original.RunID)
	if err != nil {
		return nil, "", err
	}
	next := homeAssistantReturnID(original.RunID, len(returns)+1)
	if len(returns) == 0 {
		return nil, next, nil
	}
	return returns[len(returns)-1], next, nil
}
func (c HomeAssistantMigrationRoutes) returns(ctx context.Context, move string) ([]*workflow.Run, error) {
	var out []*workflow.Run
	for {
		run, err := c.Engine.GetRun(ctx, homeAssistantReturnID(move, len(out)+1))
		if errors.Is(err, workflow.ErrNotFound) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, run)
	}
}
func homeAssistantReturnID(move string, attempt int) string {
	if attempt == 1 {
		return move + ":rollback"
	}
	return move + ":rollback:" + strconv.Itoa(attempt)
}
