<script lang="ts">
  import type { DeviceEntry, SectionState } from "#lib/dashboard/people.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { statusLabel } from "#lib/server-card-adapter.js";
  import {
    AlertTriangle,
    HeartPulse,
    MonitorSmartphone,
    Server,
    Waypoints,
  } from "@lucide/svelte";
  import { tileHref } from "./operations.js";

  interface Props {
    dashboardServerCount: number;
    dashboardConnectedServerCount: number;
    dashboardHealthyServerCount: number;
    dashboardRunningServiceCount: number;
    dashboardServiceCount: number;
    devicesState: SectionState<DeviceEntry>;
    activeAlerts: number;
    monitoringStatus: string;
  }

  let {
    dashboardServerCount,
    dashboardConnectedServerCount,
    dashboardHealthyServerCount,
    dashboardRunningServiceCount,
    dashboardServiceCount,
    devicesState,
    activeAlerts,
    monitoringStatus,
  }: Props = $props();
</script>

<!-- The overview figures read before the server rows; each one
     links on to its page. -->
<div
  data-kx="plate"
  class="grid shrink-0 grid-cols-2 overflow-hidden text-sm sm:flex sm:divide-x sm:divide-border"
  data-testid="stack-kpi-strip"
>
  <a
    class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
    href={tileHref("servers")}
  >
    <Server class="h-4 w-4 shrink-0 text-primary" />
    <span class="truncate text-xs text-muted-foreground"
      >{tr("ui.dashboard.nodes")}</span
    >
    <span class="font-semibold text-foreground">
      {dashboardServerCount}
    </span>
    <span
      class="truncate text-xs text-muted-foreground"
      data-testid="worker-connected-count"
      >{tr("ui.homelab.connectedOfTotal", {
        connected: dashboardConnectedServerCount,
        total: dashboardServerCount,
      })}</span
    >
  </a>
  <a
    class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
    href={tileHref("health")}
    title={tr("ui.homelab.heartbeat")}
  >
    <HeartPulse class="h-4 w-4 shrink-0 text-success" />
    <span class="truncate text-xs text-muted-foreground"
      >{tr("ui.dashboard.healthy")}</span
    >
    <span class="font-semibold text-foreground">
      {dashboardHealthyServerCount}
    </span>
  </a>
  <a
    class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
    href={tileHref("services")}
    data-testid="stack-running-services-kpi"
  >
    <Waypoints class="h-4 w-4 shrink-0 text-info" />
    <span class="truncate text-xs text-muted-foreground"
      >{tr("ui.dashboard.services")}</span
    >
    <span class="font-semibold text-foreground" data-testid="metric-card-value">
      {dashboardRunningServiceCount}
    </span>
    <span class="truncate text-xs text-muted-foreground">
      {tr("ui.homelab.recorded", { count: dashboardServiceCount })}
    </span>
  </a>
  {#if devicesState.state === "ready"}
    <a
      class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
      href="#dashboard-people-title"
      data-testid="stack-devices-kpi"
    >
      <MonitorSmartphone class="h-4 w-4 shrink-0 text-primary" />
      <span class="truncate text-xs text-muted-foreground"
        >{tr("ui.dashboard.devices")}</span
      >
      <span class="font-semibold text-foreground">
        {devicesState.items.length}
      </span>
      <span class="truncate text-xs text-muted-foreground">
        {tr("ui.homelab.onlineCount", {
          count: devicesState.items.filter((item) => item.online).length,
        })}
      </span>
    </a>
  {/if}
  <a
    class="flex min-w-0 flex-1 items-center gap-1.5 px-3 py-2 transition-colors hover:bg-muted/30"
    href={tileHref("alerts")}
    title={statusLabel(monitoringStatus)}
  >
    <AlertTriangle class="h-4 w-4 shrink-0 text-warning" />
    <span class="truncate text-xs text-muted-foreground"
      >{tr("ui.dashboard.alerts")}</span
    >
    <span class="font-semibold text-foreground">
      {activeAlerts}
    </span>
  </a>
</div>
