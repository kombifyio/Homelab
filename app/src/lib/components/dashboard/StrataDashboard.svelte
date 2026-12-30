<script lang="ts">
  import { tr, formatDateTime } from "#lib/i18n.svelte.js";
  import { onMount, type Snippet } from "svelte";

  import type { StackIdentity } from "@kombiverselabs/ui/identity";
  import ClientDownloadMenu from "#lib/components/app-shell/ClientDownloadMenu.svelte";
  import HomelabTitle from "#lib/components/dashboard/HomelabTitle.svelte";
  import { dashboardGreeting } from "#lib/dashboard/greeting.js";
  import type { QuickAction } from "#lib/components/dashboard/KpiQuickAdd.svelte";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import {
    groupNodesByDeployment,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
  import type {
    DeviceEntry,
    PersonEntry,
    SectionState,
  } from "#lib/dashboard/people.js";
  import {
    loadCpuSeries,
    loadTimeline,
    statusSentence,
    type CpuSeries,
    type StatusFacts,
    type Timeline,
  } from "#lib/dashboard/strata.js";
  import {
    buildStatCells,
    computeGaugeTipPosition,
    type GaugeTipState,
    type Rollout,
    type StatKey,
  } from "./strata/strata-helpers.js";
  import StrataStatsRow from "./strata/StrataStatsRow.svelte";
  import StrataNodeBand from "./strata/StrataNodeBand.svelte";
  import StrataDevicesHorizon from "./strata/StrataDevicesHorizon.svelte";
  import StrataTimelineSection from "./strata/StrataTimelineSection.svelte";
  import StrataGaugeTooltip from "./strata/StrataGaugeTooltip.svelte";

  interface Props {
    title: string;
    /** The saved Stack Identity; it becomes the title when present. */
    identity?: StackIdentity | null;
    nodes: NodeView[];
    facts: StatusFacts;
    stats: {
      apps: number;
      appsNote: string;
      alerts: number;
      connected: number;
    };
    rollout: Rollout | null;
    deploymentName: (deploymentId: string) => string;
    nodeHref: (node: NodeView) => string;
    onOpenService: (serviceId: string) => void;
    people: SectionState<PersonEntry>;
    devices: SectionState<DeviceEntry>;
    actions?: Snippet;
    /**
     * The "+" at the end of each figure. When given it replaces `actions`
     * (the separate "Add server" button): Servers adds a server, Services
     * adds apps, Devices links devices and people.
     */
    quickActions?: Partial<Record<StatKey, QuickAction[]>>;
    /** What one Node has to say (e.g. the wizard run's rollout), as one line under its band. */
    nodeMessages?: (node: NodeView) => NodeMessage[];
    /** The details of one message; they open as an overlay on click. */
    nodeMessageDetails?: Snippet<[NodeView, NodeMessage]>;
  }

  let {
    title,
    identity = null,
    nodes,
    facts,
    stats,
    rollout,
    deploymentName,
    nodeHref,
    onOpenService,
    people,
    devices,
    actions,
    quickActions,
    nodeMessages,
    nodeMessageDetails,
  }: Props = $props();

  const groups = $derived(groupNodesByDeployment(nodes, deploymentName));
  const sentence = $derived(statusSentence(facts));
  const anyFederated = $derived(groups.some((group) => group.federated));

  let windowEnd = $state(Date.now());
  let series = $state<Record<string, CpuSeries | undefined>>({});
  let timeline = $state<Timeline | null>(null);
  let timelineFailed = $state(false);
  let gaugeTip = $state<GaugeTipState | null>(null);

  const nodeIdsKey = $derived(
    [...new Set(nodes.map((node) => node.nodeId))].sort().join("\u0000"),
  );

  async function refreshSeries(ids: string[]) {
    const end = new Date();
    windowEnd = end.getTime();
    const results = await Promise.all(
      ids.map(async (id) => [id, await loadCpuSeries(id, end)] as const),
    );
    series = Object.fromEntries(results);
  }

  async function refreshTimeline() {
    try {
      timeline = await loadTimeline();
      timelineFailed = false;
    } catch {
      timelineFailed = true;
    }
  }

  $effect(() => {
    const ids = nodeIdsKey ? nodeIdsKey.split("\u0000") : [];
    if (ids.length > 0) void refreshSeries(ids);
  });

  onMount(() => {
    void refreshTimeline();
    // A 24-hour picture only needs to move every few minutes.
    const timer = setInterval(() => {
      void refreshTimeline();
      const ids = nodeIdsKey ? nodeIdsKey.split("\u0000") : [];
      if (ids.length > 0) void refreshSeries(ids);
    }, 5 * 60_000);
    return () => clearInterval(timer);
  });

  function showGaugeTip(node: NodeView, target: EventTarget | null) {
    const tip = computeGaugeTipPosition(node, target);
    if (tip) gaugeTip = tip;
  }

  function hideGaugeTip() {
    gaugeTip = null;
  }

  const statCells = $derived(buildStatCells(facts, stats, nodes, devices));
  const now = $derived(windowEnd);
  const today = $derived(
    formatDateTime(now, {
      weekday: "long",
      hour: "2-digit",
      minute: "2-digit",
    }),
  );
</script>

<!-- Viewport-bound like Complete: only the bands and the device list scroll. -->
<div
  class="strata relative isolate flex flex-1 flex-col overflow-hidden"
  data-testid="dashboard-strata"
>
  <svg class="strata-grain" aria-hidden="true">
    <filter id="strata-grain-filter">
      <feTurbulence
        type="fractalNoise"
        baseFrequency="0.9"
        numOctaves="2"
        stitchTiles="stitch"
      />
    </filter>
    <rect width="100%" height="100%" filter="url(#strata-grain-filter)" />
  </svg>

  <div class="@container relative flex flex-1 flex-col gap-4">
    <!-- Title on the left, the four figures beside it in one row; only a
         narrow pane (below 42rem) puts the row under the title. -->
    <header
      class="relative flex shrink-0 flex-col gap-3 @2xl:flex-row @2xl:items-end @2xl:justify-between @2xl:gap-8 min-[48rem]:has-[.client-download]:pe-14"
    >
      <!-- The client download at the top right; a phone has it in the top bar. -->
      <div class="absolute end-0 top-0 max-[47.99rem]:hidden">
        <ClientDownloadMenu />
      </div>
      <!-- Below 48rem the fixed menu toggle sits top-left: the title moves
           beside it and the date line is dropped. -->
      <div class="flex min-w-0 flex-1 flex-col gap-1.5">
        <div
          class="hidden items-center gap-3.5 font-mono text-[11px] tracking-[0.18em] text-muted-foreground uppercase min-[48rem]:flex"
        >
          <span>{today}</span>
          <span class="h-px w-12 bg-border"></span>
          <span>{dashboardGreeting()}</span>
        </div>
        <HomelabTitle
          {identity}
          fallback={title}
          class="strata-title max-w-full truncate text-3xl leading-none font-bold text-foreground md:text-4xl"
        />
        {#if sentence}
          <p
            class="max-w-[46rem] truncate text-[13px] leading-snug text-muted-foreground"
            title={sentence}
            data-testid="strata-status"
          >
            {sentence}
          </p>
        {/if}
      </div>
      {#if quickActions}
        <StrataStatsRow {statCells} {quickActions} />
      {:else}
        <div class="flex flex-col items-start gap-2 @2xl:items-end">
          <StrataStatsRow {statCells} {quickActions} />
          {@render actions?.()}
        </div>
      {/if}
    </header>

    <section
      aria-label={tr("ui.dashboard.nodes")}
      class="strata-scroll flex flex-col md:min-h-[9rem] md:flex-initial md:overflow-y-auto"
      data-testid="strata-node-list"
    >
      {#each groups as group (group.key)}
        <div
          class="relative flex shrink-0 flex-col {anyFederated
            ? 'strata-federated'
            : ''}"
          data-testid={group.federated ? "federation-bundle" : undefined}
        >
          {#if group.federated}
            <svg
              class="strata-bracket"
              viewBox="0 0 40 330"
              preserveAspectRatio="none"
              aria-hidden="true"
            >
              <path
                d="M34 6 C 8 6, 14 60, 14 110 C 14 140, 4 150, 2 165 C 4 180, 14 190, 14 220 C 14 270, 8 324, 34 324"
                fill="none"
                stroke-width="1.5"
                vector-effect="non-scaling-stroke"
              />
            </svg>
            <span
              class="strata-bracket-label font-mono text-[10px] tracking-[0.22em] uppercase"
              >{group.label}</span
            >
          {/if}
          {#each group.nodes as node (node.key)}
            <StrataNodeBand
              {node}
              cpu={series[node.nodeId]}
              {now}
              {rollout}
              {nodeHref}
              {onOpenService}
              gaugeTipOpen={gaugeTip?.node.key === node.key}
              onShowGaugeTip={(target) => showGaugeTip(node, target)}
              onHideGaugeTip={hideGaugeTip}
              messages={nodeMessages?.(node) ?? []}
              {nodeMessageDetails}
            />
          {/each}
        </div>
      {/each}
    </section>

    <StrataDevicesHorizon {people} {devices} />

    <StrataTimelineSection {timeline} {timelineFailed} {now} />
  </div>
</div>

{#if gaugeTip}
  <StrataGaugeTooltip tip={gaugeTip} />
{/if}

<style>
  .strata {
    --strata-federation: oklch(0.66 0.17 290);
    margin: -0.5rem;
    padding: 1rem;
    border-radius: var(--radius-card, 1rem);
    background:
      radial-gradient(
        1200px 600px at 12% -10%,
        color-mix(in oklab, var(--color-primary) 16%, transparent),
        transparent 60%
      ),
      radial-gradient(
        900px 500px at 100% 110%,
        color-mix(in oklab, var(--strata-federation) 10%, transparent),
        transparent 60%
      ),
      repeating-linear-gradient(
        90deg,
        color-mix(in oklab, var(--color-foreground) 3%, transparent) 0,
        color-mix(in oklab, var(--color-foreground) 3%, transparent) 1px,
        transparent 1px,
        transparent 120px
      ),
      var(--color-background);
  }
  @media (min-width: 768px) {
    .strata {
      padding: 1.5rem 2.25rem;
    }
  }
  .strata-grain {
    position: absolute;
    inset: 0;
    width: 100%;
    height: 100%;
    opacity: 0.06;
    pointer-events: none;
    z-index: -1;
  }
  .strata-federated {
    margin-left: 2.25rem;
  }
  .strata-bracket {
    position: absolute;
    left: -2.25rem;
    top: 1rem;
    bottom: 1rem;
    width: 1.75rem;
    height: calc(100% - 2rem);
    stroke: var(--strata-federation);
  }
  .strata-bracket-label {
    position: absolute;
    left: -3.4rem;
    top: 50%;
    transform: translateY(-50%) rotate(180deg);
    writing-mode: vertical-rl;
    color: color-mix(
      in oklab,
      var(--strata-federation) 70%,
      var(--color-foreground)
    );
    text-decoration: none;
  }
  .strata-scroll {
    scrollbar-width: thin;
    scrollbar-color: color-mix(
        in oklab,
        var(--color-muted-foreground) 35%,
        transparent
      )
      transparent;
    mask-image: linear-gradient(
      to bottom,
      transparent 0,
      #000 8px,
      #000 calc(100% - 14px),
      transparent 100%
    );
  }
</style>
