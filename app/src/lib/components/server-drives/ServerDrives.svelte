<script lang="ts">
  import { untrack } from "svelte";
  import { HardDrive } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import {
    getLocale,
    isMessageKey,
    tr,
    formatDateTime,
    formatNumber,
  } from "#lib/i18n.svelte.js";
  import { homeChangeRefusalText, parseApiError } from "#lib/api/errors.js";
  import {
    changeServerDrive,
    getMediaFolder,
    getServerDrives,
    setMediaFolder,
    type DrivePurpose,
    type MediaFolder,
    type ServerDrive,
    type ServerDriveAction,
    type ServerDrivePhotos,
    type ServerDrives,
  } from "#lib/api/server-drives.js";
  import {
    asOf,
    NoCurrentAnswerError,
    readUntilCurrent,
  } from "#lib/api/current-answer.js";
  import { getCurrentHomelabIdentity } from "#lib/api/homelabIdentity.js";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import { homeChangesRefused } from "#lib/stores/features.js";
  import OwnerRecoveryDialog from "#lib/components/wizard/owner/OwnerRecoveryDialog.svelte";

  let {
    serverId,
    stackId = "",
    refreshKey = 0,
  }: {
    serverId: string;
    stackId?: string;
    refreshKey?: number;
  } = $props();

  type Pending =
    // Name and size as the owner saw them when asked.
    | {
        kind: "erase";
        id: string;
        purpose: DrivePurpose;
        name: string;
        bytes: number;
      }
    | { kind: "stop"; id: string; purpose: DrivePurpose }
    | { kind: "apps"; id: string };

  // How often a running switch of the media apps is looked at again.
  const switchCheckMs = 10_000;
  // How often the drives are looked at again while a copy is running.
  const copyCheckMs = 30_000;
  // How long a copy asked for may take to show up as running.
  const copyStartMs = 5 * 60_000;
  // An earlier state is shown while the server is asked again, which takes it
  // up to two minutes; its answer is collected this often.
  const refreshChecks = { everyMs: 3_000, rereads: 40 };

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
  let pending = $state<Pending | null>(null);
  // The last attempt before a copy was asked for; while it is unchanged the
  // copy asked for has not reported back yet.
  let copyAskedAfter = $state<string | null>(null);
  let copyAskedAt = 0;
  let media = $state<MediaFolder | null>(null);
  // Whether the owner still has to create the key that opens this copy after
  // a loss of the server, or only has to copy again; "" while unknown.
  let recoveryKey = $state<"" | "missing" | "created">("");
  let settingUpRecovery = $state(false);
  let identityOrigin = $state<string | undefined>();
  let recoveryRequest = 0;
  // A drive to release once the apps have switched away from it.
  let releaseAfter = $state("");
  let request = 0;
  let scope = "";

  $effect(() => {
    const server = serverId;
    void refreshKey;
    void localRefresh;
    const current = ++request;
    untrack(() => {
      if (scope !== server) {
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
      scope = server;
      if (!server) return;
      loading = true;
      const show = (value: ServerDrives) => {
        report = value;
        // From here on the server itself says whether a copy is running.
        if (
          value.copy?.running ||
          value.copy?.state === "not-selected" ||
          Date.now() - copyAskedAt > copyStartMs
        ) {
          copyAskedAfter = null;
        }
        loadProblem = "";
      };
      void readUntilCurrent(() => getServerDrives(server), {
        ...refreshChecks,
        wanted: () => current === request,
        onEarlier: show,
      }).then(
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
      void loadMedia(server);
    });
    return () => {
      request++;
    };
  });

  $effect(() => {
    if (media?.change !== "applying") return;
    const server = serverId;
    const timer = setInterval(() => void loadMedia(server), switchCheckMs);
    return () => clearInterval(timer);
  });

  // A running copy ends on the server, so look again while the page is shown.
  $effect(() => {
    if (!copying) return;
    const timer = setInterval(() => {
      if (document.visibilityState === "visible" && !loading && !busy) {
        localRefresh++;
      }
    }, copyCheckMs);
    return () => clearInterval(timer);
  });

  async function loadMedia(server: string) {
    if (!stackId) return;
    let next: MediaFolder;
    try {
      next = await getMediaFolder(stackId);
    } catch {
      // Without it the drives are still shown; the apps lines stay away.
      return;
    }
    if (server !== serverId) return;
    media = next;
    if (releaseAfter && next.change !== "applying") {
      const drive = releaseAfter;
      releaseAfter = "";
      if (next.change !== "failed") {
        await change({ action: "stop", purpose: "media", drive_id: drive });
      }
    }
  }

  async function loadRecoveryKey(server: string) {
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
    if (copy?.connected && !busy) void change({ action: "copy_now" });
    else localRefresh++;
  }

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

  function size(bytes: number): string {
    const [unit, divisor] =
      bytes >= 1e12
        ? (["terabyte", 1e12] as const)
        : bytes >= 1e9
          ? (["gigabyte", 1e9] as const)
          : (["megabyte", 1e6] as const);
    return formatNumber(bytes / divisor, {
      style: "unit",
      unit,
      maximumFractionDigits: unit === "terabyte" ? 1 : 0,
    });
  }

  function when(value?: string): string {
    return value && Number.isFinite(Date.parse(value))
      ? formatDateTime(value)
      : "";
  }

  function productName(app: string): string {
    return app.charAt(0).toUpperCase() + app.slice(1);
  }

  function photoLine(photos: ServerDrivePhotos): string {
    const app = productName(photos.app);
    // Photos inside the backup itself have no place of their own.
    const place =
      photos.place === "drive"
        ? "Drive"
        : photos.place === "server"
          ? "Server"
          : "Backup";
    switch (photos.state) {
      case "safe":
        return tr(`drives.photos.safe${place}`, { app });
      case "older":
        return tr(
          `drives.photos.older${place === "Drive" ? "Drive" : "Server"}`,
          { app },
        );
      case "needs_drive":
        return tr("drives.photos.needsDrive", { app });
      case "failed":
        return tr("drives.photos.failed", { app });
      default:
        return tr("drives.photos.waiting", { app });
    }
  }

  // Which sentence about the apps belongs under a media drive.
  function appsState(drive: ServerDrive) {
    if (!media) return stackId ? "" : "noHomelab";
    if (!hasApps) {
      return media.folder === drive.media_folder ? "later" : "laterNotYet";
    }
    const onDrive = media.folder === drive.media_folder;
    if (!onDrive && onAnotherDrive(drive)) return "notYet";
    if (media.change === "applying")
      return onDrive ? "switching" : "switchingBack";
    if (media.change === "failed") return onDrive ? "failed" : "failedBack";
    return onDrive ? "reading" : "notYet";
  }

  // The media folder is another drive listed here.
  function onAnotherDrive(drive: ServerDrive): boolean {
    return drives.some(
      (other) =>
        other.id !== drive.id &&
        !!other.media_folder &&
        other.media_folder === media?.folder,
    );
  }

  // The apps read another folder than this drive's.
  function otherFolder(drive: ServerDrive): boolean {
    return !!media?.folder && media.folder !== drive.media_folder;
  }

  // Installed media apps change with the drive, and that changes the homelab.
  // A drive for the backup never does, and finishing or taking back a change
  // that failed half-way needs no plan.
  function appsRefused(asking: Pending, drive: ServerDrive): boolean {
    if (!$homeChangesRefused || !hasApps) return false;
    if (asking.kind === "apps") return true;
    if (asking.purpose !== "media") return false;
    if (asking.kind === "erase") return true;
    if (media?.change === "failed")
      return $homeChangesRefused === "owner_decides";
    return media?.folder === drive.media_folder;
  }

  function reasonCode(error: unknown): string | undefined {
    const details = parseApiError(error).details as
      { reason_code?: string } | undefined;
    return details?.reason_code;
  }

  function failureText(error: unknown): string {
    const refused = homeChangeRefusalText(error);
    if (refused) return refused;
    return problem(reasonCode(error) ?? "other");
  }

  // Points the media apps at a drive folder, or back with an empty folder.
  async function switchApps(folder: string, replace: boolean) {
    if (!stackId) return;
    const server = serverId;
    const next = await setMediaFolder(stackId, folder, replace);
    if (server === serverId) media = next;
  }

  async function runSwitch(driveId: string, folder: string, replace: boolean) {
    if (busy) return;
    busy = true;
    actionDrive = driveId;
    actionError = "";
    try {
      await switchApps(folder, replace);
      pending = null;
    } catch (error) {
      actionError = failureText(error);
    } finally {
      busy = false;
    }
  }

  // Releases a media drive: the apps switch back first, also when an earlier
  // switch back did not work.
  async function stopMedia(drive: ServerDrive) {
    if (
      media &&
      (media.folder === drive.media_folder ||
        (media.change === "failed" && !onAnotherDrive(drive)))
    ) {
      await runSwitch(drive.id, "", false);
      if (actionError) return;
      if (media?.change === "applying") {
        releaseAfter = drive.id;
        return;
      }
    }
    await change({ action: "stop", purpose: "media", drive_id: drive.id });
  }

  function driveName(name: string): string {
    return name.trim() || tr("drives.unnamed");
  }

  function problem(code: string): string {
    const key = `drives.problem.${code}`;
    return isMessageKey(key) ? tr(key) : tr("drives.problem.other");
  }

  function reason(code?: string): string {
    const key = `drives.unusable.${code ?? "other"}`;
    return isMessageKey(key) ? tr(key) : tr("drives.unusable.other");
  }

  // keepApps leaves the apps alone, for a drive they already point at.
  async function change(
    action: ServerDriveAction,
    replace = false,
    keepApps = false,
  ) {
    if (busy) return;
    busy = true;
    actionError = "";
    actionDrive =
      action.action === "copy_now"
        ? ""
        : (action.drive_id ??
          drives.find((drive) => drive.use === action.purpose)?.id ??
          "");
    const server = serverId;
    const startsCopy =
      action.action === "copy_now" ||
      (action.action === "use" && action.purpose === "backup");
    const before = copy?.last_attempt_at ?? "";
    try {
      const result = await changeServerDrive(server, action);
      if (server !== serverId) return;
      pending = null;
      if (startsCopy) {
        copyAskedAfter = before;
        copyAskedAt = Date.now();
      }
      try {
        // Apps only move after their confirmation; without any, the choice
        // is remembered. While they are unknown the row offers it later.
        if (
          !keepApps &&
          action.action === "use" &&
          result.media_folder &&
          media &&
          (replace || !hasApps)
        ) {
          await switchApps(result.media_folder, replace);
        }
      } finally {
        localRefresh++;
      }
    } catch (error) {
      if (server !== serverId) return;
      actionError = failureText(error);
    } finally {
      busy = false;
    }
  }

  function choose(drive: ServerDrive, purpose: DrivePurpose) {
    actionError = "";
    if (drive.state === "blank") {
      pending = {
        kind: "erase",
        id: drive.id,
        purpose,
        name: drive.name,
        bytes: drive.size_bytes,
      };
      return;
    }
    if (purpose === "media" && (hasApps || otherFolder(drive))) {
      pending = { kind: "apps", id: drive.id };
      return;
    }
    pending = null;
    void change({ action: "use", drive_id: drive.id, purpose });
  }

  function confirmPending(drive: ServerDrive) {
    if (!pending) return;
    if (pending.kind === "erase") {
      void change(
        {
          action: "use",
          drive_id: drive.id,
          purpose: pending.purpose,
          erase: true,
          confirm_name: pending.name,
          confirm_size_bytes: pending.bytes,
        },
        media !== null,
      );
      return;
    }
    if (pending.kind === "apps") {
      // A drive already set up only needs the apps switched.
      if (drive.use === "media" && drive.media_folder) {
        void runSwitch(drive.id, drive.media_folder, true);
      } else {
        void change(
          { action: "use", drive_id: drive.id, purpose: "media" },
          true,
        );
      }
      return;
    }
    if (pending.purpose === "media") {
      void stopMedia(drive);
    } else {
      void change({ action: "stop", purpose: "backup" });
    }
  }

  function confirmText(asking: Pending, drive: ServerDrive): string {
    if (asking.kind === "erase") {
      return tr("drives.confirmErase", {
        name: driveName(asking.name),
        size: size(asking.bytes),
      });
    }
    const values = { name: driveName(drive.name), apps };
    if (asking.kind === "apps") {
      return tr("drives.confirmApps", {
        ...values,
        size: size(drive.size_bytes),
      });
    }
    return asking.purpose === "media" &&
      hasApps &&
      media?.folder === drive.media_folder
      ? tr("drives.confirmStopApps", values)
      : tr("drives.confirmStop", values);
  }
</script>

{#snippet outcome()}
  {#if busy}
    <p class="mt-3 text-sm" role="status">{tr("drives.working")}</p>
  {/if}
  {#if actionError}
    <p class="mt-3 text-sm text-destructive" role="alert">{actionError}</p>
  {/if}
{/snippet}

{#if report?.support !== "not_applicable"}
  <section
    data-kx="plate"
    class="mb-6 p-5"
    data-testid="server-drives"
    aria-busy={loading || busy}
    aria-labelledby="server-drives-title"
  >
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex items-center gap-2">
        <HardDrive class="h-5 w-5 text-primary" />
        <h2 id="server-drives-title" class="text-lg font-semibold">
          {tr("drives.title")}
        </h2>
      </div>
      <Button
        variant="ghost"
        size="sm"
        disabled={loading || busy}
        onclick={() => localRefresh++}
        testId="server-drives-refresh">{tr("drives.checkAgain")}</Button
      >
    </div>
    <p class="mt-2 text-sm text-muted-foreground">{tr("drives.intro")}</p>

    {#if loading && !report}
      <p class="mt-4 text-sm" role="status">{tr("drives.loading")}</p>
    {:else if earlier}
      <p
        class="mt-4 text-xs text-muted-foreground"
        role="status"
        data-testid="server-drives-as-of"
      >
        {loading ? `${earlier} · ${tr("drives.loading")}` : earlier}
      </p>
    {/if}
    {#if loadProblem && !loading}
      <p class="mt-4 text-sm text-warning" role="alert">
        {loadProblem}
      </p>
    {/if}
    {#if report?.support === "offline"}
      <p class="mt-4 text-sm text-warning" role="status">
        {tr("drives.offline")}
      </p>
    {:else if report?.support === "update_required"}
      <p class="mt-4 text-sm" role="status">{tr("drives.updateRequired")}</p>
    {:else if report?.support === "available"}
      {#if copy && !loadProblem}
        <div class="mt-4 border-t border-border pt-4" data-state={copy.state}>
          <p class="text-sm font-medium" role="status">
            {#if copying}
              {tr("drives.copy.copying")}
            {:else if copy.state === "current"}
              <span class:text-success={copy.recoverable !== false}
                >{tr("drives.copy.current")}</span
              >
            {:else if copy.state === "failed"}
              <span class="text-destructive">{tr("drives.copy.failed")}</span>
            {:else if copy.state === "outdated"}
              <span class="text-warning">{tr("drives.copy.outdated")}</span>
            {:else if copy.state === "not-connected"}
              <span class="text-warning"
                >{tr("drives.copy.unplugged", {
                  name: driveName(copy.drive_name ?? ""),
                })}</span
              >
            {:else if copy.state === "waiting-for-first-copy"}
              {tr("drives.copy.waiting")}
            {:else}
              {tr("drives.copy.none")}
            {/if}
          </p>
          {#if copy.state === "failed" && !copying}
            <p class="mt-1 text-sm">{problem(copy.failure_code ?? "other")}</p>
          {:else if copy.state === "not-selected"}
            <p class="mt-1 text-sm text-muted-foreground">
              {tr("drives.copy.noneHint")}
            </p>
          {/if}
          {#if when(copy.last_copy_at)}
            <p class="mt-1 text-xs text-muted-foreground">
              {tr("drives.copy.lastCopy", { when: when(copy.last_copy_at) })}
            </p>
          {/if}
          {#if copy.recoverable === false && recoveryKey === "created" && copying}
            <!-- The copy that will open with the new key is being made. -->
          {:else if copy.recoverable === false}
            <p class="mt-2 text-sm text-warning">
              {tr(
                recoveryKey === "created"
                  ? "drives.copy.keyNotCopied"
                  : "drives.copy.noKey",
              )}
            </p>
            {#if recoveryKey === "missing"}
              <p class="mt-1 text-sm">{tr("drives.copy.createKey")}</p>
              <Button
                class="mt-2"
                variant="primary"
                size="sm"
                disabled={busy}
                onclick={() => (settingUpRecovery = true)}
                testId="server-drives-recovery"
                >{tr("wizard.identity.recoverySetup")}</Button
              >
            {/if}
          {:else if copy.last_copy_at}
            <p class="mt-1 text-xs text-muted-foreground">
              {tr("drives.copy.restore")}
            </p>
          {/if}
          {#each report.photos ?? [] as photos (photos.app)}
            <p
              class="mt-2 text-sm"
              class:text-warning={photos.state !== "safe"}
              data-testid="server-drive-photos"
            >
              {photoLine(photos)}
            </p>
          {/each}
          {#if copy.state !== "not-selected"}
            <div class="mt-3 flex flex-wrap gap-2">
              {#if copy.connected && !copying}
                <Button
                  size="sm"
                  disabled={busy}
                  onclick={() => change({ action: "copy_now" })}
                  testId="server-drives-copy-now">{tr("drives.copyNow")}</Button
                >
              {/if}
              {#if !backupDriveListed}
                <Button
                  variant="ghost"
                  size="sm"
                  disabled={busy}
                  onclick={() => change({ action: "stop", purpose: "backup" })}
                  testId="server-drives-forget">{tr("drives.stop")}</Button
                >
              {/if}
            </div>
          {/if}
        </div>
      {/if}

      {#if !outcomeDrive}{@render outcome()}{/if}

      {#if drives.length === 0}
        <p class="mt-4 border-t border-border pt-4 text-sm">
          {tr("drives.none")}
        </p>
      {:else}
        <ul class="mt-4 divide-y divide-border border-t border-border">
          {#each drives as drive (drive.id)}
            {@const asking = pending?.id === drive.id ? pending : null}
            {@const appsLine = drive.use === "media" ? appsState(drive) : ""}
            <li class="py-4" data-drive-state={drive.state}>
              <div
                class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between"
              >
                <div class="min-w-0">
                  <p class="break-words text-sm font-medium">
                    <bdi>{driveName(drive.name)}</bdi>
                    {#if drive.size_bytes > 0}
                      <span class="font-normal text-muted-foreground"
                        >· <bdi>{size(drive.size_bytes)}</bdi></span
                      >
                    {/if}
                  </p>
                  <p class="mt-1 text-sm text-muted-foreground">
                    {#if drive.use === "backup"}
                      {tr("drives.usedBackup")}
                    {:else if drive.use === "media"}
                      {tr("drives.usedMedia")}
                    {:else if drive.state === "blank"}
                      {tr("drives.empty")}
                    {:else if drive.state === "unusable"}
                      {reason(drive.reason_code)}
                    {:else}
                      {tr("drives.ready")}
                    {/if}
                    {#if drive.use && drive.state === "unusable"}
                      <span class="mt-1 block text-warning"
                        >{drive.reason_code === "not_closed"
                          ? problem("drive_not_closed")
                          : reason(drive.reason_code)}</span
                      >
                    {/if}
                  </p>
                </div>
                {#if drive.use && !asking}
                  <div class="flex flex-wrap gap-2 sm:justify-end lg:shrink-0">
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={busy ||
                        appsLine === "switching" ||
                        appsLine === "switchingBack"}
                      onclick={() => {
                        actionError = "";
                        pending = {
                          kind: "stop",
                          id: drive.id,
                          purpose: drive.use ?? "backup",
                        };
                      }}
                      testId="server-drive-stop">{tr("drives.stop")}</Button
                    >
                  </div>
                {:else if drive.state !== "unusable" && !asking}
                  <div class="flex flex-wrap gap-2 sm:justify-end lg:shrink-0">
                    <Button
                      variant="primary"
                      size="sm"
                      disabled={busy}
                      onclick={() => choose(drive, "backup")}
                      testId="server-drive-backup"
                      >{tr("drives.useBackup")}</Button
                    >
                    <Button
                      size="sm"
                      disabled={busy}
                      onclick={() => choose(drive, "media")}
                      testId="server-drive-media"
                      >{tr("drives.useMedia")}</Button
                    >
                  </div>
                {/if}
              </div>
              {#if drive.state === "unplugged" && appsLine !== "switchingBack" && appsLine !== "failedBack"}
                <p class="mt-2 text-sm text-warning" role="status">
                  {tr(hasApps ? "drives.unpluggedApps" : "drives.unplugged")}
                </p>
              {:else if drive.state === "closed" && appsLine !== "switchingBack" && appsLine !== "failedBack"}
                <p class="mt-2 text-sm text-warning" role="status">
                  {tr("drives.closed")}
                </p>
                {#if !asking}
                  <Button
                    class="mt-2"
                    size="sm"
                    disabled={busy}
                    onclick={() =>
                      change(
                        { action: "use", drive_id: drive.id, purpose: "media" },
                        false,
                        true,
                      )}
                    testId="server-drive-open">{tr("drives.open")}</Button
                  >
                {/if}
              {:else if appsLine}
                <p
                  class="mt-2 text-sm"
                  class:text-destructive={appsLine === "failed" ||
                    appsLine === "failedBack"}
                  role="status"
                  data-testid="server-drive-apps"
                >
                  {tr(`drives.apps.${appsLine}`, { apps })}
                </p>
                {#if $homeChangesRefused === "owner_decides" && (appsLine === "failed" || appsLine === "failedBack")}
                  <HomeChangeNote class="mt-2" />
                {:else if appsLine === "failed" || appsLine === "failedBack" || ((appsLine === "notYet" || appsLine === "laterNotYet") && !asking)}
                  <Button
                    class="mt-2"
                    size="sm"
                    disabled={busy}
                    onclick={() => {
                      actionError = "";
                      if (appsLine === "failedBack") {
                        void stopMedia(drive);
                      } else if (appsLine === "failed") {
                        void runSwitch(
                          drive.id,
                          drive.media_folder ?? "",
                          true,
                        );
                      } else {
                        pending = { kind: "apps", id: drive.id };
                      }
                    }}
                    testId="server-drive-apps-action"
                    >{tr(
                      appsLine === "notYet" || appsLine === "laterNotYet"
                        ? "drives.apps.use"
                        : "drives.apps.retry",
                    )}</Button
                  >
                {/if}
              {/if}
              {#if drive.use === "media" && !asking && media && media.change !== "applying" && media.change !== "failed" && media.folder !== drive.media_folder}
                <p
                  class="mt-2 text-sm text-muted-foreground"
                  data-testid="server-drive-release"
                >
                  {tr("drives.releaseHint")}
                </p>
              {/if}
              {#if asking}
                <div
                  class="mt-3"
                  role="group"
                  data-testid="server-drive-confirm"
                >
                  <p class="text-sm font-medium">
                    {confirmText(asking, drive)}
                  </p>
                  {#if asking.kind === "apps" || (asking.kind === "erase" && asking.purpose === "media")}
                    {#if otherFolder(drive)}
                      <p class="mt-1 text-sm">{tr("drives.otherFolder")}</p>
                    {:else if hasApps}
                      <p class="mt-1 text-sm text-muted-foreground">
                        {tr("drives.filesAddedBefore")}
                      </p>
                    {/if}
                  {/if}
                  {#if appsRefused(asking, drive)}
                    <HomeChangeNote class="mt-1" />
                  {/if}
                  <div class="mt-3 flex flex-wrap gap-2">
                    {#if !appsRefused(asking, drive)}
                    <Button
                      variant={asking.kind === "erase"
                        ? "destructive"
                        : "primary"}
                      size="sm"
                      disabled={busy}
                      onclick={() => confirmPending(drive)}
                      testId="server-drive-confirm-yes"
                      >{tr(
                        asking.kind === "erase"
                          ? "drives.erase"
                          : asking.kind === "apps"
                            ? "drives.apps.use"
                            : "drives.stop",
                      )}</Button
                    >
                    {/if}
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={busy}
                      onclick={() => (pending = null)}
                      >{tr("drives.cancel")}</Button
                    >
                  </div>
                </div>
              {/if}
              {#if outcomeDrive === drive.id}{@render outcome()}{/if}
            </li>
          {/each}
        </ul>
      {/if}
    {/if}
  </section>
{/if}

{#if settingUpRecovery && stackId}
  <OwnerRecoveryDialog
    deploymentId={stackId}
    origin={identityOrigin}
    action="setup"
    onClose={() => (settingUpRecovery = false)}
    onConfirmed={recoveryConfirmed}
  />
{/if}
