<script lang="ts">
  import type { CanonicalServer } from "#lib/api/registry.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import GuardBackupCoverage from "./GuardBackupCoverage.svelte";
  import GuardBackupTargets from "./GuardBackupTargets.svelte";
  import { createGuardBackupController } from "./guard-backup-controller.svelte.js";
  import { testedPoints } from "./guard-backup-coverage.js";
  import { formatTime } from "./guard-panel-format.js";

  interface Props {
    server: CanonicalServer | null;
    serverName: string;
    /** The panel's clock: an age or a passed deadline shows without a reread. */
    now: number;
    stackId?: string;
    agentId?: string;
    onChanged?: () => void | Promise<void>;
  }

  let { server, serverName, now, stackId, agentId, onChanged }: Props =
    $props();

  const backup = createGuardBackupController({
    getServer: () => server,
    getStackId: () => stackId,
    getAgentId: () => agentId,
    onChanged: () => onChanged?.(),
  });

  const remoteCopyCap = $derived(backup.remoteCopyCap);
  const hasRemoteCopyCapInfo = $derived(
    remoteCopyCap.storedBytes !== undefined ||
      remoteCopyCap.maxBytes !== undefined ||
      remoteCopyCap.denialReason !== undefined,
  );
  const tested = $derived(testedPoints(backup.receipts));
</script>

{#if backup.available || hasRemoteCopyCapInfo}
  <section
    class="mt-5 rounded-lg border border-border p-3"
    aria-labelledby="guard-backup-title"
    data-testid="guard-backup-history"
  >
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h3 id="guard-backup-title" class="text-sm font-semibold text-foreground">
        {tr("guard.backup.title")}
      </h3>
      {#if backup.available}
        <Button
          variant="outline"
          size="sm"
          disabled={backup.busy || backup.unresolved}
          onclick={backup.loadRecoveryPoints}
        >
          {tr(
            backup.phase === "loading"
              ? "guard.backup.loading"
              : "guard.backup.load",
          )}
        </Button>
      {/if}
    </div>
    {#if backup.available}
      <p class="mt-2 text-xs text-muted-foreground">
        {tr("guard.backup.recorded")}
      </p>
    {/if}
    {#if backup.offsiteCopy}
      <p class="mt-2 text-sm text-muted-foreground" role="status">
        {#if backup.offsiteCopy.state === "succeeded" && backup.offsiteCopy.time}
          {tr("guard.backup.offsiteDone", {
            when: formatTime(backup.offsiteCopy.time),
          })}
        {:else if backup.offsiteCopy.state === "running"}
          {tr("guard.backup.offsiteRunning")}
        {:else if backup.offsiteCopy.state === "failed"}
          {tr("guard.backup.offsiteFailed")}
        {:else if backup.offsiteCopy.state === "paused" || backup.offsiteCopy.state === "unverified"}
          {tr("guard.backup.offsitePaused")}
        {:else}
          {tr("guard.backup.offsiteNone")}
        {/if}
      </p>
    {/if}
    {#if backup.statusRead}
      <GuardBackupCoverage
        receipts={backup.receipts}
        {now}
        {stackId}
        serverId={server?.id}
        onChanged={() => void backup.loadRecoveryPoints()}
      />
    {/if}
    <GuardBackupTargets cap={remoteCopyCap} copy={backup.remoteCopy} {now} />
    {#if backup.error}
      <p class="mt-2 text-sm text-destructive" role="alert">
        {backup.error}
      </p>
    {/if}
    {#if backup.phase !== "idle" && backup.phase !== "loading" && backup.recoveryPoints.length === 0 && !backup.error}
      <p class="mt-3 text-sm text-muted-foreground" role="status">
        {tr("guard.backup.empty")}
      </p>
    {/if}
    {#if backup.recoveryPoints.length > 0}
      <label for="guard-backup-point" class="mt-3 block text-sm font-medium"
        >{tr("guard.backup.choose")}</label
      >
      <select
        id="guard-backup-point"
        bind:value={backup.selectedAnchor}
        disabled={backup.busy || backup.unresolved}
        onchange={backup.resetRestoreSelection}
        class="mt-1 w-full rounded-md border border-input bg-background p-2 text-sm"
      >
        <option value="">{tr("guard.backup.placeholder")}</option>
        {#each backup.recoveryPoints as point (point.evidenceId)}
          <option value={point.evidenceId}
            >{formatTime(point.recordedAt)} · {tr(
              point.currentPlan
                ? "guard.backup.currentPlan"
                : "guard.backup.historicalPlan",
            )}{point.state === "clock-skew"
              ? ` · ${tr("guard.backup.clockSkew")}`
              : ""}{tested.has(point.evidenceId)
              ? ` · ${tr("guard.backup.pointTested")}`
              : ""}</option
          >
        {/each}
      </select>
      {#if backup.restoreAvailable}
        {#if backup.confirmingRestore && backup.selectedPoint}
          <p class="mt-3 text-sm">
            {tr("guard.backup.confirm", {
              when: formatTime(backup.selectedPoint.recordedAt),
            })}
          </p>
          <div class="mt-2 flex flex-wrap gap-2">
            <Button
              size="sm"
              disabled={backup.busy}
              onclick={backup.stageSelectedRestore}
              >{tr("guard.backup.confirmAction")}</Button
            >
            <Button
              variant="outline"
              size="sm"
              onclick={() => (backup.confirmingRestore = false)}
              >{tr("guard.cancel")}</Button
            >
          </div>
        {:else}
          <Button
            class="mt-3"
            variant="outline"
            size="sm"
            disabled={!backup.selectedPoint || backup.busy}
            onclick={() => (backup.confirmingRestore = true)}
            >{tr("guard.backup.stage")}</Button
          >
        {/if}
      {/if}
    {/if}
    {#if backup.phase === "restoring"}
      <p class="mt-3 text-sm" role="status">{tr("guard.backup.running")}</p>
    {:else if backup.phase === "staged"}
      <p class="mt-3 text-sm" role="status">{tr("guard.backup.staged")}</p>
    {:else if backup.phase === "unverified"}
      <p class="mt-3 text-sm text-warning" role="status">
        {tr("guard.backup.unverified")}
      </p>
    {/if}
    {#if backup.stagedRestore && backup.phase === "staged" && !backup.historicalRestore}
      {#if backup.activationAvailable}
        {#if backup.confirmingActivation === "activate"}
          <p class="mt-3 text-sm">
            {tr("guard.backup.activateConfirm", { name: serverName })}
          </p>
          <div class="mt-2 flex gap-2">
            <Button size="sm" onclick={() => backup.submitActivationRequest()}
              >{tr("guard.backup.activateAction")}</Button
            >
            <Button
              size="sm"
              variant="outline"
              onclick={() => (backup.confirmingActivation = null)}
              >{tr("guard.cancel")}</Button
            >
          </div>
        {:else}
          <Button
            class="mt-3"
            size="sm"
            onclick={() => (backup.confirmingActivation = "activate")}
            >{tr("guard.backup.activate")}</Button
          >
        {/if}
      {:else}
        <p class="mt-3 text-sm text-muted-foreground">
          {tr("guard.backup.activationUnavailable")}
        </p>
      {/if}
    {/if}
    {#if backup.historicalRestore}
      <p class="mt-3 text-sm text-warning" role="status">
        {tr("guard.backup.historicalOperation")}
      </p>
    {/if}
    {#if backup.phase === "activating"}
      <p class="mt-3 text-sm" role="status">
        {tr("guard.backup.activating")}
      </p>
    {:else if backup.phase === "activated" || backup.phase === "recovered"}
      {#if !backup.historicalRestore}
        <p class="mt-3 text-sm" role="status">
          {tr(
            backup.phase === "activated"
              ? "guard.backup.activated"
              : "guard.backup.recovered",
          )}
        </p>
        {#if backup.restoreVerifiedAt && !backup.historicalRestore}<p
            class="mt-1 text-xs text-muted-foreground"
          >
            {tr("guard.backup.accessVerified", {
              when: formatTime(backup.restoreVerifiedAt),
            })}
          </p>{/if}
      {/if}
    {:else if backup.phase === "recovery-required"}
      <p class="mt-3 text-sm text-warning" role="status">
        {tr("guard.backup.recoveryRequired")}
      </p>
      <div class="mt-2 flex flex-wrap gap-2">
        {#if backup.jobId && backup.stagedRestore}
          <Button
            size="sm"
            variant="outline"
            onclick={backup.observeOriginalRestore}
            >{tr("guard.backup.checkOriginal")}</Button
          >
        {:else if backup.pendingActivation}
          <Button
            size="sm"
            variant="outline"
            onclick={() => backup.submitActivationRequest(true)}
            >{tr("guard.backup.resumeRequest")}</Button
          >
        {/if}
        {#if backup.stagedRestore && backup.restoreAdmission && backup.recoveryAvailable && !backup.historicalRestore}
          {#if backup.confirmingActivation === "recover"}
            <p class="w-full text-sm">{tr("guard.backup.recoverConfirm")}</p>
            <Button size="sm" onclick={backup.recoverOriginalRestore}
              >{tr("guard.backup.recoverAction")}</Button
            >
            <Button
              size="sm"
              variant="outline"
              onclick={() => (backup.confirmingActivation = null)}
              >{tr("guard.cancel")}</Button
            >
          {:else}
            <Button
              size="sm"
              variant="outline"
              onclick={() => (backup.confirmingActivation = "recover")}
              >{tr("guard.backup.recover")}</Button
            >
          {/if}
        {/if}
      </div>
    {/if}
    {#if backup.busy && backup.jobId}
      <p class="mt-1 text-xs text-muted-foreground">
        {tr("guard.backup.job", { id: backup.jobId })}
      </p>
    {/if}
  </section>
{/if}
