<script lang="ts">
  /**
   * Where a second copy can lie. The owner's own targets come first and are the
   * only ones with controls; the copy a plan includes is shown as it is. When
   * that copy is full, the way on is a drive at this server, never a larger
   * plan and never deleting anything.
   */
  import {
    formatRemoteCopyStorageBytes,
    type RemoteCopyCapSummary,
    type ServerBackupRemoteCopySummary,
  } from "#lib/api/stacks.js";
  import { formatNumber, tr } from "#lib/i18n.svelte.js";
  import {
    capOutlook,
    includedCopyWords,
    INCLUDED_LIMIT_GB,
    momentLabel,
  } from "./guard-backup-coverage.js";
  import { formatTime } from "./guard-panel-format.js";

  interface Props {
    cap: RemoteCopyCapSummary;
    copy?: ServerBackupRemoteCopySummary;
    now: number;
  }

  let { cap, copy, now }: Props = $props();

  const importCommand =
    "stackkit backup target import --owner-approve < s3-target.json";
  /** The card of this page where a drive is chosen (`ServerDrives`). */
  const drivesAnchor = "server-drives-title";

  const size = (bytes: number) =>
    formatRemoteCopyStorageBytes(bytes, formatNumber);
  const full = $derived(cap.denialReason === "remote_copy_cap_exceeded");
  const outlook = $derived(capOutlook(cap, copy));
  const usedPercent = $derived(
    cap.storedBytes === undefined || !cap.maxBytes
      ? null
      : Math.min(100, Math.round((cap.storedBytes / cap.maxBytes) * 100)),
  );
  // Nothing says "included" about a home whose plan has no copy.
  const included = $derived(
    copy !== undefined &&
      copy.state !== "not_included" &&
      copy.state !== "ending",
  );

  function toDrives(event: MouseEvent) {
    const title = document.getElementById(drivesAnchor);
    if (!title) return;
    event.preventDefault();
    title.scrollIntoView({ block: "start" });
    title.tabIndex = -1;
    title.focus({ preventScroll: true });
  }
</script>

{#snippet drives()}
  <a
    class="font-medium text-foreground underline underline-offset-2"
    href="#{drivesAnchor}"
    onclick={toDrives}>{tr("guard.backup.drive.action")}</a
  >
{/snippet}

{#if cap.storedBytes !== undefined || cap.maxBytes !== undefined}
  <div
    class="mt-3 rounded-md border border-border bg-muted/30 p-3"
    data-testid="guard-remote-copy-storage"
  >
    <div class="flex flex-wrap items-baseline justify-between gap-2 text-xs">
      <span class="font-medium text-foreground">
        {tr("guard.backup.offsiteStorageLabel")}
      </span>
      {#if cap.storedBytes !== undefined && cap.maxBytes !== undefined}
        <span class="font-medium text-foreground">
          {tr("guard.backup.offsiteUsageWithCap", {
            used: size(cap.storedBytes),
            limit: size(cap.maxBytes),
          })}
        </span>
      {:else if cap.storedBytes !== undefined}
        <span class="text-muted-foreground">
          {tr("guard.backup.offsiteUsageOnly", { used: size(cap.storedBytes) })}
        </span>
      {:else if cap.maxBytes !== undefined}
        <span class="text-muted-foreground">
          {tr("guard.backup.offsiteCapOnly", { limit: size(cap.maxBytes) })}
        </span>
      {/if}
    </div>
    {#if usedPercent !== null}
      <div
        class="mt-2 h-2 w-full overflow-hidden rounded-full bg-muted"
        role="progressbar"
        aria-label={tr("guard.backup.offsiteStorageLabel")}
        aria-valuenow={usedPercent}
        aria-valuemin={0}
        aria-valuemax={100}
      >
        <div
          class="h-full rounded-full transition-all {usedPercent >= 100
            ? 'bg-destructive'
            : usedPercent >= 85
              ? 'bg-warning'
              : 'bg-primary'}"
          style:width={`${usedPercent}%`}
        ></div>
      </div>
    {/if}
    {#if cap.measuredAt}
      <p class="mt-1.5 text-[11px] text-muted-foreground">
        {tr("guard.backup.offsiteMeasuredAt", {
          when: formatTime(cap.measuredAt),
        })}
      </p>
    {/if}
  </div>
{/if}

{#if cap.denialReason}
  <div
    class="mt-3 rounded-md border p-3 text-sm text-foreground {full
      ? 'border-destructive/40 bg-destructive/10'
      : 'border-warning/40 bg-warning/10'}"
    role={full ? "alert" : "status"}
    data-testid="guard-remote-copy-denial"
    data-reason={cap.denialReason}
    data-outlook={full ? outlook.kind : undefined}
  >
    {#if full}
      <p class="font-semibold">
        {tr("guard.backup.remoteCopyCapExceeded.title")}
      </p>
      <p class="mt-1">{tr("guard.backup.remoteCopyCapExceeded.body")}</p>
      <p class="mt-1">
        {#if outlook.kind === "persistent" && cap.maxBytes !== undefined}
          {tr("guard.backup.cap.persistent", {
            active: size(outlook.active),
            limit: size(cap.maxBytes),
            short: size(outlook.short),
          })}
        {:else if outlook.kind === "temporary"}
          {tr("guard.backup.cap.temporary")}
        {:else}
          {tr("guard.backup.cap.open")}
        {/if}
      </p>
      <p class="mt-1">
        {copy?.last_copy_at
          ? tr("guard.backup.cap.lastCopy", {
              when: momentLabel(copy.last_copy_at, now),
            })
          : tr("guard.backup.cap.noCopy")}
      </p>
      <p class="mt-2 font-medium">
        {outlook.drive
          ? tr("guard.backup.cap.drive", { size: size(outlook.drive) })
          : tr("guard.backup.cap.driveUnsized")}
      </p>
      <p class="mt-1">{tr("guard.backup.cap.keep")}</p>
      <p class="mt-2">{@render drives()}</p>
    {:else if cap.denialReason === "remote_copy_usage_unavailable"}
      <p class="font-semibold">
        {tr("guard.backup.remoteCopyUsageUnavailable.title")}
      </p>
      <p class="mt-1 text-muted-foreground">
        {tr("guard.backup.remoteCopyUsageUnavailable.body")}
      </p>
      <p class="mt-1.5 text-muted-foreground">
        {tr("guard.backup.remoteCopyUsageUnavailable.stepWait")}
      </p>
    {:else}
      <p class="font-semibold">
        {tr("guard.backup.remoteCopyCapUnavailable.title")}
      </p>
      <p class="mt-1 text-muted-foreground">
        {tr("guard.backup.remoteCopyCapUnavailable.body")}
      </p>
      <p class="mt-1.5 text-muted-foreground">
        {tr("guard.backup.remoteCopyCapUnavailable.stepWait")}
      </p>
    {/if}
    {#if cap.deniedAt}
      <p class="mt-1.5 text-[11px] text-muted-foreground">
        {tr("guard.backup.remoteCopyDeniedAt", {
          when: formatTime(cap.deniedAt),
        })}
      </p>
    {/if}
  </div>
{/if}

<details class="mt-4 text-sm" data-testid="guard-backup-targets">
  <summary class="cursor-pointer py-1 font-semibold text-foreground">
    {tr("guard.backup.targets.title")}
  </summary>
  <ul class="mt-1 divide-y divide-border">
    <li class="py-3" data-target="drive">
      <p class="font-medium">{tr("guard.backup.drive.title")}</p>
      <p class="mt-1 text-muted-foreground">{tr("guard.backup.drive.text")}</p>
      <p class="mt-1">{@render drives()}</p>
    </li>
    <li class="py-3" data-target="own-remote">
      <p class="font-medium">{tr("guard.backup.own.title")}</p>
      <p class="mt-1 text-muted-foreground">{tr("guard.backup.own.text")}</p>
      <p class="mt-1 text-muted-foreground">
        {tr("guard.backup.own.control")}
      </p>
      <code
        class="mt-1 block break-words rounded bg-muted px-2 py-1 text-xs"
        dir="ltr">{importCommand}</code
      >
    </li>
    <li class="py-3" data-target="included">
      <p class="font-medium">{tr("guard.backup.included.title")}</p>
      <p class="mt-1">{includedCopyWords(copy, now)}</p>
      {#if included}
        <p class="mt-1 text-muted-foreground">
          {copy?.cadence === "daily"
            ? tr("guard.backup.included.daily")
            : copy?.cadence === "weekly"
              ? tr("guard.backup.included.weekly")
              : tr("guard.backup.included.fixed")}
          {copy?.photos_included
            ? tr("guard.backup.included.scopeMedia")
            : tr("guard.backup.included.scopeContent")}
        </p>
      {:else if copy?.state === "not_included"}
        <p class="mt-1 text-muted-foreground">
          {tr("guard.backup.included.terms", {
            beta: formatNumber(INCLUDED_LIMIT_GB.beta),
            regular: formatNumber(INCLUDED_LIMIT_GB.regular),
          })}
        </p>
      {/if}
      <p class="mt-1 text-muted-foreground">
        {copy?.own_hardware
          ? tr("guard.backup.included.ownKey")
          : tr("guard.backup.included.key")}
      </p>
      {#if copy?.state !== "ending"}
        <p class="mt-1 text-muted-foreground">
          {tr("guard.backup.included.deadline")}
        </p>
      {/if}
    </li>
  </ul>
</details>
