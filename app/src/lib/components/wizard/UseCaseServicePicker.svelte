<script lang="ts">
  import type { Snippet } from "svelte";
  import { Check, ChevronDown } from "@lucide/svelte";
  import type { UseCaseCatalogComponent } from "#lib/api/useCaseCatalog.js";
  import { brandDomainForTool } from "#lib/brand-logo.js";
  import BrandLogoIcon from "../BrandLogoIcon.svelte";
  import BrandLogoScope from "../BrandLogoScope.svelte";
  import ServiceInfo from "./creation-goal-card/ServiceInfo.svelte";
  import { serviceStatus } from "./creation-goal-card/service-preview.js";

  let {
    useCase,
    components,
    selectedId,
    disabledIds,
    appLock,
    notInRelease,
    label,
    summary,
    context,
    onselect,
    oninfo,
  }: {
    useCase: string;
    components: UseCaseCatalogComponent[];
    selectedId?: string;
    disabledIds: string[];
    appLock?: string;
    notInRelease: boolean;
    label: string;
    /** A guided card can collapse the list on narrow screens. */
    summary: boolean;
    context?: Snippet;
    onselect: (id: string) => void;
    oninfo: (
      component: UseCaseCatalogComponent,
      trigger: HTMLButtonElement,
    ) => void;
  } = $props();

  let expanded = $state(false);
  let trigger = $state<HTMLButtonElement>();
  const choicesId = $props.id();
  const chosen = $derived(
    components.find((component) => component.id === selectedId) ??
      components[0],
  );
  // A dedicated mail server has no selected webmail client.
  const selectingClient = $derived(!(useCase === "mail" && appLock));
  const collapsible = $derived(summary && components.length > 1 && selectingClient);

  function status(app: UseCaseCatalogComponent, compact = false) {
    return serviceStatus(
      app,
      notInRelease || disabledIds.includes(app.id),
      compact,
    );
  }
  function chooseApp(id: string) {
    onselect(id);
    if (!expanded) return;
    expanded = false;
    if (trigger?.offsetWidth) trigger.focus({ preventScroll: true });
  }
</script>

{#snippet identity(app: UseCaseCatalogComponent, selected = false)}
  <span class="switch-mark">
    <BrandLogoScope domain={brandDomainForTool(app.id, app.name)}>
      <BrandLogoIcon class="h-5 w-5" fallbackLabel={app.name} />
    </BrandLogoScope>
    {#if selected}<span class="service-check"
        ><Check size={11} strokeWidth={3} aria-hidden="true" /></span
      >{/if}
  </span>
  <span class="service-identity">
    <strong><bdi>{app.name}</bdi></strong>
    <small data-maturity={app.maturity ?? "unknown"} title={status(app)}
      >{status(app, true)}</small
    >
  </span>
{/snippet}

{#if chosen}
  <div class="service-summary">
    {#if collapsible}
      <div class="summary-chosen">
        <button
          type="button"
          class="app-picker"
          bind:this={trigger}
          aria-expanded={expanded}
          aria-controls={choicesId}
          onclick={() => (expanded = !expanded)}
        >
          {@render identity(chosen)}
          <ChevronDown size={16} aria-hidden="true" />
        </button>
        {#if !expanded}
          <ServiceInfo
            {useCase}
            service={chosen}
            status={status(chosen)}
            collapsed
            {oninfo}
          />
        {/if}
      </div>
    {/if}
    <div
      id={choicesId}
      class="choices"
      class:summary-switch={collapsible}
      class:expanded
      role="group"
      aria-label={label}
      aria-describedby={appLock ? choicesId + "-lock" : undefined}
    >
      {#each components as app (app.id)}
        {@const selected = selectingClient && app.id === chosen.id}
        <div class="switch-item" class:chosen={selected}>
          {#if components.length > 1}
            <button
              type="button"
              class="switch-option"
              disabled={disabledIds.includes(app.id) || !!appLock}
              aria-pressed={selected}
              onclick={() => chooseApp(app.id)}
            >
              {@render identity(app, selected)}
            </button>
          {:else}
            <div class="single">{@render identity(app)}</div>
          {/if}
          <ServiceInfo {useCase} service={app} status={status(app)} {oninfo} />
        </div>
      {/each}
    </div>
    {#if appLock}
      <p class="choice-lock" id={choicesId + "-lock"} role="status">{appLock}</p>
    {/if}
    {@render context?.()}
  </div>
{:else}
  {@render context?.()}
{/if}

<style>
  .service-summary {
    display: flex;
    flex-wrap: wrap;
    gap: 8px 14px;
    align-items: center;
    min-width: 0;
  }
  .choice-lock {
    flex-basis: 100%;
    margin: 0;
    font-size: 0.875rem;
    color: var(--muted-foreground);
  }
  .summary-chosen {
    display: none;
  }
  .choices {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 148px), 1fr));
    gap: 7px;
    flex: 1 1 380px;
    min-width: 0;
  }
  .switch-item,
  .summary-chosen {
    min-width: 0;
    align-items: stretch;
    border: 1px solid var(--border);
    border-radius: var(--radius-control, 10px);
    background: var(--card);
  }
  .switch-item {
    display: flex;
  }
  .switch-item.chosen:not(:only-child) {
    border-color: color-mix(in oklch, var(--primary) 55%, var(--border));
    background: color-mix(in oklch, var(--primary) 6%, var(--card));
  }
  button,
  .single {
    display: flex;
    flex: 1;
    align-items: center;
    gap: 6px;
    min-width: 0;
    min-height: 46px;
    padding-block: 6px;
    padding-inline: 8px 3px;
    text-align: start;
    color: inherit;
    border-radius: inherit;
  }
  button {
    cursor: pointer;
  }
  button:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  button:disabled {
    cursor: not-allowed;
  }
  .switch-mark {
    position: relative;
    display: grid;
    place-items: center;
    width: 26px;
    height: 26px;
    flex-shrink: 0;
    background: var(--background);
    border: 1px solid var(--border);
    border-radius: 8px;
  }
  .service-identity {
    display: grid;
    align-content: center;
    gap: 2px;
    min-width: 0;
    line-height: 1.3;
    overflow-wrap: anywhere;
  }
  strong {
    font-size: 13px;
  }
  small {
    color: var(--muted-foreground);
    font-size: 12px;
  }
  .service-check {
    display: grid;
    place-items: center;
    position: absolute;
    inset-inline-end: -4px;
    bottom: -5px;
    width: 15px;
    height: 15px;
    background: var(--primary);
    color: var(--primary-foreground);
    border-radius: 50%;
  }
  .app-picker > :global(svg) {
    flex: none;
    color: var(--primary);
    margin-inline-start: auto;
  }
  .app-picker[aria-expanded="true"] > :global(svg) {
    transform: rotate(180deg);
  }
  @container goal-card (min-width: 641px) and (max-width: 790px) {
    .choices:has(> :nth-child(4)) .switch-option {
      padding-inline: 5px 0;
      gap: 5px;
    }
    .choices:has(> :nth-child(4)) .switch-mark {
      width: 22px;
      height: 22px;
    }
  }
  @container goal-card (max-width: 640px) {
    .summary-chosen {
      display: flex;
      width: 100%;
    }
    .summary-switch:not(.expanded) {
      display: none;
    }
    .choices {
      grid-template-columns: repeat(auto-fit, minmax(min(100%, 210px), 1fr));
    }
    .app-picker {
      padding-inline-end: 10px;
    }
  }
  @media (hover: hover) and (pointer: fine) {
    button:hover:not(:disabled) {
      color: var(--primary);
      background: color-mix(in oklch, var(--primary) 5%, transparent);
    }
  }
</style>
