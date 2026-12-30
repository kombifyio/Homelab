<script lang="ts">
  import { Trash2 } from "@lucide/svelte";
  import { Dialog } from "@kombiverselabs/ui/primitives";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import DomainMonitoring from "#lib/components/monitoring/DomainMonitoring.svelte";
  import MonitoringAlertsSection from "#lib/components/monitoring/MonitoringAlertsSection.svelte";
  import MonitoringAvailabilityKpis from "#lib/components/monitoring/MonitoringAvailabilityKpis.svelte";
  import MonitoringHistorySection from "#lib/components/monitoring/MonitoringHistorySection.svelte";
  import MonitoringRightNowSection from "#lib/components/monitoring/MonitoringRightNowSection.svelte";
  import { createMonitoringPageController } from "#lib/components/monitoring/monitoring-page-controller.svelte.js";
  import StorageForecast from "#lib/components/monitoring/StorageForecast.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";

  const ctrl = createMonitoringPageController();
</script>

<div class="mx-auto max-w-7xl p-4 md:p-6" data-testid="monitoring-page">
  <PageHeader title={tr("ui.monitoring.monitoring")} />

  {#if ctrl.error}
    <ErrorCallout
      class="mb-6"
      testId="monitoring-error"
      message={ctrl.error}
      onRetry={() => void ctrl.refresh()}
      retrying={ctrl.loading}
    />
  {/if}

  <!-- A question about one server, asked in a dialog in front of the page
       rather than as a banner far from the row that raised it. -->
  <Dialog
    open={ctrl.pendingDetach !== null}
    title={ctrl.pendingDetach
      ? tr("ui.monitoring.removeFrom", { name: ctrl.pendingDetach.name })
      : ""}
    description={tr("ui.monitoring.thisRevokesTheBoundGuard")}
    role="alertdialog"
    tone="danger"
    closeLabel={tr("ui.common.close")}
    onclose={ctrl.closeDetach}
  >
    <div data-testid="monitoring-detach-confirmation">
      {#if ctrl.detachError}
        <ErrorCallout
          message={ctrl.detachError}
          testId="monitoring-detach-error"
        />
      {/if}
    </div>
    {#snippet footer()}
      <Button
        variant="secondary"
        onclick={ctrl.closeDetach}
        disabled={ctrl.detaching}
      >
        {tr("ui.importExportModal.cancel")}
      </Button>
      <Button
        variant="destructive"
        testId="monitoring-detach-confirm"
        onclick={() => void ctrl.confirmDetach()}
        disabled={ctrl.detaching}
      >
        <Trash2 class="h-4 w-4" />
        {ctrl.detaching
          ? tr("ui.monitoring.removing")
          : tr("ui.monitoringServerId.removeFromView")}
      </Button>
    {/snippet}
  </Dialog>

  <MonitoringRightNowSection
    inventoryServers={ctrl.inventoryServers}
    inventoryUnavailable={ctrl.inventoryUnavailable}
    inventoryStale={ctrl.inventoryStale}
    offlineCount={ctrl.offlineCount}
    serviceCountByServer={ctrl.serviceCountByServer}
    detaching={ctrl.detaching}
    onRequestDetach={ctrl.requestDetach}
  />

  <MonitoringAlertsSection
    alerts={ctrl.alerts}
    alertsUnavailable={ctrl.alertsUnavailable}
    inventoryById={ctrl.inventoryById}
    onRetry={() => void ctrl.refreshAlerts()}
  />

  <StorageForecast
    servers={ctrl.inventoryServers}
    services={ctrl.canonicalServices}
    servicesUnavailable={ctrl.servicesUnavailable}
    inventoryStale={ctrl.inventoryStale}
    refreshKey={ctrl.storageRefreshKey}
  />

  <DomainMonitoring refreshKey={ctrl.storageRefreshKey} />

  <!--
    Availability, downtime and recovery are a projection over the recorded
    transition timeline: every episode is bounded by two committed
    transitions, so it is evidence rather than a sample.
  -->
  {#if ctrl.availabilityUnavailable}
    <section
      id="history"
      class="mb-4 scroll-mt-4 rounded-lg border border-border bg-card p-4 text-sm text-muted-foreground"
      data-testid="monitoring-availability-unavailable"
    >
      {tr("ui.monitoring.availabilityHistoryIsUnavailableOn")}
    </section>
  {:else if ctrl.availability}
    <MonitoringAvailabilityKpis
      availability={ctrl.availability}
      episodeCount={ctrl.availabilityEpisodes.length}
    />

    <MonitoringHistorySection
      availability={ctrl.availability}
      availabilityWindow={ctrl.availabilityWindow}
      availabilityEpisodes={ctrl.availabilityEpisodes}
      inventoryById={ctrl.inventoryById}
      serviceCountByServer={ctrl.serviceCountByServer}
      detaching={ctrl.detaching}
      onSelectWindow={ctrl.selectAvailabilityWindow}
      onRequestDetach={ctrl.requestDetach}
    />
  {/if}
</div>
