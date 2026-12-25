<!--
  Placement board: one column per server, its applications as rows on one
  surface. Every row has a "…" menu with what the backend admits for it
  (Move to…, Add to my homelab, Remove), each disabled with its reason when
  refused; dragging a row onto a column is the fast path for the same move.
  A row drags onto exactly the columns the backend admits as destination; the
  drop asks the page to confirm the move (`onmove`). A container that is not
  part of the homelab yet sits under its own server; dropped on that server's
  homelab area it opens the adoption flow (`onstack`). It cannot move to
  another server before it is part of the homelab.
-->
<script lang="ts">
  import type { Snippet } from "svelte";
  import {
    AlertTriangle,
    ArrowRight,
    Ban,
    ChevronDown,
    ChevronRight,
    Layers,
    Loader2,
    Plus,
    RotateCcw,
  } from "@lucide/svelte";
  import {
    ApplicationCard,
    DEFAULT_ENTITY_LABELS,
    type EntityLabels,
  } from "@kombiverselabs/ui/entity";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import { Button as LinkButton } from "@kombiverselabs/ui/primitives";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import Button from "#lib/components/ui/Button.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import ServerIdentity from "#lib/components/ui/ServerIdentity.svelte";
  import { tr, formatDateTime } from "#lib/i18n.svelte.js";
  import type {
    RegistryMoveIneligibleDestination,
    RegistryServer,
    RegistryService,
  } from "#lib/api/registry.js";
  import type {
    PlacementCard,
    PlacementColumn,
    UnmanagedCard,
  } from "#lib/services/placement.js";
  import {
    placementRowStatus,
    placementServerKey,
  } from "#lib/services/placement.js";
  import { moveIneligibleLabel } from "#lib/services/move-copy.js";
  import type { CockpitRefreshError } from "#lib/monitoring/cockpit-snapshot.js";

  interface Props {
    columns: PlacementColumn[];
    loading: boolean;
    registryError: string | null;
    cockpitStale: boolean;
    cockpitError: CockpitRefreshError | null;
    /** Adding a server: the board's empty state and its trailing affordance. */
    addServerHref: string;
    onretry: () => void;
    onmove: (service: RegistryService, target: RegistryServer) => void;
    onstack: (card: UnmanagedCard) => void;
    cardBadge?: Snippet<[PlacementCard]>;
  }

  let {
    columns,
    loading,
    registryError,
    cockpitStale,
    cockpitError,
    addServerHref,
    onretry,
    onmove,
    onstack,
    cardBadge,
  }: Props = $props();

  const D = DEFAULT_ENTITY_LABELS;
  const rowLabels = $derived<Partial<EntityLabels>>({
    kind: { ...D.kind, application: tr("ui.services.application") },
    application: {
      ...D.application,
      open: tr("entity.app.open"),
      details: tr("entity.app.details"),
      more: tr("entity.app.more"),
      noAddress: tr("ui.servicesApplicationId.noReachableAddressReported"),
      status: { ...D.application.status, unknown: tr("ui.types.unknown") },
    },
  });

  // A container outside the homelab drags only onto its own server.
  let activeUnmanaged = $state<{
    card: UnmanagedCard;
    serverKey: string;
  } | null>(null);
  let collapsed = $state<Record<string, boolean>>({});

  let activeDrag = $state<PlacementCard | null>(null);
  let activeDragServerKey = $state<string | null>(null);
  let blockedHoverServerKey = $state<string | null>(null);

  const accepts = (serverKey: string) =>
    activeDrag?.moveTargetKeys.includes(serverKey) ?? false;

  function isUseCaseSibling(card: PlacementCard): boolean {
    const dragUseCase = activeDrag?.service.move?.use_case;
    if (!dragUseCase || !activeDrag || card.key === activeDrag.key) return false;
    return (
      card.service.kit_deployment_id === activeDrag.service.kit_deployment_id &&
      card.service.server_id === activeDrag.service.server_id &&
      card.service.move?.use_case === dragUseCase
    );
  }

  function isSource(
    card: PlacementCard | null,
    server: RegistryServer,
  ): boolean {
    return (
      card?.service.server_id === server.id &&
      card.service.kit_deployment_id === server.kit_deployment_id
    );
  }

  function ineligibleFor(
    card: PlacementCard | null,
    server: RegistryServer,
  ): RegistryMoveIneligibleDestination | undefined {
    if (!card || isSource(card, server)) return undefined;
    return (
      card.ineligibleByServerKey?.[placementServerKey(server)] ??
      card.ineligibleByServerKey?.[placementServerKey({ id: server.id })] ??
      card.service.move?.ineligible_destinations?.find(
        (entry) =>
          entry.server_id === server.id &&
          (!entry.kit_deployment_id ||
            entry.kit_deployment_id === server.kit_deployment_id),
      )
    );
  }

  /** Why a row cannot move anywhere, when the reason holds for every server. */
  function cardBlockedSummary(card: PlacementCard): string | null {
    if (card.canMove || card.migrating) return null;
    const serviceWide = card.service.move?.ineligible_destinations?.find(
      (entry) =>
        entry.code === "multi_app_use_case" ||
        entry.code === "unsupported_adapter",
    );
    return serviceWide ? moveIneligibleLabel(serviceWide.code) : null;
  }

  function capacityLine(column: PlacementColumn): string {
    const cap = column.capacity;
    if (cap.source === "unknown") return "";
    return [
      // Free space is said only when it was measured; a size alone is no reading.
      cap.storageTotal && cap.storageFree !== undefined
        ? tr("ui.services.capacityStorage", {
            free: cap.storageFree,
            total: cap.storageTotal,
          })
        : "",
      cap.ramTotal && cap.ramUsed !== undefined
        ? tr("ui.services.capacityMemory", {
            used: cap.ramUsed,
            total: cap.ramTotal,
          })
        : "",
    ]
      .filter(Boolean)
      .join(" · ");
  }

  function handleUnmanagedDragStart(
    event: DragEvent,
    card: UnmanagedCard,
    serverKey: string,
  ) {
    if (!card.canStack) {
      event.preventDefault();
      return;
    }
    activeUnmanaged = { card, serverKey };
    if (event.dataTransfer) {
      event.dataTransfer.effectAllowed = "move";
      event.dataTransfer.setData("text/plain", card.runtime.id);
    }
  }

  function handleDragStart(event: DragEvent, card: PlacementCard) {
    if (!card.canMove) {
      event.preventDefault();
      return;
    }
    activeDrag = card;
    blockedHoverServerKey = null;
    if (event.dataTransfer) {
      event.dataTransfer.effectAllowed = "move";
      event.dataTransfer.setData("text/plain", card.service.id || "");
    }
  }

  function endDrag() {
    activeDrag = null;
    activeUnmanaged = null;
    activeDragServerKey = null;
    blockedHoverServerKey = null;
  }

  function handleDragOver(event: DragEvent, server: RegistryServer) {
    const serverKey = placementServerKey(server);
    if (activeUnmanaged) {
      if (activeUnmanaged.serverKey !== serverKey) return;
      event.preventDefault();
      activeDragServerKey = serverKey;
      return;
    }
    if (!activeDrag) return;
    if (accepts(serverKey)) {
      event.preventDefault();
      activeDragServerKey = serverKey;
      blockedHoverServerKey = null;
      return;
    }
    activeDragServerKey = null;
    if (!isSource(activeDrag, server)) {
      blockedHoverServerKey = serverKey;
      if (event.dataTransfer) {
        event.dataTransfer.dropEffect = "none";
      }
    }
  }

  function handleDragLeave() {
    activeDragServerKey = null;
    blockedHoverServerKey = null;
  }

  function handleDrop(event: DragEvent, target: RegistryServer) {
    event.preventDefault();
    const unmanaged = activeUnmanaged;
    const card = activeDrag;
    endDrag();
    if (unmanaged) {
      if (unmanaged.serverKey === placementServerKey(target))
        onstack(unmanaged.card);
      return;
    }
    if (!card || !card.moveTargetKeys.includes(placementServerKey(target)))
      return;
    onmove(card.service, target);
  }
</script>

{#if cockpitStale || cockpitError}
  <p
    class="mb-4 flex items-center gap-2 text-xs text-muted-foreground"
    role={cockpitError ? "alert" : "status"}
    data-testid="placement-cockpit-refresh-state"
  >
    <AlertTriangle class="h-3.5 w-3.5 shrink-0 text-warning" aria-hidden="true" />
    {cockpitError
      ? tr("ui.services.capacityTelemetryRefreshFailed")
      : tr("ui.services.showingLastVerifiedCapacityTelemetry")}
  </p>
{/if}
{#if loading}
  <LoadingNote label={tr("common.loading")} />
{:else if registryError}
  <ErrorCallout
    testId="registry-placement-warning"
    message={tr("ui.services.applicationPlacementIsTemporarilyUnavailable")}
    details={registryError}
    onRetry={onretry}
    retryLabel={tr("ui.services.retryManagementData")}
  />
{:else if columns.length === 0}
  <div data-testid="placement-empty">
    <EmptyState
      title={tr("ui.services.noNodesRegistered")}
      description={tr("ui.services.connectNodesToYourHomelab")}
    >
      {#snippet actions()}
        <span class="contents" data-testid="placement-add-server">
          <LinkButton href={addServerHref} variant="primary">
            <Plus class="h-4 w-4" aria-hidden="true" />
            {tr("ui.services.addServer")}
          </LinkButton>
        </span>
      {/snippet}
    </EmptyState>
  </div>
{:else}
  <div class="placement-board select-none" data-testid="placement-board">
    {#each columns as column (placementServerKey(column.server))}
      {@const server = column.server}
      {@const serverKey = placementServerKey(server)}
      {@const capacity = capacityLine(column)}
      {@const blockedReason = ineligibleFor(activeDrag, server)}
      {@const isBlockedColumn =
        Boolean(activeDrag) &&
        !isSource(activeDrag, server) &&
        !accepts(serverKey)}
      {@const dropping = activeDragServerKey === serverKey}

      <section
        class="placement-column"
        data-drop={dropping
          ? "target"
          : (activeDrag && accepts(serverKey)) ||
              activeUnmanaged?.serverKey === serverKey
            ? "open"
            : isBlockedColumn || (activeUnmanaged && activeUnmanaged.serverKey !== serverKey)
              ? "blocked"
              : undefined}
        data-testid="placement-column"
        data-server-id={server.id}
        data-kit-deployment-id={server.kit_deployment_id}
        data-drop-blocked={isBlockedColumn || undefined}
        ondragover={(e) => handleDragOver(e, server)}
        ondragleave={handleDragLeave}
        ondrop={(e) => handleDrop(e, server)}
        aria-label={tr("ui.services.nodeColumn", { name: server.name })}
      >
        <header class="placement-column-head">
          <ServerIdentity
            size="sm"
            name={server.name}
            href={column.href}
            axes={column.axes}
            facts={column.facts ?? []}
            testId="placement-server"
          />
          {#if capacity}
            <p
              class="mt-1 truncate text-[11px] text-muted-foreground"
              data-testid="placement-server-capacity"
            >
              {capacity}
            </p>
          {/if}
        </header>

        {#if dropping && activeUnmanaged}
          <p class="placement-drop-line" data-tone="open" data-testid="placement-stack-here">
            <Layers class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            {tr("ui.services.stackItHere", { name: activeUnmanaged.card.name })}
          </p>
        {:else if dropping && activeDrag}
          <p class="placement-drop-line" data-tone="open">
            <ArrowRight class="h-3.5 w-3.5 shrink-0 rtl:rotate-180" aria-hidden="true" />
            {#if activeDrag.service.move?.use_case && (activeDrag.service.move.use_case_workloads?.length ?? 0) > 1}
              {tr("ui.services.moveUseCaseHere", {
                useCase: activeDrag.service.move.use_case,
                count: activeDrag.service.move.use_case_workloads?.length ?? 0,
              })}
            {:else}
              {tr("ui.services.moveHere", { name: activeDrag.name })}
            {/if}
          </p>
        {:else if isBlockedColumn && activeDrag}
          <p
            class="placement-drop-line"
            data-tone={blockedHoverServerKey === serverKey ? "refused" : "blocked"}
            role="status"
            data-testid="placement-drop-blocked"
            data-blocked-code={blockedReason?.code ?? "ineligible"}
          >
            <Ban class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            {blockedReason
              ? moveIneligibleLabel(blockedReason.code)
              : tr("applicationMove.ineligible.generic")}
          </p>
        {:else if activeUnmanaged && activeUnmanaged.serverKey !== serverKey}
          <p
            class="placement-drop-line"
            data-tone="blocked"
            data-testid="placement-stack-first"
          >
            <Ban class="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
            {tr("ui.services.stackItFirst")}
          </p>
        {/if}

        {#if column.cards.length > 0}
          <ul class="placement-rows">
            {#each column.cards as card (card.key)}
              {@const service = card.service}
              {@const blockedNote = cardBlockedSummary(card)}
              {@const hasMoveLine = card.migrating || Boolean(card.migrationMessage)}
              <li
                draggable={card.canMove}
                ondragstart={(e) => handleDragStart(e, card)}
                ondragend={endDrag}
                class="placement-row"
                class:cursor-grab={card.canMove}
                data-sibling={isUseCaseSibling(card) || undefined}
                data-status={service.status}
                data-testid="placement-card"
                data-movable={card.canMove}
                data-use-case={service.move?.use_case || undefined}
              >
                <ApplicationCard
                  size="m"
                  name={card.name}
                  logoUrl={card.logoUrl}
                  status={placementRowStatus(card.status, card.statusLabel)}
                  href={card.openHref}
                  menu={card.menu}
                  onDetails={card.onDetails}
                  labels={rowLabels}
                />
                {#if hasMoveLine}
                  {@const moveStatus = card.moveStatus}
                  <div
                    class="placement-row-note"
                    role="status"
                    data-tone={moveStatus?.tone ??
                      (card.migrating ? "active" : "outcome")}
                    data-testid={card.migrating
                      ? "placement-move-status"
                      : moveStatus?.tone === "support"
                        ? "placement-move-support"
                        : moveStatus?.unwind
                          ? "placement-move-unwind"
                          : "placement-move-outcome"}
                  >
                    <p class="flex items-start gap-1.5">
                      {#if card.migrating}
                        <Loader2
                          class="mt-px h-3 w-3 shrink-0 animate-spin"
                          aria-hidden="true"
                        />
                      {:else if moveStatus?.tone === "support"}
                        <AlertTriangle
                          class="mt-px h-3 w-3 shrink-0 text-warning"
                          aria-hidden="true"
                        />
                      {/if}
                      <span>{card.migrationMessage}</span>
                    </p>
                    {#if moveStatus?.unwind && !card.migrating}
                      <Button
                        size="sm"
                        variant="secondary"
                        disabled={moveStatus.submitting}
                        onclick={moveStatus.onunwind}
                        testId="placement-move-unwind-start"
                      >
                        {#if moveStatus.submitting}
                          <Loader2 class="h-3.5 w-3.5 animate-spin" aria-hidden="true" />
                        {:else}
                          <RotateCcw class="h-3.5 w-3.5" aria-hidden="true" />
                        {/if}
                        {tr("applicationMove.unwind.start")}
                      </Button>
                      {#if moveStatus.failure}
                        <p
                          class="text-destructive"
                          data-testid="placement-move-unwind-failure"
                        >
                          {moveStatus.failure}
                        </p>
                      {/if}
                    {/if}
                  </div>
                {/if}
                {@render cardBadge?.(card)}
                {#if blockedNote}
                  <p
                    class="placement-row-note flex items-center gap-1.5"
                    data-testid="placement-card-move-blocked"
                  >
                    <Ban class="h-3 w-3 shrink-0" aria-hidden="true" />
                    <span class="truncate">{blockedNote}</span>
                  </p>
                {/if}
              </li>
            {/each}
          </ul>
        {:else if column.unmanaged.length === 0}
          <p class="py-3 text-sm text-muted-foreground">
            {tr("ui.services.noApplicationsDeployed")}
          </p>
        {/if}

        <a
          class="placement-add"
          href={column.addUseCasesHref}
          draggable={false}
          data-testid="placement-add-use-cases"
        >
          <Plus class="h-4 w-4 shrink-0" aria-hidden="true" />
          {tr("ui.services.addUseCasesHere")}
        </a>

        {#if column.unmanaged.length > 0}
          {@const open = !collapsed[serverKey]}
          <div class="placement-outside" data-testid="placement-unmanaged">
            <button
              type="button"
              class="placement-outside-toggle"
              aria-expanded={open}
              onclick={() => (collapsed[serverKey] = open)}
            >
              {#if open}<ChevronDown class="h-3.5 w-3.5" aria-hidden="true" />{:else}<ChevronRight
                  class="h-3.5 w-3.5 rtl:rotate-180"
                  aria-hidden="true"
                />{/if}
              {tr("ui.services.unmanaged")}
              <span class="ms-auto tabular-nums">{column.unmanaged.length}</span>
            </button>
            {#if open}
              <ul class="placement-rows">
                {#each column.unmanaged as card (card.key)}
                  {@const keptUntil = card.stacked
                    ? card.runtime.adoption?.stack_it?.retain_until
                    : undefined}
                  <li
                    draggable={card.canStack}
                    ondragstart={(e) =>
                      handleUnmanagedDragStart(e, card, serverKey)}
                    ondragend={endDrag}
                    class="placement-row"
                    class:cursor-grab={card.canStack}
                    data-testid="placement-unmanaged-card"
                    data-stackable={card.canStack}
                  >
                    <ApplicationCard
                      size="m"
                      name={card.name}
                      logoUrl={card.logoUrl}
                      status={placementRowStatus(card.status)}
                      href={card.openHref}
                      menu={card.menu}
                      onDetails={card.onDetails}
                      labels={rowLabels}
                    />
                    {#if keptUntil}
                      <p class="placement-row-note">
                        {tr("ui.services.originalKeptShort", {
                          date: formatDateTime(keptUntil, { dateStyle: "short" }),
                        })}
                      </p>
                    {/if}
                  </li>
                {/each}
              </ul>
            {/if}
          </div>
        {/if}
      </section>
    {/each}

    <a
      class="placement-add placement-add-server"
      href={addServerHref}
      draggable={false}
      data-testid="placement-add-server"
    >
      <Plus class="h-4 w-4 shrink-0" aria-hidden="true" />
      {tr("ui.services.addServer")}
    </a>
  </div>
{/if}

<style>
  /*
   * One surface: columns side by side, separated by a hairline, each sharing
   * the width; past what fits the board scrolls sideways. Below the phone
   * breakpoint the columns stack.
   */
  .placement-board {
    display: flex;
    align-items: stretch;
    gap: 0;
    overflow-x: auto;
    padding-block-end: 1rem;
  }
  .placement-column {
    display: flex;
    flex: 1 1 18rem;
    flex-direction: column;
    min-inline-size: 18rem;
    padding-inline: 1.25rem;
    border-radius: 0.5rem;
    outline: 2px solid transparent;
    outline-offset: -2px;
    transition:
      outline-color 150ms ease-out,
      opacity 150ms ease-out;
  }
  .placement-column:first-child {
    padding-inline-start: 0;
  }
  .placement-column + .placement-column {
    border-inline-start: 1px solid var(--border);
  }
  .placement-column[data-drop="open"] {
    outline-color: color-mix(in oklab, var(--primary) 35%, transparent);
    outline-style: dashed;
  }
  .placement-column[data-drop="target"] {
    outline-color: var(--primary);
  }
  .placement-column[data-drop="blocked"] {
    opacity: 0.6;
  }
  .placement-column-head {
    padding-block: 0.25rem 0.75rem;
    border-block-end: 1px solid var(--border);
  }
  .placement-drop-line {
    display: flex;
    align-items: center;
    gap: 0.375rem;
    padding-block: 0.5rem;
    font-size: 12px;
    color: var(--muted-foreground);
  }
  .placement-drop-line[data-tone="open"] {
    color: var(--primary);
    font-weight: 500;
  }
  .placement-drop-line[data-tone="refused"] {
    color: var(--destructive);
  }

  /*
   * The shared application row drawn flat: the card shell's documented
   * --kf-card-* properties turn its plate, wash, glow and lift off, so the
   * rows read as one list divided by hairlines.
   */
  .placement-rows {
    --kf-card-bg: transparent;
    --kf-card-border-color: transparent;
    --kf-card-radius: 0px;
    --kf-card-shadow: none;
    --kf-card-wash: none;
    --kf-card-hairline: none;
    --kf-card-hover-border: transparent;
    --kf-card-hover-glow: none;
    --kf-card-hover-lift: none;
    --kf-card-selected-border: transparent;
    --kf-card-selected-glow: none;
    display: flex;
    flex-direction: column;
  }
  .placement-row {
    padding-block: 0.25rem;
    border-radius: 0.375rem;
  }
  .placement-row + .placement-row {
    border-block-start: 1px solid var(--border);
    border-start-start-radius: 0;
    border-start-end-radius: 0;
  }
  .placement-row:hover,
  .placement-row[data-sibling] {
    background: color-mix(in oklab, var(--foreground) 4%, transparent);
  }
  .placement-row[data-sibling] {
    box-shadow: inset 2px 0 0 var(--primary);
  }
  .placement-row[data-status="archived"] {
    opacity: 0.55;
  }
  .placement-row-note {
    display: grid;
    justify-items: start;
    gap: 0.5rem;
    padding-block: 0 0.5rem;
    padding-inline: 3.25rem 0.5rem;
    font-size: 11px;
    line-height: 1.4;
    color: var(--muted-foreground);
  }
  .placement-row-note[data-tone="active"] {
    color: var(--foreground);
    font-weight: 500;
  }

  .placement-add {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    align-self: flex-start;
    min-block-size: 2.25rem;
    margin-block-start: 0.25rem;
    padding-inline: 0.25rem;
    border-radius: 0.375rem;
    font-size: 13px;
    color: var(--muted-foreground);
    text-decoration: none;
  }
  .placement-add:hover {
    color: var(--foreground);
  }
  .placement-add:focus-visible,
  .placement-outside-toggle:focus-visible {
    outline: 2px solid var(--ring, var(--primary));
    outline-offset: 2px;
  }
  .placement-add-server {
    flex: 0 0 auto;
    align-self: flex-start;
    margin-inline-start: 0.75rem;
    white-space: nowrap;
  }

  .placement-outside {
    margin-block-start: 1rem;
    padding-block-start: 0.75rem;
    border-block-start: 1px solid var(--border);
  }
  .placement-outside-toggle {
    display: flex;
    inline-size: 100%;
    align-items: center;
    gap: 0.375rem;
    min-block-size: 2.25rem;
    font-size: 12px;
    font-weight: 600;
    color: var(--muted-foreground);
  }
  .placement-outside-toggle:hover {
    color: var(--foreground);
  }

  @media (max-width: 47.99rem) {
    .placement-board {
      flex-direction: column;
      overflow-x: visible;
    }
    .placement-column {
      min-inline-size: 0;
      padding-inline: 0;
      padding-block: 1rem;
    }
    .placement-column + .placement-column {
      border-inline-start: 0;
      border-block-start: 1px solid var(--border);
    }
    .placement-add,
    .placement-outside-toggle {
      min-block-size: 2.75rem;
    }
    .placement-add-server {
      margin-inline-start: 0;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .placement-column {
      transition: none;
    }
  }
</style>
