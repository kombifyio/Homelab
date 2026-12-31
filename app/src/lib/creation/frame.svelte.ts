/**
 * The state one creation flow keeps while it is on screen, whichever frame shows
 * it: the answers and their draft, the catalog, the recommendations, the owner
 * step and the session. Created during a frame's initialization, because its
 * effects live as long as that frame.
 */
import { storageHold } from "./frame/storage";
import { untrack } from "svelte";
import { on } from "svelte/events";
import { creationCatalogChanges, hasCreationAttempt } from "./submit";
import type {
  BlueprintProfile,
  PlatformService,
  UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import type { CapacitySize } from "#lib/wizard/capacity-view.js";
import type {
  DetectedExistingApp,
  WizardRecommendationRequest,
} from "#lib/api/unifier.js";
import type { Worker } from "#lib/api/workers.js";
import {
  LayoutPreviewController,
  type LayoutPreviewState,
} from "#lib/wizard/LayoutPreviewController.js";
import type { CreationStackChoices, CreationStage } from "#lib/wizard/creationGoals.js";
import { GoalProgress } from "#lib/wizard/goal-progress.js";
import { bootstrapLevelFromSetupAutonomy } from "#lib/api/operatorProfile.js";
import { setupEvidence, setupHardware, type SetupCatalogIdentity } from "#lib/wizard/setup-result.js";
import type {
  HouseholdPersonDraft,
  HouseholdProfile,
} from "#lib/wizard/household-draft.js";
import {
  createDefaultConfig,
  getEasyAudienceQuestions,
  getEasyAccessQuestions,
  getEasyGoalQuestions,
  getVpnQuestions,
  WizardPreviewController,
  type AccessModeValue,
  type AudienceConfigKey,
  type DashboardSurface,
  type GoalConfigKey,
  type StackConfig,
  type WizardPreviewState,
} from "#lib/wizard/index.js";
import { getLocale, tr } from "#lib/i18n.svelte.js";
import { deviceHomeRegion, isDefaultHomeRegion } from "#lib/wizard/home-region.js";
import { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
import type { WizardIssue } from "#lib/wizard/validation-context.js";
import { normalizeRunKitSlug } from "#lib/wizard/wizardRunRequest.js";
import { isSmartHomeApp } from "#lib/wizard/existing-apps.js";
import {
  ORIGIN,
  smartHomeOrigin,
} from "#lib/components/wizard/creation-goal-card/smart-home-mail-setup.js";
import { keepManagedLocation } from "#lib/wizard/managed-locations.js";
import {
  managedCreationPauses,
  type ManagedCreationScope,
} from "./creation-pause.svelte";
import type { CreationContext } from "./context";
import { USE_CASE_ACCESS_FLAG } from "./use-case-access";
import {
  createCreationSession,
  isCreationStepComplete,
  type CreationFacts,
  type CreationProcess,
  type CreationSession,
  type CreationSessionState,
  type CreationStepKey,
} from "./core/index";
import {
  connectedServerValue,
  connectsServerFirstValue,
  homeAccessOnlyAvailableValue,
  homeAddressEmailValue,
  homeAddressServerValue,
  managedAddressAvailableValue,
  remoteAccessNeedsAddressValue,
  usableBaseDomain,
} from "./frame/address";
import { blockedReasonValue, stepIssuesValue } from "./frame/blocked";
import { createCreationFacts } from "./frame/facts";
import {
  enforceExistingOwnerReuseValue,
  finalizedConfigValue,
  leaveOutForCapacityValue,
  setAccessModeValue,
  setAudienceValue,
  setDashboardSurfaceValue,
  setGoalValue,
  setHouseholdPeopleValue,
  setHouseholdProfileValue,
  setUseCaseSettingValue,
} from "./frame/setters";
import type { DraftReadFailure } from "#lib/wizard/draft-storage.js";
import {
  adoptLateInitialConfig,
  applyLaneDefaults,
  createDraftHost,
  createDraftState,
  flushDraftValue,
  followEverythingGoal,
  forgetDraftValue,
  initialConfigValue,
  keepDraft,
  restoreDraft,
  writeDraftValue,
  type DraftHost,
} from "./frame/draft.svelte";
import {
  askCloudDataHomeValue,
  cloudDataKeepValue,
  cloudDataPlacementsValue,
  effectiveLayoutPinsValue,
  endCloudDataConfirmValue,
  followLayout,
  layoutAcceptanceValue,
  layoutEnabledValue,
  layoutSelectionValue,
  layoutSettledValue,
  layoutTargetValue,
  verifiedLayoutValue,
  type LayoutAccess,
} from "./frame/layout.svelte";
import { followHomeWithoutRegion } from "./frame/region.svelte";
import {
  buildRecommendationRequest,
  detectedExistingAppsValue,
  followCreationPause,
  followOwner,
  followRecommendations,
  followWorkers,
  loadCatalog,
  recommendedStackKitValue,
} from "./frame/recommendations.svelte";
import {
  applyFitRecoveryValue,
  capacityAnswerValue,
  capacityHintValue,
} from "./frame/fit";
import {
  advancedGoalQuestionsValue,
  availableGoalsValue,
  canDeployValue,
  canGoNextValue,
  creationHeldByProviderValue,
  creationScopeValue,
  earlierStepIncompleteValue,
  goalsConfiguringValue,
  goalsPickingValue,
  hasUnsavedAnswersValue,
  lastStepValue,
  placeClosedValue,
  primaryGoalQuestionsValue,
  processValue,
  reachableStepsValue,
  stepNumberValue,
} from "./frame/steps";

export { usableBaseDomain };
export type { CreationFrameOptions } from "./frame/options";
import type { CreationFrameOptions } from "./frame/options";

export class CreationFrame {
  readonly context: CreationContext;
  readonly session: CreationSession;
  readonly options: CreationFrameOptions;
  /** Draft bookkeeping: plain fields, exactly as the frame kept them before the split. */
  readonly #draft = createDraftState();

  readonly accessQuestions = getEasyAccessQuestions();
  readonly audienceQuestions = getEasyAudienceQuestions();
  readonly vpnQuestions = getVpnQuestions().filter(
    (option) => option.value !== "none",
  );
  readonly #goalQuestions = getEasyGoalQuestions();

  config = $state<StackConfig>(createDefaultConfig());
  nav = $state<CreationSessionState>(null as unknown as CreationSessionState);
  draftRestored = $state(false);
  profileChoicesChanged = $state(false);
  /**
   * The kept draft is still being read. The steps wait for it, so a creation
   * continued from another frame opens on its step, not on the first one.
   */
  draftLoading = $state(false);
  draftReadError = $state<DraftReadFailure | null>(null);
  /** Show validation only after interaction so initial rendering stays calm. */
  attempted = $state(false);
  /** Set by anything the person changes; ends once the submission is accepted. */
  userEdited = $state(false);
  /**
   * A card applying handed-over answers reports them like a choice; only what
   * follows the person's own first touch counts as something they could lose.
   */
  interacted = false;
  /** The Server step reports its own readiness; the value stays when it is left. */
  serverSelectionReady = $state(true);
  /**
   * Step 1 has two stages: the choice of use cases, then the configuration of
   * the chosen ones. Forward on the choice opens the configuration, Back there
   * returns to the choice; a process that comes for one use case has no choice.
   */
  goalsStage = $state<CreationStage>("pick");
  readonly #goalProgress = new GoalProgress();

  #recommendation = $state<WizardPreviewState>({ phase: "idle" });
  /** The last recommendation, without proposals that would leave the chosen server location. */
  readonly recommendationState = $derived(
    keepManagedLocation(this.#recommendation, this.config.managedLocation),
  );
  layoutState = $state<LayoutPreviewState>({ phase: "idle" });
  cloudDataConsent = $state<Record<string, boolean>>({});
  #carriedConsent = $state<string[]>([]);
  #layoutPins = $state<Record<string, string>>({});
  #homePins: string[] = [];
  #sentHomePins: string[] = [];
  #homeWithoutRegion = $state(false);
  platformCatalog = $state<PlatformService[]>([]);
  blueprintProfiles = $state<BlueprintProfile[]>([]);
  useCaseCatalog = $state<Map<string, UseCaseCatalogView>>(new Map());
  setupCatalog = $state<SetupCatalogIdentity>();
  editingGoal = $state<string>();
  catalogState = $state<"loading" | "ready" | "error">("loading");
  #catalogAttempt = $state(0);
  #wishesRejected = false;
  reviewSavedSetup = $state(false);
  pendingSavedSetups = $state<CreationFacts["pendingSavedSetups"]>();
  #smartHomeRefusal = $state<{
    server: string | undefined;
    message: CreationFacts["smartHomeRefusal"];
  }>();
  /** The refusal was about one server; another one is not known yet. */
  get smartHomeRefusal(): CreationFacts["smartHomeRefusal"] {
    return this.#smartHomeRefusal?.server === this.setupServerId
      ? this.#smartHomeRefusal?.message
      : undefined;
  }
  #workers = $state<Worker[]>([]);
  // The target may be a picker selection, an enrolled server handed to
  // this flow, or the one connected for the current host during creation.
  readonly setupServerId = $derived.by(
    () => this.options.homelab?.selected || this.connectedServer || undefined,
  );
  readonly setupHardware = $derived.by(() => setupHardware(
    this.#workers, this.setupServerId,
  ));
  #resolvedForServer = $state<string | undefined>(undefined);
  /**
   * The exact server and detected Home Assistant installation(s) for which the
   * person explicitly confirmed a fresh install in this session. Never persisted
   * in drafts, so a prior "new" choice cannot silently fall through over a
   * detected installation on another or newly chosen server.
   */
  #confirmedFreshFor = $state<string | undefined>(undefined);

  readonly owner: OwnerStepState;
  readonly #recommendations: WizardPreviewController;
  readonly #layouts: LayoutPreviewController;

  constructor(context: CreationContext, options: CreationFrameOptions) {
    this.context = context;
    this.options = options;

    const initial = untrack(() => ({
      process: options.process,
      draftKey: options.draftKey,
      initialConfig: options.initialConfig,
    }));
    this.draftLoading = Boolean(initial.draftKey);
    this.#draft.initialApplied = Boolean(initial.initialConfig);
    this.config = initialConfigValue(undefined, initial.initialConfig);

    this.session = createCreationSession({
      process: initial.process,
      isComplete: (key) => isCreationStepComplete(key, this.facts),
    });
    this.#draft.startStep = this.session.activeSteps()[0] ?? "goals";
    const stopSession = this.session.subscribe((state) => {
      this.nav = state;
    });
    $effect(() => stopSession);

    this.owner = new OwnerStepState(() => this.config);
    this.#recommendations = new WizardPreviewController((state) => {
      this.#recommendation = state;
      if (state.phase === "resolved") {
        this.#resolvedForServer = untrack(() => this.setupServerId);
      }
    });
    this.#layouts = new LayoutPreviewController((state) => {
      this.layoutState = state;
    });
    $effect(() => () => this.#recommendations.destroy());
    $effect(() => () => this.#layouts.destroy());

    $effect(() => {
      const process = this.process;
      untrack(() => this.session.setProcess(process));
    });

    restoreDraft(this.#draftHost());
    keepDraft(this.#draftHost(), () => { this.storageDraftSaved = false; });
    adoptLateInitialConfig(this.#draftHost());
    followRecommendations(
      this.#recommendations,
      () => this.#recommendationRequest,
      () => this.useCaseCatalog,
    );
    followLayout(this, this.#layouts, this.#layoutAccess());
    followHomeWithoutRegion(this, (without) => {
      this.#homeWithoutRegion = without;
    });
    followOwner(this);
    applyLaneDefaults(this.#draftHost());
    followEverythingGoal(this.#draftHost());
    followCreationPause(this);
    loadCatalog(this, () => this.#catalogAttempt);
    $effect(() => on(creationCatalogChanges, "unavailable", this.reloadCatalog));
    $effect(() =>
      on(creationCatalogChanges, "setup", (event) => {
        const { goal, process, reserved } = (event as CustomEvent<{
          goal: "files" | "mail";
          reserved: boolean;
          process: CreationProcess["key"];
        }>).detail;
        if (event.defaultPrevented || this.process.key !== process ||
            !this.config.goals?.[goal] || !this.session.activeSteps().includes("goals")) return;
        event.preventDefault();
        this.#wishesRejected = !reserved;
        this.pendingSavedSetups = [{ goal, reserved }];
        this.goalsStage = "configure";
        this.session.open("goals");
        this.reloadCatalog();
      }),
    );
    $effect(() =>
      on(creationCatalogChanges, "smart-home-origin", (event) => {
        const { process, message } = (event as CustomEvent<{
          process: CreationProcess["key"];
          message: CreationFacts["smartHomeRefusal"];
        }>).detail;
        // Only an open answer is asked for on the card. Otherwise the refusal
        // itself says what to choose.
        if (event.defaultPrevented || this.process.key !== process || !this.facts.smartHomeOriginOpen ||
            !this.session.activeSteps().includes("goals")) return;
        event.preventDefault();
        this.#smartHomeRefusal = { server: this.setupServerId, message };
        this.goalsStage = "configure";
        this.session.open("goals");
        this.reviewSavedSetup = true;
      }),
    );
    // An answer settles the refusal; taking it back asks the plain question.
    $effect(() => {
      if (!this.facts.smartHomeOriginOpen) this.#smartHomeRefusal = undefined;
    });
    $effect(() =>
      on(creationCatalogChanges, "change", () => {
        this.#wishesRejected = true;
        this.reloadCatalog();
      }),
    );
    followWorkers(
      () => this.context.inventory.listWorkers(),
      (workers) => {
        this.#workers = workers;
      },
    );
  }

  /** The process on screen: see `processValue` in frame/steps. */
  readonly #process = $derived.by(() => processValue(this));
  get process(): CreationProcess {
    return this.#process;
  }

  get current(): CreationStepKey {
    return this.nav.current;
  }
  get goalsPicking(): boolean {
    return goalsPickingValue(this);
  }
  get goalsConfiguring(): boolean {
    return goalsConfiguringValue(this);
  }
  get stepNumber(): number {
    return stepNumberValue(this);
  }
  get lastStep(): CreationStepKey {
    return lastStepValue(this);
  }
  get reachableSteps(): CreationStepKey[] {
    return reachableStepsValue(this);
  }

  readonly primaryGoalQuestions = $derived.by(() =>
    primaryGoalQuestionsValue(this.#goalQuestions),
  );
  readonly advancedGoalQuestions = $derived.by(() =>
    advancedGoalQuestionsValue(this.#goalQuestions),
  );
  readonly #availableGoals = $derived.by(() => availableGoalsValue(this));

  readonly facts: CreationFacts = createCreationFacts(this);

  readonly creationScope: ManagedCreationScope | null = $derived.by(() =>
    creationScopeValue(this),
  );
  readonly creationPause = $derived(
    managedCreationPauses.get(this.creationScope),
  );
  readonly #placeClosed = $derived.by(() => placeClosedValue(this));
  readonly creationHeldByProvider = $derived.by(() =>
    creationHeldByProviderValue(this.creationScope, this.#placeClosed),
  );

  readonly stepIssues: WizardIssue[] = $derived.by(() =>
    stepIssuesValue(this.nav.current, this.facts),
  );
  readonly canGoNext: boolean = $derived.by(() => canGoNextValue(this));
  readonly earlierStepIncomplete: boolean = $derived.by(() =>
    earlierStepIncompleteValue(this),
  );
  readonly storageHold = $derived.by(() =>
    storageHold(
      this.#recommendationRequest,
      this.recommendationState,
      this.context.features.isEnabled("server_hardware_fit"),
    ),
  );
  readonly canDeploy: boolean = $derived.by(
    () => !this.storageHold && canDeployValue(this),
  );
  readonly blockedReason = $derived.by(() =>
    this.storageHold && this.current === this.lastStep
      ? tr(`wizard.storage.${this.storageHold.reason}`)
      : blockedReasonValue(this, this.#placeClosed),
  );
  readonly hasUnsavedAnswers = $derived.by(() =>
    !this.storageDraftSaved && hasUnsavedAnswersValue(
      this,
      this.#draft.startStep,
      this.#draft.autoOpenedStep,
    ),
  );

  readonly #layoutEnabled = $derived.by(() => layoutEnabledValue(this));
  readonly #effectiveLayoutPins = $derived.by(() =>
    effectiveLayoutPinsValue(this, this.#layoutPins),
  );
  readonly layoutSelection = $derived.by(() =>
    layoutSelectionValue(this, this.#effectiveLayoutPins),
  );
  readonly #verifiedLayout = $derived.by(() =>
    verifiedLayoutValue(
      this.#layoutEnabled,
      this.layoutState,
      this.layoutSelection,
    ),
  );
  readonly cloudDataPlacements = $derived.by(() =>
    cloudDataPlacementsValue(this.#verifiedLayout, this.layoutState),
  );
  /** Whether each shown placement keeps its data on the Cloud server. */
  readonly cloudDataKeep = $derived.by(() =>
    cloudDataKeepValue(
      this.cloudDataPlacements,
      this.cloudDataConsent,
      this.#carriedConsent,
    ),
  );
  readonly layoutAcceptance = $derived.by(() =>
    layoutAcceptanceValue(
      this.#verifiedLayout,
      this.cloudDataPlacements,
      this.cloudDataKeep,
    ),
  );
  readonly layoutSettled = $derived.by(() =>
    layoutSettledValue(this.layoutState, this.layoutSelection),
  );
  readonly layoutFailed = $derived(this.layoutState.phase === "failed");
  setCloudDataConsent = (key: string, keep: boolean) => {
    this.cloudDataConsent = { ...this.cloudDataConsent, [key]: keep };
  };
  askCloudDataHome = (again: boolean): "none" | "pin" | "no-home" =>
    askCloudDataHomeValue(this.#layoutAccess(), {
      placements: this.cloudDataPlacements,
      keep: this.cloudDataKeep,
      effectivePins: this.#effectiveLayoutPins,
      again,
    });
  endCloudDataConfirm = (sent: boolean) => {
    endCloudDataConfirmValue(this.#layoutAccess(), sent);
  };
  readonly layoutTarget = $derived.by(() =>
    layoutTargetValue(this.layoutAcceptance, this.layoutState),
  );
  /**
   * The language and time zone this run gives the home: a new one always, an
   * existing one only while it has none, and then the review says so.
   */
  readonly homeRegion = $derived.by(() => {
    if (this.process.run !== "found" && !this.#homeWithoutRegion) return undefined;
    const region = deviceHomeRegion(getLocale());
    return this.process.run !== "found" && isDefaultHomeRegion(region) ? undefined : region;
  });
  reloadCatalog = () => {
    if (this.facts.pendingSavedSetups?.length) {
      this.catalogState = "loading";
      this.reviewSavedSetup = true;
    }
    this.#catalogAttempt += 1;
  };

  reviewProfileChanges() {
    this.profileChoicesChanged = true;
    this.goalsStage = "pick";
    if (this.session.activeSteps().includes("goals")) this.session.open("goals");
  }

  keepSubmittedWishes() {
    // A restored tab might be replaying a reservation. Only a definitive
    // refusal of the wishes permits automatic replacement on that attempt.
    // Consume that refusal on the first successful catalog read. A later
    // submission in the same tab may already have its own reservation.
    if (this.#wishesRejected) {
      this.#wishesRejected = false;
      return false;
    }
    return hasCreationAttempt(this.process, {
      stackId: this.options.layoutStackId,
      existingServerId: this.options.targetServerId,
    });
  }

  #markEdited() {
    if (this.interacted) this.userEdited = true;
  }

  setUseCaseSetting = (
    goal: GoalConfigKey,
    settingId: string,
    value: string | boolean,
  ) => {
    if (goal === "smart-home" && settingId === ORIGIN) {
      this.#confirmedFreshFor =
        value === "new" ? this.detectedHomeAssistantKey : undefined;
    }
    setUseCaseSettingValue(
      this.config,
      goal,
      settingId,
      value,
      () => this.#markEdited(),
    );
  };

  setGoal = (goal: GoalConfigKey, value: boolean) => {
    if (!value) {
      this.#goalProgress.forget(goal);
      if (goal === "smart-home") this.#confirmedFreshFor = undefined;
    }
    setGoalValue(this.config, goal, value, this.#availableGoals, () =>
      this.#markEdited(),
    );
  };

  setAccessMode = (value: AccessModeValue) => {
    setAccessModeValue(this.config, value, () => this.#markEdited());
  };

  setModernCloudServer = (serverId: string) => {
    this.#markEdited();
    this.config.serverProvisioning.modernCloudServerId =
      serverId.trim() || undefined;
    if (serverId.trim() && this.process.inactive.access)
      this.setAccessMode("anywhere");
  };

  setDashboardSurface = (value: DashboardSurface) => {
    setDashboardSurfaceValue(this.config, value, () => this.#markEdited());
  };

  setAudience = (audience: AudienceConfigKey, value: boolean) => {
    setAudienceValue(this.config, audience, value, () => this.#markEdited());
  };

  setHouseholdProfile = (profile: HouseholdProfile) => {
    setHouseholdProfileValue(this.config, profile, () => this.#markEdited());
  };

  setHouseholdPeople = (people: HouseholdPersonDraft[]) => {
    setHouseholdPeopleValue(this.config, people, () => this.#markEdited());
  };

  enforceExistingOwnerReuse() {
    if (!this.process.reusesOwner) return;
    enforceExistingOwnerReuseValue(this.config);
  }

  get useCaseAccessEnabled(): boolean {
    return this.context.features.isEnabled(USE_CASE_ACCESS_FLAG);
  }

  finalizedConfig(): StackConfig {
    return finalizedConfigValue(this.config, {
      useCaseAccessEnabled: this.useCaseAccessEnabled,
      inheritsAccess: this.process.inheritsAccess,
      region: this.homeRegion,
    });
  }

  forgetDraft() {
    forgetDraftValue(this.#draftHost());
  }

  // An explicitly saved draft must survive closing the sheet. The next
  // edit restores the normal discard prompt.
  storageDraftSaved = $state(false);

  async saveStorageDraft() {
    this.storageDraftSaved = await this.flushDraft();
    return this.storageDraftSaved;
  }

  flushDraft(): Promise<boolean> {
    return flushDraftValue(this.#draftHost());
  }

  #draftHost(): DraftHost {
    return createDraftHost(
      this,
      this.#draft,
      (config) => this.#writeDraft(config),
      () => this.#availableGoals,
    );
  }

  #layoutAccess(): LayoutAccess {
    return {
      getLayoutPins: () => this.#layoutPins,
      setLayoutPins: (pins) => {
        this.#layoutPins = pins;
      },
      setCarriedConsent: (values) => {
        this.#carriedConsent = values;
      },
      getHomePins: () => this.#homePins,
      setHomePins: (values) => {
        this.#homePins = values;
      },
      getSentHomePins: () => this.#sentHomePins,
      setSentHomePins: (values) => {
        this.#sentHomePins = values;
      },
    };
  }

  #writeDraft(config?: StackConfig): Promise<boolean> {
    return writeDraftValue(this.#draftHost(), config);
  }

  readonly #recommendationRequest =
    $derived.by<WizardRecommendationRequest | null>(() =>
      buildRecommendationRequest(this),
    );

  readonly setupEvidence = $derived.by(() => setupEvidence(
    this.#recommendationRequest,
    this.recommendationState,
    this.catalogState === "ready" ? this.setupCatalog : undefined,
    this.serverSelectionReady,
    Boolean(this.setupServerId),
  ));

  readonly setupDefaults = $derived.by<CreationStackChoices>(() => ({
    progress: this.#goalProgress,
    bootstrapLevel: bootstrapLevelFromSetupAutonomy(this.context.experience.setupAutonomy),
    // Extending a stack keeps its committed depth. A later change to the
    // creator's profile cannot reveal or replace that value.
    inheritsDepth: this.process.run === "join" || this.process.run === "extend",
    bare: String(this.config.kit) === "bare" ||
      String(this.config.serverProvisioning?.stackkitFoundation) === "bare",
    accessMode: this.process.inactive.access ? undefined : this.config.network.accessMode,
    useCaseAccessEnabled: this.useCaseAccessEnabled,
    evidence: this.setupEvidence,
    unresolved: this.facts.pendingSavedSetups,
    editingGoal: this.editingGoal,
    smartHomeExistingConflict: this.smartHomeExistingConflict,
  }));

  readonly detectedExistingApps = $derived.by<DetectedExistingApp[]>(() =>
    detectedExistingAppsValue(this, this.#resolvedForServer),
  );

  readonly detectedHomeAssistantKey = $derived.by<string | undefined>(() => {
    const serverId = this.setupServerId;
    if (!serverId) return undefined;
    const refs = this.detectedExistingApps
      .filter((app) => app.spectrum_tier === "first_class" && isSmartHomeApp(app))
      .map(
        (app) =>
          `${app.source?.server_id || serverId}:${app.source?.ref || app.service_id || app.app_id}`,
      )
      .sort();
    return refs.length > 0 ? `${serverId}|${refs.join(",")}` : undefined;
  });

  readonly smartHomeExistingConflict = $derived.by<boolean>(() => {
    const values = this.config.useCaseSettings?.["smart-home"];
    return Boolean(
      this.config.goals?.["smart-home"] &&
        !this.options.installedGoals?.includes("smart-home") &&
        values?.backend !== "openhab" &&
        smartHomeOrigin(values) === "new" &&
        this.detectedHomeAssistantKey !== undefined &&
        this.#confirmedFreshFor !== this.detectedHomeAssistantKey,
    );
  });

  adoptExistingApp = (app: DetectedExistingApp) => {
    if (
      isSmartHomeApp(app) &&
      this.config.goals?.["smart-home"] &&
      this.config.useCaseSettings?.["smart-home"]?.backend !== "openhab"
    ) {
      this.#confirmedFreshFor = undefined;
      this.setUseCaseSetting("smart-home", ORIGIN, "existing");
    }
  };

  overrideExistingApp = (app: DetectedExistingApp) => {
    if (
      isSmartHomeApp(app) &&
      this.config.goals?.["smart-home"] &&
      this.config.useCaseSettings?.["smart-home"]?.backend !== "openhab"
    ) {
      this.#confirmedFreshFor = this.detectedHomeAssistantKey;
      this.setUseCaseSetting("smart-home", ORIGIN, "new");
    }
  };

  readonly #capacityAnswer = $derived.by(() =>
    capacityAnswerValue(this.#recommendationRequest, this),
  );
  readonly capacityHint = $derived.by(() =>
    capacityHintValue(this, this.#capacityAnswer),
  );
  useCapacitySize = (size: CapacitySize) => {
    this.#markEdited();
    this.config.runtimeOfferingId = size.id;
  };
  leaveOutForCapacity = (goal: string) => {
    leaveOutForCapacityValue(this.config, goal, (g, v) => this.setGoal(g, v));
  };
  recheckServerFit = () => {
    const request = this.#recommendationRequest;
    if (request) this.#recommendations.refresh(request);
  };
  get workers(): readonly Worker[] {
    return this.#workers;
  }

  applyFitRecovery = (
    recovery: Parameters<typeof applyFitRecoveryValue>[1],
  ) => {
    applyFitRecoveryValue(this, recovery);
  };

  get recommendedStackKit(): string | undefined {
    return recommendedStackKitValue(this.recommendationState);
  }

  get remoteAccessNeedsAddress(): boolean {
    return remoteAccessNeedsAddressValue(this);
  }

  get connectedServer(): string {
    return connectedServerValue(this);
  }

  get connectsServerFirst(): boolean {
    return connectsServerFirstValue(this);
  }

  get managedAddressAvailable(): boolean {
    return managedAddressAvailableValue(this);
  }

  get homeAddressServer(): string {
    return homeAddressServerValue(this);
  }

  get homeAddressEmail(): string {
    return homeAddressEmailValue(this);
  }

  useOwnerEmail = (email: string) => {
    this.userEdited = true;
    this.config.network.homeAddressEmail = email;
    this.config.owner.email = email;
  };

  get homeAccessOnlyAvailable(): boolean {
    return homeAccessOnlyAvailableValue(this.config);
  }

  useRemoteAddress = (domain: string) => {
    const usable = usableBaseDomain(domain);
    if (!usable) return;
    this.userEdited = true;
    if (normalizeRunKitSlug(this.config) === "modern-homelab") {
      this.setAccessMode("anywhere");
    }
    this.config.network.domainBase = usable;
  };

  useHomeAccessOnly = () => {
    this.userEdited = true;
    this.setAccessMode("home");
    this.config.network.domainBase = "";
  };
}
