<script lang="ts">
  import type { CanonicalServer } from "#lib/api/registry.js";
  import { formatRemoteCopyStorageBytes } from "#lib/api/stacks.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatNumber, tr } from "#lib/i18n.svelte.js";
  import { createGuardBackupController } from "./guard-backup-controller.svelte.js";
  import { formatTime } from "./guard-panel-format.js";

  interface Props {
    server: CanonicalServer | null;
    serverName: string;
    stackId?: string;
    agentId?: string;
    onChanged?: () => void | Promise<void>;
  }

  let { server, serverName, stackId, agentId, onChanged }: Props = $props();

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
  const remoteCopyUsagePercent = $derived.by(() => {
    if (
      remoteCopyCap.storedBytes === undefined ||
      remoteCopyCap.maxBytes === undefined ||
      remoteCopyCap.maxBytes <= 0
    ) {
      return null;
    }
    return Math.min(
      100,
      Math.round((remoteCopyCap.storedBytes / remoteCopyCap.maxBytes) * 100),
    );
  });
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
        {:else}
          {tr("guard.backup.offsiteNone")}
        {/if}
      </p>
    {/if}
    {#if remoteCopyCap.storedBytes !== undefined || remoteCopyCap.maxBytes !== undefined}
      <div
        class="mt-3 rounded-md border border-border bg-muted/30 p-3"
        data-testid="guard-remote-copy-storage"
      >
        <div
          class="flex flex-wrap items-baseline justify-between gap-2 text-xs"
        >
          <span class="font-medium text-foreground">
            {tr("guard.backup.offsiteStorageLabel")}
          </span>
          {#if remoteCopyCap.storedBytes !== undefined && remoteCopyCap.maxBytes !== undefined}
            <span class="font-medium text-foreground">
              {tr("guard.backup.offsiteUsageWithCap", {
                used: formatRemoteCopyStorageBytes(
                  remoteCopyCap.storedBytes,
                  formatNumber,
                ),
                limit: formatRemoteCopyStorageBytes(
                  remoteCopyCap.maxBytes,
                  formatNumber,
                ),
              })}
            </span>
          {:else if remoteCopyCap.storedBytes !== undefined}
            <span class="text-muted-foreground">
              {tr("guard.backup.offsiteUsageOnly", {
                used: formatRemoteCopyStorageBytes(
                  remoteCopyCap.storedBytes,
                  formatNumber,
                ),
              })}
            </span>
          {:else if remoteCopyCap.maxBytes !== undefined}
            <span class="text-muted-foreground">
              {tr("guard.backup.offsiteCapOnly", {
                limit: formatRemoteCopyStorageBytes(
                  remoteCopyCap.maxBytes,
                  formatNumber,
                ),
              })}
            </span>
          {/if}
        </div>
        {#if remoteCopyUsagePercent !== null}
          <div
            class="mt-2 h-2 w-full overflow-hidden rounded-full bg-muted"
            role="progressbar"
            aria-label={tr("guard.backup.offsiteStorageLabel")}
            aria-valuenow={remoteCopyUsagePercent}
            aria-valuemin={0}
            aria-valuemax={100}
          >
            <div
              class="h-full rounded-full transition-all {remoteCopyUsagePercent >=
              100
                ? 'bg-destructive'
                : remoteCopyUsagePercent >= 85
                  ? 'bg-warning'
                  : 'bg-primary'}"
              style:width={`${remoteCopyUsagePercent}%`}
            ></div>
          </div>
        {/if}
        {#if remoteCopyCap.measuredAt}
          <p class="mt-1.5 text-[11px] text-muted-foreground">
            {tr("guard.backup.offsiteMeasuredAt", {
              when: formatTime(remoteCopyCap.measuredAt),
            })}
          </p>
        {/if}
      </div>
    {/if}
    {#if remoteCopyCap.denialReason}
      {@const capReason = remoteCopyCap.denialReason}
      <div
        class="mt-3 rounded-md border p-3 text-xs {capReason ===
        'remote_copy_cap_exceeded'
          ? 'border-destructive/40 bg-destructive/10 text-foreground'
          : 'border-warning/40 bg-warning/10 text-foreground'}"
        role={capReason === "remote_copy_cap_exceeded" ? "alert" : "status"}
        data-testid="guard-remote-copy-denial"
        data-reason={capReason}
      >
        {#if capReason === "remote_copy_cap_exceeded"}
          <p class="font-semibold text-foreground">
            {tr("guard.backup.remoteCopyCapExceeded.title")}
          </p>
          <p class="mt-1 text-muted-foreground">
            {#if remoteCopyCap.maxBytes !== undefined}
              {tr("guard.backup.remoteCopyCapExceeded.bodyWithLimit", {
                limit: formatRemoteCopyStorageBytes(
                  remoteCopyCap.maxBytes,
                  formatNumber,
                ),
              })}
            {:else}
              {tr("guard.backup.remoteCopyCapExceeded.body")}
            {/if}
          </p>
          <ul class="mt-2 list-disc space-y-1 ps-5 text-muted-foreground">
            <li>
              {tr("guard.backup.remoteCopyCapExceeded.stepFreeSpace")}
            </li>
            <li>
              {tr("guard.backup.remoteCopyCapExceeded.stepUpgrade")}
            </li>
          </ul>
        {:else if capReason === "remote_copy_usage_unavailable"}
          <p class="font-semibold text-foreground">
            {tr("guard.backup.remoteCopyUsageUnavailable.title")}
          </p>
          <p class="mt-1 text-muted-foreground">
            {tr("guard.backup.remoteCopyUsageUnavailable.body")}
          </p>
          <p class="mt-1.5 text-muted-foreground">
            {tr("guard.backup.remoteCopyUsageUnavailable.stepWait")}
          </p>
        {:else}
          <p class="font-semibold text-foreground">
            {tr("guard.backup.remoteCopyCapUnavailable.title")}
          </p>
          <p class="mt-1 text-muted-foreground">
            {tr("guard.backup.remoteCopyCapUnavailable.body")}
          </p>
          <p class="mt-1.5 text-muted-foreground">
            {tr("guard.backup.remoteCopyCapUnavailable.stepWait")}
          </p>
        {/if}
        {#if remoteCopyCap.deniedAt}
          <p class="mt-1.5 text-[11px] text-muted-foreground">
            {tr("guard.backup.remoteCopyDeniedAt", {
              when: formatTime(remoteCopyCap.deniedAt),
            })}
          </p>
        {/if}
      </div>
    {/if}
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
