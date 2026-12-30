import { creationPath } from "#lib/auth/account-change.svelte.js";
/**
 * A move of Home Assistant to another system, or its return: what the server
 * observed, what it asks the owner and what their answer would do. Only the
 * owner decides, and only on what was just read.
 */
import { CSRF_INVALID_TOKEN_CODE, fetchApi } from "#lib/api/client.js";
import {
  homeChangeRefusalText,
  isCreationAccountChanged,
  parseApiError,
} from "#lib/api/errors.js";
import { SESSION_RENEWAL_PENDING_CODE } from "#lib/auth/session-renewal.svelte.js";
import { tr, type MessageKey } from "#lib/i18n.svelte.js";

export type MoveDirection = "cutover" | "return";

export interface MoveSystem {
  /**
   * "isolated" is proven to run without devices and home network; a "running"
   * new system may control the home.
   */
  state: "running" | "isolated" | "stopped" | "unknown";
  observed_at?: string;
}

export interface MoveConfirmation {
  direction: MoveDirection;
  stops: "original" | "target";
  starts: "original" | "target";
  expires_at: string;
}

export interface HomeAssistantMove {
  /** The run that waits for the answer; a return has its own. */
  run_id: string;
  /** The move a return is asked for. */
  move_run_id: string;
  direction: MoveDirection;
  phase:
    | "preparing"
    | "awaiting_confirmation"
    | "running"
    | "completed"
    | "failed"
    | "unknown";
  /** Name of the running or failed step. */
  step?: string;
  original: MoveSystem;
  target: MoveSystem;
  copy?: {
    of: "original" | "target";
    made_at: string;
    /** "outdated": the system ran on, later changes can be missing. */
    state: "current" | "outdated" | "unknown";
  };
  confirmation?: MoveConfirmation;
  can_return: boolean;
  read_at: string;
}

/**
 * The moves an answer reports. Anything that does not read as the server
 * promises is unread, never "no move". One broken or repeated entry makes the
 * whole answer unread, because the others may contradict it. Only an answer
 * that says nothing about moves at all has none to show.
 */
export function movesOf(
  answer: { moves_state?: unknown; moves?: unknown } | null,
): { moves: HomeAssistantMove[]; unread: boolean } {
  if (
    !answer ||
    (answer.moves_state === undefined && answer.moves === undefined)
  )
    return { moves: [], unread: false };
  if (answer.moves_state !== "read" || !Array.isArray(answer.moves))
    return { moves: [], unread: true };
  const moves = answer.moves as (Partial<HomeAssistantMove> | null)[];
  const whole = moves.every(
    (move) =>
      typeof move?.run_id === "string" &&
      move.run_id !== "" &&
      typeof move.move_run_id === "string" &&
      move.move_run_id !== "" &&
      typeof move.original?.state === "string" &&
      typeof move.target?.state === "string",
  );
  const runs = new Set(moves.map((move) => move?.run_id));
  return whole && runs.size === moves.length
    ? { moves: moves as HomeAssistantMove[], unread: false }
    : { moves: [], unread: true };
}

export const moveUrl = (runId: string, action: "confirm" | "rollback") =>
  creationPath(
    `/api/v1/home-assistant/migrations/${encodeURIComponent(runId)}/${action}`,
  );

/** Exactly this question; another run, direction or time needs a new answer. */
export const questionOf = (move: HomeAssistantMove) =>
  [move.run_id, move.confirmation?.direction, move.confirmation?.expires_at]
    .join(" ")
    .trim();

/** Answering ends at the server's time; an unreadable time counts as over. */
export const moveExpired = (move: HomeAssistantMove, now: number) =>
  !(now < Date.parse(move.confirmation?.expires_at ?? ""));

/**
 * Whether the person can tell what an answer does. Switching over needs both
 * systems observed, the new one off or isolated, and a copy with its time.
 * The way back stays open with an unobserved system, because the home may have
 * no other one, and the server makes and checks its own copy first.
 */
export function moveAnswerable(move: HomeAssistantMove): boolean {
  const asked = move.confirmation;
  if (
    move.phase !== "awaiting_confirmation" ||
    !asked ||
    asked.direction !== move.direction
  )
    return false;
  if (asked.direction === "return")
    return asked.stops === "target" && asked.starts === "original";
  return (
    asked.direction === "cutover" &&
    asked.stops === "original" &&
    asked.starts === "target" &&
    (move.original.state === "running" || move.original.state === "stopped") &&
    (move.target.state === "stopped" || move.target.state === "isolated") &&
    move.copy?.of === "original" &&
    !Number.isNaN(Date.parse(move.copy.made_at))
  );
}

/** Only the server knows whether a failed move sent a shutdown request.
 * A running original can still need a return after cutover. */
export function moveReturnable(move: HomeAssistantMove): boolean {
  return (
    move.can_return && (move.phase === "completed" || move.phase === "failed")
  );
}

const STEPS: Record<string, MessageKey> = {
  "assess-source": "ui.homeAssistantMove.step.check",
  "archive-source": "ui.homeAssistantMove.step.copy",
  "provision-isolated-target": "ui.homeAssistantMove.step.prepare",
  "restore-isolated-target": "ui.homeAssistantMove.step.prepare",
  "verify-restored-configuration": "ui.homeAssistantMove.step.check",
  "stop-source": "ui.homeAssistantMove.step.stopOriginal",
  "transfer-exclusive-attachments": "ui.homeAssistantMove.step.devices",
  "activate-target": "ui.homeAssistantMove.step.startTarget",
  "verify-active-target": "ui.homeAssistantMove.step.check",
  "archive-current-target": "ui.homeAssistantMove.step.copy",
  "stop-target": "ui.homeAssistantMove.step.stopTarget",
  "return-exclusive-attachments": "ui.homeAssistantMove.step.devices",
  "archive-stopped-target": "ui.homeAssistantMove.step.copyAgain",
  "stop-copied-target": "ui.homeAssistantMove.step.stopTarget",
  "start-original": "ui.homeAssistantMove.step.startOriginal",
  "verify-original": "ui.homeAssistantMove.step.check",
};

/** The step in plain words; null while waiting or for one not known here. */
export const moveStep = (move: HomeAssistantMove): MessageKey | null =>
  move.phase === "completed" || move.phase === "awaiting_confirmation"
    ? null
    : (STEPS[move.step ?? ""] ?? null);

/** Who controls the home, where both systems were seen; null when unclear or fine. */
export function moveControl(move: HomeAssistantMove): MessageKey | null {
  const { original, target } = move;
  if (original.state === "running" && target.state === "running")
    return "ui.homeAssistantMove.both";
  return original.state === "stopped" &&
    (target.state === "stopped" || target.state === "isolated")
    ? "ui.homeAssistantMove.nobody"
    : null;
}

/**
 * Sent once: an answer belongs to the state it was given on, so a renewed
 * session never sends it again. The owner reads the new state and answers anew.
 */
const sendOnce = (url: string, body?: unknown) =>
  fetchApi(url, {
    method: "POST",
    body: body === undefined ? undefined : JSON.stringify(body),
    once: true,
  });

export const confirmMove = (move: HomeAssistantMove) =>
  sendOnce(moveUrl(move.run_id, "confirm"), {
    confirmed: true,
    direction: move.direction,
  });

/** Asks for the way back; it switches nothing and waits for its own answer. */
export const requestReturn = (move: HomeAssistantMove) =>
  sendOnce(moveUrl(move.move_run_id, "rollback"));

const CODES: Record<string, MessageKey> = {
  confirmation_direction_differs: "ui.homeAssistantMove.changed",
  confirmation_expired: "ui.homeAssistantMove.expired",
  migration_superseded: "ui.homeAssistantMove.changed",
  original_still_running: "ui.homeAssistantMove.originalRunning",
};

/** Refusals that name their reason in the details; nothing was changed. */
const HELD: Record<string, MessageKey> = {
  service_action_active: "ui.homeAssistantMove.actionActive",
  service_action_unresolved: "ui.homeAssistantMove.actionUnresolved",
};

export interface MoveRefusal {
  text: string;
  /** Where the owner removes the lock; an answer never does. */
  unlockHref?: string;
  /** Possibly no Home Assistant runs now. */
  bothMayBeOff: boolean;
}

/** What a refused or unanswered request means; unnamed ones stay unclear. */
export function moveRefusal(cause: unknown): MoveRefusal {
  const parsed = parseApiError(cause);
  const details = (parsed.details ?? {}) as {
    reason_code?: unknown;
    reason?: unknown;
    guidance?: unknown;
    unlock_service_ids?: unknown;
    both_may_be_off?: unknown;
  };
  const bothMayBeOff = details.both_may_be_off === true;
  const reason = typeof details.reason === "string" ? details.reason : "";
  // Turned away before the server looked at the answer.
  if (isCreationAccountChanged(cause))
    return {
      text: tr("ui.homeAssistantMove.accountUnverified"),
      bothMayBeOff: false,
    };
  if (
    parsed.code === SESSION_RENEWAL_PENDING_CODE ||
    parsed.code === CSRF_INVALID_TOKEN_CODE
  )
    return { text: tr("ui.homeAssistantMove.notTaken"), bothMayBeOff };
  if (parsed.isForbidden)
    return {
      text:
        homeChangeRefusalText(cause) ??
        tr(
          details.reason_code === "household_decision_required"
            ? "ui.services.adoptionConsent.ownSignIn"
            : "ui.homeAssistantMove.refused",
        ),
      bothMayBeOff,
    };
  if (parsed.status === 409 && reason === "service_locked") {
    const ids = Array.isArray(details.unlock_service_ids)
      ? details.unlock_service_ids.filter((id) => typeof id === "string" && id)
      : [];
    return ids.length === 0
      ? { text: tr("ui.homeAssistantMove.lockedElsewhere"), bothMayBeOff }
      : {
          text: tr("ui.homeAssistantMove.locked"),
          unlockHref:
            ids.length === 1
              ? `/services?service=${encodeURIComponent(ids[0])}`
              : "/services",
          bothMayBeOff,
        };
  }
  const known =
    parsed.status === 409
      ? (HELD[reason] ?? CODES[parsed.code ?? ""])
      : // Only the server's own answer proves that nothing was changed; a
        // gateway's 503 does not.
        parsed.status === 503 && typeof details.guidance === "string"
        ? parsed.code === "migration_executor_unavailable"
          ? "ui.homeAssistantMove.notConnected"
          : "ui.homeAssistantMove.servicesUnread"
        : undefined;
  return { text: tr(known ?? "ui.homeAssistantMove.unclear"), bothMayBeOff };
}
