<script lang="ts">
  import { tr } from "#lib/i18n.svelte.js";
  import KpiQuickAdd, {
    type QuickAction,
  } from "#lib/components/dashboard/KpiQuickAdd.svelte";
  import type { StatCell, StatKey } from "./strata-helpers.js";

  interface Props {
    statCells: StatCell[];
    quickActions?: Partial<Record<StatKey, QuickAction[]>>;
  }

  let { statCells, quickActions }: Props = $props();
</script>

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

<style>
  .strata-title {
    letter-spacing: -0.04em;
    /* Only the wrap style: the `text-wrap` shorthand would also reset the
       wrap mode and let a truncated server name break onto two lines. */
    text-wrap-style: balance;
  }

  /* KPI lamps: one per Node or device, lit in its state colour. */
  .strata-lamp {
    background: var(--lamp);
    box-shadow: 0 0 6px color-mix(in oklab, var(--lamp) 70%, transparent);
  }
</style>
