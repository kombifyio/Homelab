<script lang="ts" module>
  /** Default rows of app lines per server. */
  const TILE_ROWS = 3;
</script>

<!--
  One server of the Dashboard, drawn on the surface and not as a plate: its
  name (wrapping, never cut), its status in words, where it runs, and CPU,
  RAM and disk as quiet meters; under it its apps as package ApplicationCard
  lines separated by hairlines. Servers are separated by one hairline.
-->
<script lang="ts">
  import { formatPercent, tr } from "#lib/i18n.svelte.js";
  import type { Snippet } from "svelte";
  import { Ellipsis } from "@lucide/svelte";
  import NodeAppIcon from "#lib/components/dashboard/NodeAppIcon.svelte";
  import NodeAppTile from "#lib/components/dashboard/NodeAppTile.svelte";
  import NodeMessageLine from "#lib/components/dashboard/NodeMessageLine.svelte";
  import OverlayPanel from "#lib/components/ui/OverlayPanel.svelte";
  import GuardBadge from "#lib/components/guard/GuardBadge.svelte";
  import {
    meterTone,
    nodeStatusSummary,
    type NodeStatusTone,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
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
     * Rows of app lines before the rest folds behind "+ N more".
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

  // The apps grow to at most `tileRows` rows (three by default). A server
  // whose apps would need more than two rows of lines shows them as a compact
  // launcher grid of app icons instead, at most two rows of them. When the
  // apps do not fit, the last cell expands the list in place. Platform
  // services stay on the server's own service list.
  const TILE_MIN_REM = 15;
  const ICON_MIN_REM = 5.5;
  const TILE_GAP_PX = 24;
  const ICON_GAP_PX = 2;
  const FULL_TILE_ROWS = 2;
  const ICON_ROWS = 2;
  let tileAreaWidth = $state(0);
  let expanded = $state(false);
  let menuAnchor = $state<HTMLButtonElement | null>(null);
  let showMenu = $state(false);

  function columnsFor(minRem: number, gapPx: number, fallback: number): number {
    if (tileAreaWidth <= 0) return fallback;
    const rem =
      parseFloat(getComputedStyle(document.documentElement).fontSize) || 16;
    const tile = minRem * rem;
    return Math.max(1, Math.floor((tileAreaWidth + gapPx) / (tile + gapPx)));
  }
  const tileColumns = $derived(columnsFor(TILE_MIN_REM, TILE_GAP_PX, 2));
  const compact = $derived(node.apps.length > tileColumns * FULL_TILE_ROWS);
  const columns = $derived(
    compact ? columnsFor(ICON_MIN_REM, ICON_GAP_PX, 6) : tileColumns,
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
  const LAMP: Record<NodeStatusTone, string> = {
    ok: "bg-success",
    warn: "bg-warning",
    error: "bg-destructive",
    info: "bg-info",
    off: "bg-muted-foreground/40",
  };
  const TEXT: Record<NodeStatusTone, string> = {
    ok: "text-success",
    warn: "text-warning",
    error: "text-destructive",
    info: "text-info",
    off: "text-muted-foreground",
  };
  const summary = $derived(nodeStatusSummary(node.axes));
  const factLine = $derived(
    [node.role, node.kit, node.placement].filter(Boolean).join(" · "),
  );
  const shownAddress = $derived(
    node.address && node.address !== "not reported" ? node.address : "",
  );
</script>

{#snippet noDetails()}{/snippet}

<section
  class="flex shrink-0 flex-col gap-2.5 border-b border-border/60 pb-4 last:border-b-0"
  data-testid="node-row"
  data-node-id={node.nodeId}
  aria-label={node.name}
>
  <div class="flex flex-wrap items-start justify-between gap-x-8 gap-y-3">
    <div class="flex min-w-0 flex-1 basis-64 flex-col gap-1">
      <div class="flex min-w-0 items-start gap-2">
        <a
          href={detailsHref}
          draggable={false}
          class="min-w-0 flex-1 text-[17px] leading-snug font-bold tracking-tight [overflow-wrap:anywhere] text-foreground hover:text-primary focus-visible:outline-2 focus-visible:outline-primary"
          data-testid="node-row-name">{node.name}</a
        >
        {#if actions}
          <button
            bind:this={menuAnchor}
            type="button"
            class="-mt-1 -me-1.5 inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground focus-visible:outline-2 focus-visible:outline-primary md:h-8 md:w-8"
            aria-haspopup="true"
            aria-expanded={showMenu}
            aria-label={tr("ui.nodeActions.menu", { node: node.name })}
            title={tr("ui.nodeActions.menu", { node: node.name })}
            data-testid="node-actions-toggle"
            onclick={() => (showMenu = !showMenu)}
          >
            <Ellipsis class="h-4 w-4" aria-hidden="true" />
          </button>
        {/if}
      </div>
      <span
        class="inline-flex items-center gap-1.5 text-xs font-medium {TEXT[
          summary.tone
        ]}"
        title={summary.detail}
        data-testid="node-row-status"
      >
        <span class="h-2 w-2 shrink-0 rounded-full {LAMP[summary.tone]}"></span>
        {summary.label}
        <span class="sr-only">({summary.detail})</span>
      </span>
      {#if factLine || shownAddress}
        <p
          class="text-xs text-muted-foreground [overflow-wrap:anywhere]"
          data-testid="node-row-facts"
        >
          {factLine}{#if shownAddress}<span
              class="font-mono text-[11px] text-muted-foreground/80"
              >{factLine ? " · " : ""}{shownAddress}</span
            >{/if}
        </p>
      {/if}
      {#if node.canonical}
        <div class="mt-0.5 flex min-h-[22px] items-center">
          <GuardBadge
            server={node.canonical}
            capabilities={node.server?.capabilities}
            href={detailsHref}
          />
        </div>
      {/if}
    </div>

    <div class="grid w-full grid-cols-3 gap-4 sm:w-72">
      {#each meters as meter (meter.label)}
        {@const tone = meterTone(meter.value)}
        <div class="flex min-w-0 flex-col gap-1">
          <span class="text-[11px] text-muted-foreground">
            {meter.label}
            {#if meter.value === null}
              <span aria-hidden="true">–</span><span class="sr-only"
                >{tr("actors.state.unknown")}</span
              >
            {:else}
              {formatPercent(meter.value, 1)}
            {/if}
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

  <div class="flex min-w-0 flex-col">
    <div
      id={tilesId}
      class="grid content-start {compact ? 'gap-0.5' : 'gap-x-6 gap-y-0'} {node
        .apps.length === 0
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
            ? 'min-h-[3.75rem] flex-col gap-0.5 text-[11px]'
            : 'min-h-11 text-xs'} items-center justify-center rounded-lg font-medium text-primary hover:bg-muted/40 focus-visible:outline-2 focus-visible:outline-primary"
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
        class="text-sm text-muted-foreground"
        data-testid="node-row-no-apps"
      >
        {tr("ui.node.noApps")}
      </p>
    {/if}
  </div>

  <!-- Only a Node with something to say spends a line on it. -->
  {#if messages.length > 0}
    <NodeMessageLine
      {messages}
      details={messageDetails ?? noDetails}
      label={tr("ui.nodeMessage.panel", { node: node.name })}
    />
  {/if}
</section>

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
