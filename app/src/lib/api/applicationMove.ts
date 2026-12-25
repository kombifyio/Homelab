/** Native move of one application or a multi-app use case between two servers of the same owner. */
import { fetchApi } from "./client";
import { HOME_CHANGE_TEXT, homeChangeRefusalOf } from "./errors";
import { normalizeServerOutcome } from "#lib/support/server-outcome.js";
import type { JobDetail } from "./jobs";
import type { RegistryMoveStatus } from "./registry";
import type { MessageKey } from "#lib/i18n.js";

/** Moves either one standalone application (`workloads`) or a whole multi-app use case (`use_case`), never both. */
export type ApplicationMoveRequest = {
  engine: "native";
  source_agent_id: string;
  destination_stack_id: string;
  destination_agent_id: string;
} & (
  | { workloads: [string]; use_case?: never }
  | { use_case: string; workloads?: never }
);
export interface ApplicationMoveAccepted {
  job_id: string;
  kit_deployment_id: string;
  operation: "workload_relocation";
  engine: "native";
  source_retained: true;
}
export type ApplicationMoveState =
  | "moved"
  | "aborted"
  | "destination_verification_required"
  | "preflight_failed"
  | "failed";
export interface ApplicationMoveOutcome {
  state: ApplicationMoveState;
  use_case?: string;
  workloads: string[];
  transfer_id?: string;
  source_retained: boolean;
  source_state?: string;
  readback_digest?: string;
  portable_configuration_digest?: string;
}
const MOVE_STATES: readonly ApplicationMoveState[] = [
  "moved",
  "aborted",
  "destination_verification_required",
  "preflight_failed",
  "failed",
];
// Terminal job states that read like one shown state, for the outcome of a
// move started on this page until the registry's move_status, which the board
// shows by the display rows below, replaces it: the applications run on the
// other server while this one still holds them stopped with their data, or
// this server keeps them stopped with their data until a node confirms.
// States without such a text read as "did not finish".
const SHOWN_AS: Readonly<Record<string, ApplicationMoveState>> = {
  moved_source_retirement_pending: "moved",
};

/** The shown state of a recorded outcome state, if it has one. */
function shownMoveState(
  outcome: Record<string, unknown>,
): string | undefined {
  if (typeof outcome.state !== "string") return undefined;
  const unwind = isRecord(outcome.unwind) ? outcome.unwind : {};
  if (
    outcome.state === "destination_verification_required" &&
    (unwind.state === "refused" || unwind.state === "unconfirmed")
  ) {
    // Waiting does not resolve a refused or unconfirmed unwind.
    return "failed";
  }
  return SHOWN_AS[outcome.state] ?? outcome.state;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}
/** The move dialog's heading for a refused start: a native move on a command
 * channel without the execution fence can never be accepted by retrying. */
export function applicationMoveRefusalKey(details: unknown): MessageKey {
  const account = accountRefusalKey(details);
  if (account) return account;
  return isCommandChannelRefusal(details)
    ? "applicationMove.channelUnfenced"
    : "applicationMove.failed";
}

/** The refusals that lie with the account, not with the move. */
function accountRefusalKey(details: unknown): MessageKey | undefined {
  const reason = homeChangeRefusalOf({
    status: 403,
    outcome: normalizeServerOutcome(details) ?? undefined,
  });
  return reason ? HOME_CHANGE_TEXT[reason] : undefined;
}

function isCommandChannelRefusal(details: unknown): boolean {
  return (
    isRecord(details) && details.reason_code === "command_channel_unfenced"
  );
}

const ACTIVE_JOB_STATES = new Set(["pending", "running"]);

/** The board polls while a move or its unwind job is pending or running. */
export function moveStatusActive(status: RegistryMoveStatus): boolean {
  return (
    ACTIVE_JOB_STATES.has(status.job_state) ||
    ACTIVE_JOB_STATES.has(status.unwind_job_state ?? "")
  );
}

/** How a card presents its move: progress, a result, an offer, or support. */
export type MoveStatusTone = "active" | "outcome" | "unwindable" | "support";

export interface MoveStatusDisplay {
  /** The display row of APPLICATION-MOVE-UNWIND.md section 10 (1 to 7). */
  row: number;
  key: MessageKey;
  tone: MoveStatusTone;
  /** "Start it here again" is offered. */
  unwind: boolean;
}

const UNWINDABLE_KEYS: Readonly<Record<string, MessageKey>> = {
  transferring: "applicationMove.status.interrupted",
  destination_verification_required:
    "applicationMove.status.destinationUnconfirmed",
  source_resume_required: "applicationMove.status.destinationStopped",
};

const MOVED_STATES = new Set([
  "destination_verified",
  "moved_source_retirement_pending",
  "moved",
]);

/**
 * The display row of a move status (APPLICATION-MOVE-UNWIND.md section 10):
 * rows are evaluated in order and the first match wins. The button is offered
 * exactly when the backend reports can_unwind; an orphaned pending unwind
 * older than 60 s is such a case and falls through row 2.
 */
export function moveStatusDisplay(
  status: RegistryMoveStatus,
): MoveStatusDisplay {
  const show = (
    row: number,
    key: MessageKey,
    tone: MoveStatusTone,
    unwind = false,
  ): MoveStatusDisplay => ({ row, key, tone, unwind });
  if (ACTIVE_JOB_STATES.has(status.job_state)) {
    return show(1, "applicationMove.running", "active");
  }
  if (
    ACTIVE_JOB_STATES.has(status.unwind_job_state ?? "") &&
    !status.can_unwind
  ) {
    return show(2, "applicationMove.status.unwinding", "active");
  }
  const state = status.outcome_state ?? "";
  if (state === "aborted") {
    return show(3, "applicationMove.outcome.aborted", "outcome");
  }
  if (MOVED_STATES.has(state)) {
    return show(3, "applicationMove.outcome.moved", "outcome");
  }
  if (state === "destination_activated_unconfirmed") {
    return show(4, "applicationMove.status.activatedUnconfirmed", "support");
  }
  if (status.unwind_reason_code === "stackkits_release_too_old") {
    return show(
      5,
      "applicationMove.status.releaseTooOld",
      status.can_unwind ? "unwindable" : "outcome",
      status.can_unwind,
    );
  }
  const unwindable = UNWINDABLE_KEYS[state];
  if (unwindable && status.can_unwind && status.unwind_protocol > 0) {
    return show(6, unwindable, "unwindable", true);
  }
  return show(7, "applicationMove.status.support", "support");
}

export interface ApplicationUnwindAccepted {
  unwind_job_id: string;
  epoch: number;
}

/** Starts the interrupted move's application on its source server again. */
export async function startApplicationUnwind(options: {
  sourceStackId: string;
  jobId: string;
}): Promise<ApplicationUnwindAccepted> {
  const response = await fetchApi<unknown>(
    `/api/v1/stacks/${encodeURIComponent(options.sourceStackId)}/relocations/${encodeURIComponent(options.jobId)}/unwind`,
    { method: "POST", timeoutMs: 30_000 },
  );
  const accepted = response.data;
  if (
    !isRecord(accepted) ||
    typeof accepted.unwind_job_id !== "string" ||
    typeof accepted.epoch !== "number"
  ) {
    throw new Error("The unwind acceptance is incomplete.");
  }
  return { unwind_job_id: accepted.unwind_job_id, epoch: accepted.epoch };
}

/**
 * The card's line for a refused or failed "Start it here again", or null when
 * the refusal only means the state changed (409): the registry re-read then
 * shows the current state.
 */
export function applicationUnwindFailureKey(
  status: number | undefined,
  details: unknown,
): MessageKey | null {
  if (status === 409) return null;
  const account = accountRefusalKey(details);
  if (account) return account;
  return isCommandChannelRefusal(details)
    ? "applicationMove.channelUnfenced"
    : "applicationMove.unwind.failed";
}

export async function startApplicationMove(options: {
  sourceStackId: string;
  request: ApplicationMoveRequest;
  idempotencyKey: string;
}): Promise<ApplicationMoveAccepted> {
  const response = await fetchApi<unknown>(
    `/api/v1/stacks/${encodeURIComponent(options.sourceStackId)}/relocations`,
    {
      method: "POST",
      headers: { "Idempotency-Key": options.idempotencyKey },
      body: JSON.stringify(options.request),
      timeoutMs: 60_000,
    },
  );
  const accepted = response.data;
  if (
    !isRecord(accepted) ||
    typeof accepted.job_id !== "string" ||
    !accepted.job_id ||
    accepted.kit_deployment_id !== options.sourceStackId ||
    accepted.operation !== "workload_relocation" ||
    accepted.engine !== "native" ||
    accepted.source_retained !== true
  ) {
    throw new Error(
      "The move acceptance does not match this StackKit. Retry the same attempt.",
    );
  }
  return {
    job_id: accepted.job_id,
    kit_deployment_id: options.sourceStackId,
    operation: "workload_relocation",
    engine: "native",
    source_retained: true,
  };
}

/** The native move outcome a finished relocation job records, if any. */
export function applicationMoveOutcome(
  job: JobDetail | undefined,
): ApplicationMoveOutcome | null {
  let result: unknown = job?.result;
  if (typeof result === "string") {
    try {
      result = JSON.parse(result);
    } catch {
      return null;
    }
  }
  const outcome = isRecord(result) ? result.workload_relocation : undefined;
  const state = isRecord(outcome) ? shownMoveState(outcome) : undefined;
  if (
    !isRecord(outcome) ||
    outcome.engine !== "native" ||
    !MOVE_STATES.includes(state as ApplicationMoveState)
  ) {
    return null;
  }
  const readback = isRecord(outcome.destination_readback)
    ? outcome.destination_readback
    : {};
  const text = (value: unknown) =>
    typeof value === "string" && value ? value : undefined;
  return {
    state: state as ApplicationMoveState,
    use_case: text(outcome.use_case),
    workloads: Array.isArray(outcome.workloads)
      ? outcome.workloads.filter(
          (ref): ref is string => typeof ref === "string",
        )
      : [],
    transfer_id: text(outcome.transfer_id),
    source_retained: outcome.source_retained === true,
    source_state: text(outcome.source_state),
    readback_digest: text(readback.readback_digest),
    portable_configuration_digest: text(
      readback.portable_configuration_digest,
    ),
  };
}
