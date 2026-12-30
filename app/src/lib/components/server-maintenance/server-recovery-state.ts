import type { JobDetail } from "#lib/api/jobs.js";
import type {
  ServerRestoreDrill,
  ServerRestoreDrillRun,
} from "#lib/api/server-recovery.js";
import { parseApiError } from "#lib/api/errors.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

const UNDO_REASONS: Record<string, MessageKey> = {
  change_undo_unavailable: "ui.serverRecovery.undoReason.unavailable",
  change_undo_not_started: "ui.serverRecovery.undoReason.notStarted",
  no_verified_change: "ui.serverRecovery.undoReason.none",
  change_not_last: "ui.serverRecovery.undoReason.notLast",
  change_running: "ui.serverRecovery.undoReason.running",
  server_changed_since: "ui.serverRecovery.undoReason.serverChanged",
  change_too_old: "ui.serverRecovery.undoReason.tooOld",
  server_state_unknown: "ui.serverRecovery.undoReason.serverUnknown",
  earlier_setup_unknown: "ui.serverRecovery.undoReason.setupUnknown",
  stackkits_version_changed: "ui.serverRecovery.undoReason.stackkitsChanged",
  stackkits_version_unknown: "ui.serverRecovery.undoReason.stackkitsChanged",
  app_version_changed: "ui.serverRecovery.undoReason.appVersion",
  app_settings_changed: "ui.serverRecovery.undoReason.appSettings",
  app_access_changed: "ui.serverRecovery.undoReason.access",
  server_settings_changed: "ui.serverRecovery.undoReason.settings",
  rolled_back_setup_undecided: "ui.serverRecovery.undoReason.setupUndecided",
  service_locked: "ui.serverRecovery.undoReason.serviceLocked",
  setup_changed_meanwhile: "ui.serverRecovery.undoReason.savedSetupChanged",
  other_change_open: "ui.serverRecovery.undoReason.otherChangeOpen",
  address_changed: "ui.serverRecovery.undoReason.addressChanged",
  several_servers: "ui.serverRecovery.undoReason.severalServers",
  service_action_active: "ui.serverRecovery.undoReason.serviceActionActive",
  maintenance_active: "ui.serverRecovery.undoReason.maintenanceActive",
  idempotency_key_reused: "ui.serverRecovery.undoReason.keyReused",
};

const DRILL_REASONS: Record<string, MessageKey> = {
  restore_drill_unavailable: "ui.serverRecovery.restoreDrillReason.unavailable",
  restore_drill_not_started: "ui.serverRecovery.restoreDrillReason.notStarted",
  restore_drill_no_home: "ui.serverRecovery.restoreDrillReason.noHome",
  restore_drill_running: "ui.serverRecovery.restoreDrillReason.running",
  restore_drill_recent: "ui.serverRecovery.restoreDrillReason.recent",
  backup_already_proven: "ui.serverRecovery.restoreDrillReason.proven",
  too_many_restore_drills: "ui.serverRecovery.restoreDrillReason.tooMany",
  server_off: "ui.serverRecovery.restoreDrillReason.serverOff",
  home_off: "ui.serverRecovery.restoreDrillReason.homeOff",
  server_unconfirmed: "ui.serverRecovery.restoreDrillReason.serverUnconfirmed",
  server_busy: "ui.serverRecovery.restoreDrillReason.serverBusy",
  no_backup: "ui.serverRecovery.restoreDrillReason.noBackup",
  needs_update: "ui.serverRecovery.restoreDrillReason.needsUpdate",
  room_unknown: "ui.serverRecovery.restoreDrillReason.roomUnknown",
  service_action_active:
    "ui.serverRecovery.restoreDrillReason.serviceActionActive",
  maintenance_active: "ui.serverRecovery.restoreDrillReason.maintenanceActive",
};

const DRILL_OUTCOME_REASONS: Record<string, MessageKey> = {
  backup_unreadable: "ui.serverRecovery.restoreDrillOutcome.backupUnreadable",
  apps_not_ready: "ui.serverRecovery.restoreDrillOutcome.appsNotReady",
  leftovers: "ui.serverRecovery.restoreDrillOutcome.leftovers",
  no_answer: "ui.serverRecovery.restoreDrillOutcome.noAnswer",
  interrupted: "ui.serverRecovery.restoreDrillOutcome.interrupted",
  other: "ui.serverRecovery.restoreDrillOutcome.failed",
  no_room: "ui.serverRecovery.restoreDrillOutcome.noRoom",
  owner_decision: "ui.serverRecovery.restoreDrillOutcome.ownerDecision",
  not_started: "ui.serverRecovery.restoreDrillOutcome.notStarted",
};

const DRILL_STATUS_LABELS: Record<string, MessageKey> = {
  queued: "ui.serverRecovery.restoreDrillStatus.queued",
  running: "ui.serverRecovery.restoreDrillStatus.running",
  passed: "ui.serverRecovery.restoreDrillStatus.passed",
  failed: "ui.serverRecovery.restoreDrillStatus.failed",
  waiting: "ui.serverRecovery.restoreDrillStatus.waiting",
  cancelled: "ui.serverRecovery.restoreDrillStatus.cancelled",
  canceled: "ui.serverRecovery.restoreDrillStatus.cancelled",
};

function entry(
  keys: Record<string, MessageKey>,
  code: unknown,
): string | undefined {
  if (typeof code !== "string" || !Object.hasOwn(keys, code)) return;
  const key = keys[code];
  if (key !== undefined) return tr(key);
}

export function undoReason(reason?: string): string {
  return entry(UNDO_REASONS, reason) ?? tr("ui.serverRecovery.undoNotPossible");
}

export function drillReason(reason?: string): string {
  return (
    entry(DRILL_REASONS, reason) ?? tr("ui.serverRecovery.restoreDrillHelp")
  );
}

export function drillLabel(status: string): string | undefined {
  return entry(DRILL_STATUS_LABELS, status);
}

export function drillRunning(drill: ServerRestoreDrill | null): boolean {
  const status = drill?.last?.status;
  return (
    status === "queued" ||
    status === "running" ||
    drill?.run.reason_code === "restore_drill_running"
  );
}

export interface RecoveryNote {
  text: string;
  error?: boolean;
}

/** A drill that could not start is a finished attempt. A waiting undo job is still active. */
export function drillOutcome(
  run?: ServerRestoreDrillRun,
): RecoveryNote | undefined {
  if (!run || run.status === "passed") return;
  if (run.status === "cancelled" || run.status === "canceled") {
    return { text: tr("ui.serverRecovery.restoreDrillOutcome.cancelled") };
  }
  if (run.status !== "failed" && run.status !== "waiting") return;
  const text =
    entry(DRILL_OUTCOME_REASONS, run.reason_code) ??
    entry(DRILL_REASONS, run.reason_code);
  return run.status === "waiting"
    ? { text: text ?? tr("ui.serverRecovery.restoreDrillOutcome.waiting") }
    : {
        text: text ?? tr("ui.serverRecovery.restoreDrillOutcome.failed"),
        error: true,
      };
}

function record(value: unknown): Record<string, unknown> | undefined {
  if (typeof value === "object" && value !== null && !Array.isArray(value))
    return value as Record<string, unknown>;
}

export function undoSucceeded(job: JobDetail): boolean {
  return job.state === "completed" && record(job.result)?.success !== false;
}

export function undoOutcome(job: JobDetail): RecoveryNote | undefined {
  const result = record(job.result);
  if (undoSucceeded(job)) {
    // The rollback and restoring the saved configuration have distinct outcomes.
    if (record(result?.saved_setup)?.status === "kept")
      return { text: tr("ui.savedSetup.notice") };
    return;
  }
  if (job.state === "canceled" || job.state === "cancelled")
    return { text: tr("ui.serverRecovery.undoCancelled") };
  const reason = record(result?.change_undo)?.reason_code;
  const text =
    entry(UNDO_REASONS, reason) ?? entry(UNDO_REASONS, job.reason_code);
  // Only the guidance is meant for the owner. Job error details are diagnostics.
  return {
    text:
      text ||
      job.user_guidance?.body?.trim() ||
      tr("ui.serverRecovery.undoFailed"),
    error: true,
  };
}

export function refusal(cause: unknown, action: "undo" | "drill") {
  const error = parseApiError(cause);
  const details = record(error.details);
  // A maintenance denial comes from a different envelope than the two recovery routes.
  const reason = details?.reason_code ?? details?.reason;
  const known = entry(action === "undo" ? UNDO_REASONS : DRILL_REASONS, reason);
  // Even a "not started" response can mean a replay lookup failed.
  // Keep the request key and show the localized reason independently.
  const uncertain =
    !error.status || error.status === 408 || error.status >= 500;
  const fallback =
    action === "undo"
      ? tr("ui.serverRecovery.undoNotPossible")
      : tr("ui.serverRecovery.restoreDrillReason.notStarted");
  return {
    uncertain,
    text:
      known ||
      error.outcome?.userGuidance?.body ||
      (uncertain ? tr("ui.serverRecovery.requestUnknown") : fallback),
  };
}
