<script lang="ts">
  import { goto } from "$app/navigation";
  import SessionRenewalPanel from "#lib/components/SessionRenewalPanel.svelte";
  import { terminalFactsShown } from "#lib/components/server-access/terminal-facts.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { features } from "#lib/stores/features.js";
  import { useViewContextOverlay } from "#lib/stores/viewContext.svelte.js";
  import { Button as LinkButton, Tabs } from "@kombiverselabs/ui/primitives";
  import { ArrowLeft } from "@lucide/svelte";
  import { untrack } from "svelte";
  import { fromStore } from "svelte/store";
  import ServerChecksTab from "./parts/ServerChecksTab.svelte";
  import ServerLogsTab from "./parts/ServerLogsTab.svelte";
  import ServerOverviewFacts from "./parts/ServerOverviewFacts.svelte";
  import ServerOverviewHeader from "./parts/ServerOverviewHeader.svelte";
  import ServerOverviewPanels from "./parts/ServerOverviewPanels.svelte";
  import ServerPortsTab from "./parts/ServerPortsTab.svelte";
  import ServerServicesTab from "./parts/ServerServicesTab.svelte";
  import ServerSettingsTab from "./parts/ServerSettingsTab.svelte";
  import { createServerDetailController } from "./parts/server-detail-controller.svelte.js";
  import { backHref } from "./parts/server-detail-helpers.js";

  const controller = createServerDetailController();

  // The owner's terminal switch is shown with the Guard terminal only.
  const featureFlags = fromStore(features.allFeatures);
  const terminalSettingShown = $derived(
    terminalFactsShown(featureFlags.current),
  );

  // The server this page shows, for kombify Cloud's Companion: the canonical
  // id once known (the route can carry the agent's worker id), the name as a
  // label only.
  useViewContextOverlay(() => {
    const canonicalId =
      controller.canonicalServer?.id ||
      controller.details?.server.server_id ||
      controller.serverId;
    if (!canonicalId) return null;
    return {
      subject: {
        resourceType: "server",
        resourceId: canonicalId,
        label:
          controller.details?.server.hostname ||
          controller.canonicalServer?.name,
      },
      facts: { serverId: canonicalId, stackId: controller.stackId },
    };
  });

  $effect(() => {
    if (controller.stackId && controller.serverId) {
      untrack(() => {
        void controller.load();
      });
    }
  });

  $effect(() => controller.connectRuntimeLogs());
</script>

<svelte:head>
  <title>{tr("ui.stacksIdServersServerId.serverDetailsKombifyHomelab")}</title>
</svelte:head>

<div
  class="mx-auto max-w-7xl p-6 md:p-8"
  data-testid="server-details-page"
  aria-busy={controller.loading || controller.refreshing}
>
  <LinkButton variant="ghost" class="mb-6" href={backHref()}>
    <ArrowLeft class="h-4 w-4 rtl:rotate-180" />
    {tr("ui.stacksIdServersServerId.backToOperations")}
  </LinkButton>

  {#if controller.loading && !controller.details}
    <LoadingNote
      label={tr("ui.stacksIdServersServerId.loadingServerDetails")}
      testid="server-details-loading-state"
    />
  {:else if controller.sessionRenewalRequired && !controller.details}
    <SessionRenewalPanel onRenewed={() => controller.load()} />
  {:else if controller.error && !controller.details}
    <ErrorCallout
      testId="server-details-error"
      message={tr("serverPage.loadError")}
      details={controller.error}
      onRetry={() => void controller.load()}
      retrying={controller.loading}
    />
  {:else if controller.details}
    {#if controller.error}
      <ErrorCallout
        class="mb-6"
        testId="server-details-refresh-error"
        tone="warning"
        message={tr("serverPage.refreshError")}
        details={controller.error}
        onRetry={() => void controller.load()}
        retrying={controller.refreshing}
      />
    {/if}
    <Tabs
      tabs={controller.serverTabs}
      value={controller.activeTab}
      onchange={controller.setTab}
      label={tr("ui.stacksIdServersServerId.serverDetailSections")}
      testId="server-tab"
      class="server-details-tabs"
    >
      {#snippet panel(tab)}
        {#if controller.details}
          {#if tab === "overview"}
            <ServerOverviewHeader
              stackId={controller.stackId}
              serverId={controller.serverId}
              details={controller.details}
              canonicalServer={controller.canonicalServer}
              bindingRepair={controller.bindingRepair}
              settingsRefused={controller.settingsRefused}
              managedLeaseId={controller.managedLeaseId}
              serverMenuActions={controller.serverMenuActions}
              onChanged={() => void controller.load()}
            />
          {/if}

          {#if controller.actionError}
            <ErrorCallout class="mb-6" message={controller.actionError} />
          {/if}

          {#if tab === "overview"}
            <ServerOverviewPanels
              stackId={controller.stackId}
              serverId={controller.serverId}
              details={controller.details}
              canonicalServer={controller.canonicalServer}
              driveRefreshKey={controller.driveRefreshKey}
              copyKeyServerId={controller.copyKeyServerId}
              modernCloudServer={controller.modernCloudServer}
              canDetachSelfOwnedServer={controller.canDetachSelfOwnedServer}
              settingsRefused={controller.settingsRefused}
              managedLeaseId={controller.managedLeaseId}
              actionLoading={controller.actionLoading}
              lifecycleBusy={controller.lifecycleBusy}
              onChanged={() => void controller.load()}
              onDetached={() => goto("/dashboard")}
            />
            <ServerOverviewFacts
              stackId={controller.stackId}
              serverId={controller.serverId}
              details={controller.details}
              canonicalServer={controller.canonicalServer}
              managedLeaseId={controller.managedLeaseId}
              access={controller.persistedAccess}
              actionLoading={controller.actionLoading}
              onBusy={controller.setLifecycleBusy}
              onChanged={() => void controller.load()}
            />
          {:else if tab === "services"}
            <ServerServicesTab
              appServices={controller.appServices}
              hostUnits={controller.hostUnits}
              hostUnitsFailing={controller.hostUnitsFailing}
            />
          {:else if tab === "ports"}
            <ServerPortsTab
              portInventory={controller.portInventory}
              portInventoryError={controller.portInventoryError}
              refreshing={controller.refreshing}
              onRefresh={() => void controller.load()}
            />
          {:else if tab === "checks"}
            <ServerChecksTab checks={controller.details.checks} />
          {:else if tab === "logs"}
            <ServerLogsTab
              stackId={controller.stackId}
              serverId={controller.serverId}
              details={controller.details}
              canonicalServer={controller.canonicalServer}
              runtimeLogs={controller.runtimeLogs}
              runtimeLogsError={controller.runtimeLogsError}
            />
          {:else}
            <ServerSettingsTab
              stackId={controller.stackId}
              serverId={controller.serverId}
              details={controller.details}
              canonicalServer={controller.canonicalServer}
              {terminalSettingShown}
              managedLeaseId={controller.managedLeaseId}
              hasLegacyOrUnboundCustody={controller.hasLegacyOrUnboundCustody}
              canDetachSelfOwnedServer={controller.canDetachSelfOwnedServer}
              isDecommissionedManagedRuntime={controller.isDecommissionedManagedRuntime}
              isManagedRuntimeCleanupStarted={controller.isManagedRuntimeCleanupStarted}
              actionLoading={controller.actionLoading}
              showCustodyResolutionConfirmation={controller.showCustodyResolutionConfirmation}
              showDecommissionConfirmation={controller.showDecommissionConfirmation}
              showDetachConfirmation={controller.showDetachConfirmation}
              onSetShowCustodyResolutionConfirmation={controller.setShowCustodyResolutionConfirmation}
              onSetShowDecommissionConfirmation={controller.setShowDecommissionConfirmation}
              onSetShowDetachConfirmation={controller.setShowDetachConfirmation}
              onResolveCustody={controller.resolveCustody}
              onDecommissionServer={controller.decommissionServer}
              onDetachServer={controller.detachServer}
              onChanged={() => void controller.load()}
            />
          {/if}
        {/if}
      {/snippet}
    </Tabs>
  {/if}
</div>
