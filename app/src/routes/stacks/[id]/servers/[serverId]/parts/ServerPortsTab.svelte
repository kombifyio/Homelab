<script lang="ts">
  import type { ServerPortInventory } from "#lib/api/port-inventory.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatDateTime, tr } from "#lib/i18n.svelte.js";
  import { EmptyState, ErrorState } from "@kombiverselabs/ui/states";
  import { Activity, RefreshCw } from "@lucide/svelte";
  import { formatStatus, statusKind } from "./server-detail-helpers.js";

  interface Props {
    portInventory: ServerPortInventory | null;
    portInventoryError: string | null;
    refreshing: boolean;
    onRefresh: () => void;
  }

  let { portInventory, portInventoryError, refreshing, onRefresh }: Props =
    $props();
</script>

<section id="port-inventory" data-testid="server-port-inventory">
  <div class="mb-4 flex flex-wrap items-start justify-between gap-3">
    <div>
      <div class="flex items-center gap-2">
        <Activity class="h-5 w-5 text-info" />
        <h2 class="text-lg font-semibold text-foreground">
          {tr("ui.stacksIdServersServerId.portAllocations")}
        </h2>
      </div>
      <p class="mt-1 text-sm text-muted-foreground">
        {tr(
          "ui.stacksIdServersServerId.desiredListenersDurableReservationsAnd",
        )}
      </p>
    </div>
    {#if portInventory?.observed_at}
      <p class="text-xs text-muted-foreground">
        {tr("ui.serverDetail.observedAt", {
          time: formatDateTime(portInventory.observed_at),
        })}
      </p>
    {/if}
  </div>

  {#if portInventoryError}
    <ErrorState
      size="inline"
      title={tr("ui.stacksIdServersServerId.portInventoryIsNotAvailable")}
      description={portInventoryError}
    >
      {#snippet actions()}
        <Button variant="secondary" onclick={onRefresh} disabled={refreshing}>
          <RefreshCw class="h-4 w-4 {refreshing ? 'animate-spin' : ''}" />
          {refreshing
            ? tr("ui.monitoring.refreshing")
            : tr("ui.homelabDashboardPage.refresh")}
        </Button>
      {/snippet}
    </ErrorState>
  {:else if !portInventory || portInventory.allocations.length === 0}
    <EmptyState
      size="inline"
      title={portInventory?.observed_at
        ? portInventory.listeners_complete
          ? tr("ui.stacksIdServersServerId.noPortAllocationsRecorded")
          : tr("ui.stacksIdServersServerId.portEvidenceIsPartial")
        : tr("ui.stacksIdServersServerId.noPortEvidenceYet")}
      description={portInventory?.observed_at
        ? portInventory.listeners_complete
          ? tr("ui.stacksIdServersServerId.noCompilerDeclaredReservationOr")
          : tr("ui.stacksIdServersServerId.noDesiredListenerIsReserved")
        : tr("ui.stacksIdServersServerId.noDesiredListenerIsReserved2")}
    />
  {:else}
    <div class="overflow-x-auto rounded-lg border border-border">
      <table class="w-full min-w-[760px] text-start text-sm">
        <thead
          class="bg-muted/40 text-xs uppercase tracking-wide text-muted-foreground"
        >
          <tr>
            <th class="px-4 py-3 font-medium"
              >{tr("ui.stacksIdServersServerId.listener")}</th
            >
            <th class="px-4 py-3 font-medium"
              >{tr("ui.stacksIdServersServerId.intent")}</th
            >
            <th class="px-4 py-3 font-medium"
              >{tr("ui.stacksIdServersServerId.reservation")}</th
            >
            <th class="px-4 py-3 font-medium">{tr("ui.services.observed")}</th>
            <th class="px-4 py-3 font-medium"
              >{tr("ui.stacksIdServersServerId.exposed")}</th
            >
            <th class="px-4 py-3 font-medium"
              >{tr("ui.stacksIdServersServerId.drift")}</th
            >
          </tr>
        </thead>
        <tbody class="divide-y divide-border">
          {#each portInventory.allocations as allocation (allocation.id)}
            <tr class="bg-background/30 align-top">
              <td class="px-4 py-3">
                <p class="font-mono font-medium text-foreground">
                  {allocation.bind_address}:{allocation.port}/{allocation.transport}
                </p>
                <p class="mt-1 text-xs text-muted-foreground">
                  {allocation.node_ref ||
                    (allocation.desired
                      ? tr("serverPage.primaryServer")
                      : tr("serverPage.runtimeOnly"))}
                </p>
              </td>
              <td class="px-4 py-3 text-foreground">
                <p>
                  {allocation.desired
                    ? formatStatus(allocation.exposure)
                    : tr("ui.stacksIdServersServerId.notDeclared")}
                </p>
                {#if allocation.kit_deployment_id}
                  <p
                    class="mt-1 max-w-40 truncate text-xs text-muted-foreground"
                    title={allocation.kit_deployment_id}
                  >
                    {allocation.kit_deployment_id}
                  </p>
                {/if}
              </td>
              <td class="px-4 py-3">
                <span
                  data-kx="status"
                  data-status={statusKind(
                    allocation.claim_state ||
                      allocation.reservation_state ||
                      "unknown",
                  )}
                  class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                >
                  {formatStatus(
                    allocation.claim_state ||
                      allocation.reservation_state ||
                      "unknown",
                  )}
                </span>
              </td>
              <td class="px-4 py-3">
                <span
                  data-kx="status"
                  data-status={statusKind(allocation.observed_state)}
                  class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                >
                  {formatStatus(allocation.observed_state)}
                </span>
              </td>
              <td class="px-4 py-3">
                <span
                  data-kx="status"
                  data-status={statusKind(allocation.exposed_state)}
                  class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                >
                  {formatStatus(allocation.exposed_state)}
                </span>
              </td>
              <td class="px-4 py-3">
                <span
                  data-kx="status"
                  data-status={statusKind(allocation.drift_state)}
                  class="inline-flex rounded-full px-2.5 py-0.5 text-xs font-medium"
                >
                  {formatStatus(allocation.drift_state)}
                </span>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
    {#if !portInventory.listeners_complete || !portInventory.exposures_complete}
      <p class="mt-3 text-sm text-muted-foreground">
        {tr("ui.stacksIdServersServerId.runtimeEvidenceIsPartialUnknown")}
      </p>
    {/if}
  {/if}
</section>
