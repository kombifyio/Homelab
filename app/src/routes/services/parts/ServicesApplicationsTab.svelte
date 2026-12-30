<script lang="ts">
  import type {
    ServiceApplication,
    ServiceRowRejection,
  } from "#lib/api/services.js";
  import ServiceList, {
    type ServiceListGroup,
    type ServiceListItem,
  } from "#lib/components/inventory/ServiceList.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { stateLabel, tr, trn } from "#lib/i18n.svelte.js";
  import {
    actionLabel,
    applicationActionLines,
  } from "#lib/services/application-actions.js";
  import {
    actionFailed,
    actionState,
    type ServiceActionTracker,
  } from "#lib/services/service-action-tracker.svelte.js";
  import { SegmentedControl } from "@kombiverselabs/ui/primitives";
  import { AlertTriangle } from "@lucide/svelte";
  import type { Snippet } from "svelte";
  import type { ApplicationSummary } from "./types.js";

  interface Props {
    loading: boolean;
    inventoryLoading: boolean;
    registryError: string | null;
    inventoryError: string | null;
    actionError: string | null;
    inventoryRejected: ServiceRowRejection[];
    statusFilter: string;
    applicationSummary: ApplicationSummary;
    applicationRows: ServiceListItem[];
    applicationGroups: ServiceListGroup[];
    applicationById: ReadonlyMap<string, ServiceApplication>;
    serviceApplications: ServiceApplication[];
    systemServices: { containers: ServiceListGroup[] };
    tracker: ServiceActionTracker;
    addUseCases: Snippet<[string]>;
    onStatusFilterChange: (next: string) => void;
    onRetryManagement: () => void;
  }

  let {
    loading,
    inventoryLoading,
    registryError,
    inventoryError,
    actionError,
    inventoryRejected,
    statusFilter,
    applicationSummary,
    applicationRows,
    applicationGroups,
    applicationById,
    serviceApplications,
    systemServices,
    tracker,
    addUseCases,
    onStatusFilterChange,
    onRetryManagement,
  }: Props = $props();
</script>

<!-- Applications View -->
{#if inventoryLoading}
  <LoadingNote
    class="mb-6"
    label={tr("ui.services.loadingCanonicalServiceInventory")}
    testid="inventory-services-loading"
  />
{:else if inventoryError}
  <ErrorCallout
    class="mb-6"
    testId="inventory-services-error-panel"
    message={inventoryError}
  />
{/if}

{#if inventoryRejected.length > 0}
  <section
    class="mb-6 flex gap-3 rounded-lg border border-warning/30 bg-warning/10 p-4 text-sm text-warning"
    role="status"
    data-testid="inventory-rows-rejected"
  >
    <AlertTriangle class="mt-0.5 h-5 w-5 shrink-0" />
    <div class="min-w-0">
      <p class="font-semibold">
        {trn("ui.serviceCards.rowsRejected", inventoryRejected.length)}
      </p>
      <p class="mt-1 text-warning/80">
        {tr("ui.serviceCards.rowsRejectedHint")}
      </p>
    </div>
  </section>
{/if}

{#if !loading && !registryError && applicationSummary.total > 0}
  {@const s = applicationSummary}
  <div
    class="-mx-1 mb-4 overflow-x-auto whitespace-nowrap p-1 animate-in fade-in duration-200"
    data-testid="services-status-filter"
  >
    <SegmentedControl
      items={[
        { value: "all", label: `${tr("ui.services.all")} ${s.total}` },
        {
          value: "running",
          label: `${tr("ui.services.running")} ${s.running}`,
        },
        {
          value: "pending",
          label: `${tr("ui.services.pending")} ${s.pending}`,
        },
        {
          value: "observed",
          label: `${tr("ui.services.filterNotInHomelab")} ${s.observed}`,
        },
        { value: "error", label: `${tr("ui.services.error")} ${s.error}` },
      ]}
      value={statusFilter}
      label={tr("ui.services.applications")}
      onchange={onStatusFilterChange}
    />
  </div>
{/if}

{#if !inventoryLoading && !inventoryError}
  <ServiceList
    groups={applicationGroups}
    title={tr("ui.services.applications")}
    countLabel={trn("ui.services.applicationsShown", applicationSummary.total, {
      shown: applicationRows.length,
    })}
    emptyTitle={serviceApplications.length === 0
      ? tr("ui.services.noApplicationsReported")
      : tr("ui.services.noApplicationsMatching", { status: statusFilter })}
    emptyBody={serviceApplications.length === 0
      ? tr("ui.services.noApplicationsBody")
      : tr("ui.services.clearTheFilterToShow")}
    emptyAction={serviceApplications.length === 0
      ? emptyAddUseCases
      : undefined}
    testId="runtime-service-list"
    cardTestId="runtime-service-card"
  >
    {#snippet children(item)}
      {@const application = applicationById.get(item.id)}
      {#if application}
        <!-- Actions live on the card's capability row; governed operations
             (verify, move, adopt, delete) live in the detail sheet. The
             inline strip keeps the result of the last action visible. -->
        {#each applicationActionLines(application, tracker, actionError) as line (line.componentId)}
          {@const serviceActionJob = line.job}
          <div
            class="mt-1 rounded border p-2 text-xs {actionState(
              serviceActionJob,
            ) === 'pending_verification'
              ? 'border-warning/50 bg-warning/10'
              : 'border-border/70 bg-muted/25'}"
            data-testid="managed-service-action-status"
            data-service-id={line.componentId}
            role={actionFailed(serviceActionJob) ? "alert" : "status"}
          >
            <p class="font-medium text-foreground">
              {tr("ui.serviceCards.jobLine", {
                name: line.name,
                action: actionLabel(serviceActionJob.action),
                state: stateLabel(actionState(serviceActionJob)),
              })}
              {#if serviceActionJob.converging}{tr(
                  "ui.services.verifying",
                )}{/if}
            </p>
            {#if serviceActionJob.detail}<p class="mt-1 text-muted-foreground">
                {serviceActionJob.detail}
              </p>{/if}
          </div>
        {/each}
      {/if}
    {/snippet}
  </ServiceList>

  {#snippet emptyAddUseCases()}
    {@render addUseCases("services-empty-add-use-cases")}
  {/snippet}

  {#if systemServices.containers.length > 0}
    <div class="mt-10">
      <ServiceList
        groups={systemServices.containers}
        title={tr("ui.services.systemServices")}
        countLabel={tr(
          "ui.services.observedTechnicalComponentsWithoutApplication",
        )}
        emptyTitle={tr("ui.services.noSystemServices")}
        emptyBody={tr("ui.services.unclassifiedRuntimeComponentsAppearHere")}
        display="adaptive"
        testId="system-service-list"
        cardTestId="system-service-card"
      />
    </div>
  {/if}
{/if}

{#if registryError}
  <div
    class="flex gap-3 rounded-lg border border-warning/30 bg-warning/10 p-4 text-sm text-warning animate-in fade-in"
    role="status"
    data-testid="registry-services-warning"
  >
    <AlertTriangle class="mt-0.5 h-5 w-5 shrink-0 text-warning" />
    <div class="min-w-0">
      <p class="font-semibold">
        {tr("ui.services.applicationManagementIsTemporarilyUnavailable")}
      </p>
      <p class="mt-1 text-warning/80">
        {tr("ui.services.anyRuntimeInventoryShownAbove")}
      </p>
      <p class="mt-2 break-words font-mono text-xs text-warning/70">
        {registryError}
      </p>
      <Button
        variant="secondary"
        size="sm"
        class="mt-3"
        onclick={onRetryManagement}
      >
        {tr("ui.services.retryManagementData")}
      </Button>
    </div>
  </div>
{/if}
