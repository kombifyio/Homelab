<script lang="ts">
  import InstalledUseCases from "#lib/components/hub/InstalledUseCases.svelte";
  import PlacementBoard from "#lib/components/inventory/PlacementBoard.svelte";
  import PlacementClassBoard from "#lib/components/inventory/PlacementClassBoard.svelte";
  import { terminalFactsShown } from "#lib/components/server-access/terminal-facts.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { placeUseCasesHref } from "#lib/server-links.js";
  import {
    PLACEMENT_BOARD_CLASSES_FLAG,
    features,
    getDefaultEnabled,
  } from "#lib/stores/features.js";
  import {
    Button as LinkButton,
    SegmentedControl,
  } from "@kombiverselabs/ui/primitives";
  import { PageHeader } from "@kombiverselabs/ui/shell";
  import AddOwnApplication from "#lib/components/services/AddOwnApplication.svelte";
  import { Plus } from "@lucide/svelte";
  import { onMount } from "svelte";
  import { MediaQuery } from "svelte/reactivity";
  import ServicesApplicationsTab from "./parts/ServicesApplicationsTab.svelte";
  import ServicesDetailSheet from "./parts/ServicesDetailSheet.svelte";
  import ServicesModals from "./parts/ServicesModals.svelte";
  import { createServicesController } from "./parts/services-controller.svelte.js";

  const featureFlags = features.allFeatures;
  /** Default off. A missing flag definition keeps today's server columns. */
  const placementClassesOn = $derived(
    $featureFlags.get(PLACEMENT_BOARD_CLASSES_FLAG)?.enabled ??
      getDefaultEnabled(PLACEMENT_BOARD_CLASSES_FLAG),
  );
  // With the Guard terminal shown, the sheet offers Open only when the
  // service's terminal opens, and otherwise says why.
  const terminalFactsOn = $derived(terminalFactsShown($featureFlags));

  const controller = createServicesController({
    getPlacementClassesOn: () => placementClassesOn,
    getTerminalFactsOn: () => terminalFactsOn,
  });

  // Only the page head differs below the shell's phone breakpoint (48rem):
  // the view switch is one row under the title. Everything below the head is
  // the same at every width.
  const wide = new MediaQuery("min-width: 48rem");

  $effect(() => {
    controller.syncDetailTerminalAccess();
  });

  $effect(() => {
    controller.syncSelectedServer();
  });

  $effect(() => {
    controller.syncCockpit();
  });

  onMount(() => controller.mount());
</script>

<ServicesModals
  registry={controller.registry}
  stackIt={controller.stackIt}
  containerTerminal={controller.containerTerminal}
  adoptionService={controller.adoptionService}
  releaseAdoption={controller.releaseAdoption}
  moveSource={controller.moveSource}
  moveTarget={controller.moveTarget}
  moveSubmitting={controller.moveSubmitting}
  moveFailure={controller.moveFailure}
  moveFailureKey={controller.moveFailureKey}
  onCloseStackIt={controller.closeStackIt}
  onCloseTerminal={controller.closeContainerTerminal}
  onCloseAdoption={controller.closeAdoptionDialog}
  onRefreshRegistry={controller.refreshRegistryQuietly}
  onCancelMove={controller.cancelMigration}
  onConfirmMove={controller.confirmMigration}
/>

<div
  class="p-4 md:p-6 animate-in fade-in duration-300"
  data-testid="services-page"
>
  <!-- One view-switcher pattern across the app: a group of toggle buttons,
       like the server list and Apps. It selects which content the page
       shows, so it stays visible at every width. -->
  {#snippet modeSwitch()}
    <div data-testid="services-mode-switch">
      <SegmentedControl
        items={[
          { value: "services", label: tr("nav.allServices") },
          { value: "servers", label: tr("nav.servicesPlacement") },
          { value: "use-cases", label: tr("ui.homelab.installedUseCases") },
        ]}
        value={controller.activeTab}
        label={tr("ui.services.servicesMode")}
        onchange={controller.setActiveTab}
      />
    </div>
  {/snippet}

  <!-- The page's one primary action: the creation wizard adding use cases. -->
  {#snippet addUseCases(testId: string)}
    <span class="contents" data-testid={testId}>
      <LinkButton href={placeUseCasesHref()} variant="primary">
        <Plus class="h-4 w-4" aria-hidden="true" />
        {tr("ui.services.addUseCases")}
      </LinkButton>
    </span>
  {/snippet}

  {#if wide.current}
    <PageHeader title={tr("ui.services.services")}>
      {#snippet actions()}
        <div class="flex flex-wrap items-center gap-3">
          {@render modeSwitch()}
          {#if controller.activeTab === "use-cases"}<AddOwnApplication />{/if}
          {@render addUseCases("services-add-use-cases")}
        </div>
      {/snippet}
    </PageHeader>
  {:else}
    <!-- Phone head: the title with the primary action, then the switch as
         one row that never wraps (it scrolls sideways if a language is long). -->
    <PageHeader title={tr("ui.services.services")}>
      {#snippet actions()}
        {#if controller.activeTab === "use-cases"}<AddOwnApplication />{/if}
        {@render addUseCases("services-add-use-cases")}
      {/snippet}
    </PageHeader>
    <div class="-mx-1 -mt-1 mb-3 overflow-x-auto whitespace-nowrap p-1">
      {@render modeSwitch()}
    </div>
  {/if}

  {#if controller.actionError}
    <ErrorCallout
      class="mb-4"
      testId="services-action-error"
      message={controller.actionError}
    />
  {/if}

  {#if controller.activeTab === "services"}
    <ServicesApplicationsTab
      loading={controller.loading}
      inventoryLoading={controller.inventoryLoading}
      registryError={controller.registryError}
      inventoryError={controller.inventoryError}
      actionError={controller.actionError}
      inventoryRejected={controller.inventoryRejected}
      statusFilter={controller.statusFilter}
      applicationSummary={controller.applicationSummary}
      applicationRows={controller.applicationRows}
      applicationGroups={controller.applicationGroups}
      applicationById={controller.applicationById}
      serviceApplications={controller.serviceApplications}
      systemServices={controller.systemServices}
      tracker={controller.tracker}
      {addUseCases}
      onStatusFilterChange={(next) => (controller.statusFilter = next)}
      onRetryManagement={() => void controller.loadRegistryManagement()}
    />
  {:else if controller.activeTab === "use-cases"}
    <InstalledUseCases />
  {:else if controller.placementClassView}
    <PlacementClassBoard
      native={controller.placementClassView.native}
      managed={controller.placementClassView.managed}
      columns={controller.placementClassView.columns}
      loading={controller.loading}
      registryError={controller.registryError}
      cockpitStale={controller.cockpitStale}
      cockpitError={controller.cockpitError}
      addServerHref={controller.boardAddServerHref}
      onretry={() => void controller.loadRegistryManagement()}
      onopen={(serviceId) => controller.openServiceSheet(serviceId)}
      onmove={controller.openMigration}
      onstack={(card) => controller.openAdoptionDialog(card.runtime, false)}
    />
  {:else}
    <PlacementBoard
      columns={controller.placementColumns}
      loading={controller.loading}
      registryError={controller.registryError}
      cockpitStale={controller.cockpitStale}
      cockpitError={controller.cockpitError}
      addServerHref={controller.boardAddServerHref}
      onretry={() => void controller.loadRegistryManagement()}
      onmove={controller.openMigration}
      onstack={(card) => controller.openAdoptionDialog(card.runtime, false)}
    />
  {/if}
</div>

<ServicesDetailSheet
  open={controller.detailOpen}
  saving={controller.saving}
  registry={controller.registry}
  serviceApplications={controller.serviceApplications}
  boardMoves={controller.boardMoves}
  detailRow={controller.detailRow}
  detailRuntimeService={controller.detailRuntimeService}
  detailRegistryService={controller.detailRegistryService}
  detailApplication={controller.detailApplication}
  detailMembers={controller.detailMembers}
  detailAppActions={controller.detailAppActions}
  tracker={controller.tracker}
  bind:tab={controller.detailTab}
  onclose={controller.closeServiceSheet}
  onOpenStackedOriginal={controller.openStackedOriginal}
  onRemoveOld={controller.handleRemoveOld}
/>
