<script lang="ts">
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import type { AvailabilityReport } from "#lib/api/monitoring.js";
  import { formatDuration } from "#lib/dashboard/time.js";
  import { tr, trn } from "#lib/i18n.svelte.js";
  import {
    causeShare,
    formatRatio,
    windowLabel,
  } from "./monitoring-helpers.js";

  interface Props {
    availability: AvailabilityReport;
    episodeCount: number;
  }

  let { availability, episodeCount }: Props = $props();
</script>

<div
  class="mb-4 grid gap-3 sm:grid-cols-2 xl:grid-cols-4"
  data-testid="monitoring-section-availability"
>
  <KfCardShell tag="section" accent="muted" class="flex flex-col gap-2 p-4">
    <span class="text-xs text-muted-foreground"
      >{tr("ui.monitoring.availabilityWindow", {
        window: windowLabel(availability.window, "long"),
      })}</span
    >
    <span
      class="text-[32px] font-semibold leading-none tracking-tight text-foreground"
      data-testid="monitoring-availability-ratio"
      >{formatRatio(availability.uptime_ratio)}</span
    >
    <span class="font-mono text-[11px] text-muted-foreground">
      {tr("ui.monitoring.overObserved", {
        duration: formatDuration(availability.observed_seconds),
      })}
    </span>
  </KfCardShell>

  <KfCardShell tag="section" accent="muted" class="flex flex-col gap-2 p-4">
    <span class="text-xs text-muted-foreground"
      >{tr("ui.monitoring.totalDowntime")}</span
    >
    <span
      class="text-[32px] font-semibold leading-none tracking-tight text-foreground"
      >{formatDuration(availability.down_seconds)}</span
    >
    <span class="font-mono text-[11px] text-muted-foreground">
      {trn("ui.monitoring.acrossEpisodes", episodeCount)}
    </span>
  </KfCardShell>

  <KfCardShell tag="section" accent="muted" class="flex flex-col gap-2 p-4">
    <span class="text-xs text-muted-foreground"
      >{tr("ui.monitoring.meanTimeToRecover")}</span
    >
    <span
      class="text-[32px] font-semibold leading-none tracking-tight text-foreground"
      >{formatDuration(availability.mttr_seconds)}</span
    >
    <span class="font-mono text-[11px] text-muted-foreground">
      {tr("ui.monitoring.recoveredOngoingExcluded", {
        count: availability.closed_episodes,
      })}
    </span>
  </KfCardShell>

  <KfCardShell tag="section" accent="muted" class="flex flex-col gap-2.5 p-4">
    <span class="text-xs text-muted-foreground"
      >{tr("ui.monitoring.downtimeByCause")}</span
    >
    {#if availability.by_cause.length === 0}
      <span class="text-[11.5px] text-muted-foreground"
        >{tr("ui.monitoring.noDowntimeInThisWindow")}</span
      >
    {:else}
      <div class="flex flex-col gap-2">
        {#each availability.by_cause.slice(0, 3) as cause (cause.reason_code)}
          <div class="flex items-center gap-2.5">
            <span
              class="w-[104px] shrink-0 truncate font-mono text-[10.5px] text-muted-foreground"
              title={cause.reason_code}>{cause.reason_code}</span
            >
            <div class="h-2 flex-1 overflow-hidden rounded-full bg-muted">
              <span
                class="block h-2 rounded-full bg-destructive"
                style={`width: ${causeShare(availability, cause.seconds)}%`}
              ></span>
            </div>
            <span class="shrink-0 font-mono text-[10.5px] text-foreground"
              >{formatDuration(cause.seconds)}</span
            >
          </div>
        {/each}
      </div>
    {/if}
  </KfCardShell>
</div>
