<script lang="ts">
  import type {
    CanonicalService,
    ServiceApplication,
  } from "#lib/api/services.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { componentGrants } from "#lib/services/application-card.js";
  import {
    isActionActive,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { Loader2, RefreshCw } from "@lucide/svelte";
  import { when } from "./detail-helpers.js";

  interface Props {
    application: ServiceApplication;
    logComponent?: CanonicalService;
    logState?: ServiceActionTracker["logs"][string];
    logJob?: ServiceActionTracker["jobs"][string];
    onSelectLogComponent: (id: string) => void;
    onFetchLogs: (component: CanonicalService) => void;
    onLoadMoreLogs: (component: CanonicalService) => void;
  }

  let {
    application,
    logComponent,
    logState,
    logJob,
    onSelectLogComponent,
    onFetchLogs,
    onLoadMoreLogs,
  }: Props = $props();
</script>

<div class="space-y-4" data-testid="application-panel-logs">
  {#if !logComponent}
    <EmptyState title={tr("ui.serviceDetail.components.empty")} />
  {:else}
    <div class="flex flex-wrap items-center gap-2">
      <SegmentedControl
        class="flex-wrap"
        items={application.components.map((component) => ({
          value: component.id,
          label: component.name || component.service_key,
        }))}
        value={logComponent.id}
        label={tr("ui.serviceDetail.logs.component")}
        onchange={onSelectLogComponent}
      />
      <div class="ml-auto flex items-center gap-2">
        {#if logState?.loading || (logJob?.action === "logs" && isActionActive(logJob))}
          <Loader2 class="h-3.5 w-3.5 animate-spin text-muted-foreground" />
        {/if}
        <Button
          variant="secondary"
          size="sm"
          disabled={logState?.loading || !componentGrants(logComponent, "logs") ||
            isActionActive(logJob)}
          onclick={() => onFetchLogs(logComponent)}
        >
          <RefreshCw class="h-3.5 w-3.5" />
          {logState
            ? tr("ui.services.refreshLogs")
            : tr("ui.services.fetchLogs")}
        </Button>
      </div>
    </div>

    {#if !componentGrants(logComponent, "logs")}
      <p class="text-sm text-muted-foreground">
        {tr("ui.serviceDetail.logs.notGranted")}
      </p>
    {/if}
    {#if logState?.error}
      <ErrorCallout message={logState.error} />
    {/if}
    {#if logState && logState.entries.length > 0}
      <ol
        class="max-h-[32rem] space-y-1 overflow-auto rounded-lg border border-border bg-background/60 p-2 font-mono text-[11px]"
        data-testid="application-log-entries"
      >
        {#each logState.entries as entry, index (index)}
          <li class="rounded p-1.5 odd:bg-muted/20">
            <time class="text-muted-foreground" datetime={entry.timestamp}
              >{when(entry.timestamp)}</time
            >
            <pre
              class="whitespace-pre-wrap break-words text-foreground">{entry.message}</pre>
          </li>
        {/each}
      </ol>
      {#if logState.nextCursor}
        <Button
          variant="secondary"
          size="sm"
          disabled={logState?.loading || isActionActive(logJob)}
          onclick={() => onLoadMoreLogs(logComponent)}
          >{tr("ui.services.loadOlderLogs")}</Button
        >
      {/if}
    {:else if logState && !logState.loading && !logState.error}
      <p class="text-sm text-muted-foreground">
        {tr("ui.services.theLastLogPageWas")}
      </p>
    {/if}
  {/if}
</div>
