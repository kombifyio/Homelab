/**
 * Session tracker for governed service actions.
 *
 * Every governed mutation (start, stop, restart, update, backup) is accepted
 * by the control plane as a governed RIL action card and a logs page as a
 * job, and the card or the job receipt (not the POST acknowledgement) is the
 * result. The tracker owns
 * that lifecycle for every surface that runs actions - the Services board and
 * the application detail page - so a button renders the same executing /
 * verifying truth everywhere:
 *
 *   queueing -> queued/running (job) -> completed -> verifying (the server
 *   measures again after the action) -> done.
 *
 * Log pages ride the same job mechanism but are collected into `logs`.
 */
import { getJob, type JobDetail } from "../api/jobs";
import {
  SERVICE_LOCK_ACTIONS,
  getGovernedActionCard,
  getManagedServiceLogs,
  runManagedServiceAction,
  type ApplicationUpdateOutcome,
  type ApplicationUpdateSelection,
  type ManagedServiceAction,
  type ManagedServiceLogEntry,
  type CanonicalService,
} from "../api/services";
import { homeChangeRefusalText } from "../api/errors";
import { tr, type MessageKey } from "../i18n.svelte";
import type { ApplicationReading } from "./application-reading";
import { readOwnApplicationLogs } from "./own-application";
import {
  serviceActionFailureKind,
  serviceActionFailureKindForCard,
  serviceActionFailureText,
} from "./service-action-failure";

export interface TrackedServiceAction {
  action: ManagedServiceAction;
  jobId: string;
  /** The governed action card a mutation runs as. */
  actionCardId?: string;
  state: string;
  detail?: string;
  logCursor?: string;
  expectedInventoryRevision: number;
  converging?: boolean;
  convergenceDeadline?: number;
  /** The server says that it has measured since it finished the action. */
  reported?: boolean;
  /** The server's time of the newest report read since, which only names it. */
  report?: string;
  /** How many different reports the page has read since the action ended. */
  reports?: number;
  reasonCode?: string;
  retryable?: boolean;
  historyId?: string;
  /** The release an application update moves to. */
  update?: ApplicationUpdateSelection;
  /** What the node did for an application update (updated, rolled back, ...). */
  applicationOutcome?: ApplicationUpdateOutcome;
}

export interface TrackedServiceLogs {
  loading: boolean;
  entries: ManagedServiceLogEntry[];
  nextCursor?: string;
  error?: string;
}

/** One governed action run in this browser session (never persisted). */
export interface ServiceActionHistoryEntry {
  id: string;
  serviceId: string;
  serviceName: string;
  action: ManagedServiceAction;
  jobId: string;
  state: string;
  detail?: string;
  startedAt: string;
  updatedAt: string;
}

/** The slice of a canonical service the tracker needs to run an action. */
export interface TrackableService {
  id: string;
  name: string;
  inventory_revision: number;
}

export interface ServiceActionTrackerHooks {
  /** Re-read the service inventory after a mutation finished. */
  refresh: () => Promise<void>;
  /** What the caller's newest inventory says about a service and its application. */
  reading: (serviceId: string) => ApplicationReading | undefined;
}

const TERMINAL_STATES = [
  "completed",
  "failed",
  "error",
  "cancelled",
  "canceled",
];
const HISTORY_LIMIT = 50;
/**
 * How much longer than for a verdict the page waits for a report at all: an
 * older Guard on a quiet server reports about once a minute.
 */
const REPORT_GRACE_MS = 45_000;

export function normalizeJobState(state: string | undefined): string {
  return (state ?? "").trim().toLowerCase() || "queued";
}

export function isActionTerminal(state: string): boolean {
  return TERMINAL_STATES.includes(normalizeJobState(state));
}

/** Actions that are done only when the application runs again. */
function startsApplication(action: ManagedServiceAction): boolean {
  return action === "start" || action === "restart";
}

/** A job still in flight, or one whose effect inventory has not confirmed yet. */
export function isActionActive(job: TrackedServiceAction | undefined): boolean {
  if (!job) return false;
  return Boolean(job.converging) || !isActionTerminal(job.state);
}

/**
 * What the action came to, for its label. The server carrying it out is not
 * "completed" while the page still checks, the application still starts or no
 * report confirms it.
 */
export function actionState(job: TrackedServiceAction): string {
  if (job.converging) return "in_progress";
  switch (job.reasonCode) {
    case "application_still_starting":
      return "starting";
    case "inventory_observation_timeout":
      return "not_reported";
    default:
      return job.state;
  }
}

export function actionFailed(job: TrackedServiceAction | undefined): boolean {
  return (
    Boolean(job) &&
    isActionTerminal(job!.state) &&
    normalizeJobState(job!.state) !== "completed"
  );
}

/** A governed action card read as the job shape the tracker follows. */
async function readActionCardAsJob(cardId: string): Promise<JobDetail> {
  const card = await getGovernedActionCard(cardId);
  const state =
    card.status === "completed" || card.status === "failed"
      ? card.status
      : card.status === "denied"
        ? "cancelled"
        : card.status === "executing" || card.status === "verifying"
          ? "running"
          : "queued";
  // The card's codes are for the log and for agents. Evidence means the server
  // ran the action and reported that it did not work; a card that ended without
  // it never reached the server.
  const failureKind =
    state === "failed" ? serviceActionFailureKindForCard(card) : undefined;
  return {
    id: card.execution_id ?? card.id,
    type: "ril_action_card",
    state,
    progress: state === "completed" ? 100 : 0,
    message: "",
    error: failureKind ? serviceActionFailureText(failureKind) : undefined,
    result:
      failureKind === "planChanged"
        ? { reason_code: "restart_plan_changed", retryable: false }
        : undefined,
    created_at: card.created_at,
    updated_at: card.updated_at,
  };
}

function jobOutcome(result: JobDetail["result"]): {
  reasonCode?: string;
  retryable?: boolean;
} {
  if (!result || typeof result !== "object") return {};
  const root = result as Record<string, unknown>;
  const records: Record<string, unknown>[] = [root];
  for (const value of [root.service_action_receipt, root.command_result]) {
    if (value && typeof value === "object") {
      records.push(value as Record<string, unknown>);
    }
  }
  const commandResult = root.command_result;
  if (commandResult && typeof commandResult === "object") {
    const data = (commandResult as Record<string, unknown>).data;
    if (data && typeof data === "object") {
      const dataRecord = data as Record<string, unknown>;
      records.push(dataRecord);
      if (typeof dataRecord.output === "string") {
        try {
          const output = JSON.parse(dataRecord.output);
          if (output && typeof output === "object") {
            records.push(output as Record<string, unknown>);
          }
        } catch {
          // Human output is valid but has no structured outcome metadata.
        }
      }
    }
  }
  for (const record of records) {
    const reasonCode =
      typeof record.reason_code === "string"
        ? record.reason_code
        : typeof record.reasonCode === "string"
          ? record.reasonCode
          : undefined;
    const retryable =
      typeof record.retryable === "boolean" ? record.retryable : undefined;
    if (reasonCode || retryable !== undefined) return { reasonCode, retryable };
  }
  return {};
}

/** The application update outcome a job result carries, if any. */
export function applicationUpdateOutcome(
  result: JobDetail["result"],
): ApplicationUpdateOutcome | undefined {
  if (!result || typeof result !== "object") return undefined;
  const outcome = (result as Record<string, unknown>)
    .application_update_outcome;
  if (!outcome || typeof outcome !== "object") return undefined;
  const value = outcome as ApplicationUpdateOutcome;
  return typeof value.result === "string" ? value : undefined;
}

/** Why the server did not start an update, in the owner's words. */
const REFUSAL_REASONS: Record<string, MessageKey> = {
  checkpoint_failed: "ui.serviceCards.appUpdate.reason.dataNotSaved",
  release_not_newer: "ui.serviceCards.appUpdate.reason.notNewer",
  release_not_after_default: "ui.serviceCards.appUpdate.reason.notNewer",
  registry_unresolved: "ui.serviceCards.appUpdate.reason.source",
  digest_mismatch: "ui.serviceCards.appUpdate.reason.source",
  service_stopped_by_owner: "ui.serviceCards.appUpdate.reason.stopped",
  time_too_short: "ui.serviceCards.appUpdate.reason.time",
  server_busy: "ui.serviceCards.appUpdate.reason.busy",
  update_not_dispatched: "ui.serviceCards.appUpdate.reason.notReached",
  automatic_update_not_dispatched: "ui.serviceCards.appUpdate.reason.notReached",
  generate_failed: "ui.serviceCards.appUpdate.reason.prepare",
  release_package_incomplete: "ui.serviceCards.appUpdate.reason.prepare",
  guard_profile_unavailable: "ui.serviceCards.appUpdate.reason.prepare",
};

/** One localized line for an application update outcome. */
export function applicationUpdateOutcomeText(
  outcome: ApplicationUpdateOutcome,
  fallback?: ApplicationUpdateSelection,
): string {
  const to =
    outcome.target?.version ||
    fallback?.version ||
    tr("ui.serviceCards.versionUnknown");
  const from = outcome.prior?.version || tr("ui.serviceCards.versionUnknown");
  switch (outcome.result) {
    case "updated":
      return tr("ui.serviceCards.appUpdate.updated", { to });
    case "rolled_back":
      // The server read the data back before it closed the return.
      return outcome.operation_state === "finalized"
        ? tr("ui.serviceCards.appUpdate.rolledBack", { to, from })
        : tr("ui.serviceCards.appUpdate.rolledBackOnly", { to, from });
    case "rollback_failed":
      return tr("ui.serviceCards.appUpdate.rollbackFailed", { from });
    case "unresolved":
      return tr("ui.serviceCards.appUpdate.unresolved", { to });
    case "finalized":
      return tr("ui.serviceCards.appUpdate.finalized");
    case "finalize_failed":
      return tr("ui.serviceCards.appUpdate.finalizeFailed");
    default:
      if (outcome.reason_code === "release_operation_open") {
        return tr("ui.serviceDetail.database.reasonOpen");
      }
      if (outcome.reason_code === "stackkits_release_too_old") {
        return serviceActionFailureText("homeTooOld");
      }
      const reason = REFUSAL_REASONS[outcome.reason_code ?? ""];
      return reason
        ? tr("ui.serviceCards.appUpdate.refused", { reason: tr(reason) })
        : tr("ui.serviceCards.appUpdate.reason.other");
  }
}

/** Whether the page has waited long enough, for a verdict or for a report. */
function waited(action: TrackedServiceAction, forReport: boolean): boolean {
  return (
    Date.now() >=
    (action.convergenceDeadline ?? 0) + (forReport ? REPORT_GRACE_MS : 0)
  );
}

/** Whether a slow answer brings a report from before one already read. */
function outdated(
  action: TrackedServiceAction,
  reading: ApplicationReading | undefined,
): boolean {
  const report = reading?.service.health?.observed_at;
  return Boolean(
    report && action.report && Date.parse(report) < Date.parse(action.report),
  );
}

/** The action with the report the page now reads counted. */
function withReport(
  action: TrackedServiceAction,
  reading: ApplicationReading | undefined,
): TrackedServiceAction {
  const report = reading?.service.health?.observed_at;
  if (!report || report === action.report) return action;
  return { ...action, report, reports: (action.reports ?? 0) + 1 };
}

/**
 * Whether the page reads what the server measured after the action. The server
 * says so itself. An older Guard does not, but it measures one report after the
 * other: the first the page reads may be from before the action's end and the
 * second may have begun before it, the third has not. No clock is involved.
 */
function measuredAfter(action: TrackedServiceAction): boolean {
  return Boolean(action.reported) || (action.reports ?? 0) >= 3;
}

/**
 * What a start or restart came to, or undefined while the page keeps reading.
 * The server finishing the action is not the end for the person: the
 * application still has to come up. "Done" is said only for an application
 * that runs. An address that does not answer is a failure only at the end of
 * the wait, which is the longer one with an older Guard: that one does not say
 * that the application may still be coming up.
 */
function settledStart(
  action: TrackedServiceAction,
  reading: ApplicationReading | undefined,
): Pick<
  TrackedServiceAction,
  "state" | "detail" | "reasonCode" | "retryable"
> | undefined {
  const state = (measuredAfter(action) && reading?.state) || "unknown";
  const atEnd = waited(action, !action.reported && state !== "starting");
  if (state === "running") {
    return {
      state: action.state,
      detail: tr("ui.services.actionCompletedAndFreshInventory"),
    };
  }
  if (
    state === "broken" ||
    state === "stopped" ||
    state === "ended" ||
    (state === "unanswered" && atEnd)
  ) {
    return {
      state: "failed",
      detail: serviceActionFailureText("failed"),
      reasonCode: "application_not_running",
      retryable: true,
    };
  }
  if (!atEnd) return undefined;
  return {
    state: action.state,
    detail: tr(
      state === "starting"
        ? "ui.services.actionApplicationStillStarting"
        : "ui.services.actionCompletedButNoNewer",
    ),
    reasonCode:
      state === "starting"
        ? "application_still_starting"
        : "inventory_observation_timeout",
    retryable: true,
  };
}

export class ServiceActionTracker {
  jobs = $state<Record<string, TrackedServiceAction>>({});
  logs = $state<Record<string, TrackedServiceLogs>>({});
  history = $state<ServiceActionHistoryEntry[]>([]);

  #hooks: ServiceActionTrackerHooks;
  #active = false;
  #polling = false;
  #checking = false;
  #sequence = 0;

  constructor(hooks: ServiceActionTrackerHooks) {
    this.#hooks = hooks;
  }

  /** Mark the owning view as mounted; late responses of a closed view are dropped. */
  start(): void {
    this.#active = true;
  }

  stop(): void {
    this.#active = false;
  }

  hasActiveJobs(): boolean {
    return Object.values(this.jobs).some(
      (job) => Boolean(job.jobId) && !isActionTerminal(job.state),
    );
  }

  hasConverging(): boolean {
    return Object.values(this.jobs).some((job) => job.converging);
  }

  /** Poll jobs and inventory convergence; call from the owner's interval. */
  async tick(): Promise<void> {
    if (this.hasActiveJobs()) await this.#pollJobs();
    if (!this.hasConverging() || this.#checking) return;
    this.#checking = true;
    try {
      await this.#checkConvergence();
    } finally {
      this.#checking = false;
    }
  }

  /**
   * Run one governed action. Returns the failure message, or null when the
   * control plane accepted it (its job is then tracked).
   */
  async run(
    service: TrackableService,
    action: ManagedServiceAction,
    logCursor?: string,
    update?: ApplicationUpdateSelection,
    operationId?: string,
  ): Promise<string | null> {
    if (action === "logs" && (service as Partial<CanonicalService>).own_application) {
      return this.ownApplicationLogs(service as unknown as CanonicalService);
    }
    const historyId =
      action === "logs" ? undefined : `h${Date.now()}-${(this.#sequence += 1)}`;
    this.jobs = {
      ...this.jobs,
      [service.id]: {
        action,
        jobId: "",
        state: "queueing",
        logCursor,
        expectedInventoryRevision: service.inventory_revision,
        historyId,
        update,
      },
    };
    if (historyId) {
      const now = new Date().toISOString();
      this.history = [
        {
          id: historyId,
          serviceId: service.id,
          serviceName: service.name,
          action,
          jobId: "",
          state: "queueing",
          startedAt: now,
          updatedAt: now,
        },
        ...this.history,
      ].slice(0, HISTORY_LIMIT);
    }
    if (action === "logs") {
      const previous = this.logs[service.id];
      this.logs = {
        ...this.logs,
        [service.id]: {
          loading: true,
          entries: previous?.entries ?? [],
          nextCursor: previous?.nextCursor,
        },
      };
    }
    try {
      const result = await runManagedServiceAction(
        service.id,
        action,
        service.inventory_revision,
        crypto.randomUUID(),
        action === "logs" ? { cursor: logCursor } : undefined,
        update,
        operationId,
      );
      if (!this.#active) return null;
      // A guardrail change is applied by the control plane before it answers,
      // so there is no job to follow - only a read model to re-read.
      if (SERVICE_LOCK_ACTIONS.has(action)) {
        const { [service.id]: _cleared, ...rest } = this.jobs;
        this.jobs = rest;
        this.#touchHistory(historyId, { state: "completed" });
        await this.#hooks.refresh();
        return null;
      }
      if (!result.job_id) {
        throw new Error(tr("ui.services.serviceActionDidNotReturn"));
      }
      this.jobs = {
        ...this.jobs,
        [service.id]: {
          action,
          jobId: result.job_id,
          actionCardId: result.action_card_id,
          // The POST is only an acknowledgement; the job receipt is the result.
          state: "queued",
          logCursor,
          expectedInventoryRevision: service.inventory_revision,
          historyId,
          update,
        },
      };
      this.#touchHistory(historyId, { jobId: result.job_id, state: "queued" });
      void this.#pollJobs();
      return null;
    } catch (err) {
      if (!this.#active) return null;
      const error =
        homeChangeRefusalText(err) ??
        serviceActionFailureText(serviceActionFailureKind(err));
      this.jobs = {
        ...this.jobs,
        [service.id]: {
          action,
          jobId: "",
          state: "failed",
          detail: error,
          logCursor,
          expectedInventoryRevision: service.inventory_revision,
          historyId,
          update,
        },
      };
      this.#touchHistory(historyId, { state: "failed", detail: error });
      if (action === "logs") {
        const previous = this.logs[service.id];
        this.logs = {
          ...this.logs,
          [service.id]: {
            loading: false,
            entries: previous?.entries ?? [],
            nextCursor: previous?.nextCursor,
            error,
          },
        };
      }
      // The refused action was issued against what this page last read. Reading
      // it again is what lets the next attempt go through.
      void this.#hooks.refresh();
      return error;
    }
  }

  /**
   * Follow a job that already runs on the server, for example after the page
   * was reloaded. An action of this session on the same service stays.
   */
  follow(
    service: TrackableService,
    action: ManagedServiceAction,
    job: Pick<JobDetail, "id" | "state">,
    update?: ApplicationUpdateSelection,
  ): void {
    const known = this.jobs[service.id];
    if (known && (known.action !== "logs" || isActionActive(known))) return;
    this.jobs = {
      ...this.jobs,
      [service.id]: {
        action,
        jobId: job.id,
        state: normalizeJobState(job.state),
        expectedInventoryRevision: service.inventory_revision,
        update,
      },
    };
    void this.#pollJobs();
  }

  /**
   * The log tail of an app StackKits runs as an own application: one
   * redacted page of every container, read through own-application.logs.
   */
  async ownApplicationLogs(service: CanonicalService): Promise<string | null> {
    this.logs = { ...this.logs, [service.id]: { loading: true, entries: this.logs[service.id]?.entries ?? [] } };
    const answer = await readOwnApplicationLogs(service);
    if ("error" in answer) {
      this.logs = { ...this.logs, [service.id]: { loading: false, entries: [], error: answer.error } };
      return answer.error;
    }
    const stamp = /\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})/;
    const entries: ManagedServiceLogEntry[] = answer.text
      .split("\n")
      .filter((line) => line.trim() !== "")
      .map((line) => {
        const at = stamp.exec(line)?.[0];
        return { timestamp: at ?? new Date().toISOString(), message: at ? line.replace(at, "").trim() : line };
      });
    this.logs = { ...this.logs, [service.id]: { loading: false, entries } };
    return null;
  }

  /** Fetch the next older page of logs once the previous collection settled. */
  loadMoreLogs(service: TrackableService): void {
    const nextCursor = this.logs[service.id]?.nextCursor;
    if (!nextCursor || isActionActive(this.jobs[service.id])) return;
    void this.run(service, "logs", nextCursor);
  }

  #touchHistory(
    historyId: string | undefined,
    patch: Partial<ServiceActionHistoryEntry>,
  ): void {
    if (!historyId) return;
    this.history = this.history.map((entry) =>
      entry.id === historyId
        ? { ...entry, ...patch, updatedAt: new Date().toISOString() }
        : entry,
    );
  }

  async #loadLogs(serviceId: string, cursor: string | undefined) {
    const previous = this.logs[serviceId];
    try {
      const page = await getManagedServiceLogs(serviceId, { cursor });
      if (!this.#active) return;
      if (page.status === "failed")
        throw new Error(tr("ui.services.serviceLogsCouldNotBe"));
      this.logs = {
        ...this.logs,
        [serviceId]: {
          loading: false,
          entries: cursor
            ? [...(previous?.entries ?? []), ...page.entries]
            : page.entries,
          nextCursor: page.next_cursor,
        },
      };
    } catch (err) {
      if (!this.#active) return;
      const error =
        err instanceof Error
          ? err.message
          : tr("ui.services.serviceLogsCouldNotBe");
      this.logs = {
        ...this.logs,
        [serviceId]: {
          loading: false,
          entries: previous?.entries ?? [],
          nextCursor: previous?.nextCursor,
          error,
        },
      };
    }
  }

  async #pollJobs(): Promise<void> {
    if (this.#polling) return;
    const activeActions = Object.entries(this.jobs).filter(
      ([, job]) => Boolean(job.jobId) && !isActionTerminal(job.state),
    );
    if (activeActions.length === 0) return;
    this.#polling = true;
    try {
      const updates = await Promise.all(
        activeActions.map(async ([serviceId, action]) => {
          try {
            const job = action.actionCardId
              ? await readActionCardAsJob(action.actionCardId)
              : await getJob(action.jobId);
            return { serviceId, action, job };
          } catch {
            // Retain the job as pollable after a transient read failure.
            return null;
          }
        }),
      );
      if (!this.#active) return;
      const next = { ...this.jobs };
      const completedLogs: Array<{ serviceId: string; cursor?: string }> = [];
      let refreshInventory = false;
      for (const update of updates) {
        if (!update) continue;
        const current = next[update.serviceId];
        if (!current || current.jobId !== update.action.jobId) continue;
        const state = normalizeJobState(update.job.state);
        const terminal = isActionTerminal(state);
        const outcome = jobOutcome(update.job.result);
        const applicationOutcome = applicationUpdateOutcome(update.job.result);
        const known = this.#hooks.reading(update.serviceId) !== undefined;
        const convergenceWindowSeconds = known ? 90 : 60;
        const detail = applicationOutcome
          ? applicationUpdateOutcomeText(applicationOutcome, current.update)
          : state === "completed"
            ? startsApplication(current.action)
              ? tr("ui.services.actionApplicationStarting")
              : update.job.message ||
                tr("ui.services.actionCompletedInventoryIsRefreshing")
            : terminal
              ? update.job.error_details ||
                update.job.error ||
                update.job.message ||
                tr("ui.services.serviceActionDidNotComplete")
              : update.job.message || update.job.current_step;
        next[update.serviceId] = {
          ...current,
          state,
          converging: state === "completed" && current.action !== "logs",
          convergenceDeadline:
            state === "completed" && current.action !== "logs"
              ? Date.now() + convergenceWindowSeconds * 1000
              : undefined,
          reasonCode: applicationOutcome?.reason_code ?? outcome.reasonCode,
          retryable: outcome.retryable,
          applicationOutcome,
          detail,
        };
        this.#touchHistory(current.historyId, {
          state: actionState(next[update.serviceId]!),
          detail,
        });
        if (state === "completed") {
          if (current.action === "logs") {
            completedLogs.push({
              serviceId: update.serviceId,
              cursor: current.logCursor,
            });
          } else {
            refreshInventory = true;
          }
        } else if (terminal && current.action === "logs") {
          const previousLogs = this.logs[update.serviceId];
          this.logs = {
            ...this.logs,
            [update.serviceId]: {
              loading: false,
              entries: previousLogs?.entries ?? [],
              nextCursor: previousLogs?.nextCursor,
              error:
                next[update.serviceId]?.detail ??
                tr("ui.services.serviceLogCollectionDidNot"),
            },
          };
        } else if (terminal && outcome.reasonCode === "restart_plan_changed") {
          refreshInventory = true;
        }
      }
      this.jobs = next;
      if (refreshInventory) void this.#hooks.refresh();
      for (const log of completedLogs) {
        void this.#loadLogs(log.serviceId, log.cursor);
      }
    } finally {
      this.#polling = false;
    }
  }

  /** Re-read the inventory now, after a change that ran outside this tracker. */
  async refreshInventory(): Promise<void> {
    await this.#hooks.refresh();
  }

  /** The converging jobs whose server has measured since it finished them. */
  async #reportedJobs(): Promise<string[]> {
    const asked = Object.values(this.jobs).filter(
      (job) => job.converging && job.actionCardId && !job.reported,
    );
    const answers = await Promise.all(
      asked.map((job) =>
        getGovernedActionCard(job.actionCardId!).catch(() => undefined),
      ),
    );
    return asked
      .filter((_, index) => answers[index]?.server_reported)
      .map((job) => job.jobId);
  }

  async #checkConvergence(): Promise<void> {
    // The card first: what is read after it is at least as new as it says.
    const reported = await this.#reportedJobs();
    const before = new Set(
      Object.keys(this.jobs).map((id) => this.#hooks.reading(id)?.service),
    );
    await this.#hooks.refresh();
    if (!this.#active) return;
    const next = { ...this.jobs };
    for (const [serviceId, job] of Object.entries(next)) {
      if (!job.converging) continue;
      const read = this.#hooks.reading(serviceId);
      // A read that failed or came too late leaves the earlier state standing.
      const reading =
        before.has(read?.service) || outdated(job, read) ? undefined : read;
      const action = withReport(
        { ...job, reported: job.reported || reported.includes(job.jobId) },
        reading,
      );
      next[serviceId] = action;
      if (startsApplication(action.action)) {
        const settled = settledStart(action, reading);
        if (settled) {
          next[serviceId] = { ...action, converging: false, ...settled };
          this.#touchHistory(action.historyId, {
            state: actionState(next[serviceId]),
            detail: settled.detail,
          });
        }
        continue;
      }
      const confirmed =
        measuredAfter(action) ||
        (reading !== undefined &&
          reading.service.inventory_revision >
            action.expectedInventoryRevision);
      if (!confirmed && waited(action, true)) {
        const detail = tr("ui.services.actionCompletedButNoNewer");
        next[serviceId] = {
          ...action,
          converging: false,
          reasonCode: "inventory_observation_timeout",
          retryable: true,
          detail,
        };
        this.#touchHistory(action.historyId, {
          state: actionState(next[serviceId]),
          detail,
        });
        continue;
      }
      if (confirmed) {
        const detail = tr("ui.services.actionCompletedAndFreshInventory");
        next[serviceId] = { ...action, converging: false, detail };
        this.#touchHistory(action.historyId, { state: action.state, detail });
      }
    }
    this.jobs = next;
  }
}
