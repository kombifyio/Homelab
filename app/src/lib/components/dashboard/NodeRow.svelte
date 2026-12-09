<script lang="ts" module>
  /** Default rows of app tiles per server card. */
  const TILE_ROWS = 3;
</script>

<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import type { Snippet } from "svelte";
  import { Ellipsis } from "@lucide/svelte";
  import NodeAppIcon from "#lib/components/dashboard/NodeAppIcon.svelte";
  import NodeAppTile from "#lib/components/dashboard/NodeAppTile.svelte";
  import NodeMessageLine from "#lib/components/dashboard/NodeMessageLine.svelte";
  import OverlayPanel from "#lib/components/ui/OverlayPanel.svelte";
  import GuardBadge from "#lib/components/guard/GuardBadge.svelte";
  import ServerIdentity from "#lib/components/ui/ServerIdentity.svelte";
  import { meterTone, type NodeView } from "#lib/dashboard/homelab-model.js";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";

  interface Props {
    node: NodeView;
    detailsHref: string;
    onOpenService: (serviceId: string) => void;
    /** What this Node has to say; shown as one fixed status line. */
    messages?: readonly NodeMessage[];
    /** The details of one message; they open as an overlay on click. */
    messageDetails?: Snippet<[NodeMessage]>;
    /** Node-scoped controls (assign, managed-runtime actions); opened from the menu. */
    actions?: Snippet;
    /**
     * Rows of app tiles before the rest folds behind "+ N more".
     * `Infinity` lists every app (a single-server homelab, where the
     * Dashboard is the app launcher).
     */
    tileRows?: number;
  }

  let {
    node,
    detailsHref,
    onOpenService,
    messages = [],
    messageDetails,
    actions,
    tileRows = TILE_ROWS,
  }: Props = $props();

  // A card is only as tall as its content: the app tiles grow to at most
  // `tileRows` rows (three by default) beside the server facts, so many
  // servers fit on one page. A server whose apps would need more than two
  // rows of full tiles shows them as a compact launcher grid of app icons
  // instead, at most two rows of them. When the apps do not fit, the last
  // cell expands the card in place to list the rest. Platform services stay
  // on the server's own service list.
  const TILE_MIN_REM = 13;
  const ICON_MIN_REM = 5.5;
  const TILE_GAP_PX = 6;
  const FULL_TILE_ROWS = 2;
  const ICON_ROWS = 2;
  let tileAreaWidth = $state(0);
  let expanded = $state(false);
  let menuAnchor = $state<HTMLButtonElement | null>(null);
  let showMenu = $state(false);

  function columnsFor(minRem: number, fallback: number): number {
    if (tileAreaWidth <= 0) return fallback;
    const rem =
      parseFloat(getComputedStyle(document.documentElement).fontSize) || 16;
    const tile = minRem * rem;
    return Math.max(
      1,
      Math.floor((tileAreaWidth + TILE_GAP_PX) / (tile + TILE_GAP_PX)),
    );
  }
  const tileColumns = $derived(columnsFor(TILE_MIN_REM, 2));
  const compact = $derived(node.apps.length > tileColumns * FULL_TILE_ROWS);
  const columns = $derived(
    compact ? columnsFor(ICON_MIN_REM, 6) : tileColumns,
  );
  const rows = $derived(
    compact ? Math.min(ICON_ROWS, Math.max(1, tileRows)) : tileRows,
  );
  // A single-server homelab lists every app (`tileRows` is `Infinity`).
  const baseCapacity = $derived(
    tileRows === Infinity ? Infinity : columns * Math.max(1, rows),
  );
  const collapsible = $derived(node.apps.length > baseCapacity);
  const shown = $derived(
    !collapsible || expanded ? node.apps.length : baseCapacity - 1,
  );
  const visibleApps = $derived(node.apps.slice(0, shown));
  const hiddenCount = $derived(node.apps.length - shown);
  const tilesId = $derived(`node-row-apps-${node.key}`);

  const meters = $derived([
    { label: "CPU", value: node.cpu },
    { label: "RAM", value: node.ram },
    { label: tr("ui.stacksIdServersServerId.disk"), value: node.disk },
  ]);
  const toneClass: Record<string, string> = {
    ok: "bg-success",
    warn: "bg-warning",
    error: "bg-destructive",
    off: "bg-muted-foreground/40",
  };
</script>

{#snippet noDetails()}{/snippet}

{#snippet menuToggle()}
  <button
    bind:this={menuAnchor}
    type="button"
    class="-my-1 -mr-1.5 inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground focus-visible:outline-2 focus-visible:outline-primary"
    aria-haspopup="true"
    aria-expanded={showMenu}
    aria-label={tr("ui.nodeActions.menu", { node: node.name })}
    title={tr("ui.nodeActions.menu", { node: node.name })}
    data-testid="node-actions-toggle"
    onclick={() => (showMenu = !showMenu)}
  >
    <Ellipsis class="h-4 w-4" aria-hidden="true" />
  </button>
{/snippet}

<article
  data-kx="plate"
  class="grid shrink-0 overflow-hidden md:grid-cols-[17.5rem_minmax(0,1fr)]"
  data-testid="node-row"
  data-node-id={node.nodeId}
>
  <div
    class="flex min-w-0 flex-col gap-1.5 border-b border-border bg-muted/20 px-3.5 py-2.5 md:border-r md:border-b-0"
  >
    <ServerIdentity
      size="md"
      testId="node-row"
      name={node.name}
      href={detailsHref}
      axes={node.axes}
      facts={[node.role, node.kit, node.placement]}
      address={node.address}
      trailing={actions ? menuToggle : undefined}
    />
    <div class="-mt-0.5 flex h-[22px] items-center">
      {#if node.canonical}
        <GuardBadge
          server={node.canonical}
          capabilities={node.server?.capabilities}
          href={detailsHref}
        />
      {/if}
    </div>
    <div class="grid grid-cols-3 gap-2">
      {#each meters as meter (meter.label)}
        {@const tone = meterTone(meter.value)}
        <div class="flex min-w-0 flex-col gap-1">
          <span class="text-[11px] text-muted-foreground">
            {meter.label}
            {meter.value === null ? "n/a" : `${Number(meter.value.toFixed(1))}%`}
          </span>
          <span class="h-1 overflow-hidden rounded-full bg-muted">
            <span
              class="block h-1 rounded-full {toneClass[tone]}"
              style={`width: ${meter.value ?? 0}%`}
            ></span>
          </span>
        </div>
      {/each}
    </div>
  </div>

  <div class="flex min-w-0 flex-col overflow-hidden p-2">
    <div
      id={tilesId}
      class="grid content-start {compact ? 'gap-0.5' : 'gap-1.5'} {node.apps
        .length === 0
        ? 'hidden'
        : ''}"
      style:grid-template-columns="repeat({columns}, minmax(0, 1fr))"
      data-density={compact ? "compact" : "full"}
      data-testid="node-row-apps"
      bind:clientWidth={tileAreaWidth}
    >
      {#each visibleApps as service (service.id)}
        {#if compact}
          <NodeAppIcon {node} {service} {onOpenService} />
        {:else}
          <NodeAppTile {node} {service} {onOpenService} />
        {/if}
      {/each}
      {#if collapsible}
        <button
          type="button"
          class="flex {compact
            ? 'm-1 min-h-[3.75rem] flex-col gap-0.5 text-[11px]'
            : 'h-[3.25rem] text-xs'} items-center justify-center rounded-lg border border-dashed border-border font-medium text-primary hover:border-primary/40 hover:bg-muted/40 focus-visible:outline-2 focus-visible:outline-primary"
          aria-expanded={expanded}
          aria-controls={tilesId}
          data-testid="node-row-more"
          onclick={() => (expanded = !expanded)}
        >
          {expanded
            ? tr("ui.nodeRow.showLess")
            : tr("ui.nodeRow.moreServices", { count: hiddenCount })}
        </button>
      {/if}
    </div>
    {#if node.apps.length === 0}
      <p
        class="flex flex-1 items-center text-sm text-muted-foreground"
        data-testid="node-row-no-apps"
      >
        {tr("ui.node.noApps")}
      </p>
    {/if}
  </div>

  <!-- Only a Node with something to say spends a line on it. -->
  {#if messages.length > 0}
    <NodeMessageLine
      class="md:col-span-2"
      {messages}
      details={messageDetails ?? noDetails}
      label={tr("ui.nodeMessage.panel", { node: node.name })}
    />
  {/if}
</article>

{#if showMenu && actions}
  <OverlayPanel
    anchor={menuAnchor}
    label={tr("ui.nodeActions.menu", { node: node.name })}
    testId="node-actions-overlay"
    width={340}
    onClose={() => (showMenu = false)}
  >
    <div class="flex flex-col gap-2 p-3" data-testid="node-actions-menu">
      {@render actions()}
    </div>
  </OverlayPanel>
{/if}
