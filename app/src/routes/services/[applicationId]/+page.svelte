<script lang="ts">
  import { goto } from "$app/navigation";
  import { page } from "$app/state";
  import ServiceAdoptionDialog from "#lib/components/inventory/ServiceAdoptionDialog.svelte";
  import { terminalFactsShown } from "#lib/components/server-access/terminal-facts.js";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LazyView from "#lib/components/ui/LazyView.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { features } from "#lib/stores/features.js";
  import { Tabs } from "@kombiverselabs/ui/primitives";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import { ArrowLeft } from "@lucide/svelte";
  import { onMount } from "svelte";
  import { fromStore } from "svelte/store";
  import ApplicationActivityTab from "./parts/ApplicationActivityTab.svelte";
  import ApplicationComponentsTab from "./parts/ApplicationComponentsTab.svelte";
  import ApplicationLogsTab from "./parts/ApplicationLogsTab.svelte";
  import ApplicationOverviewTab from "./parts/ApplicationOverviewTab.svelte";
  import ApplicationSettingsTab from "./parts/ApplicationSettingsTab.svelte";
  import { createApplicationDetailController } from "./parts/detail-controller.svelte.js";
  import { parseTab, TABS } from "./parts/detail-helpers.js";

  const applicationId = $derived(page.params.applicationId ?? "");
  // With the Guard terminal shown, each container's own fact decides and a
  // closed one says why; the server's reason is said once above the list.
  const featureFlags = fromStore(features.allFeatures);
  const terminalFactsOn = $derived(terminalFactsShown(featureFlags.current));

  const controller = createApplicationDetailController({
    getApplicationId: () => applicationId,
    getTerminalFactsOn: () => terminalFactsOn,
  });

  const loadTerminalModal = () =>
    import("#lib/components/server-access/ServerTerminalModal.svelte");

  $effect(() => {
    controller.syncLogsOnTabOpen();
  });

  $effect(() => {
    controller.syncActivityOnTabOpen();
  });

  onMount(() => controller.mount());
</script>

{#if controller.adoption}{#key `${controller.adoption.service.id}:${controller.adoption.release}`}<ServiceAdoptionDialog
      service={controller.adoption.service}
      release={controller.adoption.release}
      onClose={controller.closeAdoption}
      onComplete={controller.reloadQuietly}
    />{/key}{/if}

{#if controller.containerTerminal}
  <LazyView
    load={loadTerminalModal}
    props={{
      serverId: controller.containerTerminal.serverId,
      serverName: controller.containerTerminal.serverName,
      container: controller.containerTerminal.container,
      onClose: controller.closeContainerTerminal,
    }}
    onAbort={controller.closeContainerTerminal}
  />
{/if}

<div class="service-detail p-4 md:p-6" data-testid="service-application-detail">
  <PageHeader
    class="service-heading"
    title={controller.application?.display_name ||
      tr("ui.servicesApplicationId.applicationDetails")}
  >
    {#snippet actions()}
      <Button
        variant="ghost"
        class="service-back"
        ariaLabel={tr("ui.servicesApplicationId.backToServices")}
        onclick={() => goto("/services")}
      >
        <ArrowLeft class="h-4 w-4 shrink-0 rtl:rotate-180" />
        <span class="service-back-label"
          >{tr("ui.servicesApplicationId.backToServices")}</span
        >
      </Button>
    {/snippet}
  </PageHeader>

  {#if controller.loading}
    <LoadingNote
      label={tr("ui.serviceDetail.loading")}
      testid="application-detail-loading"
    />
  {:else if controller.loadError}
    <ErrorCallout
      testId="application-detail-error"
      message={controller.loadError}
      onRetry={() => void controller.load()}
      retryLabel={tr("ui.serviceDetail.retry")}
    />
  {:else if controller.application}
    {#if controller.actionError}
      <ErrorCallout
        class="mb-4"
        testId="application-detail-action-error"
        message={controller.actionError}
      />
    {/if}

    {@const application = controller.application}
    {@const componentCount = application.components.length}
    <Tabs
      class="service-sections"
      tabs={TABS.map((id) => ({
        id,
        label: tr(`ui.serviceDetail.tab.${id}`),
        badge: id === "components" ? componentCount : undefined,
      }))}
      value={controller.tab}
      onchange={(id) => controller.setTab(parseTab(id))}
      label={tr("ui.serviceDetail.tabsLabel")}
      testId="application-tab"
    >
      {#snippet panel(id)}
        <!-- A snippet is a deferred function, so the narrowing of the branch above
             does not reach it; this guard restores it for the type checker. -->
        {#if !application}{:else if id === "overview"}
          <ApplicationOverviewTab
            {application}
            server={controller.server}
            stack={controller.stack}
            logo={controller.logo}
            version={controller.version}
            ownVersion={controller.ownVersion}
            ownApplicationOnly={controller.ownApplicationOnly}
            databases={controller.databases}
            placement={controller.placement}
            status={controller.status}
            ownership={controller.ownership}
            lockedComponent={controller.lockedComponent}
            heroActions={controller.heroActions}
            repairNotice={controller.repairNotice}
            actionLines={controller.actionLines}
            baseOpenUrl={controller.baseOpenUrl}
            openUrl={controller.openUrl}
            accessUrls={controller.accessUrls}
            terminalTargets={controller.terminalTargets}
            serverAccess={controller.serverAccess}
            serverAccessLoading={controller.serverAccessLoading}
            terminalEnabled={controller.terminalEnabled}
            {terminalFactsOn}
            terminalOpens={controller.terminalOpens}
            onOpenComponentTerminal={controller.openComponentTerminal}
            connectGuide={controller.connectGuide}
            keyLinks={controller.keyLinks}
            officialClients={controller.officialClients}
            tracker={controller.tracker}
            versionUpdatable={controller.versionUpdatable}
            onRequestVersionUpdate={(offer) =>
              void controller.requestVersionUpdate(offer)}
            onRestartComponent={(component) =>
              void controller.requestComponentAction(component, "restart")}
            onUpdateComponent={(component) =>
              void controller.requestComponentAction(component, "update")}
            onReloadQuietly={controller.reloadQuietly}
          />
        {:else if id === "components"}
          <ApplicationComponentsTab
            {application}
            tracker={controller.tracker}
            componentPlacement={controller.componentPlacement}
            componentActions={controller.componentActions}
          />
        {:else if id === "logs"}
          <ApplicationLogsTab
            {application}
            logComponent={controller.logComponent}
            logState={controller.logState}
            logJob={controller.logJob}
            onSelectLogComponent={controller.selectLogComponent}
            onFetchLogs={(component) => void controller.fetchLogs(component)}
            onLoadMoreLogs={(component) =>
              controller.tracker.loadMoreLogs(component)}
          />
        {:else if id === "activity"}
          <ApplicationActivityTab
            recorded={controller.recorded}
            activityRows={controller.activityRows}
            onRefresh={() => void controller.loadActivity()}
          />
        {:else}
          <ApplicationSettingsTab
            {application}
            {componentCount}
            tracker={controller.tracker}
            removal={controller.removal}
            onReloadQuietly={controller.reloadQuietly}
            onRequestComponentAction={(component, action) =>
              void controller.requestComponentAction(component, action)}
            onOpenAdoption={controller.openAdoption}
          />
        {/if}
      {/snippet}
    </Tabs>
  {/if}
</div>

<style>
  .service-detail {
    container: service-detail / inline-size;
  }

  /* Keep all five destinations in sight, including inside the narrow rail layout. */
  @container service-detail (max-width: 40rem) {
    .service-detail :global(.service-heading) {
      flex-flow: row-reverse nowrap;
      align-items: center;
      gap: 0.5rem;
      padding-block: 0 0.75rem;
    }
    .service-detail :global(.service-heading > div:first-child) {
      flex: 1;
      min-inline-size: 0;
      overflow-wrap: anywhere;
    }
    .service-detail :global(.service-heading .kx-page-header__actions) {
      flex: 0 0 auto;
      inline-size: auto;
    }
    .service-detail :global(.service-back) {
      inline-size: 44px;
      padding-inline: 0;
    }
    .service-back-label {
      display: none;
    }

    .service-detail :global(.service-sections > [role="tablist"]) {
      flex-wrap: wrap;
      gap: 0.125rem;
      mask-image: none;
    }

    .service-detail
      :global(.service-sections > [role="tablist"] > [role="tab"]) {
      flex: 1 0 auto;
      min-inline-size: 26%;
      background: transparent;
      max-inline-size: 100%;
      min-block-size: 2.75rem;
      padding-inline: 0.5rem;
      justify-content: center;
      white-space: normal;
      overflow-wrap: anywhere;
    }

    .service-detail
      :global(.service-sections > [role="tablist"] > [aria-selected="true"]) {
      background: var(--secondary);
      color: var(--foreground);
    }

    .service-detail :global(.service-back),
    .service-detail
      :global([data-testid="application-settings-component"] button) {
      min-block-size: 2.75rem;
      max-inline-size: 100%;
      white-space: normal;
      overflow-wrap: anywhere;
    }
  }
  @container service-detail (max-width: 20rem) {
    .service-detail :global(.service-heading) {
      padding-block-end: 0.25rem;
    }
    .service-detail :global(.service-heading h1) {
      font-size: 1.075rem;
      line-height: 1.2;
    }
    .service-detail :global(.service-sections) {
      gap: 0.5rem;
    }
    .service-detail
      :global(.service-sections > [role="tablist"] > [role="tab"]) {
      padding-inline: 0.25rem;
    }
  }
</style>
