import { parseApiError } from "#lib/api/errors.js";
import type { HomeRestore } from "#lib/api/homeRestore.js";
import { formatDateTime, isMessageKey, tr } from "#lib/i18n.svelte.js";

export type HomeRestoreState =
  | "hidden"
  | "offer"
  | "refused"
  | "running"
  | "done";

export interface HomeRestoreNotice {
  text: string;
  details?: string;
  ownTab?: boolean;
}

export interface HomeRestoreItem {
  id: string;
  text: string;
}

export const RUNNING_POLL_MS = 5_000;
export const IDLE_POLL_MS = 30_000;
/** One request cuts the old server off within 85 seconds, or the next does. */
export const CUT_OFF_MS = 100_000;
export const CUT_OFF_TURNS = 3;
export const DONE_SHOWN_MS = 14 * 24 * 60 * 60 * 1000;
export const RESUME_MARKER = "kombify.homelab.home-restore-resume";
export const RESUME_MAX_AGE_MS = 10 * 60 * 1000;

/**
 * Reasons that are no news on the homelab's page: the server answers or did
 * minutes ago, the page already shows what runs or that it is switched off,
 * or kombify never operated this server.
 */
export const QUIET_REASONS = new Set([
  "old_server_answers",
  "server_recently_seen",
  "server_switched_off",
  "server_setup_running",
  "restore_running",
  "own_hardware",
  "several_servers",
]);

/** What a plan lacks for the new server; the way on is the plan. */
export const PLAN_REASONS = [
  "subscription_paused",
  "subscription_ended",
  "plan_too_small",
];

export const HOME_RESTORE_STEPS = [
  "old_server",
  "new_server",
  "data",
  "apps",
] as const;

const AFTERWARDS_ITEMS = new Set(["device_connections", "member_access"]);

/** Codes in the order Homelab sends them; one this build cannot word is left out. */
export function homeRestoreItems(codes: string[]): HomeRestoreItem[] {
  return codes.flatMap((code) => {
    const key = `homeRestore.item.${code}`;
    return isMessageKey(key) ? [{ id: code, text: tr(key) }] : [];
  });
}

export function formatRestoreAppName(app: string): string {
  return app.charAt(0).toUpperCase() + app.slice(1);
}

/** A moment in the person's own time, with the zone it is meant in. */
export function formatRestoreMoment(at: string): string {
  return formatDateTime(at, {
    day: "numeric",
    month: "short",
    year: "numeric",
    hour: "2-digit",
    minute: "2-digit",
    timeZoneName: "short",
  });
}

export function restoreReasonText(code: string): string {
  if (code === "server_starting") return tr("homeRestore.serverStarting");
  if (code === "server_limit")
    return tr("homeRestore.reason.no_server_available");
  const key = `homeRestore.reason.${code}`;
  return isMessageKey(key) ? tr(key) : tr("homeRestore.reason.other");
}

export function restoreReasonOf(cause: unknown): string {
  const details = parseApiError(cause).details as
    | { reason_code?: unknown }
    | null
    | undefined;
  return typeof details?.reason_code === "string" ? details.reason_code : "";
}

export function deriveRestoreStep(view: HomeRestore | null): number {
  switch (view?.phase) {
    case "closing_old_server":
    case "removing_old_server":
      return 0;
    case "server_needed":
    case "starting_server":
      return 1;
    default:
      return view?.restore?.result ? 3 : 2;
  }
}

export function derivePreviewLists(view: HomeRestore | null): {
  comesBack: HomeRestoreItem[];
  lost: HomeRestoreItem[];
  afterwards: HomeRestoreItem[];
} {
  const comesBack: HomeRestoreItem[] = [
    ...homeRestoreItems(view?.comes_back ?? []),
    ...(view?.photos ?? [])
      .filter((photo) => photo.comes_back)
      .map((photo) => ({
        id: `photos-${photo.app}`,
        text: tr("homeRestore.item.photos", {
          app: formatRestoreAppName(photo.app),
        }),
      })),
  ];
  const lost: HomeRestoreItem[] = [
    ...(view?.photos ?? [])
      .filter((photo) => !photo.comes_back)
      .map((photo) => ({
        id: `photos-${photo.app}`,
        text: tr(
          photo.reason === "not_in_plan"
            ? "homeRestore.item.photosNotInPlan"
            : "homeRestore.item.photosNoCopy",
          { app: formatRestoreAppName(photo.app) },
        ),
      })),
    ...homeRestoreItems(
      (view?.does_not_come_back ?? []).filter(
        (code) => !AFTERWARDS_ITEMS.has(code),
      ),
    ),
  ];
  const afterwards = homeRestoreItems(
    (view?.does_not_come_back ?? []).filter((code) =>
      AFTERWARDS_ITEMS.has(code),
    ),
  );
  return { comesBack, lost, afterwards };
}

export function deriveRestoreTitle(params: {
  mode: HomeRestoreState;
  serverReason: string;
  needsHelp: boolean;
  stopped: boolean;
  reason: string;
  view: HomeRestore | null;
  answers: boolean;
  serverGone: boolean;
}): string {
  const {
    mode,
    serverReason,
    needsHelp,
    stopped,
    reason,
    view,
    answers,
    serverGone,
  } = params;
  if (mode === "done") return tr("homeRestore.done.title");
  if (serverReason === "server_recently_seen" || (needsHelp && !serverReason))
    return tr("homeRestore.silent");
  if (stopped) return tr("homeRestore.stopped.title");
  if (mode === "running") return tr("homeRestore.running.title");
  if (reason === "server_switched_off") return tr("homeRestore.switchedOff");
  if (view?.server && !answers && reason === "server_recently_seen")
    return tr("homeRestore.silent");
  if (!view?.server || answers || QUIET_REASONS.has(reason))
    return tr("homeRestore.action");
  return tr(
    view.server.gone || (serverGone && !view.restart)
      ? "homeRestore.gone"
      : "homeRestore.silent",
  );
}

export function deriveRestoreLine(params: {
  mode: HomeRestoreState;
  notice: HomeRestoreNotice | null;
  previewOpen: boolean;
  restarted: boolean;
  view: HomeRestore | null;
  reason: string;
  paused: boolean;
  serverReason: string;
  needsHelp: boolean;
  stopped: boolean;
}): string {
  const {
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
  } = params;
  const run = view?.restore;
  if (mode === "offer" || mode === "refused") {
    if (notice && !previewOpen) return notice.text;
    if (restarted && view?.restart) return tr("homeRestore.serverStarting");
  }
  if (mode === "offer")
    return tr("homeRestore.offer", {
      when: formatRestoreMoment(view!.copy!.at),
    });
  if (mode === "refused") return restoreReasonText(reason);
  if (mode === "done")
    return tr("homeRestore.done.asOf", {
      when: formatRestoreMoment(run?.result?.copy_at ?? run!.restored_at!),
    });
  if (paused) return notice?.text ?? restoreReasonText(view!.reason_code!);
  // The line names what the server lacks instead of asking to continue.
  if (serverReason === "server_switched_off" && !notice)
    return tr("homeRestore.switchedOff");
  if ((serverReason || needsHelp) && !notice) return restoreReasonText(reason);
  if (stopped) return notice?.text ?? tr("homeRestore.stopped.body");
  // Homelab waits for the limit of new servers and then goes on by itself.
  if (reason === "server_limit") return tr("homeRestore.running.limit");
  // Told to start after a stop: the page asks to continue once it answers.
  if (reason === "server_starting") return restoreReasonText(reason);
  return tr("homeRestore.running.leave");
}

export function deriveRestoreTechnical(params: {
  stopped: boolean;
  notice: HomeRestoreNotice | null;
  previewOpen: boolean;
  view: HomeRestore | null;
  mode: HomeRestoreState;
  reason: string;
}): string {
  const { stopped, notice, previewOpen, view, mode, reason } = params;
  if (stopped || (notice && !previewOpen)) {
    return notice?.details || view?.restore?.last_error || "";
  }
  if (
    mode === "refused" &&
    restoreReasonText(reason) === tr("homeRestore.reason.other")
  ) {
    return reason;
  }
  return "";
}
