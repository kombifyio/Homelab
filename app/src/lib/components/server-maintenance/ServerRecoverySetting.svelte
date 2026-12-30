<script lang="ts">
  import { untrack } from "svelte";
  import {
    SettingsRow,
    type SettingsRowFact,
  } from "@kombiverselabs/ui/settings";
  import Button from "#lib/components/ui/Button.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { formatDateTime, tr } from "#lib/i18n.svelte.js";
  import {
    drillLabel,
    drillReason,
    undoReason,
  } from "./server-recovery-state.js";
  import { ServerRecovery } from "./server-recovery.svelte.js";

  interface Props {
    serverId: string;
    onChanged?: () => void;
  }

  let { serverId, onChanged }: Props = $props();
  const recovery = $derived(new ServerRecovery(serverId, () => onChanged?.()));
  $effect(() => {
    const selected = recovery;
    return untrack(() => selected.start());
  });

  const lastChange = $derived(recovery.change);
  const restoreDrill = $derived(recovery.drill);
  const changeRead = $derived(recovery.changes.state);
  const drillRead = $derived(recovery.drills.state);
  const lastChangeDescription = $derived.by(() => {
    if (changeRead === "paused")
      return tr("ui.serverRecovery.lastChangeLoadFailed");
    if (changeRead === "loading" || recovery.undoJob || recovery.undoStarting)
      return tr("ui.serverRecovery.lastChangeHelp");
    if (recovery.changing || changeRead === "delayed") return undefined;
    if (!lastChange?.change) {
      return lastChange?.undo.reason_code === "change_undo_unavailable"
        ? undoReason(lastChange.undo.reason_code)
        : tr("ui.serverRecovery.lastChangeNone");
    }
    return lastChange.undo.available
      ? tr("ui.serverRecovery.lastChangeHelp")
      : undoReason(lastChange.undo.reason_code);
  });

  const lastChangeFacts = $derived.by<SettingsRowFact[]>(() => {
    const change = lastChange?.change;
    if (!change) return [];
    const items: SettingsRowFact[] = [];
    const timestamp = change.applied_at ?? change.recorded_at;
    if (timestamp) {
      items.push({
        label: tr("ui.serverRecovery.lastChangeAppliedFact"),
        value: formatDateTime(timestamp),
      });
    }
    if (change.stackkits_version) {
      items.push({
        label: tr("ui.serverRecovery.lastChangeVersionFact"),
        value: change.stackkits_version,
        mono: true,
      });
    }
    items.push({
      label: tr("ui.serverRecovery.lastChangeIdFact"),
      value: change.change_id,
      mono: true,
    });
    return items;
  });

  const restoreDrillDescription = $derived.by(() => {
    if (drillRead === "paused")
      return tr("ui.serverRecovery.restoreDrillLoadFailed");
    if (
      drillRead === "loading" ||
      recovery.drillJob ||
      recovery.drillStarting ||
      recovery.testing
    )
      return tr("ui.serverRecovery.restoreDrillHelp");
    if (!restoreDrill) return tr("ui.serverRecovery.restoreDrillEmpty");
    return restoreDrill.run.available
      ? tr("ui.serverRecovery.restoreDrillHelp")
      : drillReason(restoreDrill.run.reason_code);
  });

  const restoreDrillFacts = $derived.by<SettingsRowFact[]>(() => {
    if (!restoreDrill) return [];
    const items: SettingsRowFact[] = [
      {
        label: tr("ui.serverRecovery.restoreDrillProvenFact"),
        value: restoreDrill.proven_at
          ? formatDateTime(restoreDrill.proven_at)
          : tr("ui.serverRecovery.restoreDrillNeverProven"),
      },
    ];
    if (restoreDrill.newest_backup_at)
      items.push({
        label: tr("ui.serverRecovery.restoreDrillBackupFact"),
        value: formatDateTime(restoreDrill.newest_backup_at),
      });
    const last = recovery.drillJob ?? restoreDrill.last;
    const label = last && drillLabel(last.status);
    if (label)
      items.push({
        label: tr("ui.serverRecovery.restoreDrillLastFact"),
        value: last?.ended_at
          ? label + " · " + formatDateTime(last.ended_at)
          : label,
      });
    if (restoreDrill.next_at)
      items.push({
        label: tr("ui.serverRecovery.restoreDrillNextFact"),
        value: formatDateTime(restoreDrill.next_at),
      });
    return items;
  });
</script>

<SettingsRow
  label={tr("ui.serverRecovery.lastChangeLabel")}
  description={lastChangeDescription}
  facts={lastChangeFacts.length ? lastChangeFacts : undefined}
  align="start"
  narrow="below"
>
  {#if changeRead === "loading"}
    <span class="text-sm text-muted-foreground" role="status"
      >{tr("common.loading")}</span
    >
  {:else if changeRead === "paused"}
    <Button
      variant="secondary"
      testId="server-last-change-recheck"
      onclick={() => void recovery.changes.refresh()}
      >{tr("ui.serverRecovery.checkStatus")}</Button
    >
    {#if recovery.undoJob}
      <p
        class="basis-full text-sm text-muted-foreground"
        role="status"
        data-testid="server-last-change-undo-started"
      >
        {tr("ui.serverRecovery.statusUnknown")}
      </p>
    {/if}
  {:else if recovery.undoJob}
    <div data-testid="server-last-change-undo-started">
      <LoadingNote
        label={changeRead === "delayed"
          ? tr("ui.serverRecovery.undoReadbackDelayed")
          : tr("ui.serverRecovery.undoRunning")}
        testid="server-last-change-undo-running"
      />
    </div>
  {:else if recovery.undoStarting}
    <LoadingNote
      label={tr("ui.serverRecovery.undoStarting")}
      testid="server-last-change-undo-running"
    />
  {:else if recovery.changing}
    <LoadingNote
      label={tr("ui.serverRecovery.changeBusy")}
      testid="server-last-change-busy"
    />
  {:else if lastChange?.change}
    <Button
      variant="secondary"
      testId="server-last-change-undo-button"
      disabled={!recovery.canUndo}
      onclick={() => void recovery.undo()}
    >
      {tr("ui.serverRecovery.undoButton")}
    </Button>
  {:else if changeRead !== "delayed"}
    <span
      class="text-sm text-muted-foreground"
      data-testid="server-last-change-empty"
      >{tr("ui.serverRecovery.lastChangeNoneShort")}</span
    >
  {/if}
  {#if !recovery.undoJob && changeRead === "delayed"}
    <p
      class="basis-full text-sm text-muted-foreground"
      role="status"
      data-testid="server-last-change-readback-delayed"
    >
      {tr("ui.serverRecovery.statusReadbackDelayed")}
    </p>
  {/if}
  {#if recovery.undoMessage}
    <p
      class="basis-full text-sm"
      class:text-destructive={recovery.undoMessage.error}
      role={recovery.undoMessage.error ? "alert" : "status"}
      data-testid={recovery.undoMessage.error
        ? "server-last-change-error"
        : "server-last-change-outcome"}
    >
      {recovery.undoMessage.text}
    </p>
  {/if}
</SettingsRow>

<SettingsRow
  label={tr("ui.serverRecovery.restoreDrillLabel")}
  description={restoreDrillDescription}
  facts={restoreDrillFacts.length ? restoreDrillFacts : undefined}
  align="start"
  narrow="below"
>
  {#if drillRead === "loading"}
    <span class="text-sm text-muted-foreground" role="status"
      >{tr("common.loading")}</span
    >
  {:else if drillRead === "paused"}
    <Button
      variant="secondary"
      testId="server-restore-drill-recheck"
      onclick={() => void recovery.drills.refresh()}
      >{tr("ui.serverRecovery.checkStatus")}</Button
    >
    {#if recovery.drillJob}
      <p
        class="basis-full text-sm text-muted-foreground"
        role="status"
        data-testid="server-restore-drill-started"
      >
        {tr("ui.serverRecovery.statusUnknown")}
      </p>
    {/if}
  {:else if recovery.drillJob}
    <div data-testid="server-restore-drill-started">
      <LoadingNote
        label={drillRead === "delayed"
          ? tr("ui.serverRecovery.restoreDrillReadbackDelayed")
          : tr("ui.serverRecovery.restoreDrillAccepted")}
        testid="server-restore-drill-running"
      />
    </div>
  {:else if recovery.drillStarting || recovery.testing}
    <LoadingNote
      label={tr("ui.serverRecovery.restoreDrillRunning")}
      testid="server-restore-drill-running"
    />
  {:else if restoreDrill}
    <Button
      variant="secondary"
      testId="server-restore-drill-run-button"
      disabled={!recovery.canTest}
      onclick={() => void recovery.testBackup()}
    >
      {tr("ui.serverRecovery.restoreDrillRunButton")}
    </Button>
  {:else}
    <span
      class="text-sm text-muted-foreground"
      data-testid="server-restore-drill-empty"
      >{tr("ui.serverRecovery.restoreDrillEmptyShort")}</span
    >
  {/if}
  {#if !recovery.drillJob && drillRead === "delayed"}
    <p
      class="basis-full text-sm text-muted-foreground"
      role="status"
      data-testid="server-restore-drill-readback-delayed"
    >
      {tr("ui.serverRecovery.statusReadbackDelayed")}
    </p>
  {/if}
  {#if recovery.drillMessage}
    <p
      class="basis-full text-sm"
      class:text-destructive={recovery.drillMessage.error}
      role={recovery.drillMessage.error ? "alert" : "status"}
      data-testid={recovery.drillMessage.error
        ? "server-restore-drill-error"
        : "server-restore-drill-outcome"}
    >
      {recovery.drillMessage.text}
    </p>
  {/if}
</SettingsRow>
