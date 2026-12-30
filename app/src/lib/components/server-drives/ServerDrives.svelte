<script lang="ts">
  import { HardDrive } from "@lucide/svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import OwnerRecoveryDialog from "#lib/components/wizard/owner/OwnerRecoveryDialog.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import DriveCopyStatus from "./DriveCopyStatus.svelte";
  import { createServerDrivesController } from "./server-drives-controller.svelte.js";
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
    <p class="mt-2 text-sm text-muted-foreground">{tr("drives.intro")}</p>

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
      {#if ctrl.copy && !ctrl.loadProblem}
        <DriveCopyStatus
          copy={ctrl.copy}
          photos={ctrl.report.photos ?? []}
          copying={ctrl.copying}
          busy={ctrl.busy}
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
        <ul class="mt-4 divide-y divide-border border-t border-border">
          {#each ctrl.drives as drive (drive.id)}
            <ServerDriveRow
              {drive}
              drives={ctrl.drives}
              media={ctrl.media}
              {stackId}
              hasApps={ctrl.hasApps}
              apps={ctrl.apps}
              busy={ctrl.busy}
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
                void ctrl.runSwitch(target.id, target.media_folder ?? "", true);
              }}
              onStartAppsPending={ctrl.startAppsPending}
              onConfirmPending={ctrl.confirmPending}
              onCancelPending={ctrl.cancelPending}
            />
          {/each}
        </ul>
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
