<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import { DAY_MS, type Timeline } from "#lib/dashboard/strata.js";
  import { formatClock } from "#lib/dashboard/time.js";
  import { computeLabelledEvents, EVENT_TONE } from "./strata-helpers.js";

  interface Props {
    timeline: Timeline | null;
    timelineFailed: boolean;
    now: number;
  }

  let { timeline, timelineFailed, now }: Props = $props();

  const labelledEvents = $derived(computeLabelledEvents(timeline, now));
</script>

<section
  class="flex shrink-0 flex-col gap-1"
  aria-label={tr("ui.dashboard.last24h")}
>
  <div
    class="flex justify-between font-mono text-[10px] tracking-[0.16em] text-muted-foreground uppercase"
  >
    <span class="flex min-w-0 items-baseline gap-3">
      <span>{tr("ui.dashboard.last24h")}</span>
      {#if timelineFailed}
        <span
          class="truncate tracking-normal text-warning normal-case"
          role="status">{tr("ui.dashboard.eventHistoryUnavailable")}</span
        >
      {:else if timeline && timeline.events.length === 0 && timeline.unavailable.length === 0}
        <span class="truncate tracking-normal normal-case"
          >{tr("ui.strataDashboard.nothingHappenedNoRolloutsRestores")}</span
        >
      {:else if timeline && timeline.unavailable.length > 0}
        <span class="truncate tracking-normal normal-case" role="status"
          >{tr("ui.strata.notShown", {
            items: timeline.unavailable.join(", "),
          })}</span
        >
      {/if}
    </span>
    <a
      href="/monitoring"
      class="shrink-0 tracking-normal text-primary normal-case"
      >{tr("ui.strataDashboard.monitoring")}</a
    >
  </div>
  <div class="relative h-9" data-testid="strata-timeline">
    <div class="absolute inset-x-0 top-5 h-px bg-border"></div>
    <div class="strata-ticks absolute inset-x-0 top-4 h-[9px]"></div>
    {#if timeline}
      {#each timeline.events.slice(-12) as event (event.id)}
        {@const pct = Math.max(
          0,
          Math.min(100, ((event.at - (now - DAY_MS)) / DAY_MS) * 100),
        )}
        <!-- Late events hang their label to the left so it stays on the line. -->
        <span
          class="absolute top-3 flex flex-col gap-1.5 {pct > 70
            ? 'items-end'
            : 'items-start'}"
          style={pct > 70
            ? `right:${(100 - pct).toFixed(1)}%`
            : `left:${pct.toFixed(1)}%`}
          title={`${event.label} · ${formatClock(event.at)}`}
        >
          <span
            class="box-border h-3.5 w-3.5 rounded-full border-2 bg-background"
            style={`border-color:${EVENT_TONE[event.tone]}`}
          ></span>
          {#if labelledEvents.has(event.id)}
            <span
              class="hidden max-w-40 truncate text-[11px] text-muted-foreground md:inline"
              >{event.label} · {formatClock(event.at)}</span
            >
          {/if}
        </span>
      {/each}
    {/if}
  </div>
  {#if timeline && timeline.events.length > 0}
    <ol class="flex flex-col gap-1 text-xs text-muted-foreground md:hidden">
      {#each timeline.events.slice(-3) as event (event.id)}
        <li>
          <span style={`color:${EVENT_TONE[event.tone]}`}>●</span>
          {formatClock(event.at)} · {event.label}
        </li>
      {/each}
    </ol>
  {/if}
</section>

<style>
  .strata-ticks {
    background-image: repeating-linear-gradient(
      90deg,
      var(--color-border) 0,
      var(--color-border) 1px,
      transparent 1px,
      transparent calc(100% / 24)
    );
  }
</style>
