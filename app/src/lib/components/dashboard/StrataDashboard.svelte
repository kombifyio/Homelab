<script lang="ts">
  import {
    tr,
    formatDateTime,
    formatPercent,
    stateLabel,
  } from "#lib/i18n.svelte.js";
  import { onMount, type Snippet } from "svelte";
  import { portal } from "@kombiverselabs/ui/shell";

  import type { StackIdentity } from "@kombiverselabs/ui/identity";
  import HomelabTitle from "#lib/components/dashboard/HomelabTitle.svelte";
  import { dashboardGreeting } from "#lib/dashboard/greeting.js";
  import NodeMessageLine from "#lib/components/dashboard/NodeMessageLine.svelte";
  import ServiceLogo from "#lib/components/dashboard/ServiceLogo.svelte";
  import { EntityAvatar, type EntityIcon } from "@kombiverselabs/ui/entity";
  import KpiQuickAdd, {
    type QuickAction,
  } from "#lib/components/dashboard/KpiQuickAdd.svelte";
  import type { NodeMessage } from "#lib/dashboard/node-messages.js";
  import {
    groupNodesByDeployment,
    meterTone,
    nodeStatusSummary,
    serviceDisplayName,
    serviceState,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
  import {
    deviceGlyph,
    type DeviceEntry,
    type PeopleEntry,
    type PersonEntry,
    type SectionState,
  } from "#lib/dashboard/people.js";
  import {
    cpuCurvePath,
    DAY_MS,
    loadCpuSeries,
    loadTimeline,
    statusSentence,
    type CpuSeries,
    type StatusFacts,
    type Timeline,
  } from "#lib/dashboard/strata.js";
  import { formatClock, formatRelative } from "#lib/dashboard/time.js";

  type StatKey = "servers" | "services" | "devices" | "alerts";

  interface Rollout {
    nodeKey: string;
    label: string;
    progress: number;
  }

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

  let windowEnd = $state(Date.now());
  let series = $state<Record<string, CpuSeries | undefined>>({});
  let timeline = $state<Timeline | null>(null);
  let timelineFailed = $state(false);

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

  const ring = (radius: number, value: number | null) => {
    const circumference = 2 * Math.PI * radius;
    return `${((circumference * (value ?? 0)) / 100).toFixed(1)} ${circumference.toFixed(1)}`;
  };
  const toneVar: Record<string, string> = {
    ok: "var(--color-success)",
    warn: "var(--color-warning)",
    error: "var(--color-destructive)",
    info: "var(--color-info)",
    off: "var(--color-muted-foreground)",
  };
  /** The same tone the server cards show: the design system's axis table. */
  const nodeTone = (node: NodeView) =>
    toneVar[nodeStatusSummary(node.axes).tone];
  let gaugeTip = $state<{ node: NodeView; right: number; top: number } | null>(
    null,
  );
  /** Opens the ring tooltip to the left of the ring, kept inside the window. */
  function showGaugeTip(node: NodeView, target: EventTarget | null) {
    if (!(target instanceof HTMLElement)) return;
    const rect = target.getBoundingClientRect();
    const half = 130;
    const middle = rect.top + rect.height / 2;
    gaugeTip = {
      node,
      right: Math.max(8, window.innerWidth - rect.left + 12),
      top: Math.min(Math.max(middle, half + 8), window.innerHeight - half - 8),
    };
  }
  function hideGaugeTip() {
    gaugeTip = null;
  }
  /** Tooltip rows for the load rings, in ring order, outside in. */
  const gaugeRows = (node: NodeView) =>
    [
      { key: "cpu", label: "CPU", ring: tr("ui.strataDashboard.outerRing"), meaning: tr("ui.strataDashboard.processorLoad"), percent: node.cpu, color: toneVar[meterTone(node.cpu)] },
      { key: "ram", label: tr("ui.stacksIdServersServerId.memory"), ring: tr("ui.strataDashboard.middleRing"), meaning: tr("ui.strataDashboard.memoryInUse"), percent: node.ram, color: "var(--color-info)" },
      { key: "disk", label: tr("ui.stacksIdServersServerId.disk"), ring: tr("ui.strataDashboard.innerRing"), meaning: tr("ui.strataDashboard.storageUsed"), percent: node.disk, color: toneVar[meterTone(node.disk)] },
    ].map((row) => ({
      ...row,
      value: row.percent === null ? tr("ui.time.notReported") : formatPercent(row.percent),
    }));
  const nodeFacts = (node: NodeView) =>
    [...new Set([node.role, node.kit, node.placement].filter(Boolean))];
  // Each bead is 4.25rem wide and centred on its point; the points keep half a
  // bead from both ends, so no bead hangs out of its lane at any width.
  const BEAD_PX = 76;
  let laneWidths = $state<Record<string, number>>({});
  /** How many beads fit the lane; the last slot becomes "+N" when not all do. */
  function beadFit(width: number, count: number) {
    const capacity = width > 0 ? Math.max(2, Math.floor(width / BEAD_PX)) : 6;
    const slots = Math.min(count, Math.min(8, capacity));
    const shown = count > slots ? slots - 1 : count;
    return { slots, shown, hidden: count - shown };
  }
  const beadLeft = (index: number, count: number) =>
    count <= 1
      ? "2.125rem"
      : `calc(2.125rem + (100% - 4.25rem) * ${(index / (count - 1)).toFixed(4)})`;
  const anyFederated = $derived(groups.some((group) => group.federated));

  /** People first, then devices: online ones before the most recently seen. */
  const orbitItems = $derived<PeopleEntry[]>([
    ...(people.state === "ready" ? people.items : []),
    ...[...(devices.state === "ready" ? devices.items : [])].sort(
      (left, right) =>
        Number(right.online === true) - Number(left.online === true) ||
        (Date.parse(right.lastSeen ?? "") || 0) -
          (Date.parse(left.lastSeen ?? "") || 0),
    ),
  ]);
  // Devices and people sit on a shallow arc, one slot of 112 px (92 on a
  // phone) each; the outer slots keep half a slot from the ends, so no label
  // leaves the section. The arc and the entries follow the same curve.
  // The arc grows with the height the page leaves it: the ends keep room
  // for the two label lines under an avatar, the middle rises at most 40 px.
  const HORIZON_LABELS = 50;
  let horizonWidth = $state(0);
  let horizonHeight = $state(84);
  const horizon = $derived.by(() => {
    const width = horizonWidth;
    // A phone gets narrower slots, so three entries still share the arc.
    const slot = width > 0 && width < 480 ? 92 : 112;
    const pad = slot / 2;
    const height = Math.max(84, horizonHeight);
    const base = height - HORIZON_LABELS;
    const rise = Math.min(40, base - 18);
    const horizonY = (x: number) =>
      base - Math.sin(Math.PI * Math.min(1, Math.max(0, x / width))) * rise;
    const count = orbitItems.length;
    const span = Math.max(0, width - 2 * pad);
    const capacity = width > 0 ? Math.max(1, Math.floor(span / slot) + 1) : 0;
    const slots = Math.min(count, capacity);
    const shown = count > slots ? slots - 1 : count;
    const at = (index: number) => {
      const t = slots <= 1 ? 0.5 : index / (slots - 1);
      const x = pad + span * t;
      return { x, y: horizonY(x) };
    };
    const arc =
      width > 0
        ? "M" +
          Array.from({ length: 41 }, (_, step) => {
            const x = (width * step) / 40;
            return `${x.toFixed(1)},${horizonY(x).toFixed(1)}`;
          }).join(" L")
        : "";
    return { slots, shown, hidden: count - shown, at, arc, height, label: slot - 6 };
  });
  const peopleTotal = $derived(
    people.state === "ready" ? people.items.length : 0,
  );
  const devicesTotal = $derived(
    devices.state === "ready" ? devices.items.length : 0,
  );
  const devicesOnline = $derived(
    devices.state === "ready"
      ? devices.items.filter((item) => item.online === true).length
      : 0,
  );
  // Events close together on the 24-hour line share one place: only the
  // first of them is labelled, the rest keep their dot and tooltip.
  const LABEL_GAP_PCT = 14;
  const labelledEvents = $derived.by(() => {
    const labelled = new Set<string>();
    if (!timeline) return labelled;
    let lastPct = -Infinity;
    for (const event of timeline.events.slice(-12)) {
      const pct = ((event.at - (now - DAY_MS)) / DAY_MS) * 100;
      if (pct - lastPct >= LABEL_GAP_PCT) {
        labelled.add(event.id);
        lastPct = pct;
      }
    }
    return labelled;
  });
  const deviceCount = $derived(
    devices.state === "ready" ? String(devices.items.length) : "—",
  );
  const deviceNote = $derived(
    devices.state === "ready"
      ? tr("ui.homelab.onlineCount", {
          count: devices.items.filter((item) => item.online).length,
        })
      : devices.state === "loading"
        ? tr("common.loading")
        : stateLabel("unavailable"),
  );
  /** One lamp per Node / device: lit when connected or online. */
  const statCells = $derived<
    Array<{
      key: StatKey;
      value: string;
      label: string;
      note: string;
      href: string;
      lamps: Array<string | undefined>;
    }>
  >([
    {
      key: "servers",
      value: String(facts.nodes),
      label: tr("ui.strataDashboard.nodes"),
      note: `${stats.connected}/${facts.nodes} connected`,
      href: "/monitoring",
      lamps: nodes.map(nodeTone),
    },
    {
      key: "services",
      value: String(stats.apps),
      label: tr("ui.services.services"),
      note: stats.appsNote,
      href: "/services",
      lamps: [] as string[],
    },
    {
      key: "devices",
      value: deviceCount,
      label: tr("ui.strataDashboard.devices"),
      note: deviceNote,
      href: "#strata-devices",
      lamps:
        devices.state === "ready"
          ? devices.items.map((item) => (item.online ? toneVar.ok : toneVar.off))
          : [],
    },
    {
      key: "alerts",
      value: String(stats.alerts),
      label: tr("ui.strataDashboard.alerts"),
      note: stats.alerts === 0 ? tr("ui.strata.quiet") : tr("ui.strata.activeNote"),
      href: "/monitoring",
      lamps: [] as string[],
    },
  ]);
  const orbitMessages = $derived(
    [
      people.state === "unavailable" || people.state === "error"
        ? people.message
        : "",
      devices.state === "unavailable" || devices.state === "error"
        ? devices.message
        : "",
      ...(people.state === "ready" ? people.notices ?? [] : []),
      ...(devices.state === "ready" ? devices.notices ?? [] : []),
    ].filter(Boolean),
  );
  const eventTone: Record<string, string> = {
    ok: "var(--color-success)",
    info: "var(--color-info)",
    warn: "var(--color-warning)",
    error: "var(--color-destructive)",
  };
  const now = $derived(windowEnd);
  const today = $derived(
    formatDateTime(now, {
      weekday: "long",
      hour: "2-digit",
      minute: "2-digit",
    }),
  );
</script>

{#snippet figures()}
  <!-- Four figures in one row, set as type: a hairline between them, no
       frame and no fill. Only a phone-narrow pane (below 28rem) sets them
       two by two. -->
  <div
    class="grid min-w-0 grid-cols-2 gap-y-3 @md:grid-cols-4 @md:gap-y-0 @2xl:flex @2xl:shrink-0 @2xl:items-stretch"
    data-testid="strata-stats"
  >
    {#each statCells as stat, index (stat.key)}
      {@const add = quickActions?.[stat.key] ?? []}
      <div
        class="strata-stat flex min-w-0 flex-col gap-1 {index % 2 === 1
          ? 'border-s border-border/70 ps-3 @2xl:ps-5'
          : index > 0
            ? '@md:border-s @md:border-border/70 @md:ps-3 @2xl:ps-5'
            : ''} {index < statCells.length - 1 ? 'pe-3 @2xl:pe-5' : ''}"
        data-testid="strata-stat"
        data-stat={stat.key}
      >
        <a
          href={stat.href}
          class="truncate font-mono text-[9.5px] tracking-[0.14em] text-muted-foreground uppercase no-underline hover:text-primary @2xl:text-[10px] @2xl:tracking-[0.16em]"
          >{stat.label}</a
        >
        <div class="flex items-center gap-1">
          <a
            href={stat.href}
            class="strata-title text-2xl leading-none font-semibold text-foreground tabular-nums no-underline hover:text-primary @2xl:text-[1.75rem]"
            >{stat.value}</a
          >
          {#if add.length > 0}
            <KpiQuickAdd
              actions={add}
              label={tr("ui.strata.quickAdd", { kpi: stat.label })}
              testId={`strata-quick-${stat.key}`}
            />
          {/if}
        </div>
        <span class="flex min-w-0 items-center gap-1.5 @2xl:max-w-[9.5rem]">
          {#if stat.lamps.length > 0}
            <span
              class="hidden shrink-0 items-center gap-[3px] @md:flex"
              aria-hidden="true"
              data-testid="strata-stat-lamps"
            >
              {#each stat.lamps.slice(0, 6) as lamp, lampIndex (lampIndex)}
                <span
                  class="strata-lamp h-1.5 w-1.5 rounded-full"
                  style={`--lamp:${lamp}`}
                ></span>
              {/each}
            </span>
          {/if}
          <span class="truncate text-[11px] text-muted-foreground"
            >{stat.note}</span
          >
        </span>
      </div>
    {/each}
  </div>
{/snippet}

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
      class="flex shrink-0 flex-col gap-3 @2xl:flex-row @2xl:items-end @2xl:justify-between @2xl:gap-8"
    >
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
        {@render figures()}
      {:else}
        <div class="flex flex-col items-start gap-2 @2xl:items-end">
          {@render figures()}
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
            {@const cpu = series[node.nodeId]}
            {@const curve =
              cpu?.state === "ready"
                ? cpuCurvePath(cpu.points, now - DAY_MS, now)
                : null}
            {@const tone = nodeTone(node)}
            {@const rolling = rollout?.nodeKey === node.key}
            {@const status = nodeStatusSummary(node.axes)}
            {@const address =
              node.address && node.address !== "not reported"
                ? node.address
                : ""}
            <!-- A Node that only runs platform services still shows them. -->
            {@const beads = node.apps.length > 0 ? node.apps : node.system}
            {@const fit = beadFit(laneWidths[node.key] ?? 0, beads.length)}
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
                    title={node.name}
                    >{node.name}</a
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
                  title={[nodeFacts(node).join(" · "), address]
                    .filter(Boolean)
                    .join(" · ")}
                  data-testid="strata-band-facts"
                >
                  {nodeFacts(node).join(" · ")}
                </span>
              </div>

              <!-- Two lanes, each named on its left: the CPU curve of the last
                   24 hours on top, the server's apps (or, without apps, its
                   system services) below. -->
              <div
                class="grid min-w-0 grid-cols-[minmax(0,1fr)] @4xl:grid-cols-[4.75rem_minmax(0,1fr)] @4xl:gap-3"
              >
                <div
                  class="relative hidden h-[92px] font-mono text-[10px] leading-tight tracking-[0.08em] text-muted-foreground uppercase @4xl:block"
                  aria-hidden="true"
                  data-testid="strata-lane-labels"
                >
                  <span class="strata-lane-label absolute top-[10px] right-0">
                    {tr("ui.strata.laneCpu")}
                  </span>
                  <span class="strata-lane-label absolute top-[50px] right-0">
                    {node.apps.length > 0
                      ? tr("ui.strata.laneApps")
                      : tr("ui.strata.laneSystem")}
                  </span>
                </div>
              <div
                class="relative h-[92px] min-w-0"
                bind:clientWidth={laneWidths[node.key]}
              >
                <svg
                  class="absolute inset-x-0 top-0 h-[36px] w-full"
                  viewBox="0 0 800 70"
                  preserveAspectRatio="none"
                  role="img"
                  aria-label={curve
                    ? tr("ui.strata.cpuCurve", { name: node.name })
                    : tr("ui.strata.noCpuCurve", { name: node.name })}
                  data-testid="strata-curve"
                  data-state={curve ? "ready" : (cpu?.state ?? "loading")}
                >
                  {#if curve}
                    <defs>
                      <linearGradient
                        id="strata-fill-{node.nodeId}"
                        x1="0"
                        x2="0"
                        y1="0"
                        y2="1"
                      >
                        <stop offset="0" stop-color={tone} stop-opacity="0.28" />
                        <stop offset="1" stop-color={tone} stop-opacity="0" />
                      </linearGradient>
                    </defs>
                    <path d={curve.area} fill="url(#strata-fill-{node.nodeId})" />
                    <path
                      class="strata-wave"
                      pathLength="1"
                      d={curve.line}
                      fill="none"
                      stroke={tone}
                      stroke-width="1.4"
                      vector-effect="non-scaling-stroke"
                    />
                  {:else}
                    <line
                      x1="0"
                      x2="800"
                      y1="66"
                      y2="66"
                      stroke="var(--color-muted-foreground)"
                      stroke-opacity="0.45"
                      stroke-dasharray="3 6"
                      vector-effect="non-scaling-stroke"
                    />
                  {/if}
                </svg>
                {#if !curve}
                  <span
                    class="absolute top-2.5 left-0 font-mono text-[11px] text-muted-foreground"
                  >
                    {cpu?.state === "error"
                      ? tr("ui.strataDashboard.cpuSeriesUnavailable")
                      : cpu
                        ? tr("ui.strataDashboard.noCpuDataInThe")
                        : tr("ui.strataDashboard.loadingCpu")}
                  </span>
                {/if}
                {#if rolling && rollout}
                  <div class="strata-pulse" aria-hidden="true"></div>
                  <span
                    class="absolute top-0 right-0 max-w-[70%] truncate rounded bg-background/70 px-1.5 font-mono text-[11px] text-warning"
                    data-testid="strata-rollout"
                  >
                    {rollout.label} · {formatPercent(rollout.progress)}
                  </span>
                {/if}
                {#each beads.slice(0, fit.shown) as service, index (service.id)}
                  {@const state = serviceState(service)}
                  <button
                    type="button"
                    class="strata-bead absolute top-[42px] flex w-[4.25rem] -translate-x-1/2 flex-col items-center gap-1"
                    style={`left:${beadLeft(index, fit.slots)}`}
                    title={[serviceDisplayName(service), state.label]
                      .filter(Boolean)
                      .join(" · ")}
                    data-testid="node-app-tile"
                    data-service-id={service.id}
                    onclick={() => onOpenService(service.id)}
                  >
                    <!-- The logo stands on the page, no frame; a state other
                         than healthy is a small dot at its corner. -->
                    <span
                      class="strata-bead-logo relative flex h-7 w-7 items-center justify-center"
                    >
                      <ServiceLogo
                        {service}
                        plate={false}
                        class="h-full w-full"
                      />
                      {#if state.tone !== "ok"}
                        <span
                          class="strata-bead-state"
                          style={`--bead-state:${toneVar[state.tone] ?? toneVar.off}`}
                          aria-hidden="true"
                        ></span>
                      {/if}
                    </span>
                    <span
                      class="strata-bead-name max-w-full truncate text-[10.5px] leading-tight text-muted-foreground"
                      >{serviceDisplayName(service)}</span
                    >
                  </button>
                {/each}
                {#if fit.hidden > 0}
                  <a
                    href={nodeHref(node)}
                    class="strata-bead absolute top-[42px] flex w-[4.25rem] -translate-x-1/2 flex-col items-center gap-1 no-underline"
                    style={`left:${beadLeft(fit.shown, fit.slots)}`}
                    data-testid="strata-more-apps"
                  >
                    <span
                      class="strata-bead-logo flex h-7 w-7 items-center justify-center font-mono text-[13px] font-semibold text-primary tabular-nums"
                    >
                      +{fit.hidden}
                    </span>
                    <span
                      class="strata-bead-name max-w-full truncate text-[10.5px] leading-tight text-muted-foreground"
                      >{tr("ui.strata.allApps")}</span
                    >
                  </a>
                {/if}
              </div>
              </div>

              <!-- Load rings: CPU outside, memory in the middle, disk inside,
                   services in the centre. Hover or focus explains each value. -->
              <a
                href={nodeHref(node)}
                class="strata-gauge relative hidden @2xl:block"
                aria-describedby={gaugeTip?.node.key === node.key ? "strata-gauge-tip" : undefined}
                onpointerenter={(event) => showGaugeTip(node, event.currentTarget)}
                onpointerleave={hideGaugeTip}
                onfocus={(event) => showGaugeTip(node, event.currentTarget)}
                onblur={hideGaugeTip}
                aria-label={tr("ui.strata.gaugeAria", {
                  name: node.name,
                  cpu: node.cpu ?? tr("ui.common.unknown"),
                  ram: node.ram ?? tr("ui.common.unknown"),
                  disk: node.disk ?? tr("ui.common.unknown"),
                  services: node.apps.length + node.system.length,
                })}
                data-testid="strata-gauge"
              >
                <svg
                  width="72"
                  height="72"
                  viewBox="0 0 96 96"
                  aria-hidden="true"
                >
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
                          : toneVar[meterTone(gauge.v)]}
                        stroke-width="5"
                        stroke-linecap="round"
                        stroke-dasharray={ring(gauge.r, gauge.v)}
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
            {@const messages = nodeMessages?.(node) ?? []}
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
          {/each}
        </div>
      {/each}
    </section>

    <!-- Devices and people on a shallow horizon, aligned with the server
         bands: the name column on the left, the arc where the lanes run, and
         a ring for how many devices are online where the load rings sit.
         Every entry has a slot of its own, so names never overlap; what
         does not fit becomes "+N". -->
    <section
      id="strata-devices"
      class="grid shrink-0 items-stretch gap-2 md:max-h-[12rem] md:min-h-[5.25rem] md:flex-1 md:shrink @2xl:grid-cols-[11rem_minmax(0,1fr)_4.5rem] @2xl:gap-4 @5xl:grid-cols-[15.5rem_minmax(0,1fr)_4.5rem] @5xl:gap-6"
      aria-labelledby="strata-devices-title"
      data-testid="strata-devices"
    >
      <div class="flex min-w-0 flex-col gap-1 self-center">
        <h2
          id="strata-devices-title"
          class="strata-title truncate text-xl font-bold text-foreground"
        >
          {tr("ui.dashboard.devicesPeople")}
        </h2>
        <span
          class="truncate font-mono text-[10.5px] text-muted-foreground"
          data-testid="strata-devices-summary"
        >
          {tr("ui.strata.presenceSummary", {
            people: peopleTotal,
            online: devicesOnline,
            devices: devicesTotal,
          })}
        </span>
        <a
          href="/actors"
          class="w-fit text-xs text-primary no-underline hover:underline"
          data-testid="strata-devices-all">{tr("actors.seeAll")} →</a
        >
      </div>

      <div
        class="relative min-h-[84px] min-w-0"
        bind:clientWidth={horizonWidth}
        bind:clientHeight={horizonHeight}
      >
        {#if horizonWidth > 0 && orbitItems.length > 0}
          <svg
            class="absolute inset-0 h-full w-full"
            viewBox={`0 0 ${horizonWidth} ${horizon.height}`}
            preserveAspectRatio="none"
            aria-hidden="true"
          >
            <defs>
              <linearGradient
                id="strata-horizon-fill"
                x1="0"
                x2="0"
                y1="0"
                y2="1"
              >
                <stop
                  offset="0"
                  stop-color="var(--color-primary)"
                  stop-opacity="0.07"
                />
                <stop
                  offset="1"
                  stop-color="var(--color-primary)"
                  stop-opacity="0"
                />
              </linearGradient>
            </defs>
            <path
              d={`${horizon.arc} L${horizonWidth},${horizon.height} L0,${horizon.height} Z`}
              fill="url(#strata-horizon-fill)"
            />
            <path
              d={horizon.arc}
              fill="none"
              stroke="color-mix(in oklab, var(--color-muted-foreground) 45%, transparent)"
              stroke-width="1.25"
              stroke-dasharray="2 5"
              vector-effect="non-scaling-stroke"
            />
          </svg>
        {/if}
        <ul
          class="absolute inset-0"
          aria-label={tr("ui.dashboard.devicesPeople")}
          data-testid="strata-device-list"
        >
          {#each orbitItems.slice(0, horizon.shown) as entry, index (entry.id)}
            {@const point = horizon.at(index)}
            {@const online = entry.kind === "device" && entry.online === true}
            <li
              class="absolute flex -translate-x-1/2 flex-col items-center text-center"
              style={`left:${point.x.toFixed(1)}px;top:${(point.y - 14).toFixed(1)}px;width:${horizon.label}px`}
              title={[entry.name, entry.detail].filter(Boolean).join(" · ")}
              data-testid="strata-orbit-entry"
              data-kind={entry.kind}
              data-online={online ? "true" : "false"}
            >
              <span
                class="relative isolate flex {online
                  ? 'strata-presence-live'
                  : ''} {entry.kind === 'person' && entry.audience === 'owner'
                  ? 'strata-presence-owner'
                  : ''}"
              >
                {#if entry.kind === "person"}
                  <EntityAvatar name={entry.name} shape="circle" size={28} />
                {:else}
                  <EntityAvatar
                    name={entry.name}
                    shape="tile"
                    size={28}
                    icon={deviceGlyph(entry) as unknown as EntityIcon}
                    presence={entry.online === null
                      ? "unknown"
                      : entry.online
                        ? "online"
                        : "offline"}
                    muted={!online}
                  />
                {/if}
              </span>
              <span
                class="mt-1.5 max-w-full truncate text-xs leading-4 font-semibold {entry.kind ===
                  'device' && !online
                  ? 'text-muted-foreground'
                  : 'text-foreground'}">{entry.name}</span
              >
              <span
                class="max-w-full truncate font-mono text-[10px] leading-4 {online
                  ? 'text-success'
                  : 'text-muted-foreground'}"
              >
                {#if entry.kind === "device"}
                  {online
                    ? tr("actors.presence.online")
                    : entry.lastSeen
                      ? formatRelative(entry.lastSeen)
                      : tr(
                          entry.online === false
                            ? "actors.presence.offline"
                            : "actors.presence.unknown",
                        )}
                {:else}
                  {entry.status}
                {/if}
              </span>
            </li>
          {/each}
          {#if horizon.hidden > 0}
            {@const point = horizon.at(horizon.shown)}
            <li
              class="absolute flex -translate-x-1/2 flex-col items-center text-center"
              style={`left:${point.x.toFixed(1)}px;top:${(point.y - 14).toFixed(1)}px;width:${horizon.label}px`}
            >
              <a
                href="/actors"
                class="flex flex-col items-center no-underline"
                data-testid="strata-devices-more"
              >
                <span
                  class="strata-presence-more flex h-7 w-7 items-center justify-center rounded-full font-mono text-[11px] font-semibold text-primary"
                  >+{horizon.hidden}</span
                >
                <span class="mt-1.5 text-xs leading-4 font-semibold text-primary"
                  >{tr("ui.strata.presenceAll")}</span
                >
              </a>
            </li>
          {/if}
        </ul>
        {#if people.state === "loading" || devices.state === "loading"}
          <p class="absolute top-6 left-0 text-sm text-muted-foreground">
            {tr("ui.dashboard.loadingDevicesPeople")}
          </p>
        {/if}
      </div>

      <a
        href="/actors"
        class="strata-gauge relative hidden self-center @2xl:block"
        aria-label={tr("ui.strata.presenceSummary", {
          people: peopleTotal,
          online: devicesOnline,
          devices: devicesTotal,
        })}
        data-testid="strata-devices-gauge"
      >
        <svg width="72" height="72" viewBox="0 0 96 96" aria-hidden="true">
          <circle
            cx="48"
            cy="48"
            r="40"
            fill="none"
            stroke="var(--color-muted)"
            stroke-width="5"
          />
          {#if devicesTotal > 0 && devicesOnline > 0}
            <circle
              cx="48"
              cy="48"
              r="40"
              fill="none"
              stroke="var(--color-success)"
              stroke-width="5"
              stroke-linecap="round"
              stroke-dasharray={ring(40, (devicesOnline / devicesTotal) * 100)}
              transform="rotate(-90 48 48)"
            />
          {/if}
          <text
            x="48"
            y="52"
            text-anchor="middle"
            fill="var(--color-foreground)"
            font-size="18"
            font-weight="600"
            font-family="ui-monospace, monospace"
            >{devicesOnline}/{devicesTotal}</text
          >
          <text
            x="48"
            y="67"
            text-anchor="middle"
            fill="var(--color-muted-foreground)"
            font-size="9.5"
            letter-spacing="1"
            font-family="ui-monospace, monospace"
            >{tr("actors.presence.online").toUpperCase()}</text
          >
        </svg>
      </a>

      {#if orbitMessages.length > 0}
        <p
          class="truncate text-[11px] text-muted-foreground @2xl:col-start-2"
          role="status"
          title={orbitMessages.join(" · ")}
          data-testid="strata-orbit-state"
        >
          {orbitMessages.join(" · ")}
        </p>
      {/if}
    </section>

    <section class="flex shrink-0 flex-col gap-1" aria-label={tr("ui.dashboard.last24h")}>
      <div
        class="flex justify-between font-mono text-[10px] tracking-[0.16em] text-muted-foreground uppercase"
      >
        <span class="flex min-w-0 items-baseline gap-3">
          <span>{tr("ui.dashboard.last24h")}</span>
          {#if timelineFailed}
            <span class="truncate tracking-normal text-warning normal-case" role="status"
              >{tr("ui.dashboard.eventHistoryUnavailable")}</span
            >
          {:else if timeline && timeline.events.length === 0 && timeline.unavailable.length === 0}
            <span class="truncate tracking-normal normal-case"
              >{tr("ui.strataDashboard.nothingHappenedNoRolloutsRestores")}</span
            >
          {:else if timeline && timeline.unavailable.length > 0}
            <span class="truncate tracking-normal normal-case" role="status"
              >{tr("ui.strata.notShown", { items: timeline.unavailable.join(", ") })}</span
            >
          {/if}
        </span>
        <a href="/monitoring" class="shrink-0 tracking-normal text-primary normal-case"
          >{tr("ui.strataDashboard.monitoring")}</a
        >
      </div>
      <div class="relative h-9" data-testid="strata-timeline">
        <div class="absolute inset-x-0 top-5 h-px bg-border"></div>
        <div class="strata-ticks absolute inset-x-0 top-4 h-[9px]"></div>
        {#if timeline}
          {#each timeline.events.slice(-12) as event (event.id)}
            {@const pct = Math.max(
              0,
              Math.min(100, ((event.at - (now - DAY_MS)) / DAY_MS) * 100),
            )}
            <!-- Late events hang their label to the left so it stays on the line. -->
            <span
              class="absolute top-3 flex flex-col gap-1.5 {pct > 70
                ? 'items-end'
                : 'items-start'}"
              style={pct > 70
                ? `right:${(100 - pct).toFixed(1)}%`
                : `left:${pct.toFixed(1)}%`}
              title={`${event.label} · ${formatClock(event.at)}`}
            >
              <span
                class="box-border h-3.5 w-3.5 rounded-full border-2 bg-background"
                style={`border-color:${eventTone[event.tone]}`}
              ></span>
              {#if labelledEvents.has(event.id)}
                <span
                  class="hidden max-w-40 truncate text-[11px] text-muted-foreground md:inline"
                  >{event.label} · {formatClock(event.at)}</span
                >
              {/if}
            </span>
          {/each}
        {/if}
      </div>
      {#if timeline && timeline.events.length > 0}
        <ol class="flex flex-col gap-1 text-xs text-muted-foreground md:hidden">
          {#each timeline.events.slice(-3) as event (event.id)}
            <li>
              <span style={`color:${eventTone[event.tone]}`}>●</span>
              {formatClock(event.at)} · {event.label}
            </li>
          {/each}
        </ol>
      {/if}
    </section>
  </div>
</div>

<!-- One portaled node per open tooltip, so the scrolling Node list never
     clips it (and Svelte's block removal stays inside the rail). -->
{#if gaugeTip}
  {@const tipNode = gaugeTip.node}
  <div
    id="strata-gauge-tip"
    class="strata-gauge-tip"
    role="tooltip"
    data-kx="menu-plate"
    data-testid="strata-gauge-tip"
    use:portal
    style={`right:${gaugeTip.right}px;top:${gaugeTip.top}px`}
  >
    <p class="strata-gauge-tip-title">
      {tipNode.name}
      <span>{tr("ui.strata.rightNow")}</span>
    </p>
    {#each gaugeRows(tipNode) as row (row.key)}
      <div class="strata-gauge-row">
        <span
          class="strata-gauge-swatch"
          style={`--swatch:${row.color}`}
          aria-hidden="true"
        ></span>
        <span class="strata-gauge-label">
          {row.label}
          <small>{row.ring} · {row.meaning}</small>
        </span>
        <span class="strata-gauge-value">{row.value}</span>
        <span class="strata-gauge-bar" aria-hidden="true">
          <span style={`width:${row.percent ?? 0}%;background:${row.color}`}
          ></span>
        </span>
      </div>
    {/each}
    <div class="strata-gauge-row strata-gauge-row--count">
      <span class="strata-gauge-count" aria-hidden="true"
        >{tipNode.apps.length + tipNode.system.length}</span
      >
      <span class="strata-gauge-label">
        {tr("ui.dashboard.servicesOnNode")}
        <small
          >{tr("ui.strata.centre", { apps: tipNode.apps.length, system: tipNode.system.length })}</small
        >
      </span>
    </div>
    <p class="strata-gauge-tip-foot">
      {tr("ui.strataDashboard.greenBelow75AmberFrom")}
    </p>
  </div>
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
  .strata-title {
    letter-spacing: -0.04em;
    /* Only the wrap style: the `text-wrap` shorthand would also reset the
       wrap mode and let a truncated server name break onto two lines. */
    text-wrap-style: balance;
  }
  /* The button itself never moves, so the pointer stays on it: only the
     icon lifts a little (Tailwind's -translate-x-1/2 centres the button
     through `translate`, which a `transform` would add to). */
  .strata-bead-logo {
    transition:
      transform 160ms ease-out,
      box-shadow 160ms ease-out;
  }
  .strata-bead:hover .strata-bead-logo,
  .strata-bead:focus-visible .strata-bead-logo {
    transform: translateY(-2px) scale(1.06);
  }
  .strata-bead:focus-visible {
    outline: none;
  }
  .strata-bead:focus-visible .strata-bead-logo {
    box-shadow:
      0 0 0 3px var(--color-background),
      0 0 0 5px var(--color-ring);
  }
  .strata-bead:hover .strata-bead-name,
  .strata-bead:focus-visible .strata-bead-name {
    color: var(--color-foreground);
  }
  .strata-lane-label {
    max-width: 100%;
    text-align: right;
  }
  /* The logo stands on the page without a frame; only a state other than
     healthy marks it, with a dot at its top right corner. */
  .strata-bead-logo {
    border-radius: 23%;
  }
  .strata-bead-state {
    position: absolute;
    top: -2px;
    right: -3px;
    width: 0.5rem;
    height: 0.5rem;
    border-radius: 999px;
    background: var(--bead-state);
    box-shadow: 0 0 0 2px var(--color-background);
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
    color: color-mix(in oklab, var(--strata-federation) 70%, var(--color-foreground));
    text-decoration: none;
  }
  .strata-scroll {
    scrollbar-width: thin;
    scrollbar-color: color-mix(in oklab, var(--color-muted-foreground) 35%, transparent)
      transparent;
    mask-image: linear-gradient(
      to bottom,
      transparent 0,
      #000 8px,
      #000 calc(100% - 14px),
      transparent 100%
    );
  }
  /* Presence horizon: a soft breathing halo behind an online device, a
     primary ring around the owner, a dashed circle for "+N". */
  .strata-presence-live::before {
    content: "";
    position: absolute;
    inset: -3px;
    z-index: -1;
    border-radius: 32%;
    background: color-mix(in oklab, var(--color-success) 22%, transparent);
    animation: strata-breathe 3.2s ease-in-out infinite;
  }
  .strata-presence-owner {
    border-radius: 999px;
    box-shadow:
      0 0 0 2px var(--color-background),
      0 0 0 3.5px var(--color-primary);
  }
  .strata-presence-more {
    border: 1.25px dashed color-mix(in oklab, var(--color-primary) 55%, transparent);
    background: var(--color-background);
  }
  .strata-ticks {
    background-image: repeating-linear-gradient(
      90deg,
      var(--color-border) 0,
      var(--color-border) 1px,
      transparent 1px,
      transparent calc(100% / 24)
    );
  }
  .strata-pulse {
    position: absolute;
    top: 37px;
    left: 0;
    width: 8px;
    height: 8px;
    border-radius: 999px;
    background: var(--color-warning);
    box-shadow: 0 0 0 6px color-mix(in oklab, var(--color-warning) 18%, transparent);
    animation: strata-travel 2.8s linear infinite;
  }
  .strata-halo {
    transform-origin: center;
    transform-box: fill-box;
    animation: strata-breathe 3.2s ease-in-out infinite;
  }
  .strata-wave {
    stroke-dasharray: 1;
    animation: strata-draw 2.4s cubic-bezier(0.2, 0.7, 0.2, 1) both;
  }
  @keyframes strata-travel {
    from {
      left: 0;
      opacity: 1;
    }
    to {
      left: 30%;
      opacity: 0.2;
    }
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
  @keyframes strata-draw {
    from {
      stroke-dashoffset: 1;
    }
    to {
      stroke-dashoffset: 0;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .strata-halo,
    .strata-presence-live::before,
    .strata-wave,
    .strata-pulse {
      animation: none;
    }
    .strata-bead-logo {
      transition: none;
    }
  }

  /* KPI lamps: one per Node or device, lit in its state colour. */
  .strata-lamp {
    background: var(--lamp);
    box-shadow: 0 0 6px color-mix(in oklab, var(--lamp) 70%, transparent);
  }

  .strata-gauge {
    border-radius: 999px;
    cursor: help;
    outline: none;
  }
  .strata-gauge:focus-visible {
    box-shadow: 0 0 0 2px var(--color-ring);
  }
  /* Portaled to <body>; the menu-plate role owns fill and blur. */
  .strata-gauge-tip {
    position: fixed;
    z-index: 60;
    width: 17.5rem;
    transform: translateY(-50%);
    display: flex;
    flex-direction: column;
    gap: 0.6rem;
    padding: 0.85rem 0.95rem;
    border-radius: 0.9rem;
    pointer-events: none;
    animation: strata-tip-in 140ms ease-out;
  }
  .strata-gauge-tip-title {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.5rem;
    font-size: 0.875rem;
    font-weight: 700;
    color: var(--color-foreground);
  }
  .strata-gauge-tip-title span {
    font-family: ui-monospace, monospace;
    font-size: 10px;
    font-weight: 500;
    letter-spacing: 0.14em;
    text-transform: uppercase;
    color: var(--color-muted-foreground);
  }
  .strata-gauge-row {
    display: grid;
    grid-template-columns: 1.25rem minmax(0, 1fr) auto;
    align-items: center;
    column-gap: 0.6rem;
    row-gap: 0.3rem;
  }
  .strata-gauge-swatch {
    width: 0.75rem;
    height: 0.75rem;
    border-radius: 999px;
    border: 3px solid var(--swatch);
    justify-self: center;
  }
  .strata-gauge-label {
    display: flex;
    flex-direction: column;
    font-size: 0.8rem;
    font-weight: 600;
    color: var(--color-foreground);
    line-height: 1.2;
  }
  .strata-gauge-label small {
    font-size: 0.7rem;
    font-weight: 400;
    color: var(--color-muted-foreground);
  }
  .strata-gauge-value {
    font-family: ui-monospace, monospace;
    font-size: 0.8rem;
    font-variant-numeric: tabular-nums;
    color: var(--color-foreground);
  }
  .strata-gauge-bar {
    grid-column: 2 / 4;
    height: 3px;
    border-radius: 999px;
    background: var(--color-muted);
    overflow: hidden;
  }
  .strata-gauge-bar > span {
    display: block;
    height: 100%;
    border-radius: inherit;
  }
  .strata-gauge-row--count {
    padding-top: 0.55rem;
    border-top: 1px solid var(--color-border);
  }
  .strata-gauge-count {
    font-family: ui-monospace, monospace;
    font-size: 0.8rem;
    font-weight: 700;
    color: var(--color-muted-foreground);
    text-align: center;
  }
  .strata-gauge-tip-foot {
    font-size: 0.7rem;
    color: var(--color-muted-foreground);
  }
  @keyframes strata-tip-in {
    from {
      opacity: 0;
      transform: translate(4px, -50%);
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .strata-gauge-tip {
      animation: none;
    }
  }
</style>