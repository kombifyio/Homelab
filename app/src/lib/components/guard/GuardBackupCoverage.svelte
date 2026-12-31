<script lang="ts">
  /**
   * What a restore of this server brings back, per kind of data, and what is
   * left when the server is gone. What is not in the backup is said first and
   * in words. A server that does not report it yet gets no claim at all.
   */
  import { getCurrentHomelabIdentity } from "#lib/api/homelabIdentity.js";
  import type { RecoveryReceipts } from "#lib/api/stacks.js";
  import Button from "#lib/components/ui/Button.svelte";
  import OwnerRecoveryDialog from "#lib/components/wizard/owner/OwnerRecoveryDialog.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    CircleCheck,
    CircleDashed,
    Minus,
    TriangleAlert,
  } from "@lucide/svelte";
  import {
    hostLoss,
    keyWords,
    kindList,
    kindRow,
    momentLabel,
    uncovered,
    type CoverageTone,
  } from "./guard-backup-coverage.js";

  interface Props {
    /** Null: this server's release does not report it. */
    receipts: RecoveryReceipts | null;
    now: number;
    stackId?: string;
    serverId?: string;
    /** The key was set up: read the server again. */
    onChanged: () => void;
  }

  let { receipts, now, stackId, serverId, onChanged }: Props = $props();

  const verifyCommand = "stackkit backup recovery-key verify --owner-approve";

  const gaps = $derived(receipts ? uncovered(receipts) : null);
  const loss = $derived(receipts ? hostLoss(receipts, now) : null);
  const keyMissing = $derived(receipts?.key.state === "not-configured");

  let origin = $state<string | undefined>(undefined);
  let settingUp = $state(false);
  let asking = $state(false);
  let refused = $state(false);

  /** Only the server that holds the recovery makes the key. */
  async function setUpKey() {
    if (!stackId || asking) return;
    asking = true;
    refused = false;
    try {
      const { owner } = await getCurrentHomelabIdentity(stackId);
      origin = owner.origin;
      settingUp =
        owner.recovery?.server_id === serverId &&
        owner.recovery?.action === "setup";
      refused = !settingUp;
    } catch {
      refused = true;
    } finally {
      asking = false;
    }
  }

  const ICON = {
    ok: CircleCheck,
    attention: TriangleAlert,
    unknown: CircleDashed,
    none: Minus,
  } satisfies Record<CoverageTone, unknown>;
  const COLOR: Record<CoverageTone, string> = {
    ok: "text-success",
    attention: "text-warning",
    unknown: "text-muted-foreground",
    none: "text-muted-foreground",
  };
</script>

<div class="mt-4" data-testid="guard-backup-coverage">
  {#if !receipts || !loss || !gaps}
    <p class="text-sm" role="status">{tr("guard.backup.coverage.older")}</p>
  {:else}
    {#if gaps.missing.length > 0}
      <div
        class="rounded-md border border-warning/40 bg-warning/10 p-3 text-sm text-foreground"
        role="status"
        data-testid="guard-backup-uncovered"
      >
        <p class="font-semibold">
          {tr("guard.backup.coverage.missing", {
            kinds: kindList(gaps.missing),
          })}
        </p>
        <p class="mt-1">{tr("guard.backup.coverage.missingHint")}</p>
      </div>
    {/if}
    {#if gaps.unknown.length > 0}
      <p class="mt-2 text-sm">
        {tr("guard.backup.coverage.missingUnknown", {
          kinds: kindList(gaps.unknown),
        })}
      </p>
    {/if}

    <h4 class="mt-4 text-sm font-semibold text-foreground">
      {tr("guard.backup.loss.title")}
    </h4>
    <div data-testid="guard-backup-host-loss" data-ready={loss.ready}>
      <p class="mt-1 flex items-start gap-2 text-sm font-medium">
        {#if loss.ready}
          <CircleCheck
            class="mt-0.5 h-4 w-4 shrink-0 text-success"
            aria-hidden="true"
          />
        {:else}
          <TriangleAlert
            class="mt-0.5 h-4 w-4 shrink-0 text-warning"
            aria-hidden="true"
          />
        {/if}
        <span>{loss.title}</span>
      </p>
      {#if loss.text}
        <p class="mt-1 text-sm text-muted-foreground">{loss.text}</p>
      {/if}
    </div>

    <h4 class="mt-4 text-sm font-semibold text-foreground">
      {tr("guard.backup.key.title")}
    </h4>
    <p class="mt-1 text-sm">{keyWords(receipts, now)}</p>
    {#if keyMissing}
      {#if stackId}
        <Button
          class="mt-2"
          size="sm"
          variant="outline"
          disabled={asking}
          onclick={setUpKey}
          testId="guard-backup-key-setup"
          >{tr("wizard.identity.recoverySetup")}</Button
        >
      {/if}
      {#if refused}
        <p class="mt-2 text-sm text-warning" role="alert">
          {tr("guard.backup.key.elsewhere")}
        </p>
      {/if}
    {:else if receipts.key.state !== "verified" && receipts.key.state !== "unknown"}
      <ol
        class="mt-2 list-decimal space-y-1 ps-5 text-sm"
        data-testid="guard-backup-key-steps"
      >
        <li>{tr("guard.backup.key.stepSave")}</li>
        <li>
          {tr("guard.backup.key.stepCheck")}
          <code
            class="mt-1 block break-words rounded bg-muted px-2 py-1 text-xs"
            dir="ltr">{verifyCommand}</code
          >
        </li>
        <li>{tr("guard.backup.key.stepRead")}</li>
      </ol>
    {/if}

    <h4 class="mt-4 text-sm font-semibold text-foreground">
      {tr("guard.backup.coverage.title")}
    </h4>
    <ul class="mt-1 divide-y divide-border">
      {#each receipts.kinds as entry (entry.kind)}
        {@const row = kindRow(entry, now)}
        {@const Icon = ICON[row.tone]}
        <li
          class="py-2 text-sm"
          data-testid="guard-backup-kind"
          data-kind={row.kind}
          data-tone={row.tone}
        >
          <div
            class="flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1"
          >
            <span class="font-medium">{row.label}</span>
            <span class="inline-flex items-center gap-1.5 {COLOR[row.tone]}">
              <Icon class="h-4 w-4 shrink-0" aria-hidden="true" />
              <span>{row.state}</span>
            </span>
          </div>
          {#if row.facts.length > 0}
            <ul class="mt-1 space-y-0.5 text-xs text-muted-foreground">
              {#each row.facts as fact, index (index)}
                <li class="break-words">{fact}</li>
              {/each}
            </ul>
          {/if}
        </li>
      {/each}
    </ul>
    {#if receipts.mixedMoments}
      <p class="mt-2 text-xs text-muted-foreground">
        {tr("guard.backup.coverage.mixed")}
      </p>
    {/if}
    {#if receipts.incomplete}
      <p class="mt-2 text-xs text-warning">
        {tr("guard.backup.coverage.incomplete")}
      </p>
    {/if}
    <p class="mt-2 text-xs text-muted-foreground">
      {tr("guard.backup.coverage.readAt", {
        when: momentLabel(receipts.observedAt, now),
      })}
    </p>
  {/if}
</div>

{#if settingUp && stackId}
  <OwnerRecoveryDialog
    deploymentId={stackId}
    {origin}
    action="setup"
    onClose={() => (settingUp = false)}
    onConfirmed={() => {
      settingUp = false;
      onChanged();
    }}
  />
{/if}
