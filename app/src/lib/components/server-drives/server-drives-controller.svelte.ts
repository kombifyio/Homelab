import { untrack } from "svelte";
import {
  asOf,
  NoCurrentAnswerError,
  readUntilCurrent,
} from "#lib/api/current-answer.js";
import { getCurrentHomelabIdentity } from "#lib/api/homelabIdentity.js";
import {
  getMediaFolder,
  getServerDrives,
  type MediaFolder,
  type ServerDrive,
  type ServerDrives,
} from "#lib/api/server-drives.js";
import { getLocale, tr } from "#lib/i18n.svelte.js";
import { createServerDriveActions } from "./server-drives-actions.js";
import {
  COPY_CHECK_MS,
  COPY_START_MS,
  productName,
  reasonCode,
  REFRESH_CHECKS,
  SWITCH_CHECK_MS,
  type PendingDriveAction,
  type RecoveryKeyState,
} from "./server-drives-helpers.js";

export interface ServerDrivesControllerOptions {
  getServerId: () => string;
  getStackId: () => string;
  getRefreshKey: () => number;
}

export function createServerDrivesController(
  options: ServerDrivesControllerOptions,
) {
  let report = $state<ServerDrives | null>(null);
  let loading = $state(true);
  // Why the last check brought no current state; "" when it did.
  let loadProblem = $state("");
  let localRefresh = $state(0);
  let busy = $state(false);
  let actionError = $state("");
  // The drive the last action was about; its outcome is shown beside it. Empty
  // for an action on the copy.
  let actionDrive = $state("");
  let pending = $state<PendingDriveAction | null>(null);
  // The last attempt before a copy was asked for; while it is unchanged the
  // copy asked for has not reported back yet.
  let copyAskedAfter = $state<string | null>(null);
  let copyAskedAt = 0;
  let media = $state<MediaFolder | null>(null);
  // Whether the owner still has to create the key that opens this copy after
  // a loss of the server, or only has to copy again; "" while unknown.
  let recoveryKey = $state<RecoveryKeyState>("");
  let settingUpRecovery = $state(false);
  let identityOrigin = $state<string | undefined>();
  let recoveryRequest = 0;
  // A drive to release once the apps have switched away from it.
  let releaseAfter = $state("");
  let request = 0;
  let scope = "";
  let mediaRequest = 0;

  // The drives on the page are from before: a change or a new check is running,
  // or the server did not answer.
  const earlier = $derived(asOf(report, !loading && !loadProblem));
  const copy = $derived(report?.copy);
  const drives = $derived(report?.drives ?? []);
  const copying = $derived(
    copy?.running === true ||
      (copyAskedAfter !== null &&
        copy !== undefined &&
        copy.state !== "not-connected" &&
        (copy.last_attempt_at ?? "") === copyAskedAfter),
  );
  const apps = $derived(
    new Intl.ListFormat(getLocale()).format(
      (media?.apps ?? []).map(productName),
    ),
  );
  const outcomeDrive = $derived(
    drives.some((drive) => drive.id === actionDrive) ? actionDrive : "",
  );
  const hasApps = $derived((media?.apps.length ?? 0) > 0);
  const backupDriveListed = $derived(
    drives.some((drive) => drive.use === "backup"),
  );

  const actions = createServerDriveActions({
    getServerId: options.getServerId,
    getStackId: options.getStackId,
    getBusy: () => busy,
    setBusy: (value) => {
      busy = value;
    },
    getActionError: () => actionError,
    setActionError: (value) => {
      actionError = value;
    },
    setActionDrive: (value) => {
      actionDrive = value;
    },
    getPending: () => pending,
    setPending: (value) => {
      pending = value;
    },
    getMedia: () => media,
    setMedia: (value) => {
      mediaRequest++;
      media = value;
    },
    getDrives: () => drives,
    getCopy: () => copy,
    getHasApps: () => hasApps,
    markCopyAsked: (before) => {
      copyAskedAfter = before;
      copyAskedAt = Date.now();
    },
    setReleaseAfter: (driveId) => {
      releaseAfter = driveId;
    },
    refresh: () => {
      localRefresh++;
    },
  });

  async function loadMedia(server: string) {
    const stackId = options.getStackId();
    if (!stackId) return;
    const sequence = ++mediaRequest;
    const current = () =>
      sequence === mediaRequest &&
      server === options.getServerId() &&
      stackId === options.getStackId();
    let next: MediaFolder;
    try {
      next = await getMediaFolder(stackId);
    } catch {
      if (current() && media?.change !== "applying") media = null;
      return;
    }
    if (!current()) return;
    media = next;
    if (releaseAfter && next.change !== "applying") {
      const drive = releaseAfter;
      releaseAfter = "";
      if (next.change !== "failed") {
        await actions.change({
          action: "stop",
          purpose: "media",
          drive_id: drive,
        });
      }
    }
  }

  async function loadRecoveryKey(server: string) {
    const stackId = options.getStackId();
    if (!stackId || recoveryKey === "created" || settingUpRecovery) return;
    const current = ++recoveryRequest;
    try {
      const { owner } = await getCurrentHomelabIdentity(stackId);
      // The key is made on the server that holds the recovery. A further
      // server of the homelab receives it later and seals a later copy to it.
      if (current !== recoveryRequest || owner.recovery?.server_id !== server)
        return;
      identityOrigin = owner.origin;
      recoveryKey =
        owner.recovery.action === "setup"
          ? "missing"
          : owner.recovery_ready || owner.recovery.action
            ? "created"
            : "";
    } catch {
      // The warning stays; only the way to the key is not offered.
    }
  }

  // The copy made before does not hold the new key yet.
  function recoveryConfirmed() {
    settingUpRecovery = false;
    recoveryRequest++;
    recoveryKey = "created";
    if (copy?.connected && !busy) void actions.change({ action: "copy_now" });
    else localRefresh++;
  }

  $effect(() => {
    const server = options.getServerId();
    const context = JSON.stringify([server, options.getStackId()]);
    void options.getRefreshKey();
    void localRefresh;
    const current = ++request;
    untrack(() => {
      if (scope !== context) {
        report = null;
        pending = null;
        actionError = "";
        copyAskedAfter = null;
        media = null;
        releaseAfter = "";
        recoveryKey = "";
        recoveryRequest++;
        settingUpRecovery = false;
      }
      scope = context;
      if (!server) return;
      loading = true;
      const show = (value: ServerDrives) => {
        report = value;
        const asking = pending;
        if (
          asking &&
          !value.drives.some(
            (drive) =>
              drive.id === asking.id &&
              (asking.kind !== "erase" ||
                (drive.state === "blank" &&
                  drive.name === asking.name &&
                  drive.size_bytes === asking.bytes)),
          )
        ) {
          pending = null;
        }
        // From here on the server itself says whether a copy is running.
        if (
          value.copy?.running ||
          value.copy?.state === "not-selected" ||
          Date.now() - copyAskedAt > COPY_START_MS
        ) {
          copyAskedAfter = null;
        }
        loadProblem = "";
      };
      void readUntilCurrent(
        async () => {
          const answer = await getServerDrives(server);
          if (answer.server_id !== server)
            throw new Error("Unexpected drive report");
          return answer;
        },
        {
          ...REFRESH_CHECKS,
          wanted: () => current === request,
          onEarlier: show,
        },
      ).then(
        (value) => {
          if (!value) return;
          show(value);
          loading = false;
          if (value.copy?.recoverable === false) void loadRecoveryKey(server);
        },
        (cause: unknown) => {
          if (current !== request) return;
          loadProblem =
            cause instanceof NoCurrentAnswerError ||
            reasonCode(cause) === "server_timeout"
              ? tr("drives.problem.server_timeout")
              : tr("drives.loadFailed");
          loading = false;
        },
      );
      media = null;
      void loadMedia(server);
    });
    return () => {
      request++;
    };
  });

  $effect(() => {
    if (media?.change !== "applying") return;
    const server = options.getServerId();
    const timer = setInterval(() => void loadMedia(server), SWITCH_CHECK_MS);
    return () => clearInterval(timer);
  });

  // A running copy ends on the server, so look again while the page is shown.
  $effect(() => {
    if (!copying) return;
    const timer = setInterval(() => {
      if (document.visibilityState === "visible" && !loading && !busy) {
        localRefresh++;
      }
    }, COPY_CHECK_MS);
    return () => clearInterval(timer);
  });

  return {
    get report() {
      return report;
    },
    get loading() {
      return loading;
    },
    get loadProblem() {
      return loadProblem;
    },
    get busy() {
      return busy;
    },
    get actionError() {
      return actionError;
    },
    get pending() {
      return pending;
    },
    get media() {
      return media;
    },
    get recoveryKey() {
      return recoveryKey;
    },
    get settingUpRecovery() {
      return settingUpRecovery;
    },
    get identityOrigin() {
      return identityOrigin;
    },
    get earlier() {
      return earlier;
    },
    get copy() {
      return copy;
    },
    get drives() {
      return drives;
    },
    get copying() {
      return copying;
    },
    get apps() {
      return apps;
    },
    get outcomeDrive() {
      return outcomeDrive;
    },
    get hasApps() {
      return hasApps;
    },
    get backupDriveListed() {
      return backupDriveListed;
    },
    refresh: () => {
      pending = null;
      localRefresh++;
    },
    openRecoverySetup: () => {
      settingUpRecovery = true;
    },
    closeRecoverySetup: () => {
      settingUpRecovery = false;
    },
    recoveryConfirmed,
    ...actions,
    startStopPending(drive: ServerDrive) {
      actionError = "";
      pending = {
        kind: "stop",
        id: drive.id,
        purpose: drive.use ?? "backup",
      };
    },
    startAppsPending(driveId: string) {
      actionError = "";
      pending = { kind: "apps", id: driveId };
    },
    clearActionError: () => {
      actionError = "";
    },
    cancelPending: () => {
      pending = null;
    },
  };
}
