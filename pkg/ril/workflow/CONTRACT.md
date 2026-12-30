# pkg/ril/workflow — Component Contract

**Status:** binding for the package. Companion to the RIL Orchestration ADR
(`docs/ADR/`). Last updated 2026-08-26.

## Purpose

A durable, **embedded** workflow-orchestration engine for the Runtime
Intelligence Layer. It drives the multi-step, long-running, human-in-the-loop
flows the RIL needs — Action-Card remediation, drift correction, cert rotation,
rolling updates — with crash/restart safety, retries, durable timers, and saga
compensation (rollback).

It is the durable **executor** substrate. Approval and execution today live in
`internal/routes/ril_governed_actions.go` and
`internal/rilactionexecution/service.go`, with the ledger in
`pkg/controlplane/ril_action_execution_ledger.go`; this engine adds
checkpoint/resume and saga compensation on top of that path.

## Design: checkpoint-per-step state machine (NOT replay)

A workflow is an ordered list of named steps (`WorkflowDefinition.Steps()`).
The engine:

1. Persists the run's **current mutable state** in `ril_workflow_runs`
   (`current_step` = source of truth) and one row per step in
   `ril_workflow_steps`.
2. Runs `Steps()[current_step]`, checkpoints the step result, then advances
   `current_step`. A restart between those writes observes the completed step
   and advances without executing it again.
3. On restart, reads `current_step` and **continues from there**. Completed
   steps are NOT re-executed (idempotency keys guard side effects).
4. A step may **suspend** the run (`SuspendDirective`) to await an external
   signal (approval, agent-result) and/or arm a durable timer
   (escalation/reminder). The run goes `suspended`; a `Signal` or fired
   `Timer` resumes it. A delivery failure leaves the timer due and retryable;
   only a successful delivery or an already-resolved signal marks it fired.
5. On unrecoverable step failure, the engine runs each completed step's
   `Compensate` in reverse order (saga). Pending compensation, or one whose
   outcome is unclear, remains `compensating` and is polled by the existing
   worker, including after a restart. The run context checkpoints the recovery
   job before returning; stable activity keys and canonical durable job
   reservations close the gap before that checkpoint. Only confirmed recovery
   marks the step compensated. An unclear rollback ends, as failed, once its
   exact command is settled: by the owner's decision on the unknown outcome, by
   a late answer of the server, or because no server ever ran it. It is never
   sent again. Its command is queued only under the running job's execution
   fence, so none can appear after the job ended. Homelab keeps a settled command
   for a day. When a record may have been removed (`command_record_beyond_retention`),
   or an earlier one is missing before a later one (`earlier_command_record_missing`),
   the gap is named on the compensating run, stays blocked across timeouts,
   restarts and late replies, and no longer ends by itself. The current
   authenticated owner can list it through the worker's existing unresolved
   outcomes route and record an independently verified outcome through the
   personal `verify-rollback` action
   (`verified_applied` or `verified_not_applied`, never `accept_unknown`) under
   the existing owner, tenant, expected-revision and fresh multi-factor rules;
   that resolution is tied to the exact run, card, execution, job and missing
   command, issues no new command or grant, never infers success, and ends the
   compensation and original operation as `failed`. These rules hold only among
   processes that follow them. A process of an earlier release can start a job
   from an outdated copy, sends under the first ID it does not find, although
   the record of that ID may have been removed, and queues a rollback without
   the fence. So while one still runs, and for a rollback it queued, a proof
   that no server ran it is not reliable. A release is only safe here once every
   earlier process has ended. Nothing in the code enforces that. A recovery card whose
   approval ends before it began is closed as `dismissed`. A rollback proven to have failed
   (`ErrCompensationFailed`) is not repeated: its step keeps the error and no
   earlier step is rolled back. In both cases the original run then becomes
   `failed` with its original cause. This process-local engine does not claim
   fleet fencing.

## Reused existing infrastructure (do NOT duplicate)

- `pkg/ril/actions` — governed action-card authority and lifecycle over
  Postgres. The remediation workflow **drives this authority**; it does not own
  a second card state machine.
- `internal/rilactionexecution` plus `pkg/grpcserver` — the governed action
  activity reuses the exact-once execution ledger and the typed
  `SendStackKitCommand` path. `StackKitCommandHandler` binds each result to the
  exact command, agent, and pinned release before the activity can checkpoint
  public-safe evidence. The legacy generic `Server.Results()` channel is not a
  governed StackKits result authority and must not be wired into RIL.
- `pkg/drift` — drift detection, consumed by the drift-correction workflow.
- `pkg/db/migrations` — Postgres schema via numbered SQL migrations (008).

## Design choices

- **Checkpoint state, not event sourcing.** State is mutable in the store;
  the audit trail is append-only and is not read to reconstruct run state.
  (This is what separates "adopt Temporal patterns" from "clone Temporal".)
- **Operator-defined workflows.** This engine runs an operator-defined set
  of Go workflows. Generic, user-defined workflows live in kombify-AI.
- **Embedded.** Runs on the product's own Postgres without a Temporal
  cluster — D11: RIL is an OSS, self-hostable product standard.
- **Not the provisioning queue.** `pkg/jobs.Queue` (in-memory, 24h TTL,
  single-step) stays the substrate for short provisioning/deploy/drift jobs.
  This engine is separate and durable for long-running RIL workflows.
- **Approval is not execution.** `/approve` records the decision; the explicit
  `/execute` command creates or resumes the deterministic remediation run. A
  failed action may report a separately approved recovery primitive, but the
  workflow never auto-executes that new authority.

## Tables (migration 008)

- `ril_workflow_runs` — run state (SoT). `status ∈ {pending, running,
  suspended, completed, failed, compensating, cancelled}`.
- `ril_workflow_steps` — per-step checkpoint. `status ∈ {pending, running,
  completed, failed, skipped, compensated}`. `(run_id, step_index)` unique;
  `idempotency_key` unique.
- `ril_workflow_timers` — durable timers. `kind ∈ {escalation, reminder,
  retry, schedule}`; swept by the worker, deliver a `signal_key` on fire.

## Audit and observability

- Every Postgres run, step, and timer mutation commits its current state and a
  sanitized append-only record in the existing central `audit_events` table in
  one transaction. Audit records never contain workflow input, context, output,
  raw errors, idempotency keys, credentials, or connector material.
- `GET /v1/ril/workflow-runs/{runId}` exposes the sanitized run, step, and audit
  history only when both owner and tenant match the authenticated inventory
  scope. Missing or foreign runs are indistinguishable and the response is
  `private, no-store`.
- The central `/metrics` registry publishes bounded `homelab_ril_workflow_*`
  transition, duration, and timer counters/histograms. Labels are limited to
  closed run type, step name, status, timer kind, and outcome values; run,
  tenant, owner, card, signal, and server identifiers are forbidden labels.

## Testability

Engine tests use an in-memory `fakeStore` (fake_store_test.go) that validates
all state-machine transitions via `ValidateRunTransition`/`ValidateStepTransition`.
The durable-timer invariant reconstructs the engine over the same store before
the worker sweep, so restart recovery is tested instead of an in-memory-only
callback path. `mise run test:race:core` includes the engine, definitions, and
activities in the repository's existing CGO/Linux race lane.
