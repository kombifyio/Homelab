<script lang="ts">
  import type {
    ServerDriveCopy,
    ServerDrivePhotos,
  } from "#lib/api/server-drives.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    driveName,
    driveProblemText,
    formatCopyWhen,
    photoLine,
    type RecoveryKeyState,
  } from "./server-drives-helpers.js";

  interface Props {
    copy: ServerDriveCopy;
    photos: readonly ServerDrivePhotos[];
    copying: boolean;
    busy: boolean;
    recoveryKey: RecoveryKeyState;
    backupDriveListed: boolean;
    onStartRecovery: () => void;
    onCopyNow: () => void;
    onStopBackup: () => void;
  }

  let {
    copy,
    photos,
    copying,
    busy,
    recoveryKey,
    backupDriveListed,
    onStartRecovery,
    onCopyNow,
    onStopBackup,
  }: Props = $props();
</script>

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
    <p class="mt-1 text-sm">{driveProblemText(copy.failure_code ?? "other")}</p>
  {:else if copy.state === "not-selected"}
    <p class="mt-1 text-sm text-muted-foreground">
      {tr("drives.copy.noneHint")}
    </p>
  {/if}
  {#if formatCopyWhen(copy.last_copy_at)}
    <p class="mt-1 text-xs text-muted-foreground">
      {tr("drives.copy.lastCopy", { when: formatCopyWhen(copy.last_copy_at) })}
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
        onclick={onStartRecovery}
        testId="server-drives-recovery"
        >{tr("wizard.identity.recoverySetup")}</Button
      >
    {/if}
  {:else if copy.last_copy_at}
    <p class="mt-1 text-xs text-muted-foreground">
      {tr("drives.copy.restore")}
    </p>
  {/if}
  {#each photos as entry (entry.app)}
    <p
      class="mt-2 text-sm"
      class:text-warning={entry.state !== "safe"}
      data-testid="server-drive-photos"
    >
      {photoLine(entry)}
    </p>
  {/each}
  {#if copy.state !== "not-selected"}
    <div class="mt-3 flex flex-wrap gap-2">
      {#if copy.connected && !copying}
        <Button
          size="sm"
          disabled={busy}
          onclick={onCopyNow}
          testId="server-drives-copy-now">{tr("drives.copyNow")}</Button
        >
      {/if}
      {#if !backupDriveListed}
        <Button
          variant="ghost"
          size="sm"
          disabled={busy}
          onclick={onStopBackup}
          testId="server-drives-forget">{tr("drives.stop")}</Button
        >
      {/if}
    </div>
  {/if}
</div>
