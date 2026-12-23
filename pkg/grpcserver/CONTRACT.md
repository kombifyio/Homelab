# Runtime Intelligence Layer

## Purpose

The beyond-IaC operational layer that manages infrastructure after provisioning. Provides live monitoring, drift detection, self-healing, auto-remediation, and Day-2+ operations through a gRPC agent network connected via mTLS.

## Core Features

- [x] gRPC agent protocol (Register, Heartbeat, CommandStream, ReportStatus, RunPreChecks)
- [x] mTLS certificate management (generation, validation, per-agent certs)
- [x] Command queue with backpressure (max 1000 pending) and persistence
- [x] Bidirectional command streaming (Core↔Agent)
- [x] OpenTofu + Terramate command wire (TofuCommand, TerramateCommand) —
  compatibility only; direct tofu/terramate dispatch is retired and execution
  authority is not owned here (ADR-015 superseded, see docs/ARCHITECTURE.md)
- [x] Drift detection (scheduler + handler; the operator UI was removed
  2026-08-19)
- [x] Health endpoints (/live, /ready, /startup)
- [x] Server inventory (RIL: ril_servers collection, inventory store, REST API)
- [x] RIL proto extensions (GetSystemInfo, ReportHealEvent, ReportDetection, StreamLogs, GetUpdateCandidates)
- [x] Action-Card CRUD (ril_action_cards collection, approve/dismiss lifecycle)
- [x] Self-Heal audit log (ril_heal_events collection, recipe registry)
- [x] Self-Heal Watchdog (agent-side: 5 curated recipes with auto-exec)
- [ ] Detection Engines (update-scanner, error-matcher, resource-monitor,
  security-scanner, drift-detector) — a first `pkg/ril/detection` draft was
  never wired and was removed 2026-08-19
- [x] Action-Card lifecycle state machine (pending→approved→executing→completed/failed, retry path)
- [x] NL Server Access API (Phase 3: command dispatch, services, containers, logs, metrics, config, updates, diff, search)
- [x] ConnectedAgent extended with Services + Containers for live agent state
- [x] ril_commands collection + migration (037)
- [x] Phase 4: Ad-hoc specialist agents (homelab-scanner Worker + homelab-diagnostic Vertex ADK in kombify-Agents)
- [x] Phase 5: Personal AI / Sovereignty mode (Ollama sidecar manager + local model API)
- [ ] gRPC handler implementations for ReportHealEvent + ReportDetection (protoc regen is unblocked; see Code generation below)
- [ ] Auto-restart failed tunnels/services
- [ ] Drift auto-correction (remediation engine)
- [ ] Certificate auto-renewal workflow
- [ ] Event bus with correlation and notification dispatch
- [ ] Rolling update orchestration

## User notifications (smart-home notices)

- `ReportUserNotification(UserNotification) returns (UserNotificationAck)` is the
  opt-in `user_notification` agent-channel class
  (`STACKKITS-PRODUCT-BOUNDARY-STANDARD.md` §14.9). The agent is authenticated like
  every other RPC; the node identity (tenant, stack, owner) comes from that
  authentication, never from the message. Core bounds the text (280
  characters), rate-limits the node (30 per hour), collapses by
  `automation_id`, resolves the recipients and dispatches the Feed item. A
  refusal is a structured ack (`refusal_code`, `retry_after_seconds`), not a
  transport error. The node holds no notifications-engine credential.
- `STACKKIT_OPERATION_HOUSEHOLD_REMOVE = 52` removes one household subject
  (`stackkit user remove <username> --owner-approve --json`). It requires Owner
  approval and `household_username`.

## StackKitCommand owner recovery fields

- `STACKKIT_OPERATION_OWNER_RECOVERY_SETUP = 93` (`stackkit break-glass setup
  --seal-to`), `OWNER_RECOVERY_ACKNOWLEDGE = 94` (`break-glass acknowledge`) and
  `OWNER_RECOVERY_WRITE = 95` (`break-glass write`) require Owner approval and an
  agent that advertises `stackkit.owner-recovery.v1`. All three require
  `stackkit_instance_id`, and the Agent refuses a workspace of another instance.
- A setup carries `owner_recovery_envelope_key` (field 115) and the single-use
  `owner_recovery_attempt_id` (field 117). An acknowledge of a sealed setup
  carries `owner_recovery_setup_id` (field 116) and `owner_recovery_confirmation`
  (field 118), of a console setup neither. No other operation may.
- The sealed envelope of a setup travels only in `sensitive_result_json`, never
  in the stored result, and Core refuses an answer that is not sealed. The public
  result is built new from an allowlist, by the Agent before it is journaled and
  by Core before it is stored: status, release, and for a failure
  `data.failure`, one of `not_started`, `command_failed`, `timed_out`,
  `interrupted`, `invalid_answer` or `unknown`. Live logs, stderr and rollout
  events of these operations are dropped on the node. Rejections and reasons are
  stored as fixed names too.
- The Agent passes the confirmation to the CLI on standard input.
- On a timeout the Agent sends TERM first, so that StackKits unpauses the
  identity runtime. After any abnormal end, and while it reconciles after a
  restart, the Agent runs `stackkit break-glass resume` (executor operation
  `recovery.resume`). Only when that succeeded is the command settled: a failure
  as failed, an unknown outcome as `not_applied`. Otherwise the outcome stays
  unknown as `identity_runtime_still_paused` and the cleanup is tried again,
  at most every 15 seconds. Nothing else is sent again on its own, and the node refuses a
  repeated attempt ID.

## StackKitCommand Advanced fields

- `STACKKIT_OPERATION_ADVANCED_TRUST_IMPORT = 24` imports the installation's
  Advanced issuer trust bundle. It requires Owner approval and
  `advanced_trust_bundle` (field 35, at most 64 KiB); no other operation may
  carry that field. The Agent writes the bundle to
  `.stackkit/homelab-advanced-trust-bundle.json` in the workspace and runs
  `stackkit advanced trust import --bundle <file> --expect-sha256 <digest>
  --owner-approve --json`. Agents that support it advertise
  `stackkit.advanced-trust-import.v1`. A successful result must carry
  `stackkit.local-advanced-trust/v1` evidence whose `bundleSHA256` pins the
  dispatched bytes.
- `ADVANCED_CHANGE_SET_CREATE = 25`, `ADVANCED_CHANGE_SET_APPLY = 26`,
  `ADVANCED_DRIFT_RECONCILE = 27`, `ADVANCED_ROLLBACK = 28` and
  `ADVANCED_RESTORE_DRILL = 29` are the capability-gated Advanced operations
  (`terramate.change-set.create`, `terramate.change-set.apply`,
  `drift.reconcile.advanced`, `rollback.coordinated`, `restore.drill` in the
  `stackkit.advanced-operations/v1` catalog). Each requires
  `advanced_capability` (field 36, at most 64 KiB); every other operation
  rejects it. The Agent renders the argv from the pinned release's catalog,
  refuses entries that are not available, writes the capability to a 0600
  file under `.stackkit` for `--capability` and removes it afterwards.
  Agents that support them advertise `stackkit.advanced-operations.v1`.
- `candidate_spec_json` (field 29) is accepted by `INIT` and by the change-set
  create, apply and Advanced reconcile operations (bounded JSON); without it
  those three use the workspace StackSpec at `spec_path`.
- `change_set_id` (37) and `change_set_sha256` (38) are required by
  change-set apply and Advanced reconcile and rejected elsewhere;
  `rollback_target_ref` (39) is required by `ADVANCED_ROLLBACK` (an
  executor-state snapshot id or a change-set id). Rollback and restore drill
  require Owner approval.
- `StackKitResult.advanced_change_set_sha256` (field 15) is set only for a
  successful change-set create: the SHA-256 of the stored record the result
  names in `data.path`.
- Deprecated: `DRIFT_RECONCILE` and `STACKKIT_DRIFT_MODE_STANDARD`. Validation
  rejects both; managed deployments reconcile only in Advanced Mode.
- Rollout events may carry the per-stack statuses `converged`, `drifted`,
  `pending_root` and `other_host` of the Advanced phases.

## Constraints

- MUST: All agent communication uses gRPC over mTLS (TLS 1.3)
- MUST: Every agent has a unique CA-signed certificate with agent ID in CN
- MUST: Commands are persisted to survive Core restarts
- MUST: No silent recovery — all remediation actions logged and visible in UI
- MUST: Auto-remediation is feature-gated (requires explicit user consent)
- MUST NOT: Execute remediation without a defined rollback path
- MUST NOT: Allow agents without valid mTLS certificates
- MUST NOT: Exceed command queue backpressure limit (1000 pending)

## Success Criteria

- Agents register and maintain heartbeat at ~30s intervals
- Core detects agent offline within 3 missed heartbeats
- Drift detection correctly identifies state divergence between IaC and actual
- Commands execute on agents and results stream back in real-time
- Certificate rotation completes without agent downtime

## Notes

- RIL public-beta contract: docs/RIL_HARNESS_PUBLIC_BETA.md
- Durable orchestration decision: docs/ADR/0030-ril-orchestration-engine.md
- Proto definition: api/proto/agent.proto
- Code generation: `mise run proto:generate` regenerates `pkg/api/agentpb` from
  `api/proto/agent.proto` through `buf.yaml`/`buf.gen.yaml`; `buf`,
  `protoc-gen-go` and `protoc-gen-go-grpc` are pinned in `mise.toml` [tools].
  `mise run proto:check` fails on drift and the affected dev gate runs it when
  the proto, the buf config or `pkg/api/agentpb` changes. Never hand-edit the
  generated files.
- Implementation: pkg/grpcserver/, pkg/jobs/drift_handler.go, pkg/auth/certs.go
- RIL packages: pkg/ril/actions/, internal/routes/ril_*.go
- Watchdog: pkg/agent/watchdog/ (5 recipes: service-restart, tunnel-reconnect, cert-rotate, disk-cleanup, oom-recovery)
