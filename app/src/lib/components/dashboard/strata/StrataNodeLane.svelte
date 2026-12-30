<script lang="ts">
  import { formatPercent, tr } from "#lib/i18n.svelte.js";
  import ServiceLogo from "#lib/components/dashboard/ServiceLogo.svelte";
  import {
    serviceDisplayName,
    serviceState,
    type NodeView,
  } from "#lib/dashboard/homelab-model.js";
  import {
    cpuCurvePath,
    DAY_MS,
    type CpuSeries,
  } from "#lib/dashboard/strata.js";
  import {
    beadFit,
    beadLeft,
    TONE_VAR,
    type Rollout,
  } from "./strata-helpers.js";

  interface Props {
    node: NodeView;
    cpu: CpuSeries | undefined;
    now: number;
    tone: string;
    rollout: Rollout | null;
    nodeHref: (node: NodeView) => string;
    onOpenService: (serviceId: string) => void;
  }

  let { node, cpu, now, tone, rollout, nodeHref, onOpenService }: Props =
    $props();

  let laneWidth = $state(0);

  const curve = $derived(
    cpu?.state === "ready" ? cpuCurvePath(cpu.points, now - DAY_MS, now) : null,
  );
  const rolling = $derived(rollout?.nodeKey === node.key);
  // A Node that only runs platform services still shows them.
  const beads = $derived(node.apps.length > 0 ? node.apps : node.system);
  const fit = $derived(beadFit(laneWidth, beads.length));
</script>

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
  <div class="relative h-[92px] min-w-0" bind:clientWidth={laneWidth}>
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
          <ServiceLogo {service} plate={false} class="h-full w-full" />
          {#if state.tone !== "ok"}
            <span
              class="strata-bead-state"
              style={`--bead-state:${TONE_VAR[state.tone] ?? TONE_VAR.off}`}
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

<style>
  /* The button itself never moves, so the pointer stays on it: only the
     icon lifts a little (Tailwind's -translate-x-1/2 centres the button
     through `translate`, which a `transform` would add to). */
  .strata-bead-logo {
    transition:
      transform 160ms ease-out,
      box-shadow 160ms ease-out;
    /* The logo stands on the page without a frame; only a state other than
       healthy marks it, with a dot at its top right corner. */
    border-radius: 23%;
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
  .strata-pulse {
    position: absolute;
    top: 37px;
    left: 0;
    width: 8px;
    height: 8px;
    border-radius: 999px;
    background: var(--color-warning);
    box-shadow: 0 0 0 6px
      color-mix(in oklab, var(--color-warning) 18%, transparent);
    animation: strata-travel 2.8s linear infinite;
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
  @keyframes strata-draw {
    from {
      stroke-dashoffset: 1;
    }
    to {
      stroke-dashoffset: 0;
    }
  }
  @media (prefers-reduced-motion: reduce) {
    .strata-wave,
    .strata-pulse {
      animation: none;
    }
    .strata-bead-logo {
      transition: none;
    }
  }
</style>
