<script lang="ts">
  import type { Snippet } from "svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import NodeMessageLine from "#lib/components/dashboard/NodeMessageLine.svelte";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import {
    meterTone,
    nodeStatusSummary,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
  import type { CpuSeries } from "#lib/dashboard/strata.js";
  import StrataNodeLane from "./StrataNodeLane.svelte";
  import {
    nodeFacts,
    nodeTone,
    ringDashArray,
    TONE_VAR,
    type Rollout,
  } from "./strata-helpers.js";

  interface Props {
    node: NodeView;
    cpu: CpuSeries | undefined;
    now: number;
    rollout: Rollout | null;
    nodeHref: (node: NodeView) => string;
    onOpenService: (serviceId: string) => void;
    gaugeTipOpen: boolean;
    onShowGaugeTip: (target: EventTarget | null) => void;
    onHideGaugeTip: () => void;
    messages: NodeMessage[];
    nodeMessageDetails?: Snippet<[NodeView, NodeMessage]>;
  }

  let {
    node,
    cpu,
    now,
    rollout,
    nodeHref,
    onOpenService,
    gaugeTipOpen,
    onShowGaugeTip,
    onHideGaugeTip,
    messages,
    nodeMessageDetails,
  }: Props = $props();

  const tone = $derived(nodeTone(node));
  const status = $derived(nodeStatusSummary(node.axes));
  const address = $derived(
    node.address && node.address !== "not reported" ? node.address : "",
  );
</script>

<article
  class="grid items-center gap-3 border-b border-border/60 py-2 @2xl:grid-cols-[11rem_minmax(0,1fr)_4.5rem] @2xl:gap-4 @5xl:grid-cols-[15.5rem_minmax(0,1fr)_4.5rem] @5xl:gap-6"
  data-testid="strata-band"
  data-node-id={node.nodeId}
>
  <!-- Row 1: dot and name; row 2: one combined status; row 3:
       role · StackKit · placement. All three axes and the address sit
       in the tooltip and the Node page. -->
  <div class="flex min-w-0 flex-col gap-1">
    <div class="flex min-w-0 items-center gap-2.5">
      <svg
        width="14"
        height="14"
        viewBox="0 0 14 14"
        class="shrink-0"
        aria-hidden="true"
      >
        <circle class="strata-halo" cx="7" cy="7" r="5" fill={tone} />
        <circle cx="7" cy="7" r="4" fill={tone} />
      </svg>
      <a
        href={nodeHref(node)}
        class="strata-title min-w-0 truncate text-xl font-bold text-foreground no-underline hover:text-primary"
        title={node.name}>{node.name}</a
      >
    </div>
    <!-- The status has a line of its own, so the name keeps the
         full width of the column at every screen size. -->
    <span
      class="truncate ps-6 font-mono text-[10.5px]"
      style={`color:${tone}`}
      title={status.detail}
      data-testid="strata-band-status"
    >
      {status.label}
      <span class="sr-only">({status.detail})</span>
    </span>
    <span
      class="truncate ps-6 text-xs text-muted-foreground"
      title={[nodeFacts(node).join(" · "), address].filter(Boolean).join(" · ")}
      data-testid="strata-band-facts"
    >
      {nodeFacts(node).join(" · ")}
    </span>
  </div>

  <StrataNodeLane
    {node}
    {cpu}
    {now}
    {tone}
    {rollout}
    {nodeHref}
    {onOpenService}
  />

  <!-- Load rings: CPU outside, memory in the middle, disk inside,
       services in the centre. Hover or focus explains each value. -->
  <a
    href={nodeHref(node)}
    class="strata-gauge relative hidden @2xl:block"
    aria-describedby={gaugeTipOpen ? "strata-gauge-tip" : undefined}
    onpointerenter={(event) => onShowGaugeTip(event.currentTarget)}
    onpointerleave={onHideGaugeTip}
    onfocus={(event) => onShowGaugeTip(event.currentTarget)}
    onblur={onHideGaugeTip}
    aria-label={tr("ui.strata.gaugeAria", {
      name: node.name,
      cpu: node.cpu ?? tr("ui.common.unknown"),
      ram: node.ram ?? tr("ui.common.unknown"),
      disk: node.disk ?? tr("ui.common.unknown"),
      services: node.apps.length + node.system.length,
    })}
    data-testid="strata-gauge"
  >
    <svg width="72" height="72" viewBox="0 0 96 96" aria-hidden="true">
      {#each [{ r: 40, v: node.cpu }, { r: 31, v: node.ram }, { r: 22, v: node.disk }] as gauge (gauge.r)}
        <circle
          cx="48"
          cy="48"
          r={gauge.r}
          fill="none"
          stroke="var(--color-muted)"
          stroke-width="5"
        />
        {#if gauge.v !== null}
          <circle
            cx="48"
            cy="48"
            r={gauge.r}
            fill="none"
            stroke={gauge.r === 31
              ? "var(--color-info)"
              : TONE_VAR[meterTone(gauge.v)]}
            stroke-width="5"
            stroke-linecap="round"
            stroke-dasharray={ringDashArray(gauge.r, gauge.v)}
            transform="rotate(-90 48 48)"
          />
        {/if}
      {/each}
      <!-- Every service placed on the Node, apps and platform
           alike, so the rings add up to the Services stat. -->
      <text
        x="48"
        y="54"
        text-anchor="middle"
        fill="var(--color-muted-foreground)"
        font-size="15"
        font-family="ui-monospace, monospace"
        >{node.apps.length + node.system.length}</text
      >
    </svg>
  </a>
</article>

{#if messages.length > 0}
  <div class="pb-2.5" data-testid="strata-node-notice">
    <NodeMessageLine
      class="rounded-lg border"
      {messages}
      label={tr("ui.nodeMessage.panel", { node: node.name })}
    >
      {#snippet details(message)}
        {@render nodeMessageDetails?.(node, message)}
      {/snippet}
    </NodeMessageLine>
  </div>
{/if}

<style>
  .strata-title {
    letter-spacing: -0.04em;
    /* Only the wrap style: the `text-wrap` shorthand would also reset the
       wrap mode and let a truncated server name break onto two lines. */
    text-wrap-style: balance;
  }
  .strata-halo {
    transform-origin: center;
    transform-box: fill-box;
    animation: strata-breathe 3.2s ease-in-out infinite;
  }
  .strata-gauge {
    border-radius: 999px;
    cursor: help;
    outline: none;
  }
  .strata-gauge:focus-visible {
    box-shadow: 0 0 0 2px var(--color-ring);
  }
  @keyframes strata-breathe {
    0%,
    100% {
      opacity: 0.35;
      transform: scale(1);
    }
    50% {
      opacity: 0;
      transform: scale(2.2);
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .strata-halo {
      animation: none;
    }
  }
</style>
