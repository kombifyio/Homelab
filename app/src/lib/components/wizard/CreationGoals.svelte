<script lang="ts">
  import { onMount, tick, type Snippet } from "svelte";
  import type { SetupHardwareHints } from "@kombiverselabs/ui/usecase";
  import { addressParam } from "#lib/adoption/address-state.js";
  import {
    ANSWER_PARAM,
    parseExistingAnswer,
    SMART_HOME,
  } from "#lib/adoption/existing-home-assistant.js";
  import { smartHomeOrigin } from "./creation-goal-card/smart-home-mail-setup.js";
  import {
    creationGoals,
    supportsCreationChoice,
    type CreationGoal,
    type CreationStackChoices,
    type CreationStage,
  } from "#lib/wizard/creationGoals.js";
  import {
    getEasyGoalQuestions,
    type GoalConfigKey,
    type BundleQuestionDefinition,
  } from "#lib/wizard/index.js";
  import type {
    BlueprintProfile,
    UseCaseCatalogView,
  } from "#lib/api/useCaseCatalog.js";
  import { tr } from "#lib/i18n.svelte.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { GoalsSlice } from "#lib/creation/core/index.js";
  import type {
    CapacityHint as CapacityHintModel,
    CapacitySize,
  } from "#lib/wizard/capacity-view.js";
  import type {
    DetectedExistingApp,
    ProStarterAlternative,
    ProStarterEvaluation,
    SmartHomeRecommendation,
  } from "#lib/api/unifier.js";
  import CreationGoalsPick from "./CreationGoalsPick.svelte";
  import CreationGoalsConfigure from "./CreationGoalsConfigure.svelte";
  import CreationTemplates from "./CreationTemplates.svelte";
  import { selectedCanonicalUseCasesFromGoals } from "#lib/wizard/standardBundle.js";
  import {
    creationTemplates,
    goalTemplates,
    liveTemplates,
    templateHolds,
    ringGradient,
    templateColors,
    templateSelection,
    toggleTemplate,
    type CreationTemplateId,
  } from "#lib/wizard/creationTemplates.js";

  /**
   * Step 1 in two stages (workspace KOMBIFY-DESIGN-SYSTEM-STANDARD.md §9):
   * the choice of use cases as small fixed elements, then the configuration
   * of the chosen ones, with details on request. The host owns the stage, so
   * its forward and back buttons move between them.
   */
  let {
    config = $bindable(),
    catalog,
    blueprintProfiles,
    onGoalChange,
    onSettingChange,
    stage,
    onstagechange,
    reviewMode = false,
    questions = getEasyGoalQuestions(),
    runtimeCatalog = catalog,
    ondisclose,
    hardware = {},
    focus,
    installedGoals = [],
    capacityHint,
    onCapacitySize,
    onCapacityOmit,
    smartHomeRecommendation,
    proStarters,
    onStarterAlternative,
    detectedExistingApps = [],
    onAdoptExistingApp,
    onOverrideExistingApp,
    stackChoices,
    homelab,
  }: {
    config: GoalsSlice;
    catalog: Map<string, UseCaseCatalogView>;
    /** The profiles the release declares; none leaves the template row out. */
    blueprintProfiles: readonly BlueprintProfile[];
    onGoalChange: (goal: GoalConfigKey, value: boolean) => void;
    onSettingChange: (
      goal: GoalConfigKey,
      setting: string,
      value: string | boolean,
    ) => void;
    stage: CreationStage;
    onstagechange: (stage: CreationStage) => void;
    reviewMode?: boolean;
    questions?: BundleQuestionDefinition<GoalConfigKey>[];
    runtimeCatalog?: Map<string, UseCaseCatalogView>;
    ondisclose?: (event: {
      kind: "detail-level" | "drawer" | "group";
      id?: string;
      open: boolean;
    }) => void;
    /** Hardware Homelab already knows, for the guided-setup recommendation. */
    hardware?: SetupHardwareHints;
    /**
     * The one use case the person came for: only its card, opened. A use case
     * the catalog cannot offer leaves the whole choice.
     */
    focus?: string;
    /** Use cases the homelab already runs: shown as installed. */
    installedGoals?: readonly string[];
    capacityHint?: CapacityHintModel;
    onCapacitySize?: (size: CapacitySize) => void;
    onCapacityOmit?: (goal: string) => void;
    smartHomeRecommendation?: SmartHomeRecommendation;
    proStarters?: Record<string, ProStarterEvaluation>;
    onStarterAlternative?: (alt: ProStarterAlternative) => void;
    detectedExistingApps?: DetectedExistingApp[];
    onAdoptExistingApp?: (app: DetectedExistingApp) => void;
    onOverrideExistingApp?: (app: DetectedExistingApp) => void;
    /** The homelab-wide answers each card starts from. */
    stackChoices: CreationStackChoices;
    /** The homelab-wide questions of the configuration, beside the list. */
    homelab?: Snippet;
  } = $props();

  const allCards = $derived(creationGoals(questions, catalog));
  const focused = $derived(
    allCards.find(
      (card) => card.id === focus && card.availability === "available",
    ),
  );
  const available = $derived(
    allCards.filter((card) => card.availability === "available"),
  );
  // Available first, then planned (selectable intents), then coming soon.
  const ordered = $derived([
    ...available,
    ...allCards.filter((card) => card.availability === "planned"),
    ...allCards.filter(
      (card) =>
        card.availability !== "available" && card.availability !== "planned",
    ),
  ]);
  const chosen = $derived(available.filter(isSelected));
  // A focused hand-off can resume a draft with more than one goal. Keep
  // all selected cards reachable, including their local validation errors.
  const single = $derived(
    chosen.length > 1 || (chosen.length && chosen[0] !== focused)
      ? undefined
      : focused,
  );

  const creation = useCreationContext();
  const appearance = creation.appearance;
  const standardStart = $derived(
    creation.features.isEnabled("server_hardware_fit"),
  );

  // The standard starting profile and its added goals travel with the draft;
  // only explicitly selected use cases enter the creation run.
  let switchedOn = $state<CreationTemplateId[]>([]);
  const profiles = $derived(
    creationTemplates(blueprintProfiles)
      .map((template) => ({
        template,
        selection: templateSelection(
          template,
          allCards,
          standardStart,
          proStarters?.[template.id],
        ),
      }))
      .filter(({ selection }) => selection.goals.length > 0),
  );
  const selections = $derived(
    new Map(
      profiles.map(({ template, selection }) => [template.id, selection]),
    ),
  );
  const live = $derived(
    liveTemplates(
      standardStart ? Object.keys(config.creationProfiles ?? {}) : switchedOn,
      selections,
      config.goals,
    ),
  );

  function toggleProfile(id: CreationTemplateId) {
    if (standardStart) {
      const offered = profiles.find(({ template }) => template.id === id);
      if (!offered) return;
      const { template, selection } = offered;
      config.creationProfiles ??= {};
      if (live.includes(id)) {
        const added = config.creationProfiles[id]?.added ?? [];
        delete config.creationProfiles[id];
        const held = new Set(
          live
            .filter((other) => other !== id)
            .flatMap((other) => selections.get(other)?.goals ?? []),
        );
        for (const goal of added) {
          const successor = live.find(
            (other) =>
              other !== id && templateHolds(selections.get(other), goal),
          );
          if (successor) config.creationProfiles[successor]?.added.push(goal);
          else if (!held.has(goal)) onGoalChange(goal, false);
        }
      } else {
        const added = selection.goals.filter((goal) => !config.goals?.[goal]);
        config.creationProfiles[id] = {
          added,
          allowedExpansion: [...template.profile.allowedExpansion],
        };
        for (const goal of selection.goals) {
          // Never replace an existing choice or an explicit setting.
          if (!config.goals?.[goal]) {
            const card = allCards.find(
              (item) => item.question?.configKey === goal,
            );
            const values = config.useCaseSettings?.[goal] ?? {};
            // Preserve full default Photos (Immich with smart search); never
            // silently downgrade Photos to Immich Lite. Keep Smart Home in
            // container mode and Mail on existing-mail access by default.
            const settings: Record<string, string> = {
              ...(goal === "photos" ? { backend: "immich" } : {}),
              ...(goal === "smart-home"
                ? { "operating-form": "container" }
                : {}),
              ...(goal === "mail" ? { hosting: "existing" } : {}),
            };
            for (const [setting, value] of Object.entries(settings)) {
              if (
                values[setting] === undefined &&
                supportsCreationChoice(
                  runtimeCatalog.get(card?.id ?? ""),
                  setting,
                  value,
                )
              )
                onSettingChange(goal, setting, value);
            }
          }
          onGoalChange(goal, true);
        }
      }
      return;
    }
    const next = toggleTemplate(id, live, selections);
    switchedOn = next.on;
    for (const goal of next.select) onGoalChange(goal, true);
    for (const goal of next.deselect) onGoalChange(goal, false);
  }

  // A use case taken away by hand leaves the selection, and every profile
  // that held it is no longer on, also when the use case comes back.
  function changeGoal(goal: GoalConfigKey, value: boolean) {
    const previouslyLive = live;
    onGoalChange(goal, value);
    if (!value && standardStart && config.creationProfiles) {
      for (const id of previouslyLive) {
        if (templateHolds(selections.get(id), goal))
          delete config.creationProfiles[id];
      }
    }
    if (!value)
      switchedOn = switchedOn.filter(
        (id) => !templateHolds(selections.get(id), goal),
      );
  }

  /** The ring of a chosen use case: the colours of the profiles holding it. */
  function profileRing(card: CreationGoal) {
    if (!card.question || !isSelected(card)) return undefined;
    const holding = goalTemplates(card.question.configKey, live, profiles);
    const dark = $appearance === "dark";
    const colors = holding.map(
      (template) => templateColors(template, dark).accent,
    );
    const gradient = ringGradient(colors);
    if (!gradient) return undefined;
    return {
      gradient,
      label: tr("wizard.templates.partOf", {
        profiles: holding.map((template) => tr(template.titleKey)).join(", "),
      }),
      // The profiles' icons: membership that does not rely on colour.
      marks: holding.map((template) => {
        const own = templateColors(template, dark);
        return {
          id: template.id,
          icon: template.icon,
          surface: own.surface,
          accent: own.accent,
          on: own.onSurface,
        };
      }),
    };
  }
  // The final review can return directly to the chosen card. This is
  // presentation state only. It never selects a previously removed goal.
  let handedGoal = $state<string | undefined>();
  const initial = $derived(stackChoices?.editingGoal ?? handedGoal);
  let root = $state<HTMLDivElement>();

  function isSelected(card: CreationGoal) {
    return !!card.question && config.goals?.[card.question.configKey] === true;
  }
  // Nothing chosen leaves nothing to configure.
  $effect(() => {
    if (stage === "configure" && !single && chosen.length === 0)
      onstagechange("pick");
  });

  onMount(() => {
    void creation.experience.load();
    // A link that hands over setup answers opens that use case's card.
    const handed = Object.keys(config.useCaseSetupAnswers ?? {});
    const target = available.find((card) => card.id === handed[0]);
    const homeAssistantAnswer = parseExistingAnswer(addressParam(ANSWER_PARAM));
    const origin = smartHomeOrigin(config.useCaseSettings?.[SMART_HOME]);
    const smartHome =
      !reviewMode &&
      ((homeAssistantAnswer === "search" && !origin) ||
        (homeAssistantAnswer === "existing" && origin !== "new"))
        ? available.find((card) => card.id === SMART_HOME)
        : undefined;
    // Only the entry point that received a link may resolve it. A stored
    // answer is not permission to re-select a removed goal or change its app.
    if (smartHome && isSelected(smartHome) && !single) {
      handedGoal = smartHome.id;
      onstagechange("configure");
    } else if (focused && !single && chosen.length) {
      handedGoal = isSelected(focused) ? focused.id : chosen[0]?.id;
      onstagechange("configure");
    } else if (handed.length === 1 && target && isSelected(target) && !single) {
      handedGoal = target.id;
      onstagechange("configure");
    }
  });

  async function addUseCase() {
    onstagechange("pick");
    await tick();
    root?.scrollIntoView({ block: "start", behavior: "smooth" });
  }
</script>

<div
  bind:this={root}
  class="goals-preview"
  data-testid={reviewMode ? "creation-goals-preview" : "creation-goals"}
  data-stage={single ? "configure" : stage}
>
  {#if single || stage === "configure"}
    <CreationGoalsConfigure
      cards={chosen}
      planned={allCards.filter(
        (card) => card.availability === "planned" && isSelected(card),
      )}
      bind:config
      {runtimeCatalog}
      {reviewMode}
      onGoalChange={changeGoal}
      {onSettingChange}
      {hardware}
      {single}
      {initial}
      onadd={addUseCase}
      {ondisclose}
      {capacityHint}
      {onCapacitySize}
      {onCapacityOmit}
      {smartHomeRecommendation}
      {detectedExistingApps}
      {onAdoptExistingApp}
      {onOverrideExistingApp}
      {stackChoices}
      {homelab}
    />
  {:else}
    <CreationGoalsPick
      cards={ordered}
      {config}
      {reviewMode}
      {installedGoals}
      onGoalChange={changeGoal}
      ring={profileRing}
      {capacityHint}
      {onCapacitySize}
      {onCapacityOmit}
    >
      {#snippet templates()}
        <CreationTemplates
          templates={profiles}
          selected={selectedCanonicalUseCasesFromGoals(config.goals)}
          wishes={config.creationProfiles}
          {live}
          {standardStart}
          {proStarters}
          cards={allCards}
          ontoggle={toggleProfile}
          onalternative={onStarterAlternative}
        />
      {/snippet}
    </CreationGoalsPick>
  {/if}
</div>

<style>
  .goals-preview {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: 0;
    width: 100%;
    /* Uses the window's width up to the wide card; beyond that it stays centered. */
    max-width: 1440px;
    margin-inline: auto;
    min-width: 0;
    scroll-margin-block-start: 16px;
  }
</style>
