<script lang="ts">
  import type { Component } from "svelte";
  import { Info } from "@lucide/svelte";
  import {
    resolveSetup,
    UseCaseGuidedSetup,
    type UseCaseSetupAnswers,
    type UseCaseSetupChoice,
    type UseCaseSetupFlow,
    type UseCaseSetupLabels,
    type UseCaseSetupResult,
  } from "@kombiverselabs/ui/usecase";
  import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
  import Button from "#lib/components/ui/Button.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import SetupIllustration, {
    type ChoiceAppBadge,
  } from "./SetupIllustration.svelte";
  import {
    flowForNewHomeAssistant,
    ORIGIN,
    smartHomeOrigin,
  } from "./smart-home-mail-setup.js";
  import SmartHomeOrigin from "./SmartHomeOrigin.svelte";
  import "./setup-choices.css";

  let {
    flow,
    catalogView,
    answers,
    step = $bindable(0),
    level,
    label,
    labels,
    originUnconfirmed = false,
    onchange,
    oncomplete,
  }: {
    flow: UseCaseSetupFlow;
    catalogView?: UseCaseCatalogView;
    answers: UseCaseSetupAnswers;
    step: number;
    level: number;
    label: string;
    labels: UseCaseSetupLabels;
    originUnconfirmed?: boolean;
    onchange: (result: UseCaseSetupResult) => void;
    oncomplete: (result: UseCaseSetupResult) => void;
  } = $props();

  // Whether Home Assistant is already there comes first and on its own. The
  // rest of the guide is about setting up a new one.
  const asksOrigin = $derived(
    flow.questions.some((question) => question.id === ORIGIN),
  );
  const origin = $derived(
    originUnconfirmed
      ? undefined
      : smartHomeOrigin({ [ORIGIN]: [answers[ORIGIN]].flat()[0] ?? "" }),
  );
  const guided = $derived(
    !asksOrigin
      ? flow
      : origin === "new"
        ? flowForNewHomeAssistant(flow)
        : undefined,
  );
  function answerOrigin(next: "new" | "existing" | undefined) {
    step = 0;
    onchange(resolveSetup(flow, { ...answers, [ORIGIN]: next ? [next] : [] }));
  }

  function choiceApps(choice: UseCaseSetupChoice): ChoiceAppBadge[] {
    const ids: string[] = [...(choice.tools ?? [])];
    if (!ids.length && catalogView) {
      const setting = catalogView.settings.find(
        (item) => item.id === choice.id && item.workloadRef,
      );
      const addon = setting
        ? catalogView.addOns?.find((item) => item.id === setting.workloadRef)
        : undefined;
      if (addon?.defaultAlternative) ids.push(addon.defaultAlternative);
    }
    const resolved: ChoiceAppBadge[] = [];
    for (const toolId of ids) {
      if (!toolId || resolved.some((entry) => entry.id === toolId)) continue;
      const component = catalogView?.components.find(
        (item) => item.id === toolId,
      );
      resolved.push({ id: toolId, name: component?.name ?? toolId });
    }
    return resolved;
  }

  // Bind the catalog id and unlocked application badges to the shared guide's
  // icon slot. Keep supplied first-step marks and their Kubi indicator. Neither
  // the order nor the effects of the questions change when showing explanations.
  function picture(
    id: string,
    described: boolean,
    apps: ChoiceAppBadge[],
    mark?: Component<{ size?: number }>,
  ): Component<{ size?: number }> {
    return (anchor) => {
      SetupIllustration(anchor, { id, described, apps, mark });
      return {};
    };
  }
  const illustrated = $derived(
    guided && {
      ...guided,
      questions: guided.questions.map((question) => ({
        ...question,
        choices: question.choices.map((choice) => ({
          ...choice,
          icon: picture(
            choice.id,
            !!choice.description,
            choiceApps(choice),
            choice.icon,
          ),
        })),
      })),
    },
  );
  const guideId = $props.id();
  let explain = $state(false);
</script>

{#if asksOrigin}
  <SmartHomeOrigin {origin} onanswer={answerOrigin} />
{/if}
{#if illustrated}
  <div class="setup-guidance" class:explain>
    <!-- A sibling, never an interactive child of a radio or checkbox label. -->
    <button
      class="explain-choices"
      type="button"
      aria-expanded={explain}
      aria-controls={guideId}
      aria-label={tr("wizard.goals.explainChoices")}
      title={tr("wizard.goals.explainChoices")}
      onclick={() => (explain = !explain)}
    >
      <Info size={17} aria-hidden="true" />
    </button>
    <div id={guideId}>
      <UseCaseGuidedSetup
        class="goal-setup"
        bind:step
        flow={illustrated}
        {level}
        {answers}
        {label}
        {labels}
        {onchange}
        {oncomplete}
      />
    </div>
  </div>
{:else if origin}
  <Button
    variant="secondary"
    testId="smart-home-origin-apply"
    onclick={() => oncomplete(resolveSetup(flow, answers))}
    >{labels.apply}</Button
  >
{/if}
