<script lang="ts">
  import { ArrowRight, Trash2 } from "@lucide/svelte";
  import { KfCardShell } from "@kombiverselabs/ui/card";
  import type { CanonicalServer } from "#lib/api/registry.js";
  import GuardBadge from "#lib/components/guard/GuardBadge.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ServerIdentity from "#lib/components/ui/ServerIdentity.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    canonicalServerAxes,
    canonicalServerMeta,
  } from "#lib/server-card-adapter.js";
  import { serverDetailHref } from "#lib/server-links.js";
  import { serverAllowsDetach, serviceLabel } from "./monitoring-helpers.js";

  interface Props {
    inventoryServers: CanonicalServer[];
    inventoryUnavailable: boolean;
    inventoryStale: boolean;
    offlineCount: number;
    serviceCountByServer: Record<string, number>;
    detaching: boolean;
    onRequestDetach: (server: CanonicalServer) => void;
  }

  let {
    inventoryServers,
    inventoryUnavailable,
    inventoryStale,
    offlineCount,
    serviceCountByServer,
    detaching,
    onRequestDetach,
  }: Props = $props();
</script>

<!--
  Right now: the three orthogonal axes per node. A monitoring home that
  opened on a 30-day retrospective could not answer tr("ui.monitoring.isAnythingOnFire"),
  so current state comes before history.
-->
<section
  id="now"
  class="mb-4 scroll-mt-4 rounded-lg border border-border bg-card p-4"
  data-testid="monitoring-section-right-now"
  aria-labelledby="monitoring-now-title"
>
  <div class="mb-3 flex flex-wrap items-center justify-between gap-3">
    <div class="flex items-center gap-2.5">
      <h2
        id="monitoring-now-title"
        class="text-sm font-semibold text-foreground"
      >
        {tr("ui.monitoring.rightNow")}
      </h2>
      {#if offlineCount > 0}
        <span
          data-kx="status"
          data-status="error"
          class="inline-flex h-[22px] items-center gap-1.5 rounded-full px-2.5 text-[11px] font-semibold"
          data-testid="monitoring-offline-badge"
        >
          <span class="h-1.5 w-1.5 rounded-full bg-destructive"></span>
          {tr("ui.monitoring.notReporting", { count: offlineCount })}
        </span>
      {/if}
    </div>
    <div class="flex flex-wrap items-center gap-x-4 gap-y-1">
      {#if inventoryStale}
        <span
          class="text-[11.5px] font-medium text-warning"
          data-testid="monitoring-inventory-stale"
        >
          {tr("ui.monitoring.lastVerifiedCountRetainedThe")}
        </span>
      {:else}
        <span class="text-[11.5px] text-muted-foreground">
          {tr("ui.monitoring.lifecycleConnectionAndHealthAre")}
        </span>
      {/if}
    </div>
  </div>

  {#if inventoryUnavailable}
    <p
      class="text-sm text-muted-foreground"
      data-testid="monitoring-inventory-unavailable"
    >
      {tr("ui.monitoring.theCanonicalServerInventoryIs")}
    </p>
  {:else if inventoryServers.length === 0}
    <p class="text-sm text-muted-foreground">
      {tr("ui.monitoring.noNodesHaveReportedYet")}
    </p>
  {:else}
    <div class="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
      {#each inventoryServers as server (server.id)}
        <KfCardShell
          tag="div"
          accent="muted"
          density="compact"
          class="flex flex-col"
          data-testid="monitoring-node-summary"
          data-server-id={server.id}
          data-connection={server.connection?.state ?? "unknown"}
        >
          <div class="relative flex flex-col gap-2.5 p-3.5">
            <ServerIdentity
              size="sm"
              status="axes"
              stretch
              name={server.name}
              href={serverDetailHref({
                serverId: server.id,
                deploymentId: server.kit_deployment_id,
              })}
              axes={canonicalServerAxes(server)}
              facts={[canonicalServerMeta(server)]}
              testId="monitoring-node"
            >
              {#snippet trailing()}
                <ArrowRight
                  class="h-3.5 w-3.5 shrink-0 text-muted-foreground rtl:rotate-180"
                  aria-hidden="true"
                />
              {/snippet}
            </ServerIdentity>
            <span
              class="font-mono text-[10.5px] text-muted-foreground"
              data-testid="monitoring-node-service-count"
            >
              {serviceLabel(serviceCountByServer[server.id] ?? 0)}
            </span>
            <span class="relative z-10 self-start">
              <GuardBadge {server} />
            </span>
          </div>
          {#if serverAllowsDetach(server)}
            <div class="flex justify-end border-t border-border px-3 py-2">
              <Button
                variant="ghost"
                size="sm"
                testId="monitoring-node-detach"
                ariaLabel={tr("ui.monitoring.removeFromAria", {
                  name: server.name,
                })}
                onclick={() => onRequestDetach(server)}
                disabled={detaching}
              >
                <Trash2 class="h-3.5 w-3.5" />
                {tr("ui.monitoring.remove")}
              </Button>
            </div>
          {/if}
        </KfCardShell>
      {/each}
    </div>
  {/if}
</section>
