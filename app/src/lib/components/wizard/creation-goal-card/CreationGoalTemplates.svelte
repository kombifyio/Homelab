<script lang="ts">
  import { ChevronDown } from "@lucide/svelte";
  import InfoTip from "../InfoTip.svelte";
  import SetupPreset from "./SetupPreset.svelte";
  import { useCaseCopyText } from "@kombiverselabs/ui/usecase";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import type { UseCaseTemplate } from "#lib/wizard/useCaseOnboarding.js";

  interface Props {
    cardId: string;
    templates: UseCaseTemplate[];
    chosenTemplate: string;
    canChooseBackend: (alternative: string) => boolean;
    onApplyTemplate: (template: UseCaseTemplate) => void;
    smallServer?: boolean;
    smallSelected: boolean;
    onSmallServer: () => void;
  }

  let {
    cardId,
    templates,
    chosenTemplate,
    canChooseBackend,
    onApplyTemplate,
    smallServer,
    smallSelected,
    onSmallServer,
  }: Props = $props();
  const selected = $derived(
    templates.find((template) => template.id === chosenTemplate),
  );
  let expanded = $state(false);
  let trigger = $state<HTMLElement>();
  function select(start: () => void) {
    start();
    expanded = false;
    trigger?.focus({ preventScroll: true });
  }
</script>

<div class="goal-templates" data-testid={`use-case-templates-${cardId}`}>
  <details bind:open={expanded}>
    <summary bind:this={trigger}>
      <span>{tr("wizard.goals.photos.question")}</span>
      <strong>
        {selected
          ? useCaseCopyText(selected.label, getLocale())
          : smallServer && smallSelected
            ? tr("wizard.goals.photos.small")
            : tr("wizard.goals.photos.chooseStarter")}
      </strong>
      <ChevronDown size={16} aria-hidden="true" />
    </summary>
    <div
      class="goal-template-row"
      role="group"
      aria-label={tr("wizard.goals.photos.question")}
    >
      {#each templates as template (template.id)}
        <SetupPreset
          id={template.id}
          title={useCaseCopyText(template.label, getLocale())}
          help={useCaseCopyText(template.summary, getLocale())}
          chosen={chosenTemplate === template.id}
          testId={`use-case-template-${template.id}`}
          recommended={template.recommended}
          disabled={!canChooseBackend(template.alternative)}
          onclick={() => select(() => onApplyTemplate(template))}
        />
      {/each}
      {#if smallServer}
        <!-- This is a released app choice, not a synthetic template. -->
        <SetupPreset
          id="immich-lite"
          title={tr("wizard.goals.photos.small")}
          help={tr("wizard.goals.photos.lite")}
          chosen={smallSelected}
          testId="photo-small-server"
          onclick={() => select(onSmallServer)}
        />
      {/if}
    </div>
  </details>
  <InfoTip
    placement="corner"
    topic={tr("wizard.templates.label")}
    text={tr("wizard.templates.hint")}
  />
</div>

<style>
  .goal-templates {
    position: relative;
    min-width: 0;
    --info-tip-top: 4px;
    --info-tip-end: 2px;
  }
  summary {
    display: flex;
    align-items: center;
    gap: 2px 8px;
    min-height: 32px;
    cursor: pointer;
    font-weight: 600;
    font-size: 0.875rem;
    flex-wrap: wrap;
    overflow-wrap: anywhere;
    padding-inline-end: 32px;
  }
  summary::-webkit-details-marker {
    display: none;
  }
  strong {
    margin-inline-start: auto;
    font-weight: 600;
    color: var(--primary-ink);
  }
  summary :global(svg) {
    flex: none;
  }
  details[open] :global(summary svg) {
    transform: rotate(180deg);
  }
  summary:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  .goal-template-row {
    margin-top: 8px;
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(min(100%, 12rem), 1fr));
    gap: 8px;
  }
  @media (pointer: coarse) {
    summary {
      min-height: 44px;
      padding-inline-end: 48px;
    }
    .goal-templates > :global(.info-tip .info-trigger) {
      width: 44px;
      height: 44px;
    }
    .goal-templates {
      --info-tip-top: 0;
      --info-tip-end: 0;
    }
  }
</style>
