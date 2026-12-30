<script lang="ts">
  import { useWizardField } from "#lib/wizard/validation-context.js";
  import CreationGoals from "../CreationGoals.svelte";
  import BlueprintCheck from "../blueprint/BlueprintCheck.svelte";
  import type { ApprovedBlueprintHandoff } from "../blueprint/gallery-model.js";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import { tr } from "#lib/i18n.svelte.js";
  import { Check, ChevronDown } from "@lucide/svelte";
  import { SegmentedControl, Toggle } from "@kombiverselabs/ui/primitives";
  import { SettingsRow } from "@kombiverselabs/ui/settings";
  import { useCaseTitle } from "#lib/wizard/creationGoalText.js";
  import type {
    HomelabAccessFacts,
    HouseholdPeople,
  } from "#lib/creation/use-case-access.js";
  import {
    defaultDashboardSurface,
    WORKLOAD_BOOTSTRAP_LEVELS,
    type DashboardSurface,
    type UseCaseAccessChoice,
    type WizardDeploymentLane,
    type WorkloadBootstrapLevel,
  } from "#lib/wizard/types.js";
  import { setupAutonomyFromBootstrapLevel } from "#lib/api/operatorProfile.js";
  import { useCreationContext } from "#lib/creation/context.js";
  import type { GoalsSlice } from "#lib/creation/core/index.js";
  import type { SetupHardwareHints } from "@kombiverselabs/ui/usecase";
  import type {
    BlueprintProfile,
    UseCaseCatalogView,
  } from "#lib/api/useCaseCatalog.js";
  import type { DetectedExistingApp } from "#lib/api/unifier.js";
  import type {
    CreationStackChoices,
    CreationStage,
  } from "#lib/wizard/creationGoals.js";
  import type {
    ProStarterAlternative,
    ServerFitRecovery,
  } from "#lib/api/unifier.js";
  import type { WizardPreviewState } from "#lib/wizard/WizardPreviewController.js";
  import type {
    BundleQuestionDefinition,
    GoalConfigKey,
  } from "#lib/wizard/index.js";

  let {
    config = $bindable(),
    primaryGoalQuestions,
    advancedGoalQuestions,
    onGoalChange,
    onSettingChange,
    recommendationState = { phase: "idle" },
    setupDefaults,
    hardware = {},
    detectedExistingApps = [],
    onAdoptExistingApp,
    onOverrideExistingApp,
    useCaseCatalog = new Map(),
    blueprintProfiles = [],
    blueprintStackId,
    blueprintServerId,
    catalogState = "ready",
    onCatalogReload,
    ondisclose,
    focusGoal,
    installedGoals = [],
    goalsStage = "pick",
    onGoalsStage,
    asksUseCaseAccess = false,
    onFitRecovery,
    bareMode = false,
    asksSetupDepth = false,
    asksDashboardSurface = false,
    dashboardSurface,
    onDashboardSurfaceSelect,
    lane = "self-hosted",
    cloudConnected = false,
    smartHomeAddress,
  }: {
    config: GoalsSlice;
    primaryGoalQuestions: BundleQuestionDefinition<GoalConfigKey>[];
    advancedGoalQuestions: BundleQuestionDefinition<GoalConfigKey>[];
    onGoalChange: (goal: GoalConfigKey, value: boolean) => void;
    onSettingChange: (
      goal: GoalConfigKey,
      id: string,
      value: string | boolean,
    ) => void;
    recommendationState?: WizardPreviewState;
    detectedExistingApps?: DetectedExistingApp[];
    onAdoptExistingApp?: (app: DetectedExistingApp) => void;
    onOverrideExistingApp?: (app: DetectedExistingApp) => void;
    useCaseCatalog?: Map<string, UseCaseCatalogView>;
    blueprintProfiles?: BlueprintProfile[];
    blueprintStackId?: string;
    blueprintServerId?: string;
    /**
     * Where the release catalog stands. Cards need it: without it every use
     * case would read "Coming soon", which is a lie when the catalog merely
     * failed to load.
     */
    catalogState?: "loading" | "ready" | "error";
    onCatalogReload?: () => void;
    ondisclose?: (event: {
      kind: "detail-level" | "drawer" | "group";
      id?: string;
      open: boolean;
    }) => void;
    /** The one use case the person came for; the step shows only it. */
    focusGoal?: string;
    setupDefaults: CreationStackChoices;
    hardware?: SetupHardwareHints;
    /** Use cases the homelab already runs: shown as installed, not chosen again. */
    installedGoals?: readonly string[];
    /** The choice or the configuration; the wizard frame owns it. */
    goalsStage?: CreationStage;
    onGoalsStage: (stage: CreationStage) => void;
    /** The focused use case decides its own reach and people. */
    asksUseCaseAccess?: boolean;
    onFitRecovery?: (recovery: ServerFitRecovery) => void;
    bareMode?: boolean;
    /** A new stack: its default setup depth is asked here. */
    asksSetupDepth?: boolean;
    /** Where the homelab is managed is asked here. */
    asksDashboardSurface?: boolean;
    /** The surface chosen in this run, or the lane's default. */
    dashboardSurface?: DashboardSurface;
    onDashboardSurfaceSelect?: (value: DashboardSurface) => void;
    lane?: WizardDeploymentLane;
    /** kombify Cloud is reachable: the hosted lane or a Cloud-linked owner. */
    cloudConnected?: boolean;
    /** Home Assistant's own address, once the homelab's domain is known. */
    smartHomeAddress?: string;
  } = $props();

  const questions = $derived([
    ...primaryGoalQuestions,
    ...advancedGoalQuestions,
  ]);
  const catalog = $derived(useCaseCatalog);
  const catalogField = useWizardField("catalog");

  const creation = useCreationContext();

  // -- reach and people of the focused use case ------------------------------
  // The homelab default is shown as the preselected choice; a different
  // choice is this use case's own decision, and going back to the default
  // withdraws a saved one explicitly.
  const accessGoal = $derived(
    asksUseCaseAccess && focusGoal && config.goals?.[focusGoal as GoalConfigKey]
      ? focusGoal
      : "",
  );
  let accessFacts = $state<HomelabAccessFacts | null>(null);
  let homelabFacts: Promise<HomelabAccessFacts> | undefined;
  function loadHomelabFacts() {
    homelabFacts ??= creation.homelabAccess().catch((): HomelabAccessFacts => {
      // A failed read is not remembered: the next one asks again.
      homelabFacts = undefined;
      return { saved: {} };
    });
    return homelabFacts;
  }
  let accessRequested = false;
  // Unknown until the home server has answered: nobody chooses from a list
  // that may lack a member it already has.
  let household = $state<HouseholdPeople | null>(null);
  function loadAccess(goal: string) {
    household = null;
    void creation
      .householdPeople()
      .catch(
        (): HouseholdPeople => ({
          people: [],
          notice: tr("ui.people.householdListUnavailableTheHomelab"),
        }),
      )
      .then((known) => {
        household = known;
      });
    void loadHomelabFacts().then((facts) => {
        accessFacts = facts;
        // Coming back: the saved decision is the starting point.
        const saved = facts.saved[goal];
        if (saved && !config.useCaseAccess?.[goal])
          config.useCaseAccess = { ...config.useCaseAccess, [goal]: saved };
      });
  }
  $effect(() => {
    if (!accessGoal || accessRequested) return;
    accessRequested = true;
    loadAccess(accessGoal);
  });
  const ownAccess = $derived.by(() => {
    const choice = accessGoal ? config.useCaseAccess?.[accessGoal] : undefined;
    return choice && choice.mode !== "inherit" ? choice : undefined;
  });
  const shownAccess = $derived<Partial<UseCaseAccessChoice>>(
    ownAccess ?? {
      mode: accessFacts?.mode,
      audience: accessFacts?.audience,
    },
  );
  const accessPeople = $derived.by(() => {
    const known = household?.people ?? [];
    const unknown = (ownAccess?.person_refs ?? [])
      .filter((ref) => !known.some((person) => person.ref === ref))
      .map((ref) => ({ ref, name: ref }));
    return [...known, ...unknown];
  });

  function writeAccess(choice: UseCaseAccessChoice | undefined) {
    const next = { ...config.useCaseAccess };
    if (choice) next[accessGoal] = choice;
    else delete next[accessGoal];
    config.useCaseAccess = next;
  }
  function inheritAccess() {
    writeAccess(
      accessFacts?.saved[accessGoal] ? { mode: "inherit" } : undefined,
    );
  }
  function changeAccess(change: Partial<UseCaseAccessChoice>) {
    const next = { ...shownAccess, ...change };
    const mode = next.mode === "remote-private" ? "remote-private" : "local";
    const audience = next.audience ?? "owner";
    if (
      audience !== "selected" &&
      mode === accessFacts?.mode &&
      audience === accessFacts?.audience
    ) {
      inheritAccess();
      return;
    }
    writeAccess({
      mode,
      audience,
      ...(audience === "selected"
        ? { person_refs: [...(next.person_refs ?? [])] }
        : {}),
    });
  }
  // -- the homelab-wide answers the use-case cards start from ---------------
  // The stack default of the setup depth is the creator's setup autonomy,
  // stored in their own profile (design standard §9.4); Homelab writes it
  // into the new stack's bootstrap level. Each card overrides it for itself.
  let savingLevel = $state<WorkloadBootstrapLevel>();
  let levelSaveFailed = $state(false);
  const stackLevel = $derived<WorkloadBootstrapLevel>(
    savingLevel ?? setupDefaults.bootstrapLevel,
  );
  const levelLabel = (level: WorkloadBootstrapLevel) =>
    ({
      clean: tr("wizard.bootstrapLevels.level.clean"),
      identity: tr("wizard.bootstrapLevels.level.identity"),
      tailored: tr("wizard.bootstrapLevels.level.tailored"),
    })[level];
  async function changeStackLevel(level: WorkloadBootstrapLevel) {
    savingLevel = level;
    levelSaveFailed = false;
    try {
      await creation.experience.saveSetupAutonomy(
        setupAutonomyFromBootstrapLevel(level),
      );
    } catch {
      levelSaveFailed = true;
    } finally {
      savingLevel = undefined;
    }
  }

  // A homelab that exists already starts from its saved surface.
  let savedSurface = $state<DashboardSurface>();
  $effect(() => {
    if (!asksDashboardSurface || dashboardSurface) return;
    void loadHomelabFacts().then((facts) => {
      savedSurface = facts.dashboardSurface;
    });
  });
  const shownSurface = $derived<DashboardSurface>(
    dashboardSurface ?? savedSurface ?? defaultDashboardSurface(lane),
  );
  const SURFACES = [
    { id: "tool-native", key: "toolNative" },
    { id: "self-hosted-homepage", key: "homepage" },
    { id: "kombify-native", key: "kombifyNative" },
  ] as const;
  const surfaceKey = $derived(
    SURFACES.find((surface) => surface.id === shownSurface)?.key ?? "homepage",
  );
  const homelabSummary = $derived(
    [
      asksSetupDepth && !bareMode ? levelLabel(stackLevel) : "",
      asksDashboardSurface
        ? tr(`wizard.goals.dashboard.${surfaceKey}.label`)
        : "",
    ]
      .filter(Boolean)
      .join(" · "),
  );
  const surfaceWarning = $derived(
    shownSurface === "kombify-native" && !cloudConnected
      ? tr("wizard.goals.dashboard.kombifyNative.needsCloud")
      : shownSurface === "self-hosted-homepage" && stackLevel === "clean"
        ? tr("wizard.goals.dashboard.homepage.cleanNotice")
        : "",
  );
  const stackChoices = $derived<CreationStackChoices>({
    ...setupDefaults,
    bootstrapLevel: stackLevel,
    bare: bareMode,
    dashboardSurface: asksDashboardSurface ? shownSurface : undefined,
    smartHomeAddress,
  });

  function togglePerson(ref: string, chosen: boolean) {
    const refs = (shownAccess.person_refs ?? []).filter(
      (entry) => entry !== ref,
    );
    changeAccess({ person_refs: chosen ? [...refs, ref] : refs });
  }
</script>

{#snippet homelab()}
  <details id="creation-homelab" class="creation-homelab">
    <summary>
      <strong>{tr("wizard.goals.homelab.title")}</strong>
      <span>{homelabSummary}</span>
      <ChevronDown size={16} aria-hidden="true" />
    </summary>
    {#if asksSetupDepth && !bareMode}
      <SettingsRow
        label={tr("wizard.bootstrapLevels.title")}
        description={tr("wizard.bootstrapLevels.stackDefault")}
        layout="stack"
      >
        <SegmentedControl
          class="homelab-choice"
          label={tr("wizard.bootstrapLevels.title")}
          value={stackLevel}
          items={WORKLOAD_BOOTSTRAP_LEVELS.map((level) => ({
            value: level,
            label: levelLabel(level),
          }))}
          onchange={(level) =>
            void changeStackLevel(level as WorkloadBootstrapLevel)}
        />
      </SettingsRow>
    {/if}
    {#if asksDashboardSurface}
      <SettingsRow
        label={tr("wizard.goals.dashboard.heading")}
        description={tr(`wizard.goals.dashboard.${surfaceKey}.body`)}
        layout="stack"
      >
        <SegmentedControl
          class="homelab-choice"
          label={tr("wizard.goals.dashboard.heading")}
          value={shownSurface}
          items={SURFACES.map((surface) => ({
            value: surface.id,
            label: tr(`wizard.goals.dashboard.${surface.key}.label`),
          }))}
          onchange={(surface) =>
            onDashboardSurfaceSelect?.(surface as DashboardSurface)}
        />
      </SettingsRow>
    {/if}
  </details>
  {#if levelSaveFailed}
    <p class="text-sm text-destructive" role="alert">
      {tr("wizard.bootstrapLevels.saveFailed")}
    </p>
  {/if}
  {#if asksDashboardSurface && surfaceWarning}
    <p class="text-sm text-muted-foreground" role="status">{surfaceWarning}</p>
  {/if}
{/snippet}

<div class="goals-step space-y-8" data-testid="easy-step-1">
  {#if catalogState !== "ready"}
    <header class="space-y-2">
      <p class="text-xs font-semibold uppercase tracking-wider text-primary">
        {tr("wizard.preview.eyebrow")}
      </p>
      <h2 class="text-3xl font-semibold tracking-tight text-foreground">
        {tr("wizard.preview.title")}
      </h2>
      <p class="max-w-prose text-sm text-muted-foreground">
        {tr("wizard.preview.subtitle")}
      </p>
    </header>
  {/if}
  {#if catalogState === "loading"}
    <div
      class="space-y-4"
      aria-busy="true"
      data-testid="use-case-catalog-loading"
    >
      <div id={catalogField.errorId} tabindex="-1">
        <LoadingNote label={catalogField.message || tr("wizard.catalog.loading")} />
      </div>
      <div class="grid gap-4 sm:grid-cols-2 lg:grid-cols-3" aria-hidden="true">
        {#each Array(6) as _, index (index)}
          <div
            class="h-40 animate-pulse rounded-2xl border border-border bg-muted/40 motion-reduce:animate-none"
          ></div>
        {/each}
      </div>
    </div>
  {:else if catalogState === "error"}
    <div id={catalogField.errorId} tabindex="-1">
      <ErrorCallout
        title={tr("wizard.catalog.errorTitle")}
        message={catalogField.message || tr("wizard.catalog.errorBody")}
        onRetry={onCatalogReload}
        retryLabel={tr("wizard.catalog.reload")}
        testId="use-case-catalog-error"
      />
    </div>
  {:else}
    {#if !focusGoal && blueprintProfiles.length && (blueprintStackId || (blueprintServerId && !bareMode))}
      {#key JSON.stringify( [blueprintStackId, blueprintServerId, bareMode, stackLevel, blueprintProfiles] )}
        <BlueprintCheck
          profiles={blueprintProfiles}
          target={blueprintStackId
            ? { stack_id: blueprintStackId }
            : { server_id: blueprintServerId! }}
          level={bareMode ? "clean" : stackLevel}
          onapply={(handoff: ApprovedBlueprintHandoff) => {
            for (const [goalKey, enabled] of Object.entries(handoff.goals)) {
              if (enabled) onGoalChange(goalKey as GoalConfigKey, true);
            }
            for (const [goalKey, settings] of Object.entries(
              handoff.useCaseSettings,
            )) {
              for (const [setting, value] of Object.entries(settings)) {
                onSettingChange(goalKey as GoalConfigKey, setting, value);
              }
            }
            if (Object.keys(handoff.workloadBootstrapLevels).length > 0) {
              config.workloadBootstrapLevels = {
                ...config.workloadBootstrapLevels,
                ...handoff.workloadBootstrapLevels,
              };
            }
          }}
        />
      {/key}
    {/if}
    <CreationGoals
      bind:config
      {questions}
      {catalog}
      {blueprintProfiles}
      runtimeCatalog={useCaseCatalog}
      {onGoalChange}
      {onSettingChange}
      {ondisclose}
      smartHomeRecommendation={recommendationState.phase === "resolved"
        ? recommendationState.result.smart_home_recommendation
        : undefined}
      proStarters={recommendationState.phase === "resolved"
        ? recommendationState.result.pro_starters
        : undefined}
      onStarterAlternative={(alt: ProStarterAlternative) => {
        if (alt.kind === "use_owned_server" && alt.server_id) {
          onFitRecovery?.({ action: "use_owned_server", server_id: alt.server_id, server_name: alt.server_name });
        } else if (alt.kind === "switch_provider" && alt.provider_id) {
          onFitRecovery?.({
            action: "switch_provider",
            provider_id: alt.provider_id,
            offering_id: alt.offering_id,
            offering_sku: alt.offering_sku,
          });
        } else if (alt.kind === "switch_offering" && alt.offering_id) {
          onFitRecovery?.({ action: "switch_offering", offering_id: alt.offering_id, offering_sku: alt.offering_sku });
        } else if (alt.kind === "switch_profile" && alt.goal === "photos" && alt.profile) {
          onSettingChange("photos", "backend", alt.profile);
        }
      }}
      {detectedExistingApps}
      {onAdoptExistingApp}
      {onOverrideExistingApp}
      {hardware}
      focus={focusGoal}
      {installedGoals}
      stage={goalsStage}
      onstagechange={onGoalsStage}
      {stackChoices}
      homelab={(asksSetupDepth && !bareMode) || asksDashboardSurface
        ? homelab
        : undefined}
    />
    {#if accessGoal && accessFacts}
      {@const useCase = useCaseTitle(accessGoal)}
      <section
        class="use-case-access"
        aria-labelledby="use-case-access-title"
        data-testid="use-case-access"
        data-inherited={ownAccess ? undefined : "true"}
      >
        <header>
          <h3 id="use-case-access-title">
            {tr("layout.addUseCases.access.title", { useCase })}
          </h3>
          {#if ownAccess}
            <button
              type="button"
              class="access-reset"
              data-testid="use-case-access-inherit"
              onclick={inheritAccess}
              >{tr("layout.addUseCases.access.inherit")}</button
            >
          {:else}
            <span class="access-inherited"
              >{tr("layout.addUseCases.access.inherited")}</span
            >
          {/if}
        </header>
        <div class="access-row">
          <span class="access-label"
            >{tr("layout.addUseCases.access.reach")}</span
          >
          <SegmentedControl
            class="access-choice"
            label={tr("layout.addUseCases.access.reach")}
            value={shownAccess.mode ?? ""}
            items={[
              {
                value: "local",
                label: tr("layout.addUseCases.access.reach.local"),
              },
              {
                value: "remote-private",
                label: tr("layout.addUseCases.access.reach.remote"),
              },
            ]}
            onchange={(mode) =>
              changeAccess({ mode: mode as UseCaseAccessChoice["mode"] })}
          />
        </div>
        <div class="access-row">
          <span class="access-label"
            >{tr("layout.addUseCases.access.people")}</span
          >
          <SegmentedControl
            class="access-choice"
            label={tr("layout.addUseCases.access.people")}
            value={shownAccess.audience ?? ""}
            items={[
              {
                value: "owner",
                label: tr("layout.addUseCases.access.people.owner"),
              },
              {
                value: "household",
                label: tr("layout.addUseCases.access.people.household"),
              },
              {
                value: "selected",
                label: tr("layout.addUseCases.access.people.selected"),
                disabled: !household || accessPeople.length === 0,
              },
            ]}
            onchange={(audience) =>
              changeAccess({
                audience: audience as UseCaseAccessChoice["audience"],
              })}
          />
        </div>
        {#if !household}
          <LoadingNote label={tr("ui.people.signInStatusPending")} />
        {:else if household.notice}
          <ErrorCallout
            tone="warning"
            message={household.notice}
            onRetry={() => loadAccess(accessGoal)}
            testId="use-case-access-people-incomplete"
          />
        {/if}
        {#if household && shownAccess.audience === "selected"}
          <div
            class="access-people"
            role="group"
            aria-label={tr("layout.addUseCases.access.chosen", { useCase })}
            data-testid="use-case-access-people"
          >
            {#each accessPeople as person (person.ref)}
              {@const chosen = (shownAccess.person_refs ?? []).includes(
                person.ref,
              )}
              <Toggle
                pressed={chosen}
                label={person.name}
                onchange={(next) => togglePerson(person.ref, next)}
                >{#if chosen}<Check
                    size={14}
                    aria-hidden="true"
                  />{/if}{person.name}</Toggle
              >
            {/each}
          </div>
        {/if}
      </section>
    {/if}
  {/if}
</div>

<style>
  /* Hosted, the step shares one screen with the bar above it. */
  :global([data-creation-hosted]) .goals-step > :global(* + *) {
    margin-top: 12px;
  }
  .use-case-access {
    display: grid;
    gap: 14px;
    padding-top: 20px;
    border-top: 1px solid var(--border);
  }
  .use-case-access header {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    justify-content: space-between;
    gap: 8px 16px;
  }
  .use-case-access h3 {
    font-size: 15px;
    font-weight: 620;
  }
  .access-inherited {
    padding: 4px 9px;
    border: 1px solid var(--border);
    border-radius: 999px;
    color: var(--muted-foreground);
    font-size: 11px;
  }
  .access-reset {
    color: var(--primary);
    font-size: 12px;
    text-decoration: underline;
    text-underline-offset: 3px;
    cursor: pointer;
  }
  .access-reset:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 3px;
  }
  .access-row {
    display: grid;
    grid-template-columns: 120px minmax(0, 1fr);
    align-items: center;
    gap: 6px 16px;
  }
  .access-label {
    color: var(--muted-foreground);
    font-size: 12px;
  }
  .creation-homelab summary {
    display: flex;
    align-items: center;
    gap: 6px 12px;
    min-height: 40px;
    cursor: pointer;
    flex-wrap: wrap;
    font-size: 13px;
  }
  .creation-homelab summary::-webkit-details-marker {
    display: none;
  }
  .creation-homelab summary span {
    flex: 1 1 10rem;
    color: var(--muted-foreground);
  }
  .creation-homelab summary :global(svg) {
    flex: none;
    margin-inline-start: auto;
  }
  .creation-homelab[open] summary :global(svg) {
    transform: rotate(180deg);
  }
  .creation-homelab summary:focus-visible {
    outline: 2px solid var(--ring);
    outline-offset: 2px;
  }
  .access-row :global(.access-choice),
  :global(.creation-homelab .homelab-choice) {
    flex-wrap: wrap;
  }
  .access-people {
    display: flex;
    flex-wrap: wrap;
    gap: 8px;
    padding-left: 136px;
  }
  @media (max-width: 560px) {
    .access-row {
      grid-template-columns: minmax(0, 1fr);
    }
    .access-people {
      padding-left: 0;
    }
  }
</style>
