<script lang="ts">
  import { ArrowRight, Trash2 } from "@lucide/svelte";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import type {
    AvailabilityReport,
    AvailabilityWindow,
  } from "#lib/api/monitoring.js";
  import type { CanonicalServer } from "#lib/api/registry.js";
  import StateRibbon from "#lib/components/monitoring/StateRibbon.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatDuration } from "#lib/dashboard/time.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { serverDetailHref } from "#lib/server-links.js";
  import {
    buildAvailabilityWindowItems,
    buildRibbonLegend,
    formatRatio,
    formatStamp,
    serverAllowsDetach,
    serviceLabel,
    type AvailabilityEpisodeRow,
  } from "./monitoring-helpers.js";

  interface Props {
    availability: AvailabilityReport;
    availabilityWindow: AvailabilityWindow;
    availabilityEpisodes: AvailabilityEpisodeRow[];
    inventoryById: Record<string, CanonicalServer>;
    serviceCountByServer: Record<string, number>;
    detaching: boolean;
    onSelectWindow: (next: AvailabilityWindow) => void;
    onRequestDetach: (server: CanonicalServer) => void;
  }

  let {
    availability,
    availabilityWindow,
    availabilityEpisodes,
    inventoryById,
    serviceCountByServer,
    detaching,
    onSelectWindow,
    onRequestDetach,
  }: Props = $props();

  const AVAILABILITY_WINDOW_ITEMS = $derived(buildAvailabilityWindowItems());
  const RIBBON_LEGEND = $derived(buildRibbonLegend());
</script>

<!-- Anchor target for the history link on the dashboard and the rail. -->
<section
  id="history"
  class="mb-4 scroll-mt-4 rounded-lg border border-border bg-card p-4"
  data-testid="monitoring-section-ribbons"
>
  <div class="mb-4 flex flex-wrap items-center justify-between gap-3">
    <div class="flex items-baseline gap-3">
      <h2 class="text-[15px] font-semibold text-foreground">
        {tr("ui.monitoring.dailyState")}
      </h2>
      <span class="text-[11.5px] text-muted-foreground"
        >{tr("ui.monitoring.selectNodeHint")}</span
      >
    </div>
    <div class="flex flex-wrap items-center gap-4">
      <SegmentedControl
        items={AVAILABILITY_WINDOW_ITEMS}
        value={availabilityWindow}
        label={tr("ui.monitoring.availabilityWindowLabel")}
        onchange={(next) => onSelectWindow(next as AvailabilityWindow)}
      />
      <div class="flex items-center gap-3">
        {#each RIBBON_LEGEND as entry (entry.label)}
          <span
            class="inline-flex items-center gap-1.5 text-[11.5px] text-muted-foreground"
          >
            <span
              class="h-[9px] w-[9px] rounded-sm"
              style={`background: ${entry.fill}`}
            ></span>{entry.label}
          </span>
        {/each}
      </div>
    </div>
  </div>

  {#if availability.servers.length === 0}
    <p class="text-sm text-muted-foreground">
      {tr("ui.monitoring.noServersInThisWindow")}
    </p>
  {:else}
    <div class="flex flex-col gap-1.5">
      {#each availability.servers as server (server.server_id)}
        <div
          class="flex items-center gap-4 rounded-lg px-2 py-1.5 transition-colors hover:bg-muted"
          data-testid="monitoring-ribbon-row"
          data-server-id={server.server_id}
        >
          <a
            href={serverDetailHref({
              serverId: server.server_id,
              deploymentId: inventoryById[server.server_id]?.kit_deployment_id,
            })}
            class="grid min-w-0 flex-1 grid-cols-[176px_minmax(0,1fr)_112px] items-center gap-4"
          >
            <div class="flex min-w-0 flex-col gap-0.5">
              <span class="truncate text-[12.5px] font-semibold text-foreground"
                >{server.name || server.server_id}</span
              >
              <span class="font-mono text-[10.5px] text-muted-foreground">
                {serviceLabel(serviceCountByServer[server.server_id] ?? 0)}
              </span>
            </div>
            <StateRibbon
              days={server.days}
              label={tr("ui.monitoring.dailyStateLabel", {
                name: server.name || server.server_id,
              })}
            />
            <div class="flex flex-col items-end gap-0.5">
              <span class="font-mono text-[13px] font-semibold text-foreground"
                >{formatRatio(server.uptime_ratio)}</span
              >
              <span class="font-mono text-[10.5px] text-muted-foreground"
                >{tr("ui.monitoring.downFor", {
                  duration: formatDuration(server.down_seconds),
                })}</span
              >
            </div>
          </a>
          <div class="flex shrink-0 items-center gap-1">
            {#if serverAllowsDetach(inventoryById[server.server_id])}
              <Button
                variant="ghost"
                size="sm"
                testId="monitoring-ribbon-detach"
                ariaLabel={tr("ui.monitoring.removeFromAria", {
                  name: server.name || server.server_id,
                })}
                onclick={() => {
                  const current = inventoryById[server.server_id];
                  if (current) onRequestDetach(current);
                }}
                disabled={detaching}
              >
                <Trash2 class="h-3.5 w-3.5" />
              </Button>
            {/if}
            <ArrowRight
              class="h-3.5 w-3.5 text-muted-foreground rtl:rotate-180"
            />
          </div>
        </div>
      {/each}
    </div>
  {/if}
</section>

<section
  class="rounded-lg border border-border bg-card p-4"
  data-testid="monitoring-section-episodes"
>
  <div class="mb-3 flex flex-wrap items-center justify-between gap-3">
    <h2 class="text-[15px] font-semibold text-foreground">
      {tr("ui.monitoring.downtimeEpisodes")}
    </h2>
    <span class="text-[11.5px] text-muted-foreground">
      {tr("ui.monitoring.staleCountsAsDowntime")}
    </span>
  </div>

  {#if availabilityEpisodes.length === 0}
    <p class="text-sm text-muted-foreground">
      {tr("ui.monitoring.noRecordedDowntimeInThis")}
    </p>
  {:else}
    <div class="flex flex-col">
      {#each availabilityEpisodes.slice(0, 12) as episode (episode.server_id + episode.started_at)}
        <div
          class="grid grid-cols-[160px_190px_88px_minmax(0,1fr)_128px] items-center gap-4 border-t border-border py-2.5 first:border-t-0"
          data-testid="monitoring-episode-row"
        >
          <div class="flex min-w-0 items-center gap-2.5">
            <span
              class="h-2 w-2 shrink-0 rounded-full"
              style={`background: ${episode.ongoing ? "oklch(0.67 0.2 25)" : "oklch(0.79 0.14 80)"}`}
            ></span>
            <span class="truncate text-[12.5px] font-medium text-foreground"
              >{episode.server_name || episode.server_id}</span
            >
          </div>
          <span class="font-mono text-[11.5px] text-muted-foreground">
            {formatStamp(episode.started_at)} → {episode.ongoing
              ? tr("ui.monitoring.ongoing")
              : formatStamp(episode.ended_at)}
          </span>
          <span class="font-mono text-xs font-semibold text-foreground"
            >{formatDuration(episode.seconds)}</span
          >
          <span class="truncate text-[12.5px] text-foreground">
            <span class="font-mono"
              >{episode.trigger_reason ||
                tr("ui.monitoringServer.unrecorded")}</span
            >
            {#if episode.ongoing}
              <span class="text-muted-foreground"
                >{tr("ui.monitoring.notYetRecovered")}</span
              >
            {:else if episode.recovery_reason}
              <span class="text-muted-foreground"
                >{tr("ui.monitoring.recoveredBy")}
                <span class="font-mono">{episode.recovery_reason}</span></span
              >
            {/if}
          </span>
          <span
            class="truncate text-end font-mono text-[11px] text-muted-foreground"
            title={episode.evidence_ref || episode.state}
            >{episode.evidence_ref || episode.state}</span
          >
        </div>
      {/each}
    </div>
  {/if}
</section>
