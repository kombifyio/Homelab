import { parseApiError } from "#lib/api/errors.js";
import {
  continueHomeRestore,
  startHomeRestore,
  type HomeRestore,
  type HomeRestoreAction,
} from "#lib/api/homeRestore.js";
import { startGatewayStepUp } from "#lib/auth/gateway-auth.js";
import { ownTabHref } from "#lib/embedded-navigation.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  CUT_OFF_TURNS,
  RESUME_MARKER,
  RESUME_MAX_AGE_MS,
  restoreReasonOf,
  restoreReasonText,
  type HomeRestoreNotice,
} from "./home-restore-helpers.js";

function getRestoreStorage(kind: "session" | "local"): Storage | null {
  try {
    return kind === "session" ? sessionStorage : localStorage;
  } catch {
    return null;
  }
}

const seenKey = (id: string) => `homelab:home-restore-seen:${id}`;

export function wasRestoreSeen(id: string): boolean {
  try {
    return getRestoreStorage("local")?.getItem(seenKey(id)) === "1";
  } catch {
    return false;
  }
}

export function persistRestoreSeen(id: string): void {
  try {
    getRestoreStorage("local")?.setItem(seenKey(id), "1");
  } catch {
    // It shows again after a reload, for at most two weeks.
  }
}

function saveResumeMarker(stackId: string, copyAt: string, key: string): void {
  try {
    getRestoreStorage("session")?.setItem(
      RESUME_MARKER,
      JSON.stringify({ stackId, copyAt, key, at: Date.now() }),
    );
  } catch {
    // Without storage the owner confirms again after the sign-in.
  }
}

function clearResumeMarker(): void {
  getRestoreStorage("session")?.removeItem(RESUME_MARKER);
}

function readAndConsumeResumeMarker(
  stackId: string,
): { copyAt: string; key: string } | null {
  let marker: {
    stackId?: string;
    copyAt?: string;
    key?: string;
    at?: number;
  } | null = null;
  try {
    marker = JSON.parse(
      getRestoreStorage("session")?.getItem(RESUME_MARKER) ?? "null",
    );
  } catch {
    marker = null;
  }
  if (marker?.stackId !== stackId) return null;
  clearResumeMarker();
  const age = Date.now() - (marker.at ?? 0);
  if (age < 0 || age > RESUME_MAX_AGE_MS) return null;
  if (!marker.key || !marker.copyAt) return null;
  return { copyAt: marker.copyAt, key: marker.key };
}

export interface HomeRestoreActionsDeps {
  getStackId: () => string;
  getView: () => HomeRestore | null;
  getRunning: () => boolean;
  getStarting: () => boolean;
  setStarting: (value: boolean) => void;
  getContinuing: () => boolean;
  setContinuing: (value: boolean) => void;
  setRestarted: (value: boolean) => void;
  setNotice: (value: HomeRestoreNotice | null) => void;
  show: (next: HomeRestore) => void;
  read: () => Promise<void>;
  getOnChanged: () => (() => void | Promise<void>) | undefined;
}

export function createHomeRestoreActions(deps: HomeRestoreActionsDeps) {
  /** The key of a request Homelab wants repeated exactly as it was. */
  let sameKey = "";

  // ── The second factor ───────────────────────────────────────────────────
  // The same sign-in as for the recovery code: it comes back to this place and
  // sends exactly the start this browser asked for minutes ago, once.
  async function stepUp(copyAt: string, key: string): Promise<boolean> {
    const stackId = deps.getStackId();
    saveResumeMarker(stackId, copyAt, key);
    const left = await startGatewayStepUp({
      returnTo: ownTabHref(stackId),
    }).catch(() => false);
    if (!left) clearResumeMarker();
    return left;
  }

  /** `resumed` is the key of the start that a second factor interrupted. */
  async function start(resumed = "") {
    const view = deps.getView();
    const copyAt =
      (view?.next?.body?.copy_at as string | undefined) ?? view?.copy?.at;
    if (!copyAt || deps.getStarting()) return;
    const stackId = deps.getStackId();
    deps.setStarting(true);
    deps.setNotice(null);
    const key = resumed || crypto.randomUUID();
    try {
      deps.show(await startHomeRestore(stackId, copyAt, key));
      for (
        let turn = 1;
        turn < CUT_OFF_TURNS &&
        deps.getView()?.phase === "closing_old_server" &&
        !deps.getView()?.restore?.last_error;
        turn++
      ) {
        deps.show(await startHomeRestore(stackId, copyAt, crypto.randomUUID()));
      }
      await deps.getOnChanged()?.();
    } catch (cause) {
      const code = restoreReasonOf(cause);
      if (code.endsWith("step_up_required")) {
        if (!resumed && (await stepUp(copyAt, key))) return;
        deps.setNotice({
          text: tr("ui.privilegedRoute.stepUpUnavailable"),
          ownTab: true,
        });
      } else if (code === "restore_running") {
        await deps.read();
      } else if (code) {
        await deps.read();
        deps.setNotice({ text: restoreReasonText(code), details: code });
      } else {
        // No answer is not a refusal: the start may well be running.
        await deps.read();
        if (!deps.getRunning())
          deps.setNotice({
            text: tr("homeRestore.startFailed"),
            details: parseApiError(cause).message,
          });
      }
    } finally {
      deps.setStarting(false);
    }
  }

  function resume() {
    const marker = readAndConsumeResumeMarker(deps.getStackId());
    if (!marker) return;
    const view = deps.getView();
    // Once, and only while this very start is still open: another tab may have
    // sent it in the meantime, or a newer backup may have arrived.
    const seen =
      view?.next?.action === "continue"
        ? view.next.body.copy_at
        : view?.available
          ? view.copy?.at
          : undefined;
    if (marker.copyAt === seen) void start(marker.key);
  }

  /** Sends the request Homelab names. It does everything else by itself. */
  async function proceed() {
    const view = deps.getView();
    const run = view?.restore;
    const next = view?.next;
    if (!run || deps.getContinuing()) return;
    // Homelab may have gone on since the failure this answers.
    if (!next) return void deps.setNotice(null);
    if (next.action === "continue") return start();
    deps.setContinuing(true);
    deps.setNotice(null);
    const key = sameKey || `home-restore-${run.id}-${crypto.randomUUID()}`;
    sameKey = "";
    try {
      await continueHomeRestore(next, key);
      await deps.getOnChanged()?.();
    } catch (cause) {
      const details = parseApiError(cause).details as
        | { retry_scope?: unknown }
        | null
        | undefined;
      if (details?.retry_scope === "exact_same_idempotency_key") sameKey = key;
      deps.setNotice({
        text: tr("homeRestore.stopped.body"),
        details: parseApiError(cause).message,
      });
    } finally {
      await deps.read();
      deps.setContinuing(false);
    }
  }

  /** Starts the silent or switched-off server; nothing else changes. */
  async function startServer(action: HomeRestoreAction) {
    if (deps.getContinuing()) return;
    deps.setContinuing(true);
    deps.setNotice(null);
    try {
      await continueHomeRestore(action, `home-start-${crypto.randomUUID()}`);
      deps.setRestarted(true);
      await deps.getOnChanged()?.();
    } catch (cause) {
      deps.setNotice({
        text: tr("homeRestore.serverStartFailed"),
        details: parseApiError(cause).message,
      });
    } finally {
      await deps.read();
      deps.setContinuing(false);
    }
  }

  return {
    start,
    resume,
    proceed,
    startServer,
  };
}
