import { onMount } from "svelte";
import { parseApiError } from "#lib/api/errors.js";
import { getHomeRestore, type HomeRestore } from "#lib/api/homeRestore.js";
import {
  createHomeRestoreActions,
  persistRestoreSeen,
  wasRestoreSeen,
} from "./home-restore-actions.js";
import {
  CUT_OFF_MS,
  derivePreviewLists,
  deriveRestoreLine,
  deriveRestoreStep,
  deriveRestoreTechnical,
  deriveRestoreTitle,
  DONE_SHOWN_MS,
  IDLE_POLL_MS,
  PLAN_REASONS,
  QUIET_REASONS,
  restoreReasonOf,
  RUNNING_POLL_MS,
  type HomeRestoreNotice,
  type HomeRestoreState,
} from "./home-restore-helpers.js";

export interface HomeRestoreControllerOptions {
  getStackId: () => string;
  getServerGone: () => boolean;
  getAsked: () => boolean;
  getOnState: () => ((state: HomeRestoreState) => void) | undefined;
  getOnChanged: () => (() => void | Promise<void>) | undefined;
}

export function createHomeRestoreController(
  options: HomeRestoreControllerOptions,
) {
  let view = $state<HomeRestore | null>(null);
  /** The code of a refusal that came without a view. */
  let refused = $state("");
  let previewOpen = $state(false);
  let starting = $state(false);
  let continuing = $state(false);
  /** The server was told to start; it needs minutes until it answers. */
  let restarted = $state(false);
  let notice = $state<HomeRestoreNotice | null>(null);
  let doneSeen = $state(false);
  let reading = false;

  const run = $derived(view?.restore);
  const running = $derived(
    Boolean(view && run && !["none", "restored"].includes(view.phase)),
  );
  const reason = $derived(view?.reason_code || refused);
  const answers = $derived(view?.server?.answers === true);
  const mode = $derived.by<HomeRestoreState>(() => {
    if (running) return "running";
    if (view?.available && view.copy) return "offer";
    if (view?.phase === "restored" && answers && run?.restored_at) {
      const age = Date.now() - Date.parse(run.restored_at);
      if (!doneSeen && age < DONE_SHOWN_MS) return "done";
      return "hidden";
    }
    // Not offered here at all: nothing to say, not even to a link.
    if (!reason || reason === "restore_unavailable") return "hidden";
    if (options.getAsked()) return "refused";
    // A server that never reported was never a home; its failed setup shows
    // where it always did. A gone server whose owner holds the backup key still
    // needs the way back to its access file even after its row is gone.
    return !QUIET_REASONS.has(reason) &&
      !answers &&
      (Boolean(view?.server?.last_seen_at) ||
        (reason === "owner_holds_key" && Boolean(view?.server?.gone)))
      ? "refused"
      : "hidden";
  });

  // ── What stopped a running restore, and the one thing that continues it ──
  const cutOffStuck = $derived(
    view?.phase === "closing_old_server" &&
      !starting &&
      Boolean(
        run?.last_error ||
        (run && Date.now() - Date.parse(run.started_at) > CUT_OFF_MS),
      ),
  );
  const paused = $derived(
    running && PLAN_REASONS.includes(view?.reason_code ?? ""),
  );
  /** What Homelab says about a new server that takes no set-up. */
  const serverReason = $derived(
    view?.phase === "starting_server" &&
      ["server_switched_off", "server_recently_seen"].includes(
        view.reason_code ?? "",
      )
      ? view.reason_code!
      : "",
  );
  /** That server, and no request helps right now. */
  const needsHelp = $derived(
    view?.phase === "starting_server" &&
      !paused &&
      !view.next &&
      Boolean(serverReason || run?.last_error),
  );
  const stopped = $derived(
    running &&
      !continuing &&
      (paused ||
        needsHelp ||
        cutOffStuck ||
        Boolean(notice) ||
        // Homelab names a request here only where it no longer goes on alone.
        (Boolean(view?.next) && view?.phase !== "closing_old_server")),
  );

  const step = $derived(deriveRestoreStep(view));
  const previewLists = $derived(derivePreviewLists(view));
  const missing = $derived(run?.result?.missing ?? []);

  const title = $derived(
    deriveRestoreTitle({
      mode,
      serverReason,
      needsHelp,
      stopped,
      reason,
      view,
      answers,
      serverGone: options.getServerGone(),
    }),
  );
  const line = $derived(
    deriveRestoreLine({
      mode,
      notice,
      previewOpen,
      restarted,
      view,
      reason,
      paused,
      serverReason,
      needsHelp,
      stopped,
    }),
  );
  const technical = $derived(
    deriveRestoreTechnical({
      stopped,
      notice,
      previewOpen,
      view,
      mode,
      reason,
    }),
  );

  function show(next: HomeRestore) {
    const came = view && view.phase !== "restored" && next.phase === "restored";
    view = next;
    refused = "";
    doneSeen = next.restore ? wasRestoreSeen(next.restore.id) : false;
    if (next.restore && next.phase !== "none") previewOpen = false;
    if (came) void options.getOnChanged()?.();
  }

  async function read() {
    if (reading) return;
    reading = true;
    try {
      show(await getHomeRestore(options.getStackId()));
    } catch (cause) {
      const code =
        restoreReasonOf(cause) ||
        (parseApiError(cause).status === 404
          ? "restore_unavailable"
          : "restore_state_unavailable");
      // The last known state stays, unless there is nothing to show any more;
      // without one only a link needs an answer.
      if (view && code !== "restore_unavailable") return;
      view = null;
      refused = code;
    } finally {
      reading = false;
    }
  }

  const actions = createHomeRestoreActions({
    getStackId: options.getStackId,
    getView: () => view,
    getRunning: () => running,
    getStarting: () => starting,
    setStarting: (value) => {
      starting = value;
    },
    getContinuing: () => continuing,
    setContinuing: (value) => {
      continuing = value;
    },
    setRestarted: (value) => {
      restarted = value;
    },
    setNotice: (value) => {
      notice = value;
    },
    show,
    read,
    getOnChanged: options.getOnChanged,
  });

  function markSeen() {
    if (!run) return;
    doneSeen = true;
    persistRestoreSeen(run.id);
  }

  function openPreview() {
    notice = null;
    previewOpen = true;
  }

  function closePreview() {
    if (!starting) previewOpen = false;
  }

  $effect(() => options.getOnState()?.(mode));
  $effect(() => {
    if (mode !== "offer") previewOpen = false;
  });

  onMount(() => {
    let timer: ReturnType<typeof setTimeout>;
    let ended = false;
    const tick = async () => {
      if (document.visibilityState !== "hidden") await read();
      if (!ended)
        timer = setTimeout(
          tick,
          running || starting ? RUNNING_POLL_MS : IDLE_POLL_MS,
        );
    };
    void read().then(() => {
      if (ended) return;
      if (options.getAsked() && view?.available) previewOpen = true;
      actions.resume();
      timer = setTimeout(tick, running ? RUNNING_POLL_MS : IDLE_POLL_MS);
    });
    const shown = () => {
      if (document.visibilityState === "visible") void read();
    };
    document.addEventListener("visibilitychange", shown);
    return () => {
      ended = true;
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", shown);
      options.getOnState()?.("hidden");
    };
  });

  return {
    get view() {
      return view;
    },
    get run() {
      return run;
    },
    get previewOpen() {
      return previewOpen;
    },
    get starting() {
      return starting;
    },
    get continuing() {
      return continuing;
    },
    get notice() {
      return notice;
    },
    get reason() {
      return reason;
    },
    get answers() {
      return answers;
    },
    get mode() {
      return mode;
    },
    get paused() {
      return paused;
    },
    get needsHelp() {
      return needsHelp;
    },
    get stopped() {
      return stopped;
    },
    get step() {
      return step;
    },
    get comesBack() {
      return previewLists.comesBack;
    },
    get lost() {
      return previewLists.lost;
    },
    get afterwards() {
      return previewLists.afterwards;
    },
    get missing() {
      return missing;
    },
    get title() {
      return title;
    },
    get line() {
      return line;
    },
    get technical() {
      return technical;
    },
    read,
    start: actions.start,
    proceed: actions.proceed,
    startServer: actions.startServer,
    markSeen,
    openPreview,
    closePreview,
  };
}
