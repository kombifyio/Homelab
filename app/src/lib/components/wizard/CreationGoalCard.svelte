<script lang="ts">
  import { tick, untrack } from "svelte";
  import {
    ArrowRight,
    BookOpen,
    Check,
    CircleCheck,
    Plus,
    SlidersHorizontal,
    Sparkles,
    X,
  } from "@lucide/svelte";
  import {
    useCaseLabels,
    UseCaseArt,
    UseCaseCardCompact,
    type SetupHardwareHints,
  } from "@kombiverselabs/ui/usecase";
  import type {
    DetectedExistingApp,
    SmartHomeRecommendation,
  } from "#lib/api/unifier.js";
  import {
    maturityLabelled,
    type UseCaseCatalogView,
  } from "#lib/api/useCaseCatalog.js";
  import { useCaseGuideUrl } from "#lib/docs-links.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { GoalsSlice } from "#lib/creation/core/index.js";
  import { getLocale, tr } from "#lib/i18n.svelte.js";
  import type {
    CreationGoal,
    CreationStackChoices,
  } from "#lib/wizard/creationGoals.js";
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import { goalDescription } from "#lib/wizard/creationGoalText.js";
  import type { GoalConfigKey } from "#lib/wizard/index.js";
  import "./creation-goal-card/goal-card-layout.css";
  import { localUseCaseArt } from "./use-case-art.js";
  import CreationGoalControls from "./creation-goal-card/CreationGoalControls.svelte";
  import SetupDecisionConflict from "./creation-goal-card/SetupDecisionConflict.svelte";
  import CreationGoalDetails from "./creation-goal-card/CreationGoalDetails.svelte";
  import CreationGoalServiceSheet from "./creation-goal-card/CreationGoalServiceSheet.svelte";
  import { createGoalCardController } from "./creation-goal-card/goal-card-controller.svelte.js";
  import { goalResult } from "./creation-goal-card/setup-result.js";

  /**
   * One package summary opens into the application picker and guided
   * setup. Both paths use the same release, resolver and draft.
   */
  let {
    card,
    config = $bindable(),
    runtimeCatalog,
    reviewMode = false,
    onGoalChange,
    onSettingChange,
    hardware = {},
    expanded,
    completed,
    hasNext,
    showAllDone,
    single,
    oncustomize,
    oncomplete,
    smartHomeRecommendation,
    detectedExistingApps = [],
    onAdoptExistingApp,
    onOverrideExistingApp,
    stackChoices,
  }: {
    card: CreationGoal;
    config: GoalsSlice;
    runtimeCatalog: Map<string, UseCaseCatalogView>;
    reviewMode?: boolean;
    onGoalChange: (goal: GoalConfigKey, value: boolean) => void;
    onSettingChange: (
      goal: GoalConfigKey,
      setting: string,
      value: string | boolean,
    ) => void;
    hardware?: SetupHardwareHints;
    expanded: boolean;
    completed: boolean;
    hasNext: boolean;
    showAllDone: boolean;
    single: boolean;
    oncustomize: () => void;
    oncomplete: () => void;
    smartHomeRecommendation?: SmartHomeRecommendation;
    detectedExistingApps?: DetectedExistingApp[];
    onAdoptExistingApp?: (app: DetectedExistingApp) => void;
    onOverrideExistingApp?: (app: DetectedExistingApp) => void;
    /** The homelab-wide answers this card starts from. */
    stackChoices: CreationStackChoices;
  } = $props();

  const creation = useCreationContext();
  const appearance = creation.appearance;
  const localArt = $derived(localUseCaseArt(card.id, $appearance === "dark"));

  const filesSaved = useWizardField("files-saved", "immediate");
  const devSaved = useWizardField("dev-saved", "immediate");
  const mailSaved = useWizardField("mail-saved", "immediate");
  const savedField = $derived(
    card.id === "files"
      ? filesSaved
      : card.id === "dev"
        ? devSaved
        : card.id === "mail"
          ? mailSaved
          : undefined,
  );

  const controller = createGoalCardController({
    getCard: () => card,
    getConfig: () => config,
    getRuntimeCatalog: () => runtimeCatalog,
    getReviewMode: () => reviewMode,
    getHardware: () => hardware,
    getDetectedExistingApps: () => detectedExistingApps,
    getSmartHomeExistingConflict: () =>
      Boolean(stackChoices?.smartHomeExistingConflict),
    getExperienceLevel: () => creation.experience.level,
    getWithoutAccount: () => creation.auth.withoutAccount,
    onGoalChange: (goal, value) => onGoalChange(goal, value),
    onSettingChange: (goal, setting, value) =>
      onSettingChange(goal, setting, value),
    onComplete: () => {
      answering = false;
      controller.setAdvancedOpen(false);
      oncomplete();
    },
  });

  const result = $derived(
    goalResult(card, controller.setup, config, stackChoices, reviewMode),
  );
  const pending = $derived(
    !!savedField?.invalid || (!!result.issue && !controller.conflict),
  );
  // A question the person is answering stays until they apply it. Closing on
  // the first answer would drop the focus and put the other choices out of
  // reach of the arrow keys.
  let answering = $state(untrack(() => result.originOpen));
  $effect(() => {
    if (result.originOpen) answering = true;
  });
  const compact = $derived(
    !expanded && !answering && !pending && !result.needsDecision,
  );
  const guide = $derived(useCaseGuideUrl(card.catalog?.docsPath));
  // A loaded catalog can supply settings before delivery is known. The
  // result keeps that distinction visible, including after confirmation.
  const available = $derived(!!controller.catalogView);
  const canRecommend = $derived(
    !pending && !result.saved && !result.originOpen && controller.canRecommend,
  );
  // Finishing an untouched guide has the same effect as taking its shortcut.
  const fresh = $derived(canRecommend && !controller.hasChoices);

  function accept(event: MouseEvent) {
    // A double-click on one card must not accept the next package.
    if (event.detail > 1 || !available || pending || result.needsDecision)
      return;
    if (compact && completed) oncomplete();
    else if (fresh) controller.applyRecommendation();
    // The full guide commits its resolved answer in onApplySetup. Here the
    // person is keeping a draft or finishing a card without questions.
    else controller.applySetup();
  }

  let panel = $state<HTMLElement>();
  function withDecisionFocus<T>(action: (value: T) => void) {
    return (value: T) => {
      action(value);
      if (controller.conflict)
        void tick().then(() =>
          panel
            ?.querySelector<HTMLElement>(
              "fieldset[aria-describedby] button:enabled",
            )
            ?.focus(),
        );
    };
  }
</script>

<div
  bind:this={panel}
  class="goal-card guided"
  class:compact
  class:advanced-open={!compact &&
    controller.advancedOpen &&
    !result.needsDecision}
  data-card-id={card.id}
  data-testid={`creation-goal-card-${card.id}`}
  data-local-art={localArt ? "true" : undefined}
  style:--local-art={localArt}
>
  {#snippet visual()}
    <UseCaseArt
      class="goal-art"
      useCase={card.id}
      dark={$appearance === "dark"}
      shade={true}
      priority={true}
    />
  {/snippet}
  {#snippet controls()}
    <div class="goal-toolbar">
      {#if maturityLabelled(card.catalog?.maturity)}
        <span
          class="maturity-chip"
          data-maturity={card.catalog?.maturity}
          data-testid={`maturity-${card.id}`}
          title={tr("wizard.status.hint")}
          >{tr(`wizard.status.${card.catalog?.maturity}`)}</span
        >
      {/if}
      <div class="tools">
        {#if !compact && canRecommend}
          <button
            type="button"
            class="use-default"
            data-testid="configure-defaults"
            title={tr("wizard.goals.configure.replace", {
              useCase: controller.title,
            })}
            onclick={(event) => {
              if (event.detail <= 1) controller.applyRecommendation();
            }}
          >
            <Sparkles size={16} aria-hidden="true" />
            {tr("wizard.goals.configure.defaults")}
          </button>
        {/if}
        {#if guide}
          <a
            href={guide}
            target="_blank"
            rel="noreferrer"
            title={tr("wizard.goals.learnMore")}
            aria-label={tr("wizard.goals.learnMore")}
          >
            <BookOpen size={17} aria-hidden="true" />
          </a>
        {/if}
        {#if single}
          {@const label = tr(
            controller.selected ? "wizard.goals.remove" : "wizard.goals.add",
          )}
          <button
            type="button"
            title={label}
            aria-label={label}
            onclick={() => controller.toggleGoal(!controller.selected)}
          >
            {#if controller.selected}<X
                size={17}
                aria-hidden="true"
              />{:else}<Plus size={17} aria-hidden="true" />{/if}
          </button>
        {/if}
      </div>
    </div>
    {#if !compact && !pending && (!controller.conflict || controller.conflict === "files-office" || !controller.conflictOptions.change || !controller.conflictOptions.keep)}
      <div class="goal-apps">
        <CreationGoalControls
          {card}
          title={controller.title}
          hasFlow={Boolean(controller.flow)}
          bundles={controller.catalogView?.bundles}
          chosen={controller.chosen}
          notInRelease={controller.notInRelease}
          components={controller.backendComponents}
          disabledIds={controller.disabledBackendIds}
          appLock={controller.appLock}
          onSelect={withDecisionFocus(controller.choose)}
          onInfo={controller.openServiceInfo}
        />
      </div>
    {/if}
  {/snippet}
  {#snippet details()}
    {#if savedField?.invalid}
      <SetupDecisionConflict pending={savedField} />
    {:else if controller.conflict}
      <SetupDecisionConflict
        conflict={controller.conflict}
        extras={controller.affectedExtras}
        keep={controller.conflictOptions.keep}
        change={controller.conflictOptions.change}
        onResolve={(change) => {
          oncustomize();
          controller.resolveConflict(change);
        }}
      />
    {:else}
      <CreationGoalDetails
        {card}
        {result}
        {compact}
        onInfo={controller.openServiceInfo}
        title={controller.title}
        catalogView={controller.catalogView}
        onboarding={controller.onboarding}
        flow={controller.flow}
        level={controller.level}
        setupAnswers={controller.answers()}
        setupLabels={controller.setupLabels}
        chosenTemplate={controller.chosenTemplate}
        matchingExistingApps={controller.matchingExistingApps}
        smartHomeOrigin={stackChoices?.smartHomeExistingConflict
          ? undefined
          : config.useCaseSettings?.["smart-home"]?.["instance-origin"]}
        {smartHomeRecommendation}
        {stackChoices}
        {reviewMode}
        ownLevel={controller.ownLevel}
        hasTextSettings={controller.hasTextSettings}
        choiceSettings={controller.choiceSettings}
        advancedOpen={controller.advancedOpen}
        values={controller.values}
        canChooseBackend={(alternative) =>
          controller.canChoose("backend", alternative)}
        onApplyTemplate={withDecisionFocus(controller.applyTemplate)}
        onChooseApp={withDecisionFocus(controller.choose)}
        onStoreSetup={withDecisionFocus(controller.storeSetup)}
        onApplySetup={(choice) => {
          if (result.needsDecision) {
            panel
              ?.querySelector<HTMLElement>('.outcome [role="alert"]')
              ?.focus();
          } else if (fresh) controller.applyRecommendation();
          else if (available && !pending) controller.applySetup(choice);
        }}
        onRemove={() => controller.toggleGoal(false)}
        {onAdoptExistingApp}
        {onOverrideExistingApp}
        onChooseLevel={controller.chooseLevel}
        onAdvancedOpenChange={controller.setAdvancedOpen}
        onSettingChange={controller.changeSetting}
      />
      {#if compact || (!controller.flow && !result.needsDecision)}
        <div class="goal-actions">
          {#if compact && completed}
            <span
              class="confirmed"
              role="status"
              data-testid="configure-status"
            >
              <CircleCheck size={19} aria-hidden="true" />
              {showAllDone
                ? tr("wizard.goals.configure.allDone")
                : tr("wizard.goals.configure.completed", {
                    useCase: controller.title,
                  })}
            </span>
          {/if}
          {#if compact && !result.saved}
            <button
              type="button"
              data-kx="control"
              data-variant="secondary"
              data-testid="configure-customize"
              onclick={oncustomize}
            >
              <SlidersHorizontal size={16} aria-hidden="true" />
              {tr("wizard.goals.configure.customize")}
            </button>
          {/if}
          {#if available && (!compact || !completed || hasNext)}
            {@const proceed = compact && completed}
            {@const standard = !proceed && fresh}
            <button
              type="button"
              data-kx="control"
              data-variant="primary"
              data-testid={proceed
                ? "configure-resume"
                : compact && standard
                  ? "configure-defaults"
                  : "configure-accept"}
              onclick={accept}
            >
              {#if standard}<Sparkles size={16} aria-hidden="true" />{/if}
              {tr(
                proceed
                  ? "wizard.goals.configure.next"
                  : result.saved
                    ? "wizard.goals.saveInterest"
                    : standard
                      ? "wizard.goals.configure.defaults"
                      : "wizard.result.apply",
              )}
              {#if !hasNext}<Check
                  size={16}
                  aria-hidden="true"
                />{:else}<ArrowRight
                  size={16}
                  aria-hidden="true"
                  class="rtl:rotate-180"
                />{/if}
            </button>
          {/if}
        </div>
      {/if}
    {/if}
  {/snippet}
  <UseCaseCardCompact
    name={controller.title}
    description={goalDescription(card)}
    planState={controller.selected ? "included" : "available"}
    layout="tile"
    labels={useCaseLabels(getLocale())}
    {visual}
    {controls}
    {details}
    expanded={true}
    selectable={false}
  />
</div>

{#if controller.serviceInfo}
  <CreationGoalServiceSheet
    useCase={card.id}
    service={controller.serviceInfo.component}
    notInRelease={controller.notInRelease ||
      card.catalog?.deliverable === false}
    title={controller.title}
    {reviewMode}
    inspectOnly={compact}
    status={result.state === "planned" || result.state === "example"
      ? tr(`wizard.result.state.${result.state}`)
      : tr("wizard.goals.configure.suggested")}
    appLock={controller.appLock}
    canChooseService={controller.canChoose(
      "backend",
      controller.serviceInfo.component.id,
    )}
    onClose={controller.closeServiceInfo}
    onChooseService={withDecisionFocus(controller.chooseServiceFromSheet)}
  />
{/if}
