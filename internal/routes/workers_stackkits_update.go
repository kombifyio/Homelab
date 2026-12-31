package routes

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/internal/routes/tenantguard"
	ksapi "github.com/kombifyio/homelab/pkg/api"
	"github.com/kombifyio/homelab/pkg/controlplane"
	"github.com/kombifyio/homelab/pkg/httpx"
	"github.com/kombifyio/homelab/pkg/logger"
	"github.com/kombifyio/homelab/pkg/orchestrator"
	"github.com/kombifyio/homelab/pkg/runtimeconvergence"
)

// WorkerStackKitsUpdates is Homelab's StackKits update management of a
// node (D-2026-11-02-03): the proposal, the node's update setting and the
// start of an update Homelab runs without a click.
type WorkerStackKitsUpdates interface {
	StackKitsUpdate(ctx context.Context, tenantID, ownerID, workerID string) (orchestrator.StackKitsUpdateView, error)
	SetStackKitsUpdateBehavior(ctx context.Context, tenantID, ownerID, workerID, behavior string, window *controlplane.UpdateWindow) (orchestrator.StackKitsUpdateView, error)
	EvaluateStackKitsUpdate(ctx context.Context, tenantID, workerID string) (string, error)
	VerifyAfterStackKitsUpdate(ctx context.Context, tenantID, workerID string) (string, error)
}

func (h workerRouteHandlers) ownedWorkerForStackKitsUpdate(e *httpx.Event, capability string) (ownerID, tenantID, workerID string, err error) {
	ownerID, err = requireWorkerOwner(e)
	if err != nil || ownerID == "" {
		return "", "", "", err
	}
	tenantID, err = tenantguard.TenantScope(requestExplicitTenantID(e), ownerID, capability)
	if err != nil {
		return "", "", "", err
	}
	if h.stackKitsUpdates == nil {
		return "", "", "", httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "StackKits update management is unavailable", nil)
	}
	return ownerID, tenantID, strings.TrimSpace(e.Request.PathValue("id")), nil
}

func stackKitsUpdateFailure(e *httpx.Event, err error) error {
	switch {
	case errors.Is(err, controlplane.ErrNotFound):
		return httpx.NotFound(e, "Worker not found")
	case errors.Is(err, orchestrator.ErrStackKitsUpdateUnavailable):
		return httpx.Error(e, http.StatusServiceUnavailable, ksapi.ErrCodeUnavailable, "StackKits update management is unavailable", nil)
	default:
		return httpx.Error(e, http.StatusInternalServerError, ksapi.ErrCodeInternal, "Failed to read the StackKits update", nil)
	}
}

// stackKitsUpdate shows the owner the node's update setting, the pending
// release with its highlights and changelog link, and the last update.
func (h workerRouteHandlers) stackKitsUpdate(e *httpx.Event) error {
	ownerID, tenantID, workerID, err := h.ownedWorkerForStackKitsUpdate(e, "homelab.workers.stackkits_update.read")
	if err != nil || ownerID == "" {
		return err
	}
	view, err := h.stackKitsUpdates.StackKitsUpdate(e.Request.Context(), tenantID, ownerID, workerID)
	if err != nil {
		return stackKitsUpdateFailure(e, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

type stackKitsUpdateBehaviorRequest struct {
	Behavior          string                     `json:"behavior"`
	ApplicationWindow *controlplane.UpdateWindow `json:"application_window,omitempty"`
}

// setStackKitsUpdateBehavior replaces the owner's setting and window together.
func (h workerRouteHandlers) setStackKitsUpdateBehavior(e *httpx.Event) error {
	ownerID, tenantID, workerID, err := h.ownedWorkerForStackKitsUpdate(e, "homelab.workers.stackkits_update.behavior")
	if err != nil || ownerID == "" {
		return err
	}
	raw, readErr := io.ReadAll(io.LimitReader(e.Request.Body, 1025))
	var request stackKitsUpdateBehaviorRequest
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if readErr != nil || len(raw) > 1024 || decoder.Decode(&request) != nil || decoder.Decode(new(any)) != io.EOF ||
		!controlplane.ValidUpdateSetting(request.Behavior, request.ApplicationWindow) {
		return httpx.BadRequest(e, "Use ask, automatic or with_stackkits_releases. Only automatic accepts an application_window with sorted ISO days, distinct HH:mm times and an IANA time zone.", nil)
	}
	if request.Behavior == controlplane.StackKitsUpdateAutomatic {
		// This setting starts every later update without a click, not only the
		// security updates that need no plan.
		if refusal := tenantguard.RequireChangePlan(e.Request.Context(), tenantID, ownerID); refusal != nil {
			if _, readErr := h.stackKitsUpdates.StackKitsUpdate(e.Request.Context(), tenantID, ownerID, workerID); readErr != nil {
				return stackKitsUpdateFailure(e, readErr)
			}
			return refusal
		}
	}
	view, err := h.stackKitsUpdates.SetStackKitsUpdateBehavior(e.Request.Context(), tenantID, ownerID, workerID, request.Behavior, request.ApplicationWindow)
	if err != nil {
		return stackKitsUpdateFailure(e, err)
	}
	return httpx.Success(e, http.StatusOK, view)
}

// stackKitsUpdateEvaluator starts a node's pending update, and the read of what
// it runs after one, off the heartbeat path: at most one evaluation per node per
// interval and process, and at most a few at once per process, so a Guard that
// reports a pending release on every heartbeat never loops. The claim in the
// worker row makes the start once-only across replicas.
type stackKitsUpdateEvaluator struct {
	updates  WorkerStackKitsUpdates
	interval time.Duration
	slots    chan struct{}
	mu       sync.Mutex
	last     map[string]time.Time
}

const (
	stackKitsUpdateEvaluationInterval    = 2 * time.Minute
	stackKitsUpdateConcurrentEvaluations = 4
)

func newStackKitsUpdateEvaluator(updates WorkerStackKitsUpdates) *stackKitsUpdateEvaluator {
	if updates == nil {
		return nil
	}
	return &stackKitsUpdateEvaluator{
		updates: updates, interval: stackKitsUpdateEvaluationInterval,
		slots: make(chan struct{}, stackKitsUpdateConcurrentEvaluations), last: map[string]time.Time{},
	}
}

func (ev *stackKitsUpdateEvaluator) observe(requestCtx context.Context, tenantID, workerID string, convergence *runtimeconvergence.Snapshot) {
	if ev == nil || convergence == nil {
		return
	}
	select {
	case ev.slots <- struct{}{}:
	default:
		// Busy: a later heartbeat of this node evaluates it.
		return
	}
	pending := stackKitsUpdatePending(*convergence)
	key := tenantID + "\x00" + workerID
	now := time.Now()
	ev.mu.Lock()
	if now.Sub(ev.last[key]) < ev.interval {
		ev.mu.Unlock()
		<-ev.slots
		return
	}
	ev.last[key] = now
	for other, at := range ev.last {
		if now.Sub(at) > 10*ev.interval {
			delete(ev.last, other)
		}
	}
	ev.mu.Unlock()
	go func() {
		defer func() { <-ev.slots }()
		// Detached from the heartbeat, but on the same Guard-ingress login.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), time.Minute)
		defer cancel()
		if pending {
			started, err := ev.updates.EvaluateStackKitsUpdate(ctx, tenantID, workerID)
			if err != nil {
				logger.Default().Warn("stackkits_update_evaluation_failed", "worker_id", workerID, "error", err.Error())
			}
			if started != "" {
				return
			}
		}
		if _, err := ev.updates.VerifyAfterStackKitsUpdate(ctx, tenantID, workerID); err != nil {
			logger.Default().Warn("applied_state_verify_failed", "worker_id", workerID, "error", err.Error())
		}
	}()
}

func stackKitsUpdatePending(snapshot runtimeconvergence.Snapshot) bool {
	for _, component := range snapshot.Components {
		if component.Name == runtimeconvergence.StackKitsRuntimeComponent && component.UpdateAvailable != nil {
			return true
		}
	}
	return false
}
