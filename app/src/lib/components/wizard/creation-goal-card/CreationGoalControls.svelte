<script lang="ts">
  import { ChevronDown } from "@lucide/svelte";
  import {
    type UseCaseBundle,
    type UseCaseCatalogComponent,
  } from "#lib/api/useCaseCatalog.js";
  import { tr } from "#lib/i18n.svelte.js";
  import type { CreationGoal } from "#lib/wizard/creationGoals.js";
  import UseCaseServicePicker from "../UseCaseServicePicker.svelte";

  interface Props {
    card: CreationGoal;
    title: string;
    hasFlow: boolean;
    bundles?: UseCaseBundle[];
    chosen: UseCaseCatalogComponent | undefined;
    notInRelease: boolean;
    components: UseCaseCatalogComponent[];
    disabledIds: string[];
    appLock: string | undefined;
    onSelect: (id: string) => void;
    onInfo: (
      component: UseCaseCatalogComponent,
      trigger: HTMLButtonElement,
    ) => void;
  }

  let {
    card,
    title,
    hasFlow,
    bundles = [],
    chosen,
    notInRelease,
    components,
    disabledIds,
    appLock,
    onSelect,
    onInfo,
  }: Props = $props();
  const examples = $derived(bundles.filter((bundle) => bundle.examples?.[0]));
  const examplesId = $props.id();
  let examplesOpen = $state(false);
</script>

{#if !hasFlow}
  <p class="eyebrow">
    {tr("wizard.preview.serviceFor")}
    {title}
  </p>
{/if}
<UseCaseServicePicker
  useCase={card.id}
  summary={hasFlow}
  {components}
  selectedId={chosen?.id}
  label={`${tr("wizard.preview.serviceFor")} ${title}`}
  notInRelease={notInRelease || card.catalog?.deliverable === false}
  {disabledIds}
  {appLock}
  onselect={onSelect}
  oninfo={onInfo}
>
  {#snippet context()}
    {#if hasFlow && examples.length}
      <button
        type="button"
        class="examples"
        aria-expanded={examplesOpen}
        aria-controls={examplesId}
        onclick={() => (examplesOpen = !examplesOpen)}
      >
        {tr("wizard.goals.configure.examples")}
        <ChevronDown size={16} aria-hidden="true" />
      </button>
      <dl id={examplesId} hidden={!examplesOpen}>
        {#each examples as entry (entry.id)}
          <div>
            <dt>{entry.name}</dt>
            <dd>{entry.examples?.[0]}</dd>
          </div>
        {/each}
      </dl>
    {/if}
  {/snippet}
</UseCaseServicePicker>

<style>
  .examples {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    color: var(--primary);
    font-size: 13px;
    font-weight: 600;
    min-height: 32px;
    cursor: pointer;
  }
  .examples[aria-expanded="true"] :global(svg) {
    transform: rotate(180deg);
  }
  .examples:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  dl:not([hidden]) {
    flex-basis: 100%;
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 220px), 1fr));
    gap: 12px;
    font-size: 13px;
  }
  dt {
    font-weight: 600;
  }
  dd {
    color: var(--muted-foreground);
  }
</style>
