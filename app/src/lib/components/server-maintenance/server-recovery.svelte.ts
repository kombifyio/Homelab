import { get } from "svelte/store";
import {
  cancelInAppDialog,
  confirmInApp,
  inAppDialog,
  type InAppDialogRequest,
} from "#lib/dialogs/in-app-dialog.js";
import { getJob } from "#lib/api/jobs.js";
import { parseApiError } from "#lib/api/errors.js";
import {
  createRecoveryIdempotencyKey,
  getServerLastChange,
  getServerRestoreDrill,
  runServerRestoreDrill,
  undoServerLastChange,
  type ServerLastChange,
  type ServerRestoreDrill,
  type ServerRestoreDrillRun,
} from "#lib/api/server-recovery.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  drillLabel,
  drillOutcome,
  drillRunning,
  refusal,
  undoOutcome,
  undoSucceeded,
  type RecoveryNote,
} from "./server-recovery-state.js";

type ReadResult = "done" | "poll" | "stale" | "paused";

/** A single read at a time per row. Retrying a status read never resubmits the action. */
class StatusReader {
  state = $state<"loading" | "ready" | "delayed" | "paused">("loading");
  #stale = 0;
  #failures = 0;
  #timer?: ReturnType<typeof setTimeout>;
  #disposed = false;
  #reading = false;
  readonly #read: () => Promise<ReadResult>;

  constructor(read: () => Promise<ReadResult>) {
    this.#read = read;
  }

  dispose() {
    this.#disposed = true;
    clearTimeout(this.#timer);
  }

  async refresh() {
    if (this.#disposed || this.#reading) return;
    clearTimeout(this.#timer);
    this.#reading = true;
    if (this.state === "paused") {
      this.#stale = this.#failures = 0;
      this.state = "loading";
    }
    let result: ReadResult | "delayed";
    try {
      result = await this.#read();
    } catch (cause) {
      const error = parseApiError(cause);
      if (error.isNotFound) result = "stale";
      else if (
        this.state === "loading" ||
        (error.status >= 400 &&
          error.status < 500 &&
          error.status !== 408 &&
          error.status !== 429)
      )
        result = "paused";
      else result = "delayed";
    } finally {
      this.#reading = false;
    }
    if (this.#disposed) return;
    this.#stale = result === "stale" ? this.#stale + 1 : 0;
    // Bound a bad connection as well as a delayed read model, including alternating failures.
    this.#failures =
      result === "stale" || result === "delayed" ? this.#failures + 1 : 0;
    if (result === "paused" || this.#stale >= 3 || this.#failures >= 6) {
      this.state = "paused";
      return;
    }
    this.state =
      result === "stale" || result === "delayed" ? "delayed" : "ready";
    if (result !== "done")
      this.#timer = setTimeout(() => void this.refresh(), 5000);
  }
}

/** Scoped to one server. Changing the selected server disposes the readers and just this confirmation. */
export class ServerRecovery {
  readonly #id: string;
  readonly #changed: () => void;
  #disposed = false;
  #dialog: InAppDialogRequest | null = null;

  change = $state.raw<ServerLastChange | null>(null);
  drill = $state.raw<ServerRestoreDrill | null>(null);
  undoMessage = $state.raw<RecoveryNote>();
  drillMessage = $state.raw<RecoveryNote>();
  confirming = $state(false);
  undoStarting = $state(false);
  drillStarting = $state(false);
  undoJob = $state<string>();
  drillJob = $state.raw<ServerRestoreDrillRun>();
  #replaced = new Set<string>();
  #undoneChange?: string;
  #previousDrill?: string;
  #replayedDrill?: string;
  #undoAttempt?: { change: string; key: string };
  #drillKey?: string;

  readonly changes = new StatusReader(() => this.#readChange());
  readonly drills = new StatusReader(() => this.#readDrill());
  changing = $derived(this.change?.undo.reason_code === "change_running");
  testing = $derived(drillRunning(this.drill));
  #busy = $derived(
    this.confirming ||
      this.undoStarting ||
      this.drillStarting ||
      !!this.undoJob ||
      !!this.drillJob ||
      this.changing ||
      this.testing ||
      this.drill?.run.reason_code === "server_busy",
  );
  canUndo = $derived(
    !this.#busy &&
      this.changes.state === "ready" &&
      !!this.change?.change?.change_id &&
      !!this.change.undo.available,
  );
  canTest = $derived(
    !this.#busy && this.drills.state === "ready" && !!this.drill?.run.available,
  );

  constructor(id: string, changed: () => void) {
    this.#id = id;
    this.#changed = changed;
  }

  start() {
    void this.changes.refresh();
    void this.drills.refresh();
    return () => {
      this.#disposed = true;
      this.changes.dispose();
      this.drills.dispose();
      if (this.#dialog && get(inAppDialog) === this.#dialog)
        cancelInAppDialog();
    };
  }

  async undo() {
    const change = this.change?.change?.change_id;
    if (!change || this.#disposed || !this.canUndo) return;
    this.confirming = true;
    const confirmation = confirmInApp({
      title: tr("ui.serverRecovery.undoConfirmTitle"),
      message: tr("ui.serverRecovery.undoConfirmMessage"),
      confirmText: tr("ui.serverRecovery.undoButton"),
      tone: "warning",
    });
    this.#dialog = get(inAppDialog);
    const agreed = await confirmation;
    this.#dialog = null;
    this.confirming = false;
    if (
      !agreed ||
      this.#disposed ||
      !this.canUndo ||
      this.change?.change?.change_id !== change
    )
      return;
    this.undoStarting = true;
    this.undoMessage = undefined;
    if (this.#undoAttempt?.change !== change)
      this.#undoAttempt = { change, key: createRecoveryIdempotencyKey("undo") };
    try {
      const accepted = await undoServerLastChange(
        this.#id,
        change,
        this.#undoAttempt.key,
      );
      if (this.#disposed) return;
      if (
        !accepted?.job_id ||
        accepted.server_id !== this.#id ||
        accepted.change_id !== change
      ) {
        this.undoMessage = {
          text: tr("ui.serverRecovery.requestUnknown"),
          error: true,
        };
      } else {
        this.#undoAttempt = undefined;
        this.#replaced.clear();
        this.undoJob = accepted.job_id;
      }
    } catch (cause) {
      if (this.#disposed) return;
      const { text, uncertain } = refusal(cause, "undo");
      if (!uncertain) this.#undoAttempt = undefined;
      this.undoMessage = { text, error: true };
    }
    // Hold the button until fresh availability or the job has been read.
    await this.changes.refresh();
    this.undoStarting = false;
  }

  async #readChange(): Promise<ReadResult> {
    const wasChanging = this.changing;
    while (this.undoJob) {
      const id: string = this.undoJob;
      const job = await getJob(id);
      if (this.#disposed) return "done";
      if (job.id !== id) return "paused";
      const next = job.superseded_by_job_id;
      if (next) {
        this.#replaced.add(id);
        if (this.#replaced.has(next) || this.#replaced.size > 8)
          return "paused";
        this.undoJob = next;
        continue;
      }
      if (["pending", "waiting", "running"].includes(job.state)) return "poll";
      if (!["completed", "failed", "canceled", "cancelled"].includes(job.state))
        return "paused";
      if (undoSucceeded(job))
        this.#undoneChange = this.change?.change?.change_id;
      this.undoMessage = undoOutcome(job);
      this.change = null;
      this.undoJob = undefined;
      this.#changed();
    }
    const current = await getServerLastChange(this.#id);
    if (this.#disposed) return "done";
    if (current && current.server_id !== this.#id) return "paused";
    // A terminal rollback may be visible just before its applied state is invalidated.
    if ((wasChanging || this.#undoneChange || this.#undoAttempt) && !current)
      return "stale";
    if (this.#undoneChange && current?.change?.change_id === this.#undoneChange)
      return "stale";
    this.#undoneChange = undefined;
    this.change = current;
    if (this.changing) return "poll";
    const attemptSettled =
      this.#undoAttempt &&
      current?.change?.change_id !== this.#undoAttempt.change;
    if (attemptSettled) {
      this.#undoAttempt = undefined;
      this.undoMessage = undefined;
    }
    if (wasChanging || attemptSettled) this.#changed();
    return "done";
  }

  async testBackup() {
    if (this.#disposed || !this.canTest) return;
    this.drillStarting = true;
    this.drillMessage = undefined;
    this.#previousDrill = this.drill?.last?.job_id;
    this.#drillKey ??= createRecoveryIdempotencyKey("drill");
    try {
      const accepted = await runServerRestoreDrill(this.#id, this.#drillKey);
      if (this.#disposed) return;
      if (
        !accepted?.job_id ||
        accepted.server_id !== this.#id ||
        !drillLabel(accepted.status)
      ) {
        this.drillMessage = {
          text: tr("ui.serverRecovery.requestUnknown"),
          error: true,
        };
      } else {
        this.#drillKey = undefined;
        if (accepted.status === "running" || accepted.status === "queued") {
          this.drillJob = accepted;
        } else {
          // A repeated request returns the original job, even if its test has already finished.
          this.#replayedDrill = accepted.job_id;
          this.drillMessage = drillOutcome(accepted);
          if (this.drill)
            this.drill = {
              ...this.drill,
              last: accepted,
              run: { available: false },
            };
          this.drillStarting = false;
          this.#changed();
        }
      }
    } catch (cause) {
      if (this.#disposed) return;
      const { text, uncertain } = refusal(cause, "drill");
      if (!uncertain) this.#drillKey = undefined;
      this.drillMessage = { text, error: true };
    }
    await this.drills.refresh();
    this.drillStarting = false;
  }

  async #readDrill(): Promise<ReadResult> {
    const current = await getServerRestoreDrill(this.#id);
    if (this.#disposed) return "done";
    if (current && current.server_id !== this.#id) return "paused";
    const latest = current?.last;
    const wasRunning = this.testing;
    const wasBusy = this.drill?.run.reason_code === "server_busy";
    if (latest && !drillLabel(latest.status)) return "paused";
    if (this.#replayedDrill) {
      if (
        !latest?.job_id ||
        (latest.job_id === this.#replayedDrill
          ? latest.status === "running" || latest.status === "queued"
          : latest.job_id === this.#previousDrill)
      )
        return "stale";
      this.#replayedDrill = undefined;
    }
    if (this.drillJob) {
      // The server exposes only the latest drill. A delayed pre-click snapshot is not this job's result.
      if (
        !latest?.job_id ||
        (latest.job_id !== this.drillJob.job_id &&
          latest.job_id === this.#previousDrill)
      )
        return "stale";
      if (latest.job_id !== this.drillJob.job_id) {
        this.drillMessage = { text: tr("ui.serverRecovery.differentDrill") };
        this.drillJob = undefined;
      } else if (latest.status === "running" || latest.status === "queued") {
        this.drillJob = latest;
      } else {
        this.drillJob = undefined;
        this.drillMessage = drillOutcome(latest);
        this.#changed();
      }
    } else {
      if ((wasRunning || wasBusy) && !current) return "stale";
      const changed = latest?.job_id !== this.drill?.last?.job_id;
      if (drillRunning(current)) {
        if (changed) this.drillMessage = undefined;
      } else if (
        wasRunning ||
        changed ||
        !this.drillMessage ||
        (wasBusy && current?.run.reason_code !== "server_busy")
      ) {
        this.drillMessage = drillOutcome(latest);
      }
      if (wasRunning && !drillRunning(current)) this.#changed();
    }
    this.drill = current;
    if (this.testing || current?.run.reason_code === "server_busy")
      return "poll";
    if (wasBusy && !wasRunning) this.#changed();
    return "done";
  }
}
