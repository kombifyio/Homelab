<script lang="ts">
  import type { Snippet } from "svelte";
  import type {
    DrivePurpose,
    MediaFolder,
    ServerDrive,
  } from "#lib/api/server-drives.js";
  import HomeChangeNote from "#lib/components/plan/HomeChangeNote.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { homeChangesRefused } from "#lib/stores/features.js";
  import {
    appsRefused,
    appsState,
    confirmText,
    driveName,
    driveProblemText,
    driveUnusableReason,
    formatDriveSize,
    otherFolder,
    type PendingDriveAction,
  } from "./server-drives-helpers.js";

  interface Props {
    drive: ServerDrive;
    drives: readonly ServerDrive[];
    media: MediaFolder | null;
    stackId: string;
    hasApps: boolean;
    apps: string;
    busy: boolean;
    asking: PendingDriveAction | null;
    showOutcome: boolean;
    outcome: Snippet;
    onStartStop: (drive: ServerDrive) => void;
    onChoose: (drive: ServerDrive, purpose: DrivePurpose) => void;
    onOpenDrive: (drive: ServerDrive) => void;
    onRetryStopMedia: (drive: ServerDrive) => void;
    onRetrySwitchApps: (drive: ServerDrive) => void;
    onStartAppsPending: (driveId: string) => void;
    onConfirmPending: (drive: ServerDrive) => void;
    onCancelPending: () => void;
  }

  let {
    drive,
    drives,
    media,
    stackId,
    hasApps,
    apps,
    busy,
    asking,
    showOutcome,
    outcome,
    onStartStop,
    onChoose,
    onOpenDrive,
    onRetryStopMedia,
    onRetrySwitchApps,
    onStartAppsPending,
    onConfirmPending,
    onCancelPending,
  }: Props = $props();

  const uid = $props.id();
  let row: HTMLLIElement | undefined = $state();
  let confirm: HTMLDivElement | undefined = $state();
  let previous: PendingDriveAction | null = null;
  $effect(() => {
    if (asking && asking !== previous) confirm?.focus();
    if (!asking && previous) row?.focus();
    previous = asking;
  });
  const mediaUnavailable = $derived(
    !!stackId && (!media || media.change === "applying"),
  );
  const appsLine = $derived(
    drive.use === "media"
      ? appsState(drive, drives, media, stackId, hasApps)
      : "",
  );
  const confirmRefused = $derived(
    asking
      ? appsRefused(asking, drive, media, hasApps, $homeChangesRefused)
      : false,
  );
</script>

<li
  bind:this={row}
  tabindex="-1"
  class="py-4 focus-visible:ring-2"
  data-drive-state={drive.state}
>
  <div
    class="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between"
  >
    <div class="min-w-0">
      <p class="break-words text-sm font-medium">
        <bdi>{driveName(drive.name)}</bdi>
        {#if drive.size_bytes > 0}
          <span class="font-normal text-muted-foreground"
            >· <bdi>{formatDriveSize(drive.size_bytes)}</bdi></span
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
          {driveUnusableReason(drive.reason_code)}
        {:else}
          {tr("drives.ready")}
        {/if}
        {#if drive.use && drive.state === "unusable"}
          <span class="mt-1 block text-warning"
            >{drive.reason_code === "not_closed"
              ? driveProblemText("drive_not_closed")
              : driveUnusableReason(drive.reason_code)}</span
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
            (drive.use === "media" && mediaUnavailable) ||
            appsLine === "switching" ||
            appsLine === "switchingBack"}
          onclick={() => onStartStop(drive)}
          testId="server-drive-stop">{tr("drives.stop")}</Button
        >
      </div>
    {:else if !drive.use && (drive.state === "ready" || drive.state === "blank") && !asking}
      <div class="flex flex-wrap gap-2 sm:justify-end lg:shrink-0">
        <Button
          size="sm"
          variant={drive.state === "ready" ? "primary" : "secondary"}
          disabled={busy || mediaUnavailable || media?.change === "failed"}
          onclick={() => onChoose(drive, "media")}
          testId="server-drive-media"
          >{tr(
            drive.state === "ready" ? "drives.guide.films" : "drives.useMedia",
          )}</Button
        >
        <Button
          size="sm"
          disabled={busy}
          onclick={() => onChoose(drive, "backup")}
          testId="server-drive-backup">{tr("drives.useBackup")}</Button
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
        onclick={() => onOpenDrive(drive)}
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
    {:else if !asking && (appsLine === "failed" || appsLine === "failedBack" || appsLine === "notYet" || appsLine === "laterNotYet")}
      <Button
        class="mt-2"
        size="sm"
        disabled={busy ||
          (appsLine !== "failedBack" &&
            (drive.state !== "ready" ||
              !drive.media_folder ||
              mediaUnavailable))}
        onclick={() => {
          if (appsLine === "failedBack") {
            onRetryStopMedia(drive);
          } else if (appsLine === "failed") {
            onRetrySwitchApps(drive);
          } else {
            onStartAppsPending(drive.id);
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
      bind:this={confirm}
      tabindex="-1"
      aria-labelledby={uid}
      class="mt-3 rounded-md focus-visible:ring-2"
      role="group"
      data-testid="server-drive-confirm"
    >
      <p id={uid} class="text-sm font-medium">
        {confirmText(asking, drive, media, hasApps, apps)}
      </p>
      {#if asking.kind === "erase"}
        <p class="mt-1 text-sm">{tr("drives.guide.decline")}</p>
      {:else if asking.kind === "apps"}
        {#if otherFolder(drive, media)}
          <p class="mt-1 text-sm">{tr("drives.otherFolder")}</p>
        {:else if hasApps}
          <p class="mt-1 text-sm text-muted-foreground">
            {tr("drives.filesAddedBefore")}
          </p>
        {/if}
      {/if}
      {#if confirmRefused}
        <HomeChangeNote class="mt-1" />
      {/if}
      <div class="mt-3 flex flex-wrap gap-2">
        {#if !confirmRefused}
          <Button
            variant={asking.kind === "erase" ? "destructive" : "primary"}
            size="sm"
            disabled={busy ||
              (asking.kind === "apps" &&
                (mediaUnavailable || !!media?.change)) ||
              (asking.kind === "stop" &&
                asking.purpose === "media" &&
                mediaUnavailable)}
            onclick={() => onConfirmPending(drive)}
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
          onclick={onCancelPending}
          >{tr(
            asking.kind === "erase" ? "drives.guide.leave" : "drives.cancel",
          )}</Button
        >
      </div>
    </div>
  {/if}
  {#if showOutcome}{@render outcome()}{/if}
</li>
