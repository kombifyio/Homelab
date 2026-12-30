<script lang="ts">
  import type {
    RegistryService,
    ServiceRegistryPayload,
  } from "#lib/api/registry.js";
  import type {
    CanonicalService,
    ServiceApplication,
  } from "#lib/api/services.js";
  import ApplicationDetailSheet from "#lib/components/dashboard/ApplicationDetailSheet.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import { formatDate, stateLabel, tr, trn } from "#lib/i18n.svelte.js";
  import type { AppAction } from "#lib/services/application-actions.js";
  import type { ServiceActionTracker } from "#lib/services/service-action-tracker.svelte.js";
  import type { ServiceDetailTab } from "@kombiverselabs/ui/service";
  import { Trash2 } from "@lucide/svelte";
  import {
    homelabMembership,
    serviceCardStatus,
  } from "./inventory-projections.js";
  import { applicationLabel } from "./move-helpers.js";
  import type { BoardMove, RuntimeServiceRow } from "./types.js";

  interface Props {
    open: boolean;
    saving: boolean;
    registry: ServiceRegistryPayload;
    serviceApplications: ServiceApplication[];
    boardMoves: Record<string, BoardMove>;
    detailRow?: RuntimeServiceRow;
    detailRuntimeService?: CanonicalService;
    detailRegistryService?: RegistryService;
    detailApplication?: ServiceApplication;
    detailMembers: CanonicalService[];
    detailAppActions: AppAction[];
    tracker: ServiceActionTracker;
    tab?: ServiceDetailTab;
    onclose: () => void;
    onOpenStackedOriginal: (
      service: CanonicalService,
      mode: "restore_original" | "release_original",
    ) => void;
    onRemoveOld: (serviceId: string) => void;
  }

  let {
    open,
    saving,
    registry,
    serviceApplications,
    boardMoves,
    detailRow,
    detailRuntimeService,
    detailRegistryService,
    detailApplication,
    detailMembers,
    detailAppActions,
    tracker,
    tab = $bindable<ServiceDetailTab>("overview"),
    onclose,
    onOpenStackedOriginal,
    onRemoveOld,
  }: Props = $props();

  const detailStackIt = $derived(detailRow?.runtime.adoption?.stack_it);
</script>

{#snippet sheetExtras()}
  {#if detailRuntimeService && detailStackIt?.state === "stacked"}
    <div class="py-2.5 text-sm" data-testid="stacked-original">
      <p class="text-muted-foreground">
        {detailStackIt.retain_until
          ? tr("ui.services.originalKeptUntil", {
              date: formatDate(detailStackIt.retain_until),
            })
          : tr("ui.services.originalKept")}
      </p>
      <div class="mt-2 flex flex-wrap gap-2">
        <Button
          variant="secondary"
          size="sm"
          disabled={!detailStackIt.restore_available}
          onclick={() =>
            onOpenStackedOriginal(detailRuntimeService, "restore_original")}
          testId="restore-original">{tr("ui.services.restoreOriginal")}</Button
        >
        <Button
          variant="destructive"
          size="sm"
          disabled={!detailStackIt.release_original_available}
          onclick={() =>
            onOpenStackedOriginal(detailRuntimeService, "release_original")}
          testId="remove-original">{tr("ui.services.removeOriginal")}</Button
        >
      </div>
    </div>
  {/if}
  {#if detailRegistryService?.status === "archived"}
    <div class="py-2.5">
      <Button
        variant="destructive"
        size="sm"
        onclick={() => onRemoveOld(detailRegistryService.id!)}
        disabled={saving}
      >
        <Trash2 class="h-3.5 w-3.5" />
        {tr("ui.services.removeOldCopy")}
      </Button>
    </div>
  {/if}
{/snippet}

{#if open}
  <ApplicationDetailSheet
    {open}
    {onclose}
    service={detailRuntimeService}
    members={detailMembers}
    nodeName={detailRow?.targetLabel ||
      detailRow?.runtimeTargetName ||
      detailRegistryService?.server_name}
    {tracker}
    actions={detailAppActions}
    status={detailRow?.status ||
      (detailRegistryService
        ? serviceCardStatus(
            registry,
            serviceApplications,
            boardMoves,
            detailRegistryService,
          )
        : undefined)}
    statusLabel={detailRow?.statusLabel}
    operationLabel={detailRow?.workflowLabel}
    applicationHref={detailApplication
      ? `/services/${encodeURIComponent(detailApplication.application_id)}`
      : undefined}
    applicationLabel={detailApplication
      ? `${detailApplication.display_name} · ${trn("ui.services.componentCount", detailApplication.components.length)}`
      : undefined}
    fallback={!detailRuntimeService && detailRegistryService
      ? {
          name: applicationLabel(detailRegistryService),
          facts: [
            {
              label: tr("ui.serviceSheet.fact.status"),
              value: stateLabel(detailRegistryService.status),
            },
            ...(detailRegistryService.server_name
              ? [
                  {
                    label: tr("ui.serviceSheet.fact.server"),
                    value: detailRegistryService.server_name,
                  },
                ]
              : []),
            {
              label: tr("ui.serviceSheet.fact.homelab"),
              value: homelabMembership(detailRegistryService.management_state),
            },
          ],
        }
      : undefined}
    operationsExtra={sheetExtras}
    bind:tab
  />
{/if}
