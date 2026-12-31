<script lang="ts">
  import { HardDrive } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import OwnerRecoveryDialog from "#lib/components/wizard/owner/OwnerRecoveryDialog.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import DriveCopyStatus from "./DriveCopyStatus.svelte";
  import { createServerDrivesController } from "./server-drives-controller.svelte.js";
  import CardImport from "./CardImport.svelte";
  import {
    preferredDrive,
    driveName,
    formatDriveSize,
  } from "./server-drives-helpers.js";
  import ServerDriveRow from "./ServerDriveRow.svelte";

  let {
    serverId,
    stackId = "",
    refreshKey = 0,
  }: {
    serverId: string;
    stackId?: string;
    refreshKey?: number;
  } = $props();

  const ctrl = createServerDrivesController({
    getServerId: () => serverId,
    getStackId: () => stackId,
    getRefreshKey: () => refreshKey,
  });
  const recommended = $derived(
    stackId && !ctrl.media
      ? undefined
      : preferredDrive(ctrl.drives, ctrl.media),
  );
  const ordered = $derived(
    recommended
      ? [recommended, ...ctrl.drives.filter((item) => item !== recommended)]
      : ctrl.drives,
  );
  const stale = $derived(ctrl.loading || !!ctrl.loadProblem);
  const active = $derived(
    recommended?.use === "media" ? recommended : undefined,
  );
</script>

{#snippet outcome()}
  {#if ctrl.busy}
    <p class="mt-3 text-sm" role="status">{tr("drives.working")}</p>
  {/if}
  {#if ctrl.actionError}
    <p class="mt-3 text-sm text-destructive" role="alert">
      {ctrl.actionError}
    </p>
  {/if}
{/snippet}

{#if ctrl.report?.support !== "not_applicable"}
  <section
    data-kx="plate"
    class="mb-6 p-5"
    data-testid="server-drives"
    aria-busy={ctrl.loading || ctrl.busy}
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
        disabled={ctrl.loading || ctrl.busy}
        onclick={ctrl.refresh}
        testId="server-drives-refresh">{tr("drives.checkAgain")}</Button
      >
    </div>

    {#if ctrl.loading && !ctrl.report}
      <p class="mt-4 text-sm" role="status">{tr("drives.loading")}</p>
    {:else if ctrl.earlier}
      <p
        class="mt-4 text-xs text-muted-foreground"
        role="status"
        data-testid="server-drives-as-of"
      >
        {ctrl.loading
          ? `${ctrl.earlier} · ${tr("drives.loading")}`
          : ctrl.earlier}
      </p>
    {/if}
    {#if ctrl.loadProblem && !ctrl.loading}
      <p class="mt-4 text-sm text-warning" role="alert">
        {ctrl.loadProblem}
      </p>
    {/if}
    {#if ctrl.report?.support === "offline"}
      <p class="mt-4 text-sm text-warning" role="status">
        {tr("drives.offline")}
      </p>
    {:else if ctrl.report?.support === "update_required"}
      <p class="mt-4 text-sm" role="status">{tr("drives.updateRequired")}</p>
    {:else if ctrl.report?.support === "available"}
      {#if !stale}
        <div class="mt-3 space-y-1 text-sm" role="status">
          {#if recommended}
            <p class="font-semibold">
              {tr("wizard.access.recommended")} ·
              <bdi>{driveName(recommended.name)}</bdi>
              · {formatDriveSize(recommended.size_bytes)}
            </p>
            <p>
              {tr(
                recommended.use
                  ? ctrl.hasApps
                    ? "drives.guide.keep"
                    : "drives.apps.later"
                  : "drives.guide.ready",
              )}
            </p>
          {:else if ctrl.drives.length}
            <p>{tr("drives.guide.wait")}</p>
          {/if}
          {#if stackId && !ctrl.media}
            <p>{tr("drives.guide.unknown")}</p>
          {:else if ctrl.hasApps && !ctrl.media?.change}
            {#if active}
              <p>
                {tr("drives.guide.active", {
                  apps: ctrl.apps,
                  name: driveName(active.name),
                })}
              </p>
            {:else if ctrl.media?.folder === ""}
              <p>{tr("drives.guide.system", { apps: ctrl.apps })}</p>
            {:else}
              <p>{tr("drives.guide.unknown")}</p>
            {/if}
          {/if}
        </div>
      {/if}
      {#if ctrl.copy && !ctrl.loadProblem}
        <DriveCopyStatus
          copy={ctrl.copy}
          photos={ctrl.report.photos ?? []}
          copying={ctrl.copying}
          busy={ctrl.busy || !!ctrl.pending}
          recoveryKey={ctrl.recoveryKey}
          backupDriveListed={ctrl.backupDriveListed}
          onStartRecovery={ctrl.openRecoverySetup}
          onCopyNow={() => void ctrl.change({ action: "copy_now" })}
          onStopBackup={() =>
            void ctrl.change({ action: "stop", purpose: "backup" })}
        />
      {/if}

      {#if !ctrl.outcomeDrive}{@render outcome()}{/if}

      {#if ctrl.drives.length === 0}
        <p class="mt-4 border-t border-border pt-4 text-sm">
          {tr("drives.none")}
        </p>
      {:else}
        {#snippet rows(items: typeof ordered)}
          <ul class="mt-4 divide-y divide-border border-t border-border">
            {#each items as drive (drive.id)}
              <ServerDriveRow
                {drive}
                drives={ctrl.drives}
                media={stale ? null : ctrl.media}
                {stackId}
                hasApps={ctrl.hasApps}
                apps={ctrl.apps}
                busy={ctrl.busy ||
                  stale ||
                  (!!ctrl.pending && ctrl.pending.id !== drive.id)}
                asking={ctrl.pending?.id === drive.id ? ctrl.pending : null}
                showOutcome={ctrl.outcomeDrive === drive.id}
                {outcome}
                onStartStop={ctrl.startStopPending}
                onChoose={ctrl.choose}
                onOpenDrive={(target) =>
                  void ctrl.change(
                    { action: "use", drive_id: target.id, purpose: "media" },
                    false,
                    true,
                  )}
                onRetryStopMedia={(target) => {
                  ctrl.clearActionError();
                  void ctrl.stopMedia(target);
                }}
                onRetrySwitchApps={(target) => {
                  ctrl.clearActionError();
                  void ctrl.runSwitch(
                    target.id,
                    target.media_folder ?? "",
                    true,
                  );
                }}
                onStartAppsPending={ctrl.startAppsPending}
                onConfirmPending={ctrl.confirmPending}
                onCancelPending={ctrl.cancelPending}
              />
            {/each}
          </ul>
        {/snippet}
        {#if recommended}
          {@render rows([recommended])}
          {#if ordered.length > 1}
            <details
              class="mt-2 text-sm"
              open={ordered
                .slice(1)
                .some(
                  (item) =>
                    item.state === "unplugged" || item.state === "closed",
                )}
            >
              <summary
                class="cursor-pointer py-2 font-medium focus-visible:ring-2"
                >{tr("drives.guide.others")}</summary
              >
              {@render rows(ordered.slice(1))}
            </details>
          {/if}
        {:else}
          {@render rows(ordered)}
        {/if}
      {/if}
      {#if stackId && !ctrl.pending}
        <CardImport {stackId} {serverId} />
      {/if}
      {#if ctrl.drives.length}
        <details class="mt-3 text-sm">
          <summary class="cursor-pointer py-2 focus-visible:ring-2"
            >{tr("wizard.error.technicalDetails")}</summary
          >
          {#each ordered as drive (drive.id)}
            <p class="break-all">
              <bdi>{driveName(drive.name)}</bdi> · <bdi>{drive.id}</bdi>
              {#if drive.media_folder}
                · <bdi>{drive.media_folder}</bdi>{/if}
            </p>
          {/each}
        </details>
      {/if}
    {/if}
  </section>
{/if}

{#if ctrl.settingUpRecovery && stackId}
  <OwnerRecoveryDialog
    deploymentId={stackId}
    origin={ctrl.identityOrigin}
    action="setup"
    onClose={ctrl.closeRecoverySetup}
    onConfirmed={ctrl.recoveryConfirmed}
  />
{/if}
