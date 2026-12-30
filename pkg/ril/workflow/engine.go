package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/logger"
)

const signalContextKey = "__signal"

// ErrCompensationFailed is returned by a Compensate step whose rollback is
// proven to have failed for good. The run then ends as failed instead of
// polling a rollback that must not be repeated.
var ErrCompensationFailed = errors.New("workflow: compensation failed")

// Engine executes registered WorkflowDefinitions over the durable Store. It is
// the checkpoint-per-step driver: it advances a run one step at a time,
// persisting state after each step so a restart resumes from current_step
// without replaying completed steps. See CONTRACT.md.
//
// Advance is synchronous (drives a run until it suspends, completes, or fails).
// The Worker (separate file) calls Advance from a poll loop + timer sweeper.
type Engine struct {
	store RunStore
	acts  *ActivityRunner
	defs  map[RunType]WorkflowDefinition
	log   *logger.Logger
	obs   Observer

	// now and sleep are injectable for deterministic tests.
	now            func() time.Time
	sleep          func(time.Duration)
	backgroundTask func(context.Context) error

	// runLocks serializes Advance per run so the worker poll loop and inline
	// StartRun/Deliver can never drive the same run concurrently.
	runLocks sync.Map // runID -> *sync.Mutex

	// terminalObserver, when set, runs once after a run reached a terminal
	// status and its row was persisted, so a product can record what that run
	// left behind without polling the store.
	terminalObserver func(Run)
}

// ConfigureTerminalObserver registers the product hook of a terminal run.
func (e *Engine) ConfigureTerminalObserver(observer func(Run)) {
	e.terminalObserver = observer
}

// lockRun acquires the per-run lock and returns its release func.
func (e *Engine) lockRun(runID string) func() {
	v, _ := e.runLocks.LoadOrStore(runID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// tryAdvance advances a run only if no other goroutine currently holds its
// lock; otherwise it skips (returns nil). Used by the worker poll loop so one
// long-running inline advance cannot stall the whole sweep.
func (e *Engine) tryAdvance(ctx context.Context, runID string) error {
	v, _ := e.runLocks.LoadOrStore(runID, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	if !mu.TryLock() {
		return nil
	}
	defer mu.Unlock()
	return e.advance(ctx, runID)
}

// NewEngine builds an engine over the given store + activity runner.
func NewEngine(store RunStore, acts *ActivityRunner) *Engine {
	return &Engine{
		store: store,
		acts:  acts,
		defs:  make(map[RunType]WorkflowDefinition),
		log:   logger.Get().WithComponent("ril.workflow.engine"),
		obs:   noopObserver{},
		now:   func() time.Time { return time.Now().UTC() },
		sleep: time.Sleep,
	}
}

// SetObserver binds the process-local metrics sink. Durable per-run evidence
// remains in the store's append-only audit surface.
func (e *Engine) SetObserver(observer Observer) {
	if observer == nil {
		e.obs = noopObserver{}
		return
	}
	e.obs = observer
}

// Register adds a workflow definition. Call at wiring time before Advance.
func (e *Engine) Register(def WorkflowDefinition) {
	e.defs[def.Type()] = def
}

// RegisterActivity binds one named side-effect adapter before the worker starts.
func (e *Engine) RegisterActivity(name string, fn ActivityFunc) {
	e.acts.Register(name, fn)
}

// SetBackgroundTask installs one bounded, best-effort task that runs before
// each worker poll. It is used for durable work that must be retried after a
// process restart but does not itself advance a workflow.
func (e *Engine) SetBackgroundTask(task func(context.Context) error) {
	e.backgroundTask = task
}

// StartRun persists a new run and drives it through its first phase (until it
// suspends, completes, or fails). Returns the run id.
func (e *Engine) StartRun(ctx context.Context, run *Run) (string, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", fmt.Errorf("workflow: run required")
	}
	tenant, _ := tenantFromContext(ctx)
	if run.TenantID != tenant {
		return "", fmt.Errorf("workflow: tenant conflict")
	}
	if _, ok := e.defs[run.Type]; !ok {
		return "", fmt.Errorf("workflow: no definition registered for type %q", run.Type)
	}
	if err := store.CreateRun(run); err != nil {
		return "", err
	}
	return run.RunID, e.Advance(ctx, run.RunID)
}

// StartOrResumeRun creates a deterministically identified run or resumes the
// matching persisted run. This closes the HTTP retry/process-restart window
// without allowing a caller to reuse a run id for different work.
func (e *Engine) StartOrResumeRun(ctx context.Context, run *Run) (string, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return "", err
	}
	if run == nil {
		return "", fmt.Errorf("workflow: run required")
	}
	tenant, _ := tenantFromContext(ctx)
	if run.TenantID != tenant {
		return "", fmt.Errorf("workflow: tenant conflict")
	}
	if run == nil || run.RunID == "" {
		return "", fmt.Errorf("workflow: deterministic run_id required")
	}
	if _, ok := e.defs[run.Type]; !ok {
		return "", fmt.Errorf("workflow: no definition registered for type %q", run.Type)
	}
	existing, err := store.GetRun(run.RunID)
	if err == nil {
		if !sameRunIdentity(existing, run) {
			return "", fmt.Errorf("workflow: run %s identity conflict", run.RunID)
		}
		return existing.RunID, e.Advance(ctx, existing.RunID)
	}
	if !errors.Is(err, ErrNotFound) {
		return "", err
	}
	if err := store.CreateRun(run); err != nil {
		// A concurrent retry may have won the insert. Adopt it only when every
		// stable identity field and the complete input match.
		existing, getErr := store.GetRun(run.RunID)
		if getErr != nil || !sameRunIdentity(existing, run) {
			return "", err
		}
		return existing.RunID, e.Advance(ctx, existing.RunID)
	}
	return run.RunID, e.Advance(ctx, run.RunID)
}

// GetRun returns the durable current state for a run.
func (e *Engine) GetRun(ctx context.Context, runID string) (*Run, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return nil, err
	}
	return store.GetRun(runID)
}

// ListRunsForTarget reads the full history of one tenant's target in creation
// order. Callers must check the owner before disclosing any run.
func (e *Engine) ListRunsForTarget(ctx context.Context, kind RunType, target string) ([]*Run, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return nil, err
	}
	return store.ListRunsForTarget(kind, target)
}

// ListSteps returns the durable checkpoints for one run.
func (e *Engine) ListSteps(ctx context.Context, runID string) ([]*Step, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return nil, err
	}
	return store.ListSteps(runID)
}

// ListAudit returns the append-only, tenant-scoped lifecycle record for one
// run. The active Postgres store implements this optional read surface.
func (e *Engine) ListAudit(ctx context.Context, tenantID, runID string, limit int) ([]AuditEvent, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return nil, err
	}
	scopedTenant, _ := tenantFromContext(ctx)
	if tenantID != scopedTenant {
		return nil, fmt.Errorf("workflow: tenant conflict")
	}
	reader, ok := store.(interface {
		ListAudit(string, string, int) ([]AuditEvent, error)
	})
	if !ok {
		return nil, errors.New("workflow: audit store not configured")
	}
	return reader.ListAudit(tenantID, runID, limit)
}

func sameRunIdentity(left, right *Run) bool {
	return left != nil && right != nil && left.RunID == right.RunID &&
		left.TenantID == right.TenantID && left.Type == right.Type && left.OwnerID == right.OwnerID &&
		left.ServerID == right.ServerID && left.CardID == right.CardID &&
		reflect.DeepEqual(left.Input, right.Input)
}

// Deliver routes an external signal (approval, agent-result, timer fire) to the
// suspended run awaiting it, then resumes the run. Returns ErrNotFound (wrapped)
// if no run is awaiting the signal — a benign race (already resumed).
func (e *Engine) Deliver(ctx context.Context, sig Signal) error {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return err
	}
	run, err := store.FindSuspendedBySignal(sig.Key)
	if err != nil {
		return err
	}
	if sig.DeliverAt.IsZero() {
		sig.DeliverAt = e.now()
	}
	release := e.lockRun(run.RunID)
	defer release()
	// Another delivery may have moved the run while this one waited.
	if run, err = store.GetRun(run.RunID); err != nil {
		return err
	}
	if run.Status != RunSuspended || run.AwaitingSignal != sig.Key {
		return fmt.Errorf("%w: suspended run awaiting %s", ErrNotFound, sig.Key)
	}

	if run.Context == nil {
		run.Context = map[string]any{}
	}
	run.Context[signalContextKey] = sig
	run.AwaitingSignal = ""
	from := run.Status
	run.Status = RunRunning
	if err := store.UpdateRun(run); err != nil {
		return err
	}
	e.observeRun(run, from)
	e.log.Info("ril_workflow_signal_delivered", "run_id", run.RunID, "signal", sig.Key, "timed_out", sig.TimedOut)
	return e.advance(ctx, run.RunID)
}

// Advance drives a run forward under the per-run lock. See advance for the
// step-driving logic.
func (e *Engine) Advance(ctx context.Context, runID string) error {
	release := e.lockRun(runID)
	defer release()
	return e.advance(ctx, runID)
}

// advance runs steps from current_step until the run suspends (awaiting a
// signal), completes (all steps done), or fails (a step exhausts retries,
// triggering saga compensation). Caller MUST hold the per-run lock. Safe to
// call repeatedly and after a restart — completed steps are not re-run.
func (e *Engine) advance(ctx context.Context, runID string) error {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return err
	}
	run, err := store.GetRun(runID)
	if err != nil {
		return err
	}
	// A suspended run moves only by its signal or timer, through Deliver.
	if IsTerminal(run.Status) || run.Status == RunSuspended {
		return nil
	}
	def, ok := e.defs[run.Type]
	if !ok {
		return fmt.Errorf("workflow: no definition registered for type %q", run.Type)
	}
	steps := def.Steps()
	policy := def.RetryPolicy()
	if run.Status == RunCompensating {
		return e.resumeCompensation(ctx, run, steps)
	}

	// A signal delivered by Deliver() is stashed in the run context; consume it
	// so it reaches the (re-entrant) suspending step on resume.
	pending := e.consumeSignal(run)

	if run.Status == RunPending {
		now := e.now()
		from := run.Status
		run.Status = RunRunning
		run.StartedAt = &now
		if err := store.UpdateRun(run); err != nil {
			return err
		}
		e.observeRun(run, from)
	}

	for run.CurrentStep < len(steps) {
		sd := steps[run.CurrentStep]
		step, err := e.getOrCreateStep(ctx, run, sd.Name)
		if err != nil {
			return err
		}

		// Already-completed step (restart/idempotent resume): skip forward.
		if step.Status == StepCompleted {
			run.CurrentStep++
			if err := store.UpdateRun(run); err != nil {
				return err
			}
			continue
		}

		rc := &RunContext{Run: run, Activities: e.acts, Signal: pending}
		pending = nil // a signal is consumed by the first step that runs

		res, runErr := e.runStepWithRetry(ctx, run.Type, step, sd, policy, rc)
		if runErr != nil {
			return e.failWithCompensation(ctx, run, steps, runErr)
		}
		if res.Suspend != nil {
			return e.suspend(ctx, run, res.Suspend)
		}

		// Success: checkpoint the step, advance the run.
		now := e.now()
		step.Status = StepCompleted
		step.Output = res.Output
		step.Error = ""
		step.FinishedAt = &now
		if err := store.UpdateStep(step); err != nil {
			return err
		}
		e.observeStep(run.Type, step, StepRunning)
		run.CurrentStep++
		if err := store.UpdateRun(run); err != nil {
			return err
		}
	}

	now := e.now()
	from := run.Status
	run.Status = RunCompleted
	run.FinishedAt = &now
	if err := store.UpdateRun(run); err != nil {
		return err
	}
	e.observeRun(run, from)
	e.log.Info("ril_workflow_run_completed", "run_id", run.RunID, "type", string(run.Type))
	return nil
}

// runStepWithRetry executes a step, retrying transient failures per the policy
// with exponential backoff. A returned StepResult with a non-nil Suspend (or a
// successful result) ends the loop immediately — suspend/resume does NOT consume
// the retry budget; only failures increment Attempt.
func (e *Engine) runStepWithRetry(ctx context.Context, runType RunType, step *Step, sd StepDef, policy RetryPolicy, rc *RunContext) (StepResult, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return StepResult{}, err
	}
	for {
		now := e.now()
		step.StartedAt = &now
		// Pending->Running (first run) or Failed->Running (retry). On resume the
		// step is already Running; UpdateStep treats same-status as a no-op.
		from := step.Status
		step.Status = StepRunning
		if err := store.UpdateStep(step); err != nil {
			return StepResult{}, err
		}
		e.observeStep(runType, step, from)

		res, err := safeRunStep(ctx, sd.Run, rc)
		if err == nil {
			return res, nil
		}

		step.Attempt++
		step.Error = err.Error()
		from = step.Status
		step.Status = StepFailed
		if uerr := store.UpdateStep(step); uerr != nil {
			return StepResult{}, uerr
		}
		e.observeStep(runType, step, from)
		e.log.Warn("ril_workflow_step_failed", "run_id", step.RunID, "step", step.Name, "attempt", step.Attempt, "error", err.Error())

		if !policy.ShouldRetry(step.Attempt) {
			return StepResult{}, err
		}
		e.sleep(policy.Backoff(step.Attempt + 1))
		rc.Signal = nil // a signal is only valid for the first execution
	}
}

// suspend transitions the run to suspended awaiting a signal, optionally arming
// a durable timer that will deliver the same signal (timed-out) on expiry.
func (e *Engine) suspend(ctx context.Context, run *Run, d *SuspendDirective) error {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return err
	}
	from := run.Status
	suspended := *run
	suspended.Status = RunSuspended
	suspended.AwaitingSignal = d.SignalKey
	var timer *Timer
	if d.Timeout > 0 {
		kind := d.TimerKind
		if kind == "" {
			kind = TimerEscalation
		}
		timer = &Timer{RunID: run.RunID, Kind: kind, FireAt: e.now().Add(d.Timeout), SignalKey: d.SignalKey}
	}
	if err := store.SuspendRun(&suspended, timer); err != nil {
		return err
	}
	*run = suspended
	e.observeRun(run, from)
	e.log.Info("ril_workflow_run_suspended", "run_id", run.RunID, "signal", d.SignalKey, "timeout", d.Timeout.String())
	return nil
}

// failWithCompensation records the original failure before driving the saga.
func (e *Engine) failWithCompensation(ctx context.Context, run *Run, stepDefs []StepDef, cause error) error {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return err
	}
	from := run.Status
	run.Status = RunCompensating
	run.Error = cause.Error()
	if err := store.UpdateRun(run); err != nil {
		return err
	}
	e.observeRun(run, from)
	e.log.Warn("ril_workflow_compensating", "run_id", run.RunID, "cause", cause.Error())
	return e.resumeCompensation(ctx, run, stepDefs)
}

// resumeCompensation resumes only reverse rollback. Pending work and errors
// retain the compensating phase, except a proven ErrCompensationFailed, which
// ends the run. A completed rollback is never called again.
func (e *Engine) resumeCompensation(ctx context.Context, run *Run, stepDefs []StepDef) error {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return err
	}
	steps, err := store.ListSteps(run.RunID)
	if err != nil {
		return err
	}
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		if st.Status != StepCompleted {
			continue
		}
		if st.StepIndex < 0 || st.StepIndex >= len(stepDefs) {
			continue
		}
		comp := stepDefs[st.StepIndex].Compensate
		if comp == nil {
			continue
		}
		rc := &RunContext{Run: run, Activities: e.acts}
		res, cerr := safeRunStep(ctx, comp, rc)
		if res.CompensationFinalized && errors.Is(cerr, ErrCompensationFailed) {
			persisted, gerr := store.GetRun(run.RunID)
			if gerr != nil {
				return gerr
			}
			if persisted.Status != RunFailed {
				return ErrRollbackGapRevisionStale
			}
			from := run.Status
			*run = *persisted
			e.log.Error("ril_workflow_compensation_failed", "run_id", run.RunID, "step", st.Name, "error", cerr.Error())
			e.observeRun(run, from)
			e.log.Warn("ril_workflow_run_failed", "run_id", run.RunID, "error", run.Error)
			return nil
		}
		// Persist adapter checkpoints before pending/error returns or step
		// completion. External effects still use their stable activity key.
		if err := store.UpdateRun(run); err != nil {
			return err
		}
		if cerr != nil {
			st.Error = cerr.Error()
			if err := store.UpdateStep(st); err != nil {
				return err
			}
			e.log.Error("ril_workflow_compensation_failed", "run_id", run.RunID, "step", st.Name, "error", cerr.Error())
			if errors.Is(cerr, ErrCompensationFailed) {
				// The step stays uncompensated and no earlier step is rolled
				// back on top of a failed rollback.
				break
			}
			return cerr
		}
		if res.Pending || res.Suspend != nil {
			return nil
		}
		stepFrom := st.Status
		st.Status = StepCompensated
		st.Error = ""
		if uerr := store.UpdateStep(st); uerr != nil {
			return uerr
		}
		e.observeStep(run.Type, st, stepFrom)
	}

	now := e.now()
	from := run.Status
	run.Status = RunFailed
	run.FinishedAt = &now
	if err := store.UpdateRun(run); err != nil {
		return err
	}
	e.observeRun(run, from)
	e.log.Warn("ril_workflow_run_failed", "run_id", run.RunID, "error", run.Error)
	return nil
}

func (e *Engine) observeRun(run *Run, from RunStatus) {
	if run == nil || from == run.Status {
		return
	}
	var elapsed time.Duration
	if run.StartedAt != nil && run.FinishedAt != nil {
		elapsed = run.FinishedAt.Sub(*run.StartedAt)
	}
	e.obs.ObserveRunTransition(run.Type, from, run.Status, elapsed)
	if e.terminalObserver != nil && (run.Status == RunCompleted || run.Status == RunFailed || run.Status == RunCancelled) {
		e.terminalObserver(*run)
	}
}

func (e *Engine) observeStep(runType RunType, step *Step, from StepStatus) {
	if step == nil || from == step.Status {
		return
	}
	var elapsed time.Duration
	if step.StartedAt != nil {
		end := e.now()
		if step.FinishedAt != nil {
			end = *step.FinishedAt
		}
		elapsed = end.Sub(*step.StartedAt)
	}
	e.obs.ObserveStepTransition(runType, step.Name, from, step.Status, step.Attempt, elapsed)
}

// getOrCreateStep returns the step row for run.CurrentStep, creating a pending
// row (with a stable idempotency key) on first encounter.
func (e *Engine) getOrCreateStep(ctx context.Context, run *Run, name string) (*Step, error) {
	store, err := e.tenantStore(ctx)
	if err != nil {
		return nil, err
	}
	step, err := store.GetStep(run.RunID, run.CurrentStep)
	if err == nil {
		return step, nil
	}
	if !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	step = &Step{
		RunID:          run.RunID,
		StepIndex:      run.CurrentStep,
		Name:           name,
		Status:         StepPending,
		IdempotencyKey: fmt.Sprintf("%s:%d", run.RunID, run.CurrentStep),
	}
	if err := store.CreateStep(step); err != nil {
		return nil, err
	}
	return step, nil
}

// consumeSignal extracts and removes a delivered signal from the run context.
func (e *Engine) consumeSignal(run *Run) *Signal {
	if run.Context == nil {
		return nil
	}
	raw, ok := run.Context[signalContextKey]
	if !ok {
		return nil
	}
	delete(run.Context, signalContextKey)
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var sig Signal
	if json.Unmarshal(b, &sig) != nil {
		return nil
	}
	return &sig
}

// safeRunStep invokes a step function, converting a panic into an error so one
// bad step cannot crash the engine/worker.
func safeRunStep(ctx context.Context, fn StepFunc, rc *RunContext) (res StepResult, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("workflow: step panicked: %v", r)
		}
	}()
	return fn(ctx, rc)
}
