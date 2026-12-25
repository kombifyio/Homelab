/**
 * The state one creation flow keeps while it is on screen, whichever frame shows
 * it: the answers and their draft, the catalog, the recommendations, the owner
 * step and the session. Created during a frame's initialization, because its
 * effects live as long as that frame.
 */
import { untrack, type Snippet } from "svelte";
import {
  layoutRunTarget,
  type LayoutRecommendationView,
} from "#lib/api/layout.js";
import { prunePlatformServices } from "#lib/wizard/platformServices.js";
import {
  loadCreationCatalog,
  type PlatformService,
  type UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import {
  capacityHint,
  capacityRequestHost,
  type CapacityHint,
  type CapacitySize,
} from "#lib/wizard/capacity-view.js";
import type {
  DetectedExistingApp,
  WizardCapacity,
  WizardRecommendationRequest,
} from "#lib/api/unifier.js";
import type { Worker } from "#lib/api/workers.js";
import { connectedServerId, connectTarget } from "#lib/wizard/connected-server.js";
import { wizardRequestKey } from "#lib/wizard/WizardPreviewController.js";
import {
  LayoutPreviewController,
  acceptedLayoutFromPreview,
  layoutPreviewView,
  layoutSelectionKey,
  type LayoutPreviewState,
} from "#lib/wizard/LayoutPreviewController.js";
import {
  cloudDataPlacements,
  homeAskWithoutConsent,
  withCloudDataConsent,
} from "#lib/wizard/cloud-data-consent.js";
import {
  creationGoals,
  type CreationStage,
} from "#lib/wizard/creationGoals.js";
import {
  clearWizardDraft,
  loadWizardDraft,
  mergeOverDefaults,
  saveWizardDraft,
  wizardDraftWritten,
  type WizardDraft,
} from "#lib/wizard/draft-storage.js";
import type {
  HouseholdPersonDraft,
  HouseholdProfile,
} from "#lib/wizard/household-draft.js";
import {
  applyPasskeyFirstOwnerLogin,
  applyServerProvisioningMode,
  applyWizardDeploymentLane,
  buildLayoutSelection,
  createDefaultConfig,
  deriveServicesFromGoals,
  getEasyAudienceQuestions,
  getEasyAccessQuestions,
  getEasyGoalQuestions,
  getVpnQuestions,
  isValidSubstrateGuest,
  selectedCanonicalUseCasesFromGoals,
  WizardPreviewController,
  type AccessModeValue,
  type AudienceConfigKey,
  type CanonicalUseCaseGoalKey,
  type DashboardSurface,
  type GoalConfigKey,
  type ManagedProviderID,
  type StackConfig,
  type WizardPreviewState,
} from "#lib/wizard/index.js";
import { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
import type { WizardIssue } from "#lib/wizard/validation-context.js";
import {
  managedCloudAddress,
  normalizeRunKitSlug,
} from "#lib/wizard/wizardRunRequest.js";
import { tr } from "#lib/i18n.svelte.js";
import { isSmartHomeApp } from "#lib/wizard/existing-apps.js";
import { keepManagedLocation } from "#lib/wizard/managed-locations.js";
import { isManagedProviderID, managedProviders } from "#lib/wizard/managed-providers.js";
import {
  isManagedLocationOpen,
  isProviderUnavailable,
  managedCreationPauses,
  managedCreationScope,
  managedLocationScopes,
} from "./creation-pause.svelte";
import type { CreationContext } from "./context";
import { USE_CASE_ACCESS_FLAG } from "./use-case-access";
import { MODERN_HOMELAB_FOUNDING_FLAG } from "./modern-founding";
import {
  createCreationSession,
  creationStepIssues,
  creationShownSteps,
  creationStepNumber,
  creationStepOrder,
  isCreationStepComplete,
  type CreationFacts,
  type CreationIssueField,
  type CreationProcess,
  type CreationSession,
  type CreationSessionState,
  type CreationStepKey,
  withFoundingAnswers,
} from "./core/index";
import type { HomelabServerSelection } from "./homelab-servers";

/**
 * A base domain the founding run can use: a lowercase host name with a dot
 * and no reserved `.invalid` suffix (pkg/specv2 `ApplySeedDeploymentDomain`).
 */
export function usableBaseDomain(value: string): string | null {
  const domain = value.trim().toLowerCase().replace(/\.$/, "");
  if (domain.length > 253 || domain.endsWith(".invalid")) return null;
  return /^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,62}$/.test(
    domain,
  )
    ? domain
    : null;
}

export interface CreationFrameOptions {
  process: CreationProcess;
  initialConfig?: StackConfig;
  isDeploying: boolean;
  /**
   * Keeps the entered answers and the step under this name, per owner, for
   * every frame and device (a process and its target). Without it nothing is
   * kept.
   */
  draftKey?: string;
  /** The deployment the flow adds to; with a layout flow it asks for the distribution. */
  layoutStackId?: string;
  /** A replacement a superseded run handed back; shown to be confirmed again. */
  layoutReplacement?: LayoutRecommendationView;
  /** Changes when the shown recommendation must be asked for again. */
  layoutRefresh: number;
  /** A recommendation names a StackKit; the frame opens the step it applies to. */
  onRecommendationOpen?: () => void;
  onmanagedproviderselect?: (provider: ManagedProviderID) => void;
  nodeOptions?: Snippet<[StackConfig]>;
  nodeAlternative?: Snippet;
  /** The person's existing servers, offered on the Server step. */
  homelab?: HomelabServerSelection;
  /** The connected server a new homelab is set up on, when it is known. */
  targetServerId?: string;
  /** The server the owner picked inside an existing deployment to place chosen use cases on. */
  preferredLayoutServerId?: string;
  /** Canonical goals already running on that deployment (must not be pinned as new placements). */
  preferredLayoutExcludedGoals?: readonly string[];
}

function cloneConfig(value?: StackConfig): StackConfig | null {
  if (!value) return null;
  return JSON.parse(JSON.stringify(value)) as StackConfig;
}

export class CreationFrame {
  readonly context: CreationContext;
  readonly session: CreationSession;
  readonly options: CreationFrameOptions;
  /** Where this process starts; having moved on counts as work to lose. */
  #startStep: CreationStepKey;
  /** Step opened automatically on managed checkout return (not user navigation). */
  #autoOpenedStep: CreationStepKey | null = null;

  readonly accessQuestions = getEasyAccessQuestions();
  readonly audienceQuestions = getEasyAudienceQuestions();
  readonly vpnQuestions = getVpnQuestions().filter(
    (option) => option.value !== "none",
  );
  readonly #goalQuestions = getEasyGoalQuestions();

  config = $state<StackConfig>(createDefaultConfig());
  nav = $state<CreationSessionState>(null as unknown as CreationSessionState);
  draftRestored = $state(false);
  /**
   * The kept draft is still being read. The steps wait for it, so a creation
   * continued from another frame opens on its step, not on the first one.
   */
  draftLoading = $state(false);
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

  #recommendation = $state<WizardPreviewState>({ phase: "idle" });
  /** The last recommendation, without proposals that would leave the chosen server location. */
  readonly recommendationState = $derived(
    keepManagedLocation(this.#recommendation, this.config.managedLocation),
  );
  layoutState = $state<LayoutPreviewState>({ phase: "idle" });
  /**
   * "Keep {app}'s data on {server}", per placement key (recommendation,
   * deployment, server, app); off unless set for exactly that key.
   */
  cloudDataConsent = $state<Record<string, boolean>>({});
  /**
   * The placements consented at a confirm that sent other apps home: read
   * only by the recommendation that confirm asks for, then dropped.
   */
  #carriedConsent = $state<string[]>([]);
  /** Use cases sent home at confirm because their data stays home. */
  #layoutPins = $state<Record<string, string>>({});
  /** The pins the pending confirm added; dropped when it does not go through. */
  #homePins: string[] = [];
  /** Home pins of a confirm that was sent; a server refusal of that run drops them. */
  #sentHomePins: string[] = [];
  /**
   * Which products each use case is built from, straight from the StackKits
   * catalog. Cards render immediately, but only become selectable when this
   * pinned catalog advertises their applications.
   */
  platformCatalog = $state<PlatformService[]>([]);
  useCaseCatalog = $state<Map<string, UseCaseCatalogView>>(new Map());
  /**
   * Loading, failed and ready are different answers. A failed read is never
   * shown as "Coming soon" and never lets the person continue without it.
   */
  catalogState = $state<"loading" | "ready" | "error">("loading");
  #catalogAttempt = $state(0);
  #workers = $state<Worker[]>([]);
  /** The server the last resolved recommendations answered for. */
  #resolvedForServer = $state<string | undefined>(undefined);
  /**
   * The server for which "instance-origin" was set to "existing" by detection
   * rather than by the person. Any explicit choice clears it.
   */
  #autoOriginServer = $state<string | undefined>(undefined);

  readonly owner: OwnerStepState;
  readonly #recommendations: WizardPreviewController;
  readonly #layouts: LayoutPreviewController;

  /** `options` reads live: pass getters, so an effect tracks only what it uses. */
  constructor(context: CreationContext, options: CreationFrameOptions) {
    this.context = context;
    this.options = options;

    const initial = untrack(() => ({
      process: options.process,
      draftKey: options.draftKey,
      initialConfig: options.initialConfig,
    }));
    this.draftLoading = Boolean(initial.draftKey);
    this.#initialApplied = Boolean(initial.initialConfig);
    this.config = this.#initialConfig(undefined, initial.initialConfig);

    this.session = createCreationSession({
      process: initial.process,
      isComplete: (key) => isCreationStepComplete(key, this.facts),
    });
    this.#startStep = this.session.activeSteps()[0] ?? "goals";
    const stopSession = this.session.subscribe((state) => {
      this.nav = state;
    });
    $effect(() => stopSession);

    this.owner = new OwnerStepState(() => this.config);
    this.#recommendations = new WizardPreviewController((state) => {
      this.#recommendation = state;
      if (state.phase === "resolved") {
        this.#resolvedForServer = untrack(() => this.options.homelab?.selected);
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

    this.#restoreDraft();
    this.#keepDraft();
    this.#adoptLateInitialConfig();
    this.#followRecommendations();
    this.#followDetectedExistingApps();
    this.#followLayout();
    this.#followOwner();
    this.#applyLaneDefaults();
    this.#followEverythingGoal();
    this.#followCreationPause();
    this.#loadCatalog();
    $effect(() => {
      void this.context.inventory
        .listWorkers()
        .then((workers) => {
          this.#workers = workers;
        })
        .catch(() => {
          this.#workers = [];
        });
    });
  }

  #followCreationPause() {
    $effect(() => {
      const scope = this.creationScope;
      if (!scope || !this.context.auth.isAuthenticated) return;
      return untrack(() => managedCreationPauses.watch(scope));
    });
    // The chosen place stays open only while enough of its providers are ready.
    $effect(() => {
      void this.#placeScopeKey;
      if (!this.context.auth.isAuthenticated) return;
      return untrack(() => {
        const stop = this.#placeScopes.map((scope) => managedCreationPauses.watch(scope));
        return () => stop.forEach((end) => end());
      });
    });
    $effect(() => {
      const scope = this.creationScope;
      const onLast = this.nav.current === this.lastStep;
      if (onLast && scope && this.context.auth.isAuthenticated) {
        untrack(() => void managedCreationPauses.refresh(scope));
      }
    });
  }

  #initialConfig(restored?: StackConfig, stored?: StackConfig): StackConfig {
    if (restored) {
      const value = mergeOverDefaults(createDefaultConfig(), restored);
      applyPasskeyFirstOwnerLogin(value);
      return value;
    }
    const copy = cloneConfig(stored);
    if (copy) {
      applyPasskeyFirstOwnerLogin(copy);
      return copy;
    }
    const value = createDefaultConfig();
    if (value.goals) value.goals.files = true;
    return value;
  }

  /**
   * The process on screen: the requested one, and for the first founding run
   * without the steps it already has an answer for (`withFoundingAnswers`).
   */
  readonly #process = $derived.by(() =>
    withFoundingAnswers(this.options.process, {
      profileOwner:
        this.config.owner.bootstrapMode === "auto" &&
        this.owner.signedInProfileReady,
    }),
  );
  get process(): CreationProcess {
    return this.#process;
  }

  get current(): CreationStepKey {
    return this.nav.current;
  }
  /**
   * The Goals step shows its choice and something is chosen: forward opens the
   * configuration. An empty choice has nothing to configure and leaves the
   * step through the usual validation.
   */
  get goalsPicking(): boolean {
    return (
      this.nav.current === "goals" &&
      this.goalsStage === "pick" &&
      !this.process.focusGoal &&
      selectedCanonicalUseCasesFromGoals(this.config.goals).length > 0
    );
  }
  /** The Goals step shows its configuration; back returns to the choice. */
  get goalsConfiguring(): boolean {
    return (
      this.nav.current === "goals" &&
      this.goalsStage === "configure" &&
      !this.process.focusGoal
    );
  }
  get stepNumber(): number {
    return creationStepNumber(
      this.nav.current,
      creationShownSteps(this.process),
    );
  }
  get lastStep(): CreationStepKey {
    void this.nav;
    return this.session.lastStep();
  }
  get reachableSteps(): CreationStepKey[] {
    void this.nav;
    return this.session.reachableSteps();
  }

  readonly primaryGoalQuestions = $derived.by(() =>
    this.#goalQuestions.filter(
      (goal) => (goal.surface ?? "primary") === "primary",
    ),
  );
  readonly advancedGoalQuestions = $derived.by(() =>
    this.#goalQuestions.filter((goal) => goal.surface === "advanced"),
  );
  readonly #availableGoals = $derived.by(() =>
    creationGoals(
      [...this.primaryGoalQuestions, ...this.advancedGoalQuestions],
      this.useCaseCatalog,
    )
      .filter((card) => card.availability === "available")
      .flatMap((card) => (card.question ? [card.question.configKey] : []))
      .filter((goal): goal is CanonicalUseCaseGoalKey => goal !== "everything"),
  );

  // Read at the moment a step or a move asks, so each fact tracks only itself.
  readonly facts: CreationFacts = (() => {
    const frame = this;
    return {
      get requireGoal() {
        return frame.process.requireGoal;
      },
      get hasSelectedGoal() {
        return (
          selectedCanonicalUseCasesFromGoals(frame.config.goals).length > 0
        );
      },
      get catalogState() {
        return frame.catalogState;
      },
      get serverSelectionReady() {
        return frame.serverSelectionReady;
      },
      get existingServer() {
        return Boolean(frame.options.homelab?.selected);
      },
      // Modern Homelab is founded only on two of the person's connected
      // servers, so a new server never satisfies the server step.
      get modernNeedsCloudServer() {
        return (
          frame.context.features.isEnabled(MODERN_HOMELAB_FOUNDING_FLAG) &&
          frame.process.run === "found" &&
          normalizeRunKitSlug(frame.config) === "modern-homelab"
        );
      },
      get modernHomeServerValid() {
        const homeId = frame.options.homelab?.selected ?? "";
        return (
          frame.options.homelab?.servers.find((server) => server.id === homeId)
            ?.environmentClass === "local"
        );
      },
      get modernCloudServerValid() {
        const homeId = frame.options.homelab?.selected ?? "";
        const cloudId = (
          frame.config.serverProvisioning.modernCloudServerId ?? ""
        ).trim();
        const cloud = frame.options.homelab?.servers.find(
          (server) => server.id === cloudId,
        );
        return (
          Boolean(cloudId) &&
          cloudId !== homeId &&
          cloud?.environmentClass === "cloud" &&
          cloud.publicAddressReady === true
        );
      },
      get serverMode() {
        return frame.config.serverProvisioning.mode;
      },
      get hypervisorGuestValid() {
        return isValidSubstrateGuest(frame.config.serverProvisioning.substrate);
      },
      get remoteHost() {
        return frame.config.serverProvisioning.remote.host;
      },
      get usesWallet() {
        return frame.context.auth.walletSource === "kombify";
      },
      get walletItemChosen() {
        return Boolean(frame.config.serverProvisioning.remote.sshWalletItemId);
      },
      get accessMode() {
        return frame.config.network.accessMode;
      },
      get publicAccess() {
        return frame.config.network.publicAccess;
      },
      get inheritsAccess() {
        return frame.process.inheritsAccess;
      },
      get hasUsers() {
        const { onlyMe, familyFriends, public: open } = frame.config.audience;
        return onlyMe || familyFriends || open;
      },
      get ownerValid() {
        return frame.owner.adminIsValid();
      },
      get ownerIssues() {
        return frame.owner
          .ownerValidationErrors()
          .map((text) => ({ field: frame.#ownerField(text), text }));
      },
    };
  })();

  /** The managed provider, region and execution offering a new server would use; null whenever no new server is created. */
  readonly creationScope = $derived.by(() => {
    if (this.facts.existingServer || this.process.inactive.server) return null;
    const serverFit =
      this.recommendationState.phase === "resolved"
        ? this.recommendationState.result.server_fit
        : undefined;
    return managedCreationScope(this.config, serverFit);
  });
  readonly creationPause = $derived(
    managedCreationPauses.get(this.creationScope),
  );
  /** Every provider at a chosen place other than the default; empty otherwise. */
  readonly #placeScopes = $derived(
    this.creationScope && this.config.managedLocation
      ? managedLocationScopes(this.config, this.config.managedLocation)
      : [],
  );
  readonly #placeScopeKey = $derived(JSON.stringify(this.#placeScopes));
  /** The chosen place is not offered now: fewer than two providers there are ready. */
  readonly #placeClosed = $derived(
    Boolean(
      this.creationScope &&
        this.config.managedLocation &&
        !isManagedLocationOpen(this.config, this.config.managedLocation),
    ),
  );
  readonly creationHeldByProvider = $derived(
    managedCreationPauses.holds(this.creationScope) || this.#placeClosed,
  );

  #ownerField(message: string): CreationIssueField {
    if (
      message === tr("wizard.login.profile.emailRequired") ||
      message === tr("ui.ownerState.emailIsRequiredForPasswordless")
    )
      return "owner-email";
    if (message === tr("ui.ownerState.recoveryPassphrasesDoNotMatch"))
      return "owner-recovery";
    return "step";
  }

  /** What stands in the way on the current step, blockers first. */
  readonly stepIssues: WizardIssue[] = $derived.by(() =>
    creationStepIssues(this.nav.current, this.facts).map((issue) => ({
      field: issue.field,
      message: issue.text ?? (issue.messageKey ? tr(issue.messageKey) : ""),
    })),
  );
  readonly canGoNext = $derived.by(() =>
    isCreationStepComplete(this.nav.current, this.facts),
  );
  readonly earlierStepIncomplete = $derived.by(() => {
    void this.nav;
    return this.session.firstIncompleteBefore(this.nav.current) !== undefined;
  });
  readonly canDeploy = $derived.by(() => {
    const server = this.config.serverProvisioning;
    return (
      this.nav.current === this.lastStep &&
      !this.earlierStepIncomplete &&
      this.canGoNext &&
      !this.creationHeldByProvider &&
      (this.facts.existingServer ||
        server.mode !== "hypervisor" ||
        isValidSubstrateGuest(server.substrate))
    );
  });
  /** The first thing in the way, shown beside the blocked forward button. */
  readonly blockedReason = $derived.by(() => {
    const onLast = this.nav.current === this.lastStep;
    if (onLast ? this.canDeploy : this.canGoNext) return "";
    if (onLast && this.earlierStepIncomplete)
      return tr("wizard.stepper.locked");
    const pause = this.creationPause;
    if (onLast && pause && pause.state !== "ready")
      return tr("wizard.server.managed.pause.blocked", {
        provider:
          managedProviders.find((item) => item.value === pause.provider_id)
            ?.label ?? pause.provider_id,
      });
    if (onLast && isProviderUnavailable(pause)) {
      const providerLabel =
        managedProviders.find((item) => item.value === pause!.provider_id)
          ?.label ?? pause!.provider_id;
      const reason = pause!.provider_availability?.reason_code;
      if (reason === "managed_runtime_create_disabled") {
        return tr("wizard.server.managed.capacity.globalDisabledBlocked");
      }
      return tr(
        reason === "provider_capacity_exhausted"
          ? "wizard.server.managed.capacity.blocked"
          : "wizard.server.managed.capacity.disabledBlocked",
        { provider: providerLabel },
      );
    }
    if (onLast && !this.stepIssues.length && this.#placeClosed)
      return tr("wizard.server.managed.locations.closed");
    return (
      this.stepIssues[0]?.message ?? tr("wizard.validation.stepIncomplete")
    );
  });
  /**
   * Protect entered answers against accidental departure. The config carries
   * SSH passwords and recovery material, which the draft never keeps (draftKey);
   * protection ends once the submission is accepted and stays in place after a
   * failed one.
   */
  readonly hasUnsavedAnswers = $derived.by(
    () =>
      (this.userEdited ||
        (this.nav.current !== this.#startStep &&
          this.nav.current !== this.#autoOpenedStep)) &&
      !this.options.isDeploying,
  );

  // Recommended distribution: only for a run against an existing deployment
  // with something selected. The preview follows the selection in the
  // background (debounced, stale answers dropped) and is not shown; the run
  // request carries the acceptable one and its target deployment.
  readonly #layoutEnabled = $derived.by(
    () =>
      Boolean(this.options.layoutStackId) &&
      this.process.inheritsAccess &&
      !this.options.nodeAlternative,
  );
  readonly #effectiveLayoutPins = $derived.by(() => {
    const preferred = this.options.preferredLayoutServerId?.trim();
    const excluded = new Set(this.options.preferredLayoutExcludedGoals ?? []);
    const base: Record<string, string> = preferred
      ? Object.fromEntries(
          selectedCanonicalUseCasesFromGoals(this.config.goals)
            .filter((goal) => !excluded.has(goal))
            .map((goal) => [goal, preferred]),
        )
      : {};
    return { ...base, ...this.#layoutPins };
  });
  readonly layoutSelection = $derived.by(() =>
    this.#layoutEnabled && this.options.layoutStackId && this.process.layoutFlow
      ? buildLayoutSelection(
          this.config,
          this.options.layoutStackId,
          this.process.layoutFlow,
          this.#effectiveLayoutPins,
        )
      : null,
  );
  readonly #verifiedLayout = $derived.by(() =>
    this.#layoutEnabled
      ? acceptedLayoutFromPreview(this.layoutState, this.layoutSelection)
      : undefined,
  );
  /** Cloud placements of apps that keep data in the acceptable recommendation. */
  readonly cloudDataPlacements = $derived.by(() =>
    this.#verifiedLayout
      ? cloudDataPlacements(layoutPreviewView(this.layoutState))
      : [],
  );
  /** Whether each shown placement keeps its data on the Cloud server. */
  readonly cloudDataKeep = $derived.by(() =>
    Object.fromEntries(
      this.cloudDataPlacements.map((placement) => [
        placement.key,
        this.cloudDataConsent[placement.key] ??
          this.#carriedConsent.includes(placement.placement),
      ]),
    ),
  );
  readonly layoutAcceptance = $derived.by(() =>
    withCloudDataConsent(
      this.#verifiedLayout,
      this.cloudDataPlacements,
      this.cloudDataKeep,
    ),
  );
  /** The recommendation for the current question has arrived or failed. */
  readonly layoutSettled = $derived.by(() => {
    const state = this.layoutState;
    const selection = this.layoutSelection;
    if (!selection) return true;
    return (
      (state.phase === "resolved" || state.phase === "failed") &&
      state.key === layoutSelectionKey(selection)
    );
  });
  /** The recommendation for the current question could not be asked. */
  readonly layoutFailed = $derived(this.layoutState.phase === "failed");
  setCloudDataConsent = (key: string, keep: boolean) => {
    this.cloudDataConsent = { ...this.cloudDataConsent, [key]: keep };
  };
  /**
   * At confirm, every Cloud placement whose data the person keeps home goes
   * to its Home server instead: the question is asked again with that use
   * case pinned there ("pin"). A confirm that follows such a question never
   * asks again: an app still on the Cloud without consent stops it
   * ("no-home"), as does one without a Home server.
   */
  askCloudDataHome = (again: boolean): "none" | "pin" | "no-home" => {
    const ask = homeAskWithoutConsent(
      this.cloudDataPlacements,
      this.cloudDataKeep,
      this.#effectiveLayoutPins,
    );
    if (ask.kind !== "pin") return ask.kind;
    if (again) return "no-home";
    this.#carriedConsent = this.cloudDataPlacements
      .filter((placement) => this.cloudDataKeep[placement.key])
      .map((placement) => placement.placement);
    this.#homePins = Object.keys(ask.pins);
    this.#layoutPins = { ...this.#layoutPins, ...ask.pins };
    return "pin";
  };
  /**
   * Ends a confirm. Sent: the consent it carried is not read again. Not
   * sent: the Home pins it added go too, so the recommendation is asked as
   * the person left it and nothing is pre-checked.
   */
  endCloudDataConfirm = (sent: boolean) => {
    this.#carriedConsent = [];
    if (!sent && this.#homePins.length > 0) {
      const pins = { ...this.#layoutPins };
      for (const goal of this.#homePins) delete pins[goal];
      this.#layoutPins = pins;
    }
    if (sent) this.#sentHomePins = [...this.#sentHomePins, ...this.#homePins];
    this.#homePins = [];
  };
  /** A refused or replaced run asks again without the Home pins its confirm added. */
  #dropSentHomePins() {
    if (this.#sentHomePins.length === 0) return;
    const pins = { ...this.#layoutPins };
    for (const goal of this.#sentHomePins) delete pins[goal];
    this.#layoutPins = pins;
    this.#sentHomePins = [];
  }
  /** The deployment the accepted recommendation adds to; it may be another one of the homelab. */
  readonly layoutTarget = $derived.by(() =>
    this.layoutAcceptance
      ? layoutRunTarget(layoutPreviewView(this.layoutState))
      : undefined,
  );
  reloadCatalog = () => {
    this.#catalogAttempt += 1;
  };

  // -- what the person changes -----------------------------------------------

  /**
   * A decision about a use case. Stored only when set explicitly; the catalog
   * keeps the defaults. The frame owns the answers, the step only reports.
   */
  setUseCaseSetting = (
    goal: GoalConfigKey,
    settingId: string,
    value: string | boolean,
  ) => {
    if (this.interacted) this.userEdited = true;
    if (goal === "smart-home" && settingId === "instance-origin") {
      this.#autoOriginServer = undefined;
    }
    this.config.useCaseSettings ??= {};
    this.config.useCaseSettings[goal] = {
      ...(this.config.useCaseSettings[goal] ?? {}),
      [settingId]: value,
    };
  };

  setGoal = (goal: GoalConfigKey, value: boolean) => {
    if (this.interacted) this.userEdited = true;
    const goals = this.config.goals;
    if (!goals) return;
    const available = this.#availableGoals;
    goals[goal] = value;
    // If "everything" is selected, toggle all currently available use cases.
    if (goal === "everything") {
      for (const useCase of available) goals[useCase] = value;
      goals.everything = value;
    } else if (!available.includes(goal)) {
      goals[goal] = false;
      goals.everything = false;
    } else if (!value) {
      goals.everything = false;
    } else if (
      available.length > 0 &&
      available.every((useCase) => goals[useCase])
    ) {
      goals.everything = true;
    }
  };

  setAccessMode = (value: AccessModeValue) => {
    if (this.interacted) this.userEdited = true;
    this.config.network.accessMode = value;
    this.config.network.accessModeSelected = true;
  };

  setModernCloudServer = (serverId: string) => {
    if (this.interacted) this.userEdited = true;
    this.config.serverProvisioning.modernCloudServerId = serverId.trim() || undefined;
    // Its applications sign in through the server at home, so that one is
    // reachable from outside, also where the access step is not shown.
    if (serverId.trim() && this.process.inactive.access) this.setAccessMode("anywhere");
  };

  setDashboardSurface = (value: DashboardSurface) => {
    if (this.interacted) this.userEdited = true;
    this.config.dashboardSurface = value;
    this.config.dashboardSurfaceSelected = true;
  };

  setAudience = (audience: AudienceConfigKey, value: boolean) => {
    if (this.interacted) this.userEdited = true;
    this.config.audience[audience] = value;
    if (audience === "public") this.config.network.publicAccess = value;
  };

  setHouseholdProfile = (profile: HouseholdProfile) => {
    if (this.interacted) this.userEdited = true;
    this.config.household = {
      profile,
      people: this.config.household?.people ?? [],
    };
    this.config.audience.onlyMe = profile === "solo";
    this.config.audience.familyFriends = profile !== "solo";
  };

  setHouseholdPeople = (people: HouseholdPersonDraft[]) => {
    if (this.interacted) this.userEdited = true;
    this.config.household = {
      profile:
        this.config.household?.profile ??
        (this.config.audience.onlyMe ? "solo" : "shared"),
      people,
    };
  };

  // -- creating --------------------------------------------------------------

  enforceExistingOwnerReuse() {
    if (!this.process.reusesOwner) return;
    const { owner, auth } = this.config;
    owner.bootstrapMode = "none";
    owner.source = "local";
    owner.username = "";
    owner.email = "";
    owner.displayName = "";
    owner.recoveryPassphraseHash = "";
    owner.recoveryMaterialRef = "";
    auth.requirePassword = false;
    auth.requireMfa = false;
    auth.allowPasswordless = false;
  }

  /** The answers as they go into the run; the owner's secrets are ready by now. */
  /** Access per use case is offered only behind its feature flag. */
  get useCaseAccessEnabled(): boolean {
    return this.context.features.isEnabled(USE_CASE_ACCESS_FLAG);
  }

  finalizedConfig(): StackConfig {
    const config = this.config;
    // Without the flag no access decision leaves the wizard, also none a
    // kept draft still carries.
    if (!this.useCaseAccessEnabled) delete config.useCaseAccess;
    config.wizardType = "easy";
    const existingOverlay = config.services.headscale;
    deriveServicesFromGoals(config);
    // A joined Node inherits access from its Homelab; the hidden first-run
    // access default must not turn on a new overlay during goal derivation.
    if (this.process.inheritsAccess)
      config.services.headscale = existingOverlay;
    return config;
  }

  /**
   * Ends the draft together with a save still pending from the last change:
   * the wizard stays on screen while the next page loads, and that save would
   * otherwise write the answers back for the next creation in this tab.
   */
  forgetDraft() {
    this.#forgotten = true;
    clearTimeout(this.#pendingSave);
    this.#pendingSave = undefined;
    const key = this.options.draftKey;
    if (key) void clearWizardDraft(key);
  }

  /**
   * Writes a change still waiting for its debounce now, for a move to another
   * frame ("Continue in Homelab") right after the last answer.
   */
  async flushDraft(): Promise<void> {
    const key = this.options.draftKey;
    if (!key) return;
    const pending = this.#pendingSave;
    if (pending !== undefined) {
      clearTimeout(pending);
      this.#pendingSave = undefined;
      void this.#writeDraft();
    }
    await wizardDraftWritten(key);
  }
  #pendingSave: ReturnType<typeof setTimeout> | undefined;
  /** The person left; nothing writes the ended draft back. */
  #forgotten = false;
  /** A draft was found, or the person started; from then on every change is kept. */
  #keeping = false;
  /** The step the last write carried; a new step is written at once. */
  #writtenStep: CreationStepKey | undefined;
  #initialApplied = false;
  #laneApplied = false;

  #writeDraft(
    config = $state.snapshot(this.config) as StackConfig,
  ): Promise<void> {
    const { draftKey, isDeploying } = this.options;
    if (!draftKey || isDeploying || this.#forgotten) return Promise.resolve();
    const draft: WizardDraft = {
      step: this.nav.current,
      furthest: this.nav.furthest,
      config,
    };
    this.#writtenStep = draft.step;
    return saveWizardDraft(
      draftKey,
      this.process.key,
      draft,
      creationStepOrder(this.process),
    );
  }

  // -- what follows the answers ----------------------------------------------

  /**
   * Reads the draft another frame or device left for this process. It applies
   * only while the person has not started here; otherwise their own answers
   * win and overwrite it with the next change. A link that asks for a use case
   * the draft does not hold starts over: it names a new creation, not this one.
   */
  #restoreDraft() {
    let started = false;
    $effect(() => {
      const key = this.options.draftKey;
      if (started) return;
      if (!key) {
        if (this.options.homelab?.loading) return;
        started = true;
        this.#startOnFirstStep();
        this.#openManagedReturnStep();
        this.draftLoading = false;
        return;
      }
      const { isAuthenticated, modeDetected } = this.context.auth;
      if (!isAuthenticated) {
        // Without a session there is no owner to keep a draft for.
        if (modeDetected) this.draftLoading = false;
        return;
      }
      // The server choice decides the process and so which kept steps exist:
      // the draft waits until the person's servers were read and one chosen.
      if (this.options.homelab?.loading) return;
      started = true;
      this.#startOnFirstStep();
      void loadWizardDraft(key, creationStepOrder(this.process)).then(
        (draft) => {
          if (
            draft &&
            !this.userEdited &&
            this.nav.current === this.#startStep &&
            this.#linkFitsDraft(draft)
          )
            this.#applyDraft(draft);
          else this.#openManagedReturnStep();
          this.draftLoading = false;
        },
      );
    });
  }

  /**
   * Until the person's servers were read, the process is the first setup, which
   * starts on Goals. One use case for a server of the homelab starts on the
   * Server step instead. A person who began before signing in keeps their step.
   */
  #startOnFirstStep() {
    untrack(() => {
      this.session.setProcess(this.process);
      const first = this.session.activeSteps()[0];
      if (!first || first === this.#startStep || this.userEdited) return;
      const { current } = this.nav;
      if (current !== this.#startStep && current !== first) return;
      this.#startStep = first;
      this.session.restart();
    });
  }

  #openManagedReturnStep() {
    if (
      !this.context.managedPlan?.returned ||
      this.userEdited ||
      this.nav.current !== this.#startStep
    )
      return;
    const active = this.session.activeSteps();
    if (active.includes("server")) {
      this.#autoOpenedStep = "server";
      this.session.open("server");
    }
  }

  #linkFitsDraft(draft: WizardDraft): boolean {
    const kept = new Set(
      selectedCanonicalUseCasesFromGoals(draft.config.goals),
    );
    const linked = untrack(() => this.options.initialConfig)?.goals;
    const requested = selectedCanonicalUseCasesFromGoals(linked);
    // A previous draft must not add unrelated services to a paid return.
    if (this.context.managedPlan?.returned && requested.length !== kept.size)
      return false;
    return requested.every((goal) => kept.has(goal));
  }

  #applyDraft(draft: WizardDraft) {
    this.config = this.#initialConfig(draft.config);
    this.#initialApplied = true;
    this.#laneApplied = true;
    const active = this.session.activeSteps();
    // A frame without the kept step (one step alone) only writes once the
    // person changes something, so opening it never moves the draft back.
    this.#keeping = active.includes(draft.step);
    if (active.includes(draft.furthest)) this.session.open(draft.furthest);
    if (this.context.managedPlan?.returned) {
      if (active.includes("server")) this.session.open("server");
    } else if (active.includes(draft.step)) this.session.open(draft.step);
    this.draftRestored = true;
  }

  #keepDraft() {
    // Manual navigation away from the automatically opened managed-return step
    // ends automatic-step suppression so returning there later counts as work.
    $effect(() => {
      const step = this.nav.current;
      if (this.#autoOpenedStep !== null && step !== this.#autoOpenedStep) {
        this.#autoOpenedStep = null;
      }
    });

    // Keep the non-secret answers while the person works. Nothing is written
    // before the kept draft was read, so opening a frame never replaces it.
    $effect(() => {
      const { draftKey, isDeploying } = this.options;
      if (!draftKey || isDeploying || this.draftLoading) return;
      const answers = $state.snapshot(this.config) as StackConfig;
      const step = this.nav.current;
      if (
        !this.userEdited &&
        (step === this.#startStep || step === this.#autoOpenedStep) &&
        !this.#keeping
      )
        return;
      this.#keeping = true;
      untrack(() => {
        // A step change is kept at once, so another frame or a reload right
        // after it opens the same step; typed answers follow after a pause.
        if (step !== this.#writtenStep) {
          this.#pendingSave = undefined;
          void this.#writeDraft(answers);
          return;
        }
        const timer = setTimeout(() => {
          this.#pendingSave = undefined;
          void this.#writeDraft(answers);
        }, 600);
        this.#pendingSave = timer;
      });
      return () => clearTimeout(this.#pendingSave);
    });

    // Leaving the frame keeps a change still waiting for its pause.
    $effect(() => () => {
      if (this.#pendingSave !== undefined) void this.#writeDraft();
    });

    // An accepted submission ends the draft; a failed one keeps it.
    $effect(() => () => {
      if (untrack(() => this.options.isDeploying)) this.forgetDraft();
    });
  }

  #adoptLateInitialConfig() {
    $effect(() => {
      const initial = this.options.initialConfig;
      if (!initial || this.#initialApplied) return;
      this.#initialApplied = true;
      this.config = cloneConfig(initial) ?? createDefaultConfig();
      applyPasskeyFirstOwnerLogin(this.config);
    });
  }

  /** The question the recommendations are asked now; null where none is asked. */
  readonly #recommendationRequest =
    $derived.by<WizardRecommendationRequest | null>(() => {
      if (this.process.reusesOwner) return null;
      const config = this.config;
      const server = config.serverProvisioning;
      const smartHome = config.useCaseSettings?.["smart-home"];
      const selectedServer = this.options.homelab?.selected;
      const selectedWorker = selectedServer
        ? this.#workers.find(
            (worker) =>
              worker.id === selectedServer ||
              worker.server_id === selectedServer,
          )
        : undefined;
      const selectedServerRamMb = selectedWorker?.ram_mb;
      const ownedLanReachable = Boolean(
        selectedWorker
          ? isWorkerLanReachable(selectedWorker)
          : server.mode === "install-command" &&
              this.context.auth.lane !== "saas",
      );
      const allowManagedOffering =
        this.current === "server" || Boolean(selectedServer);
      const fitEnabled = this.context.features.isEnabled("server_hardware_fit");
      return {
        smart_home_settings: smartHome,
        smart_home_context: {
          existing: smartHome?.["instance-origin"] === "existing",
          needs_radio: smartHome?.["device-passthrough"] === true,
          lan_reachable: ownedLanReachable,
          ...(server.mode === "hypervisor" &&
          server.substrate?.advisoryInventory
            ? {
                proxmox_available: true,
                lan_reachable: false,
                cpu: server.substrate.advisoryInventory.cpu,
                memory_mib: server.substrate.advisoryInventory.memoryMiB,
                disk_gib: server.substrate.advisoryInventory.diskGiB,
              }
            : {}),
        },
        ...(selectedServer ? { existing_server_id: selectedServer } : {}),
        goals: selectedCanonicalUseCasesFromGoals(config.goals),
        ...(this.catalogState === "ready"
          ? { available_goals: this.#availableGoals }
          : {}),
        use_case_settings: config.useCaseSettings,
        use_case_capabilities: config.useCaseCapabilities,
        services: [],
        deployment_lane:
          this.context.auth.lane === "saas" ? "saas" : "self-hosted",
        ...(server.mode === "kombify-cloud"
          ? { provider_id: config.providerId }
          : {}),
        ...capacityRequestHost(config, {
          allowManagedOffering,
          selectedServerRamMb,
        }),
        ...(fitEnabled || (server.mode === "kombify-cloud" && this.context.auth.lane === "saas" && !selectedServer)
          ? selectedServer
            ? {
                server_fit: {
                  server_id: selectedServer,
                  source: "guard" as const,
                },
              }
            : server.mode === "kombify-cloud" && config.runtimeOfferingId
              ? {
                  server_fit: {
                    provider_id: config.providerId,
                    offering_id: config.runtimeOfferingId,
                    source: "managed",
                  },
                }
              : server.mode === "hypervisor"
                ? {
                    server_fit: {
                      source: "substrate" as const,
                      ...(server.substrate?.serverId
                        ? { host: server.substrate.serverId }
                        : {}),
                      ...(server.substrate &&
                      (server.substrate.memoryMiB > 0 ||
                        server.substrate.advisoryInventory)
                        ? {
                            observed_capacity: {
                              cpu_cores:
                                server.substrate.cpu ||
                                server.substrate.advisoryInventory?.cpu ||
                                0,
                              memory_mb:
                                server.substrate.memoryMiB ||
                                server.substrate.advisoryInventory?.memoryMiB ||
                                0,
                              disk_gb:
                                server.substrate.diskGiB ||
                                server.substrate.advisoryInventory?.diskGiB ||
                                0,
                              source: "substrate",
                              usage_observed: true,
                            },
                          }
                        : {}),
                    },
                  }
                : server.mode === "connect-remote"
                  ? {
                      server_fit: {
                        source: "ssh" as const,
                        ...(server.remote.host.trim()
                          ? { host: server.remote.host.trim() }
                          : {}),
                      },
                    }
                  : {
                      server_fit: {
                        source: "install-command" as const,
                      },
                    }
          : {}),
        surface: "easy",
      };
    });

  #followRecommendations() {
    $effect(() => {
      const request = this.#recommendationRequest;
      if (request) this.#recommendations.update(request);
      else this.#recommendations.clear();
    });
  }

  /**
   * Observed applications discovered on the selected existing server. An
   * answer (or the one shown while a changed question loads) counts only for
   * the server it was asked about, never for the one selected now.
   */
  readonly detectedExistingApps = $derived.by<DetectedExistingApp[]>(() => {
    const selected = this.options.homelab?.selected;
    if (!selected || this.#resolvedForServer !== selected) return [];
    const state = this.recommendationState;
    if (state.phase === "resolved") {
      return state.result.detected_existing_apps ?? [];
    }
    if (state.phase === "loading" || state.phase === "degraded") {
      return state.previous?.detected_existing_apps ?? [];
    }
    return [];
  });

  /**
   * When Home Assistant is detected on the selected existing server and the
   * person has not explicitly chosen an installation origin yet, pre-select
   * non-destructive observation ("existing") so the wizard proposes takeover
   * instead of a fresh install or port collision. Only that automatic choice
   * is withdrawn when another server is selected or Home Assistant is no
   * longer detected; a choice the person made stays.
   */
  #followDetectedExistingApps() {
    $effect(() => {
      const selected = this.options.homelab?.selected;
      const detected = this.detectedExistingApps;
      const hasSmartHome = detected.some(isSmartHomeApp);
      untrack(() => {
        const auto = this.#autoOriginServer;
        if (auto !== undefined && (auto !== selected || !hasSmartHome)) {
          this.#autoOriginServer = undefined;
          const settings = this.config.useCaseSettings?.["smart-home"];
          if (settings?.["instance-origin"] === "existing") {
            const { "instance-origin": _auto, ...rest } = settings;
            this.config.useCaseSettings!["smart-home"] = rest;
          }
        }
        if (!selected || !hasSmartHome) return;
        const current =
          this.config.useCaseSettings?.["smart-home"]?.["instance-origin"];
        if (current !== undefined) return;
        this.config.useCaseSettings ??= {};
        this.config.useCaseSettings["smart-home"] = {
          ...(this.config.useCaseSettings["smart-home"] ?? {}),
          "instance-origin": "existing",
        };
        this.#autoOriginServer = selected;
      });
    });
  }

  adoptExistingApp = (app: DetectedExistingApp) => {
    if (isSmartHomeApp(app)) {
      this.setUseCaseSetting("smart-home", "instance-origin", "existing");
    }
  };

  overrideExistingApp = (app: DetectedExistingApp) => {
    if (isSmartHomeApp(app)) {
      this.setUseCaseSetting("smart-home", "instance-origin", "new");
    }
  };

  /**
   * Whether the selected use cases fit the chosen server, as advice (never a
   * gate): the capacity of the recommendations answer to exactly this
   * selection and server; while a changed question is being asked there is no
   * answer, never the earlier one.
   */
  readonly #capacityAnswer = $derived.by<
    { assessed: boolean; capacity?: WizardCapacity } | undefined
  >(() => {
    const request = this.#recommendationRequest;
    const state = this.recommendationState;
    // A server whose size is not known yet (to be connected, one-liner) or
    // nothing selected gets no advice: the answer would be about another question.
    if (
      !request ||
      selectedCanonicalUseCasesFromGoals(this.config.goals).length === 0
    )
      return undefined;
    // Only the answer to the question on screen now counts: while a changed
    // selection or server is being asked (or before the state caught up with
    // it) nothing is shown, never the earlier answer.
    if (state.phase === "idle" || state.key !== wizardRequestKey(request))
      return undefined;
    if (state.phase === "resolved")
      return { assessed: true, capacity: state.result.capacity };
    // A failed answer is not a fit, and is said so.
    return state.phase === "degraded" ? { assessed: true } : undefined;
  });
  readonly capacityHint = $derived.by<CapacityHint | undefined>(() => {
    const answer = this.#capacityAnswer;
    if (!answer) return undefined;
    return capacityHint(answer.capacity, {
      currentOfferingId: this.config.runtimeOfferingId,
      managed: this.config.serverProvisioning.mode === "kombify-cloud",
      assessed: answer.assessed,
      existingRamMb:
        this.current === "goals" && !this.options.homelab?.selected
          ? this.#workers
              .filter((worker) => worker.approved && (worker.ram_mb ?? 0) > 0)
              .reduce((total, worker) => total + (worker.ram_mb ?? 0), 0)
          : undefined,
    });
  });
  /** "Use this size": the larger managed size carries the selection. */
  useCapacitySize = (size: CapacitySize) => {
    if (this.interacted) this.userEdited = true;
    this.config.runtimeOfferingId = size.id;
  };
  /** "Leave out": the use case is not selected; the answer follows the selection. */
  leaveOutForCapacity = (goal: string) => {
    const selected = selectedCanonicalUseCasesFromGoals(this.config.goals).find(
      (key) => key === goal,
    );
    if (selected) this.setGoal(selected, false);
  };
  /** Re-runs the current server capacity check, bypassing any cached answer. */
  recheckServerFit = () => {
    const request = this.#recommendationRequest;
    if (request) this.#recommendations.refresh(request);
  };
  get workers(): readonly Worker[] {
    return this.#workers;
  }

  get lanReachable(): boolean {
    return this.#recommendationRequest?.smart_home_context?.lan_reachable === true;
  }

  /** Applies one actionable fit recovery without erasing the user's choices. */
  applyFitRecovery = (recovery: {
    action: string;
    provider_id?: string;
    offering_id?: string;
    server_id?: string;
    profile?: string;
    goal?: string;
  }) => {
    if (this.interacted) this.userEdited = true;
    switch (recovery.action) {
      case "use_owned_server": {
        if (!this.options.homelab || !recovery.server_id) return;
        const homelab = this.options.homelab;
        const matchedWorker = this.#workers.find(
          (worker) =>
            worker.id === recovery.server_id ||
            worker.server_id === recovery.server_id,
        );
        const targetServerId =
          homelab.servers.find((server) => server.id === recovery.server_id)
            ?.id ??
          (matchedWorker?.server_id
            ? homelab.servers.find(
                (server) => server.id === matchedWorker.server_id,
              )?.id
            : undefined);
        if (!targetServerId) return;
        if (this.config.serverProvisioning.mode === "kombify-cloud") {
          applyServerProvisioningMode(this.config, "install-command");
        }
        homelab.select(targetServerId);
        break;
      }
      case "switch_provider":
        if (isManagedProviderID(recovery.provider_id)) {
          this.config.providerId = recovery.provider_id;
          this.config.providerChosen = true;
          this.options.onmanagedproviderselect?.(recovery.provider_id);
        }
        if (
          recovery.offering_id === "monthly-runtime-standard" ||
          recovery.offering_id === "monthly-runtime-premium" ||
          recovery.offering_id === "monthly-runtime-large"
        ) {
          this.config.runtimeOfferingId = recovery.offering_id;
        }
        break;
      case "switch_offering":
        if (
          recovery.offering_id === "monthly-runtime-standard" ||
          recovery.offering_id === "monthly-runtime-premium" ||
          recovery.offering_id === "monthly-runtime-large"
        ) {
          this.config.runtimeOfferingId = recovery.offering_id;
        }
        break;
      case "switch_profile":
        if (
          recovery.goal === "photos" &&
          (recovery.profile === "immich-lite" || recovery.profile === "ente-photos")
        ) {
          this.setUseCaseSetting("photos", "backend", recovery.profile);
        } else {
          this.goalsStage = "configure";
          this.session.open("goals");
        }
        break;
      case "omit_use_case":
        if (recovery.goal) this.leaveOutForCapacity(recovery.goal);
        break;
      case "refresh_inventory":
        this.recheckServerFit();
        break;
      case "review_selection":
        this.goalsStage = "configure";
        this.session.open("goals");
        break;
    }
  };

  get recommendedStackKit(): string | undefined {
    const state = this.recommendationState;
    const result =
      state.phase === "resolved"
        ? state.result
        : state.phase === "loading" || state.phase === "degraded"
          ? state.previous
          : undefined;
    return (
      result?.recommendations.find((item) => item.recommended) ??
      result?.recommendations[0]
    )?.stackkit;
  }

  #followLayout() {
    let targetSeen = untrack(
      () =>
        `${this.options.layoutStackId ?? ""}\u0000${this.options.preferredLayoutServerId ?? ""}`,
    );
    $effect(() => {
      const target = `${this.options.layoutStackId ?? ""}\u0000${this.options.preferredLayoutServerId ?? ""}`;
      if (target === targetSeen) return;
      targetSeen = target;
      untrack(() => {
        this.cloudDataConsent = {};
        this.#carriedConsent = [];
        this.#layoutPins = {};
        this.#homePins = [];
        this.#sentHomePins = [];
      });
    });
    $effect(() => {
      const selection = this.layoutSelection;
      untrack(() => this.#layouts.update(selection));
    });
    $effect(() => {
      const replacement = this.options.layoutReplacement;
      if (!replacement) return;
      untrack(() => {
        // A replaced recommendation is decided again from off.
        this.cloudDataConsent = {};
        this.endCloudDataConfirm(false);
        this.#dropSentHomePins();
        if (this.layoutSelection)
          this.#layouts.adopt(this.layoutSelection, replacement);
      });
    });
    let refreshSeen = untrack(() => this.options.layoutRefresh);
    $effect(() => {
      const requested = this.options.layoutRefresh;
      if (requested === refreshSeen) return;
      refreshSeen = requested;
      untrack(() => {
        this.cloudDataConsent = {};
        this.endCloudDataConfirm(false);
        this.#dropSentHomePins();
        this.#layouts.retry(this.layoutSelection);
      });
    });
  }

  #followOwner() {
    $effect(() => {
      if (this.process.reusesOwner) return;
      this.owner.setSignedInAccount(this.context.auth.signedInAccount);
    });
    $effect(() => {
      if (!this.process.reusesOwner) return;
      const { owner, auth } = this.config;
      if (
        owner.bootstrapMode === "none" &&
        owner.source === "local" &&
        owner.username === "" &&
        owner.email === "" &&
        owner.displayName === "" &&
        owner.recoveryPassphraseHash === "" &&
        owner.recoveryMaterialRef === "" &&
        !auth.requirePassword &&
        !auth.requireMfa &&
        !auth.allowPasswordless
      )
        return;
      this.enforceExistingOwnerReuse();
    });
  }

  /**
   * The backend refuses a founding run without a domain unless a Cloud Kit on
   * a kombify VPS gets its managed address, a Basement Kit stays at home, or
   * kombify Cloud gives a homelab with a server at home a kombify.me address
   * (pkg/specv2 `projectFoundDomain` and `RequiresInstallZone`,
   * internal/routes/stacks/wizard_install_zone.go). Without kombify Cloud the
   * person's connected server registers one itself, so such a homelab needs its
   * server first. Since access on the go is the standard, Create asks first
   * instead of sending a run that is refused.
   */
  get remoteAccessNeedsAddress(): boolean {
    const { network } = this.config;
    if (this.process.run !== "found") return false;
    if (managedCloudAddress(this.config)) return false;
    if (usableBaseDomain(network.domainBase ?? "")) return false;
    return !(
      this.#hasServerAtHome &&
      ((network.accessMode === "home" && this.homeAccessOnlyAvailable) ||
        this.context.auth.lane === "saas" ||
        this.connectedServer !== "" ||
        (this.config.serverProvisioning.mode === "hypervisor" &&
          normalizeRunKitSlug(this.config) === "basement-kit"))
    );
  }

  /** The person's server that is connected already, or "". */
  get connectedServer(): string {
    return this.options.targetServerId || connectedServerId(this.config);
  }

  /**
   * True when Create connects the person's server itself, over SSH or with the
   * command, before the run: the server registers the home's address, and on a
   * connected server the set-up starts without asking again. kombify Cloud has
   * its own way for both.
   */
  get connectsServerFirst(): boolean {
    return (
      this.process.run === "found" &&
      this.context.auth.lane !== "saas" &&
      normalizeRunKitSlug(this.config) === "basement-kit" &&
      this.connectedServer === "" &&
      connectTarget(this.config) !== ""
    );
  }

  /**
   * A kombify.me address needs nothing but the person: kombify Cloud registers
   * it, and without kombify Cloud the home does, confirmed with one mail.
   */
  get managedAddressAvailable(): boolean {
    return (
      this.context.auth.lane === "saas" || this.#hasServerAtHome
    );
  }

  /** The kits whose home registers a kombify.me address of its own. */
  get #hasServerAtHome(): boolean {
    const kit = normalizeRunKitSlug(this.config);
    return kit === "basement-kit" || kit === "modern-homelab";
  }

  /**
   * The server whose home gets its own kombify.me address before it is created,
   * or "" when this creation needs none (kombify Cloud, an own domain, only at
   * home).
   */
  get homeAddressServer(): string {
    const { network } = this.config;
    if (
      this.process.run !== "found" ||
      this.context.auth.lane === "saas" ||
      !this.#hasServerAtHome ||
      managedCloudAddress(this.config) ||
      network.accessMode === "home" ||
      usableBaseDomain(network.domainBase ?? "")
    )
      return "";
    return this.connectedServer;
  }

  /**
   * Where the confirmation mail goes: the address the person chose on the mail
   * page, the one entered for the sign-in, or the account's own. The placeholder of a computer without an account is
   * nobody's; without an address the mail page asks for one.
   */
  get homeAddressEmail(): string {
    const chosen = this.config.network.homeAddressEmail?.trim();
    if (chosen) return chosen;
    const entered = this.config.owner.email.trim();
    if (entered) return entered;
    const account = this.context.auth.signedInAccount.email.trim();
    return account.toLowerCase().endsWith(".invalid") ? "" : account;
  }

  /**
   * The corrected address is the one the person signs in with, too. The draft
   * keeps it, so a reopened program does not ask the first one again.
   */
  useOwnerEmail = (email: string) => {
    this.userEdited = true;
    this.config.network.homeAddressEmail = email;
    this.config.owner.email = email;
  };

  /** Only a Basement Kit can stay at home without a domain of its own. */
  get homeAccessOnlyAvailable(): boolean {
    return normalizeRunKitSlug(this.config) === "basement-kit";
  }

  /**
   * Answers the address question at Create with the person's base domain.
   * A Modern founding hides the access step and cannot work at home only, so
   * there the address also selects access from outside; every other flow
   * keeps the person's access choice.
   */
  useRemoteAddress = (domain: string) => {
    const usable = usableBaseDomain(domain);
    if (!usable) return;
    this.userEdited = true;
    if (normalizeRunKitSlug(this.config) === "modern-homelab") {
      this.setAccessMode("anywhere");
    }
    this.config.network.domainBase = usable;
  };

  /** Answers the address question at Create with access only at home. */
  useHomeAccessOnly = () => {
    this.userEdited = true;
    this.setAccessMode("home");
    this.config.network.domainBase = "";
  };

  #applyLaneDefaults() {
    $effect(() => {
      if (
        this.#laneApplied ||
        !this.process.appliesLaneDefaults ||
        !this.context.auth.modeDetected
      )
        return;
      applyWizardDeploymentLane(this.config, this.context.auth.lane);
      this.#laneApplied = true;
    });
  }

  #followEverythingGoal() {
    $effect(() => {
      const goals = this.config.goals;
      if (!goals) return;
      // Catalog loading or a temporarily unavailable release must not erase
      // saved wishes. Runtime admission still validates every submitted goal.
      const available = this.#availableGoals;
      const allSelected =
        available.length > 0 && available.every((goal) => goals[goal]);
      if (goals.everything !== allSelected) goals.everything = allSelected;
    });
  }

  #loadCatalog() {
    $effect(() => {
      if (this.catalogState === "ready" && this.config.platformServices) {
        prunePlatformServices(
          this.config,
          this.platformCatalog,
          this.managedAddressAvailable,
        );
      }
    });
    $effect(() => {
      void this.#catalogAttempt;
      let cancelled = false;
      this.catalogState = "loading";
      loadCreationCatalog().then(
        (catalog) => {
          if (cancelled) return;
          this.useCaseCatalog = catalog.views;
          this.platformCatalog = catalog.platform;
          this.catalogState = "ready";
        },
        () => {
          if (!cancelled) this.catalogState = "error";
        },
      );
      return () => {
        cancelled = true;
      };
    });
  }
}

function isPrivateLanIp(raw?: string): boolean {
  let ip = (raw ?? "").trim();
  if (!ip) return false;
  if (ip.startsWith("[") && ip.endsWith("]")) ip = ip.slice(1, -1);
  const zoneIdx = ip.indexOf("%");
  if (zoneIdx !== -1) ip = ip.slice(0, zoneIdx);
  if (ip.toLowerCase().startsWith("::ffff:")) ip = ip.slice(7);
  const ipv4Parts = ip.split(".");
  if (ipv4Parts.length === 4) {
    const octets = ipv4Parts.map((part) =>
      /^\d{1,3}$/.test(part) ? Number(part) : -1,
    );
    if (octets.some((n) => n < 0 || n > 255)) return false;
    const a = octets[0] ?? -1;
    const b = octets[1] ?? -1;
    return (
      a === 10 ||
      (a === 172 && b >= 16 && b <= 31) ||
      (a === 192 && b === 168)
    );
  }
  if (!ip.includes(":")) return false;
  // IPv6 ULA fc00::/7 (first hextet 0xfc00..0xfdff)
  const firstHextet = ip.split(":")[0] ?? "";
  if (!/^[0-9a-fA-F]{1,4}$/.test(firstHextet)) return false;
  const value = Number.parseInt(firstHextet, 16);
  return (value & 0xfe00) === 0xfc00;
}

function isWorkerLanReachable(worker: Worker): boolean {
  if (
    worker.source === "managed-runtime" ||
    Boolean(worker.lease_id) ||
    Boolean(worker.kit_deployment_id)
  ) {
    return false;
  }
  const rawTags = (worker.tags ?? "").trim();
  if (rawTags) {
    if (rawTags.startsWith("{")) {
      try {
        const parsed = JSON.parse(rawTags) as Record<string, unknown>;
        const explicit = parsed?.lan_reachable;
        if (explicit === false || explicit === "false") return false;
        if (explicit === true || explicit === "true") return true;
      } catch {
        // ignore non-JSON tags
      }
    } else {
      for (const token of rawTags.split(/[\s,;]+/)) {
        const normalized = token.trim().toLowerCase();
        if (normalized === "lan_reachable=false") return false;
        if (normalized === "lan_reachable=true") return true;
      }
    }
  }
  return isPrivateLanIp(worker.ip);
}
