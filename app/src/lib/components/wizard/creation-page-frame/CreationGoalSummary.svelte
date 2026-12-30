<script lang="ts">
  import { tick } from "svelte";
  import type { SetupHardwareHints } from "@kombiverselabs/ui/usecase";
  import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { GoalsSlice } from "#lib/creation/core/index.js";
  import { tr } from "#lib/i18n.svelte.js";
  import {
    creationGoals,
    type CreationStackChoices,
  } from "#lib/wizard/creationGoals.js";
  import { getEasyGoalQuestions } from "#lib/wizard/index.js";
  import { goalTitle } from "#lib/wizard/creationGoalText.js";
  import {
    isPlannedUseCaseGoal,
    type PlannedUseCaseGoalKey,
  } from "#lib/wizard/standardBundle.js";
  import { goalSetup } from "../creation-goal-card/setup-flow.js";
  import { goalResult } from "../creation-goal-card/setup-result.js";
  import SetupResult from "../creation-goal-card/SetupResult.svelte";

  let {
    catalog,
    config,
    stackChoices,
    questions = getEasyGoalQuestions(),
    hardware = {},
    example = false,
    onedit,
    onremoveinterest,
  }: {
    catalog: Map<string, UseCaseCatalogView>;
    config: GoalsSlice;
    stackChoices: CreationStackChoices;
    questions?: ReturnType<typeof getEasyGoalQuestions>;
    hardware?: SetupHardwareHints;
    example?: boolean;
    onedit: (id: string) => void;
    onremoveinterest: (goal: PlannedUseCaseGoalKey) => void;
  } = $props();

  const creation = useCreationContext();
  const chosen = $derived(
    creationGoals(questions, catalog).filter(
      (card) => card.question && config.goals?.[card.question.configKey],
    ),
  );
  const selected = $derived(
    chosen.filter((card) => card.availability === "available"),
  );
  const interests = $derived(
    chosen.filter((card) => card.availability === "planned"),
  );
  const headingId = $props.id();
  let heading = $state<HTMLHeadingElement>();

  async function removeInterest(goal: string) {
    if (!isPlannedUseCaseGoal(goal)) return;
    // The entire summary disappears when this was its last item.
    const step = heading?.closest<HTMLElement>('div[tabindex="-1"]');
    onremoveinterest(goal);
    await tick();
    (heading ?? step)?.focus({ preventScroll: true });
  }
</script>

{#if catalog.size && (selected.length || interests.length)}
  <section
    class="mb-5 grid min-w-0 gap-2"
    aria-labelledby={headingId}
    data-testid="creation-goal-summary"
  >
    <h3
      id={headingId}
      bind:this={heading}
      tabindex="-1"
      class="text-base font-semibold"
    >
      {tr("wizard.result.title")}
    </h3>
    {#each selected as card (card.id)}
      {@const draft = goalSetup(
        card,
        config,
        card.catalog,
        hardware,
        creation.auth.withoutAccount,
      )}
      <SetupResult
        {card}
        {example}
        result={goalResult(card, draft, config, stackChoices, example)}
        onedit={() => onedit(card.id)}
      />
    {/each}
    {#each interests as card (card.id)}
      <div
        class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 text-sm"
        data-testid={`setup-interest-${card.id}`}
      >
        <span>{goalTitle(card)} · {tr("wizard.preview.comingSoon")}</span>
        <button
          type="button"
          class="text-primary min-h-11 font-semibold hover:underline focus-visible:outline-2"
          aria-label={`${tr("wizard.goals.removeInterest")} · ${goalTitle(card)}`}
          onclick={() => removeInterest(card.id)}
          >{tr("wizard.goals.removeInterest")}</button
        >
      </div>
    {/each}
  </section>
{/if}
