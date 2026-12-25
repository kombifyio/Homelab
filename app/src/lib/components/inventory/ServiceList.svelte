<script lang="ts">
  import { tr, trn } from "#lib/i18n.svelte.js";
  import type { Snippet } from "svelte";
  import { Box, Server } from "@lucide/svelte";
  import {
    ServiceCard,
    ServiceCardCompact,
    type ServiceCardAction,
    type ServiceCardActions,
    type ServiceMetric,
    type ServicePlacement,
    type ServiceStatusKind,
    type ServiceUpdate,
  } from "@kombiverselabs/ui/service";
  import { EmptyState } from "@kombiverselabs/ui/states";
  import BrandLogoIcon from "#lib/components/BrandLogoIcon.svelte";
  import BrandLogoScope from "#lib/components/BrandLogoScope.svelte";
  import { serviceCardLabels } from "#lib/service-card-adapter.js";

  export interface ServiceListItem extends ServiceCardActions {
    id: string;
    name: string;
    meta: string;
    /**
     * Capability-driven card actions (backend allowed_actions). Takes
     * precedence over the deprecated per-callback fields when present.
     */
    actions?: ServiceCardAction[];
    /** Desired lifecycle state — renders the drift chip/dot with observedState. */
    desiredState?: string;
    /** Observed lifecycle state — renders the drift chip/dot with desiredState. */
    observedState?: string;
    description?: string;
    address?: string;
    addressUnavailableReason?: string;
    detailsHref?: string;
    placement: ServicePlacement;
    status: ServiceStatusKind;
    statusLabel?: string;
    statusMessage?: string;
    managementLabel?: string;
    metrics?: ServiceMetric[];
    /** Stable key for the real runtime target, not necessarily a server. */
    runtimeTargetId: string;
    /* Row facts consumed by the detail sheet — the card no longer renders
     * them (the fact wall moved off the card, 2026-08-30). */
    freshnessLabel?: string;
    sourceLabel?: string;
    workflowLabel?: string;
    /** Human label supplied by the authoritative read model when available. */
    targetLabel?: string;
    targetKind?: "server" | "managed_workload" | "unknown" | string;
    /** Vendor domain whose mirrored icon backs the logo; empty keeps the generic glyph. */
    logoDomain?: string;
    /** The logo image (override, recognition or vendor icon); the glyph icon stays the fallback if it fails. */
    logoSrc?: string;
    /** Measured installed version, rendered as a chip by the title. */
    version?: string;
    /** Measured available update; renders the update strip. */
    update?: ServiceUpdate;
    /** Card class of the strip tone, e.g. kf-update-security. */
    updateClass?: string;
    /** Owner guardrail engaged on the whole item. */
    locked?: boolean;
    lockedReason?: string;
    /** Attention services use the detailed standard card in adaptive lists. */
    attention?: boolean;
  }

  export interface ServiceListGroup {
    id: string;
    name: string;
    meta?: string;
    targetKind?: "server" | "managed_workload" | "unknown" | string;
    items: ServiceListItem[];
  }

  interface Props {
    groups: ServiceListGroup[];
    title?: string;
    countLabel?: string;
    /** False where the caller already names the list, e.g. on a closed line. */
    heading?: boolean;
    emptyTitle: string;
    emptyBody: string;
    /** The empty state's next step, e.g. adding use cases. */
    emptyAction?: Snippet;
    display?: "detailed" | "adaptive";
    testId?: string;
    cardTestId?: string;
    children?: Snippet<[ServiceListItem]>;
  }

  let {
    groups,
    title = tr("ui.serviceList.servicesByRuntimeTarget"),
    countLabel,
    heading = true,
    emptyTitle,
    emptyBody,
    emptyAction,
    display = "detailed",
    testId = "runtime-service-list",
    cardTestId = "runtime-service-card",
    children,
  }: Props = $props();

  let total = $derived(
    groups.reduce((sum, group) => sum + group.items.length, 0),
  );
</script>

{#snippet detailedCard(item: ServiceListItem)}
  {@const cardProps = {
    name: item.name,
    description: item.description || item.meta,
    address: item.address,
    addressUnavailableReason: item.addressUnavailableReason,
    detailsHref: item.detailsHref,
    icon: BrandLogoIcon,
    logoSrc: item.logoSrc,
    version: item.version,
    update: item.update,
    class: item.updateClass,
    labels: serviceCardLabels(),
    locked: item.locked,
    lockedReason: item.lockedReason,
    placement: item.placement,
    status: item.status,
    statusLabel: item.statusLabel,
    statusMessage: item.statusMessage,
    managementLabel: item.managementLabel,
    metrics: item.metrics,
    actions: item.actions,
    desiredState: item.desiredState,
    observedState: item.observedState,
    onOpen: item.onOpen,
    onLogs: item.onLogs,
    onEdit: item.onEdit,
    onFreeze: item.onFreeze,
    onUnfreeze: item.onUnfreeze,
    onUpdate: item.onUpdate,
    onRestart: item.onRestart,
    onInfo: item.onInfo,
  }}
  <BrandLogoScope domain={item.logoDomain || ""}>
    <div data-testid={cardTestId} data-service-id={item.id}>
      {#if children}
        <ServiceCard {...cardProps}>
          {#snippet footer()}
            {@render children(item)}
          {/snippet}
        </ServiceCard>
      {:else}
        <ServiceCard {...cardProps} />
      {/if}
    </div>
  </BrandLogoScope>
{/snippet}

{#snippet compactCard(item: ServiceListItem)}
  <BrandLogoScope domain={item.logoDomain || ""}>
    <div data-testid={cardTestId} data-service-id={item.id}>
      <ServiceCardCompact
        name={item.name}
        meta={item.meta}
        icon={BrandLogoIcon}
        logoSrc={item.logoSrc}
        placement={item.placement}
        status={item.status}
        statusLabel={item.statusLabel}
        managementLabel={item.managementLabel}
        locked={item.locked}
        lockedReason={item.lockedReason}
        actions={item.actions}
        desiredState={item.desiredState}
        observedState={item.observedState}
        showGrip={false}
        labels={serviceCardLabels()}
        onOpen={item.onOpen}
        onLogs={item.onLogs}
        onRestart={item.onRestart}
      />
    </div>
  </BrandLogoScope>
{/snippet}

<!-- Boxless section (operator direction 2026-08-19): heading and service
     tiles directly on the page ground — no wrapper container card. -->
<section data-testid={testId} aria-label={title}>
  <!-- An empty list says so once: its heading and count would repeat it. -->
  {#if heading && total > 0}
    <div class="mb-4">
      <h2 class="text-base font-semibold text-foreground">{title}</h2>
      <p class="mt-1 text-xs text-muted-foreground">
        {countLabel || trn("ui.inventory.serviceCount", total)}
      </p>
    </div>
  {/if}

  {#if total === 0}
    <EmptyState
      title={emptyTitle}
      description={emptyBody}
      actions={emptyAction}
    />
  {:else}
    <div class="space-y-4">
      {#each groups as group (group.id)}
        <!-- Groups separate with a hairline, not a nested box. -->
        <section
          class="border-t border-border/40 pt-4 first:border-t-0 first:pt-0"
          data-testid="runtime-service-group"
          data-runtime-target-id={group.id}
        >
          <div class="mb-3 flex items-start justify-between gap-3">
            <div class="min-w-0">
              <div class="flex items-center gap-2">
                {#if group.targetKind === "server"}
                  <Server class="h-4 w-4 shrink-0 text-primary" />
                {:else}
                  <Box class="h-4 w-4 shrink-0 text-primary" />
                {/if}
                <h3 class="truncate text-sm font-semibold text-foreground">
                  {group.name}
                </h3>
              </div>
              {#if group.meta}
                <p class="mt-1 truncate text-xs text-muted-foreground">
                  {group.meta}
                </p>
              {/if}
            </div>
            <span class="shrink-0 text-xs text-muted-foreground">
              {trn("ui.inventory.serviceCount", group.items.length)}
            </span>
          </div>

          {#if display === "adaptive"}
            {@const attentionItems = group.items.filter(
              (item) => item.attention,
            )}
            {@const normalItems = group.items.filter((item) => !item.attention)}
            {#if attentionItems.length > 0}
              <div class="mb-3 grid grid-cols-1 gap-3 md:grid-cols-2 xl:grid-cols-3">
                {#each attentionItems as item (item.id)}
                  {@render detailedCard(item)}
                {/each}
              </div>
            {/if}
            {#if normalItems.length > 0}
              <div
                class="grid grid-cols-1 gap-2 sm:grid-cols-2 lg:grid-cols-3 2xl:grid-cols-4"
              >
                {#each normalItems as item (item.id)}
                  {@render compactCard(item)}
                {/each}
              </div>
            {/if}
          {:else}
            <!-- Up to four tiles side by side on wide screens; the tiles stay
                 compact instead of stretching (operator direction 2026-08-19).
                 `grid-cols-1` (a minmax(0, 1fr) track) keeps a long status
                 chip from widening the single phone column past the screen. -->
            <div
              class="grid grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-3 2xl:grid-cols-4"
            >
              {#each group.items as item (item.id)}
                {@render detailedCard(item)}
              {/each}
            </div>
          {/if}
        </section>
      {/each}
    </div>
  {/if}
</section>
