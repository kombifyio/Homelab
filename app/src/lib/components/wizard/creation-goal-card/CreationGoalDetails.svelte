<script lang="ts">
  import { untrack } from "svelte";
  import SetupResult from "./SetupResult.svelte";
  import SetupGuidance from "./SetupGuidance.svelte";
  import type { GoalResult } from "./setup-result.js";
  import { ArrowUpRight, ChevronDown, House } from "@lucide/svelte";
  import SetupPreset from "./SetupPreset.svelte";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import {
    type UseCaseSetupAnswers,
    type UseCaseSetupFlow,
    type UseCaseSetupLabels,
    type UseCaseSetupResult,
  } from "@kombiverselabs/ui/usecase";
  import { useCreationContext } from "#lib/creation/context.js";
  import {
    existingHomeAssistantHref,
    loadKeptAdoption,
    type KeptInstallation,
  } from "#lib/adoption/existing-home-assistant.js";
  import { parseApiError } from "#lib/api/errors.js";
  import { recheckPageAccount } from "#lib/auth/account-change.svelte.js";
  import type {
    DetectedExistingApp,
    SmartHomeRecommendation,
  } from "#lib/api/unifier.js";
  import type {
    UseCaseCatalogComponent,
    UseCaseCatalogView,
  } from "#lib/api/useCaseCatalog.js";
  import { tr } from "#lib/i18n.svelte.js";
  import type {
    CreationGoal,
    CreationStackChoices,
  } from "#lib/wizard/creationGoals.js";
  import {
    WORKLOAD_BOOTSTRAP_LEVELS,
    type WorkloadBootstrapLevel,
  } from "#lib/wizard/types.js";
  import type {
    UseCaseOnboarding,
    UseCaseTemplate,
  } from "#lib/wizard/useCaseOnboarding.js";
  import ExistingAppTakeoverBanner from "../ExistingAppTakeoverBanner.svelte";
  import SmartHomeAdvice from "../SmartHomeAdvice.svelte";
  import UseCaseSettings from "../UseCaseSettings.svelte";
  import CreationGoalTemplates from "./CreationGoalTemplates.svelte";
  import { INHERIT, bootstrapLevelLabel } from "./goal-card-helpers.js";

  interface Props {
    card: CreationGoal;
    result: GoalResult;
    compact: boolean;
    onInfo: (app: UseCaseCatalogComponent, trigger: HTMLButtonElement) => void;
    title: string;
    catalogView: UseCaseCatalogView | undefined;
    onboarding: UseCaseOnboarding;
    flow: UseCaseSetupFlow | undefined;
    level: number;
    setupAnswers: UseCaseSetupAnswers;
    setupLabels: UseCaseSetupLabels;
    chosenTemplate: string;
    matchingExistingApps: DetectedExistingApp[];
    smartHomeOrigin: string | boolean | undefined;
    smartHomeRecommendation: SmartHomeRecommendation | undefined;
    stackChoices: CreationStackChoices | undefined;
    reviewMode: boolean;
    ownLevel: WorkloadBootstrapLevel | undefined;
    hasTextSettings: boolean;
    choiceSettings: string[];
    advancedOpen: boolean;
    values: Record<string, string | boolean>;
    canChooseBackend: (alternative: string) => boolean;
    onApplyTemplate: (template: UseCaseTemplate) => void;
    onChooseApp: (id: string) => void;
    onStoreSetup: (result: UseCaseSetupResult) => void;
    onApplySetup: (result: UseCaseSetupResult) => void;
    onRemove: () => void;
    onAdoptExistingApp?: (app: DetectedExistingApp) => void;
    onOverrideExistingApp?: (app: DetectedExistingApp) => void;
    onChooseLevel: (value: string) => void;
    onAdvancedOpenChange: (open: boolean) => void;
    onSettingChange: (id: string, value: string | boolean) => void;
  }

  let {
    card,
    result,
    compact,
    onInfo,
    title,
    catalogView,
    onboarding,
    flow,
    level,
    setupAnswers,
    setupLabels,
    chosenTemplate,
    matchingExistingApps,
    smartHomeOrigin,
    smartHomeRecommendation,
    stackChoices,
    reviewMode,
    ownLevel,
    hasTextSettings,
    choiceSettings,
    advancedOpen,
    values,
    canChooseBackend,
    onApplyTemplate,
    onChooseApp,
    onStoreSetup,
    onApplySetup,
    onRemove,
    onAdoptExistingApp,
    onOverrideExistingApp,
    onChooseLevel,
    onAdvancedOpenChange,
    onSettingChange,
  }: Props = $props();

  const creation = useCreationContext();

  // The shared guide clamps the index to the visible review. Its own
  // Change actions take the person to the exact question, preserving
  // the other answers and the chosen explanation level.
  let step = $state(
    untrack(() =>
      stackChoices?.editingGoal === card.id ? (flow?.questions.length ?? 0) : 0,
    ),
  );
  // An incoming warning can open the section. A choice inside must not
  // close it and strand keyboard focus when the warning clears.
  let depthOpen = $state(false);
  const downgraded = $derived(result.downgraded);
  // Only a single one is named for the person; of several they pick one there.
  const homeAssistants = $derived(
    matchingExistingApps.filter((app) => app.app_id === "home-assistant"),
  );
  const onlyInstallation = $derived(
    homeAssistants.length === 1 ? homeAssistants[0]?.source : undefined,
  );
  let keptInstallation = $state<KeptInstallation | null>(null);
  $effect(() => {
    if (
      !compact ||
      card.id !== "smart-home" ||
      smartHomeOrigin !== "existing" ||
      reviewMode
    ) {
      keptInstallation = null;
      return;
    }
    let current = true;
    void loadKeptAdoption().then(
      (kept) => {
        if (current) keptInstallation = kept.installation;
      },
      (cause) => {
        if (!current) return;
        keptInstallation = null;
        const problem = parseApiError(cause);
        if (problem.isForbidden || problem.isNotFound) {
          void recheckPageAccount().catch(() => {});
        }
      },
    );
    return () => {
      current = false;
    };
  });
  const linkedInstallation = $derived(
    keptInstallation
      ? { ref: keptInstallation.ref, server_id: keptInstallation.server_id }
      : onlyInstallation,
  );
  $effect(() => {
    if (downgraded) depthOpen = true;
  });
</script>

<div class="detail-content">
  <div class="goal-details">
    {#if matchingExistingApps.length > 0}
      <ExistingAppTakeoverBanner
        apps={matchingExistingApps}
        {smartHomeOrigin}
        onAdopt={onAdoptExistingApp}
        onOverride={onOverrideExistingApp}
        compact
      />
    {/if}
    {#if compact && card.id === "smart-home" && smartHomeOrigin === "existing" && !reviewMode}
      <div
        class="existing-review-callout"
        data-testid="smart-home-existing-callout"
      >
        <p>{tr("wizard.goals.smartHome.existingInspectNote")}</p>
        <a
          href={existingHomeAssistantHref({
            installation: linkedInstallation?.ref,
            server: linkedInstallation?.server_id,
            ...creation.existingHomeAssistant,
            answer: "existing",
          })}
          class="existing-review-link"
          data-testid="smart-home-view-existing-link"
        >
          {tr("wizard.existingApps.viewHomeAssistant")}<ArrowUpRight
            size={14}
            aria-hidden="true"
          />
        </a>
      </div>
    {/if}
    {#if card.id === "smart-home" && smartHomeRecommendation}
      <details
        class="smart-home-advice"
        open={smartHomeRecommendation.auto_detected}
      >
        <summary>{tr("wizard.smartHome.advice")}</summary>
        <SmartHomeAdvice recommendation={smartHomeRecommendation} compact />
      </details>
    {/if}
    <!-- A disclosure in the summary must not cover the guide on entry. -->
    {#key compact}
      <SetupResult
        {card}
        {result}
        example={reviewMode}
        oninfo={compact ? onInfo : undefined}
        onremove={onRemove}
        inGuide={!compact && Boolean(flow)}
      />
    {/key}
    {#if !compact && flow && card.id === "photos" && onboarding.templates.length > 0}
      <CreationGoalTemplates
        cardId={card.id}
        templates={onboarding.templates}
        {chosenTemplate}
        {canChooseBackend}
        {onApplyTemplate}
        smallServer={catalogView?.components.some(
          (item) => item.id === "immich-lite",
        ) && canChooseBackend("immich-lite")}
        smallSelected={values.backend === "immich-lite"}
        onSmallServer={() => onChooseApp("immich-lite")}
      />
    {/if}
    {#if !compact && flow}
      <SetupGuidance
        bind:step
        {flow}
        {catalogView}
        {level}
        answers={setupAnswers}
        label={title}
        labels={setupLabels}
        originUnconfirmed={card.id === "smart-home" &&
          Boolean(stackChoices?.smartHomeExistingConflict)}
        onchange={onStoreSetup}
        oncomplete={onApplySetup}
      />
    {/if}
    {#if !compact && card.id === "smart-home" && stackChoices?.dashboardSurface}
      <!-- Home Assistant keeps its own dashboards whichever surface
           manages the homelab. -->
      <p class="detail-tip" data-testid="dashboard-home-assistant">
        <House size={15} aria-hidden="true" /><span
          ><strong
            >{tr(
              stackChoices.dashboardSurface === "tool-native"
                ? "wizard.goals.dashboard.homeAssistant.nativeTitle"
                : "wizard.goals.dashboard.homeAssistant.title",
            )}</strong
          >
          {tr("wizard.goals.dashboard.homeAssistant.body", {
            address:
              stackChoices.smartHomeAddress ??
              tr("wizard.goals.dashboard.homeAssistant.addressPending"),
          })}</span
        >
      </p>
    {/if}
    {#if !compact && stackChoices && !stackChoices.bare && !result.saved && !reviewMode}
      <details class="depth" bind:open={depthOpen}>
        <summary>
          <span>{tr("wizard.bootstrapLevels.title")}</span>
          <strong>{result.depth}</strong>
          <ChevronDown size={16} aria-hidden="true" />
        </summary>
        <SettingsRow
          label={tr("wizard.bootstrapLevels.label", { useCase: title })}
          layout="stack"
          class="goal-level"
        >
          <div
            class="goal-level-choice"
            role="group"
            aria-label={tr("wizard.bootstrapLevels.label", { useCase: title })}
          >
            <SetupPreset
              id={INHERIT}
              title={stackChoices.inheritsDepth
                ? tr("appearance.inherit")
                : tr("wizard.bootstrapLevels.level.inherit", {
                    level: bootstrapLevelLabel(stackChoices.bootstrapLevel),
                  })}
              chosen={!ownLevel}
              help={stackChoices.inheritsDepth
                ? tr("wizard.step.inherited")
                : tr(`wizard.result.depth.${stackChoices.bootstrapLevel}`)}
              onclick={() => onChooseLevel(INHERIT)}
            />
            {#each WORKLOAD_BOOTSTRAP_LEVELS as entry (entry)}
              <SetupPreset
                id={entry}
                title={bootstrapLevelLabel(entry)}
                help={tr(`wizard.result.depth.${entry}`)}
                chosen={ownLevel === entry}
                onclick={() => onChooseLevel(entry)}
              />
            {/each}
          </div>
        </SettingsRow>
      </details>
    {/if}
  </div>
</div>
{#if !compact && hasTextSettings}
  <UseCaseSettings
    inlay={true}
    open={advancedOpen}
    onopenchange={onAdvancedOpenChange}
    catalog={catalogView}
    exclude={choiceSettings}
    preview={reviewMode}
    {values}
    onchange={onSettingChange}
  />
{/if}

<style>
  .depth {
    border-block-start: 1px solid var(--border);
  }
  .depth summary {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 2px 10px;
    min-height: 34px;
    cursor: pointer;
    font-size: 0.8125rem;
    overflow-wrap: anywhere;
    color: var(--muted-foreground);
  }
  .depth summary::-webkit-details-marker {
    display: none;
  }
  .depth strong {
    color: var(--foreground);
    font-weight: 600;
  }
  .depth summary :global(svg) {
    margin-inline-start: auto;
  }
  .depth[open] summary :global(svg) {
    transform: rotate(180deg);
  }
  .depth summary:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  @media (pointer: coarse) {
    .depth summary {
      min-height: 44px;
    }
  }
  .existing-review-callout {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px 12px;
    padding: 10px 12px;
    border: 1px solid color-mix(in oklab, var(--primary) 35%, var(--border));
    border-radius: var(--radius-control, 10px);
    background: color-mix(in oklab, var(--primary) 5%, var(--card));
    font-size: 0.8125rem;
    line-height: 1.45;
  }
  .existing-review-callout p {
    margin: 0;
    flex: 1 1 16rem;
    color: var(--foreground);
  }
  .existing-review-link {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    padding: 6px 10px;
    border: 1px solid color-mix(in oklab, var(--primary) 55%, var(--border));
    border-radius: var(--radius-control, 8px);
    background: var(--card);
    color: var(--primary);
    font-weight: 600;
    text-decoration: none;
  }
  .existing-review-link:hover {
    background: color-mix(in oklab, var(--primary) 8%, var(--card));
  }
  .existing-review-link:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
</style>
