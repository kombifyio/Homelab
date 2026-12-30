<script lang="ts">
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { stateLabel, tr } from "#lib/i18n.svelte.js";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { Activity, RefreshCw } from "@lucide/svelte";
  import {
    stateTone,
    when,
    type ActivityRow,
    type RecordedActivity,
  } from "./detail-helpers.js";

  interface Props {
    recorded: RecordedActivity;
    activityRows: ActivityRow[];
    onRefresh: () => void;
  }

  let { recorded, activityRows, onRefresh }: Props = $props();
</script>

<div class="space-y-4" data-testid="application-panel-activity">
  <div class="flex items-center justify-between gap-3">
    <p class="text-xs text-muted-foreground">
      {tr("ui.serviceDetail.activity.hint")}
    </p>
    <Button
      variant="secondary"
      size="sm"
      disabled={recorded.loading}
      onclick={onRefresh}
    >
      <RefreshCw class="h-3.5 w-3.5" />
      {tr("ui.serviceDetail.activity.refresh")}
    </Button>
  </div>
  {#if recorded.error}
    <ErrorCallout message={recorded.error} />
  {/if}
  {#if recorded.loading && activityRows.length === 0}
    <LoadingNote label={tr("common.loading")} />
  {:else if activityRows.length === 0}
    <EmptyState
      size="inline"
      title={tr("ui.services.noGovernedActionHasRun")}
    />
  {:else}
    <ol class="space-y-2" data-testid="application-activity-list">
      {#each activityRows as row (row.id)}
        <li
          class="flex flex-wrap items-start gap-3 rounded-lg border border-border bg-card/60 p-3"
        >
          <Activity class="mt-0.5 h-4 w-4 shrink-0 text-primary" />
          <div class="min-w-0 flex-1">
            <p class="text-sm font-medium">{row.title}</p>
            <p class="text-xs text-muted-foreground">
              {when(row.time)}
              {#if row.session}
                · {tr("ui.serviceDetail.activity.thisSession")}
              {/if}
            </p>
            {#if row.detail}
              <p class="mt-1 break-words text-xs text-muted-foreground">
                {row.detail}
              </p>
            {/if}
          </div>
          <span
            class="rounded-full border px-2 py-0.5 text-xs {stateTone(
              row.state,
            )}">{stateLabel(row.state)}</span
          >
        </li>
      {/each}
    </ol>
  {/if}
</div>
