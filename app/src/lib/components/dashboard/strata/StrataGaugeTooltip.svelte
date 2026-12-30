<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import { portal } from "@kombiverselabs/ui/shell";
  import { gaugeRows, type GaugeTipState } from "./strata-helpers.js";

  interface Props {
    tip: GaugeTipState;
  }

  let { tip }: Props = $props();

  const tipNode = $derived(tip.node);
</script>

<!-- One portaled node per open tooltip, so the scrolling Node list never
     clips it (and Svelte's block removal stays inside the rail). -->
<div
  id="strata-gauge-tip"
  class="strata-gauge-tip"
  role="tooltip"
  data-kx="menu-plate"
  data-testid="strata-gauge-tip"
  use:portal
  style={`right:${tip.right}px;top:${tip.top}px`}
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
        >{tr("ui.strata.centre", {
          apps: tipNode.apps.length,
          system: tipNode.system.length,
        })}</small
      >
    </span>
  </div>
  <p class="strata-gauge-tip-foot">
    {tr("ui.strataDashboard.greenBelow75AmberFrom")}
  </p>
</div>

<style>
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
