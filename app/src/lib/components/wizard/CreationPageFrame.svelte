<!--
  CreationPageFrame: the page frame of the creation flow.

  Five recognizable modules; each process visits only the ones it can change.
  The flow itself is in #lib/creation (core: session, processes, validation;
  frame: its state; modules: the steps). This frame adds what belongs to a page:
  the address, browser history and the prompt before leaving.

  Dispatches 'oncreate' event with StackConfig when the person creates the
  homelab on the last step.

  Answers and the step continue in every frame and on every device (draftKey):
  Homelab Runtime keeps the non-secret part of the config per owner and process until
  the creation is accepted, the person chooses to leave, or it expires.
  Passwords and passphrases are never stored. The steps open once the kept
  draft was read.

  The step is part of the address (`?step=goals`), one history entry per step:
  the browser's back and forward buttons move between steps, and every step
  already reached opens from the stepper. Moving forward past a step that is
  not complete stops on that step and shows what is missing.
-->
<script lang="ts">
  import { protectSessionDraft } from "#lib/auth/session-navigation.js";
  import { managedCreationPauses } from "#lib/creation/creation-pause.svelte.js";
  import { tick, untrack, type Snippet } from "svelte";
  import {
    beforeNavigate,
    goto,
    pushState,
    replaceState,
  } from "$app/navigation";
  import { page } from "$app/state";
  import PlatformStep from "./steps/PlatformStep.svelte";
  import Stepper from "./Stepper.svelte";
  import {
    ACTIVE_STANDARD_BUNDLE,
    EASY_STEPS,
    type ManagedProviderID,
    type StackConfig,
  } from "#lib/wizard/index.js";
  import type {
    LayoutRecommendationAcceptance,
    LayoutRecommendationView,
    LayoutRunTarget,
  } from "#lib/api/layout.js";
  import { tr } from "#lib/i18n.svelte.js";
  import CloudDataConsent from "./CloudDataConsent.svelte";
  import ErrorCallout from "#lib/components/ui/ErrorCallout.svelte";
  import {
    creationGoals,
    creationGoalContextFacts,
  } from "#lib/wizard/creationGoals.js";
  import { useViewContextOverlay } from "#lib/stores/viewContext.svelte.js";
  import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
  import { provideWizardValidation } from "#lib/wizard/validation-context.js";
  import { appCreationContext } from "#lib/creation/app-context.svelte.js";
  import { provideCreationContext } from "#lib/creation/context.js";
  import {
    creationShownSteps,
    creationStepKey,
    creationStepNumber,
    creationStepOnly,
    type CreationProcess,
    type CreationStepKey,
  } from "#lib/creation/core/index.js";
  import { CreationFrame } from "#lib/creation/frame.svelte.js";
  import ConnectServerFirst from "./ConnectServerFirst.svelte";
  import HomeAddressConfirm from "./HomeAddressConfirm.svelte";
  import RemoteAddressPrompt from "./RemoteAddressPrompt.svelte";
  import { ApiRequestError } from "#lib/api/client.js";
  import { connectTarget } from "#lib/wizard/connected-server.js";
  import { getHomeAddress } from "#lib/api/server-home-address.js";
  import { CREATION_MODULES } from "#lib/creation/modules.js";
  import LoadingNote from "#lib/components/ui/LoadingNote.svelte";
  import WizardHintZone from "./WizardHintZone.svelte";
  import CreationArchitecturePreview from "./CreationArchitecturePreview.svelte";
  import type { HomelabServerSelection } from "#lib/creation/homelab-servers.js";
  import {
    emitCreationEvent,
    guardCreationClose,
    keepCreationDraftBeforeLeaving,
    useCreationEntry,
  } from "#lib/creation/host.js";
  import { onCreationCommand } from "#lib/stores/postMessageBridge.js";

  interface Props {
    /** Which creation this is: its steps, what it inherits, the run it ends in. */
    process: CreationProcess;
    /**
     * Called when the person creates on the last step. `layoutRecommendation`
     * is the recommended distribution the person was shown, present only when
     * it is recorded, open and verified against their hardware; the run request
     * carries it, and finishing the run accepts it. `layoutTarget` is the
     * deployment that run must extend, which can be another deployment of the
     * homelab than `layoutStackId`.
     */
    oncreate?: (
      config: StackConfig,
      extras?: {
        layoutRecommendation?: LayoutRecommendationAcceptance;
        layoutTarget?: LayoutRunTarget;
      },
    ) => void;
    initialConfig?: StackConfig;
    isDeploying?: boolean;
    /** Text of the final button; the catalog's "Create homelab" when omitted. */
    submitLabel?: string;
    submittingLabel?: string;
    /**
     * Keeps the entered answers and the step under this name, per owner, for
     * every frame and device. Without it nothing is kept.
     */
    draftKey?: string;
    /**
     * Feedback about the submission (progress, errors). It renders directly
     * above the footer navigation, where the person pressed the button.
     */
    footerNotice?: Snippet;
    /**
     * The deployment the wizard adds to. With a process that has a layout flow
     * and a selected use case, the wizard asks for the recommended distribution
     * of the selection and shows it on the Goals step.
     */
    layoutStackId?: string;
    /** A replacement a superseded run handed back; shown to be confirmed again. */
    layoutReplacement?: LayoutRecommendationView;
    /** Changes when the shown recommendation must be asked for again. */
    layoutRefresh?: number;
    onmanagedproviderselect?: (provider: ManagedProviderID) => void;
    nodeOptions?: Snippet<[StackConfig]>;
    nodeAlternative?: Snippet;
    /** The person's existing servers, offered on the Server step. */
    homelab?: HomelabServerSelection;
    /** The connected server a new homelab is set up on, when it is known. */
    targetServerId?: string;
    /** The server chosen inside an existing deployment to pin added use cases to. */
    preferredLayoutServerId?: string;
    /** Canonical goals already running on that deployment (excluded from default pins). */
    preferredLayoutExcludedGoals?: readonly string[];
  }

  let {
    process: requestedProcess,
    oncreate,
    initialConfig,
    isDeploying = false,
    submitLabel,
    submittingLabel,
    draftKey,
    footerNotice,
    layoutStackId,
    layoutReplacement,
    layoutRefresh = 0,
    onmanagedproviderselect,
    nodeOptions,
    nodeAlternative,
    homelab,
    targetServerId,
    preferredLayoutServerId,
    preferredLayoutExcludedGoals,
  }: Props = $props();

  // Inside the embedded module the host owns the page around this frame: its
  // dialog has no place in the browser's history, and one step can stand alone.
  const entry = useCreationEntry();
  // Hosted, the frame fits the host's screen: one continue control at the
  // top, and the step below it takes the remaining height.
  const hosted = entry !== null;
  const singleStep = $derived(
    entry?.frame === "step" && entry.step && !requestedProcess.inactive[entry.step]
      ? entry.step
      : undefined,
  );
  const frameProcess = $derived(
    singleStep
      ? creationStepOnly(requestedProcess, singleStep, "wizard.step.inherited")
      : requestedProcess,
  );

  const creation = appCreationContext(
    () => layoutStackId,
    // A blank wizard's suggested Files card is not a household choice.
    () => initialConfig || frame.draftRestored || frame.userEdited
      ? frame.config.goals
      : undefined,
  );
  provideCreationContext(creation);
  const frame = new CreationFrame(creation, {
    get process() {
      return frameProcess;
    },
    get initialConfig() {
      return initialConfig;
    },
    get isDeploying() {
      return isDeploying;
    },
    get draftKey() {
      return draftKey;
    },
    get layoutStackId() {
      return layoutStackId;
    },
    get layoutReplacement() {
      return layoutReplacement;
    },
    get layoutRefresh() {
      return layoutRefresh;
    },
    onRecommendationOpen: openServerStep,
    get onmanagedproviderselect() {
      return onmanagedproviderselect;
    },
    get nodeOptions() {
      return nodeOptions;
    },
    get nodeAlternative() {
      return nodeAlternative;
    },
    get homelab() {
      return homelab;
    },
    get targetServerId() {
      return targetServerId;
    },
    get preferredLayoutServerId() {
      return preferredLayoutServerId;
    },
    get preferredLayoutExcludedGoals() {
      return preferredLayoutExcludedGoals;
    },
  });
  const session = frame.session;
  // The frame leaves out what the first founding run already knows.
  const process = $derived(frame.process);
  const standardBundle = ACTIVE_STANDARD_BUNDLE;
  // The steps in the process's order, numbered by their place in it. A
  // process for one use case calls its Goals step by that use case.
  const shownSteps = $derived(creationShownSteps(process));
  const surfaceSteps = $derived(
    shownSteps.map((key, index) => {
      const step = EASY_STEPS.find((candidate) => candidate.key === key);
      const focusLabel = key === "goals" && Boolean(process.focusGoal);
      return {
        id: index + 1,
        key,
        get label() {
          if (key === "access" && hasPlatform && platformOpen) return tr("wizard.platform.title");
          return focusLabel ? tr("wizard.step.useCase") : (step?.label ?? key);
        },
        labelKey: focusLabel ? "wizard.step.useCase" : step?.labelKey,
      };
    }),
  );
  const stepNumber = (key: CreationStepKey) =>
    creationStepNumber(key, shownSteps);

  $effect(() => protectSessionDraft(() => frame.hasUnsavedAnswers));

  // The app's own dialog replaces window.confirm. It answers later than the
  // navigation asks, so the navigation is cancelled first and repeated once
  // the person agreed to leave.
  let leaveConfirmed = false;
  beforeNavigate((navigation) => {
    if (!frame.hasUnsavedAnswers || navigation.willUnload || leaveConfirmed)
      return;
    const target = navigation.to;
    if (!target) return;
    // Back and forward between steps and targets stay on this page: the
    // history entries differ only in `?step=` and `?target=`. A link to this
    // page still asks, since it starts the flow over.
    if (
      navigation.type === "popstate" &&
      target.url.pathname === page.url.pathname
    )
      return;
    navigation.cancel();
    void confirmInApp({
      title: tr("wizard.leave.title"),
      message: tr("wizard.leave.confirm"),
      confirmText: tr("wizard.leave.confirmAction"),
      cancelText: tr("wizard.leave.stay"),
      tone: "warning",
    }).then(async (leave) => {
      if (!leave) return;
      leaveConfirmed = true;
      frame.forgetDraft();
      try {
        await goto(target.url);
      } finally {
        leaveConfirmed = false;
      }
    });
  });

  $effect(() => {
    if (!frame.hasUnsavedAnswers) return;
    const guard = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", guard);
    return () => window.removeEventListener("beforeunload", guard);
  });

  // The banner lists everything once the person tried to continue.
  provideWizardValidation({
    get attempted() {
      return frame.attempted;
    },
    get issues() {
      return frame.stepIssues;
    },
  });

  useViewContextOverlay(() => ({
    state: `wizard_${frame.current}`,
    facts: {
      wizardStep: frame.current,
      catalogState: frame.catalogState,
      ...creationGoalContextFacts(
        creationGoals(
          [...frame.primaryGoalQuestions, ...frame.advancedGoalQuestions],
          frame.catalogState === "ready" ? frame.useCaseCatalog : new Map(),
        ),
        frame.config,
      ),
    },
  }));

  const disabledStepReasons = $derived(
    Object.fromEntries(
      Object.entries(process.inactive)
        .filter(([key]) => shownSteps.includes(key as CreationStepKey))
        .map(([key, reason]) => [
          stepNumber(key as CreationStepKey),
          tr(reason),
        ]),
    ),
  );
  const reachableSteps = $derived(frame.reachableSteps.map(stepNumber));
  const stepSummaries = $derived(
    Object.fromEntries(
      frame.reachableSteps.map((key) => [
        stepNumber(key),
        CREATION_MODULES[key].summary(frame.config, frame),
      ]),
    ),
  );
  const currentModule = $derived(CREATION_MODULES[frame.current]);

  // A blocked attempt moves to the list of what is missing, so a press on a
  // button at the foot of a long step never seems to do nothing.
  let validationSummary = $state<HTMLDivElement>();
  let stepContent = $state<HTMLDivElement>();
  async function revealIssues() {
    await tick();
    validationSummary?.focus({ preventScroll: true });
    validationSummary?.scrollIntoView({
      block: "center",
      behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches
        ? "instant"
        : "smooth",
    });
  }

  // Navigation records attempted progress so guidance appears at the right time.
  async function revealStep() {
    await tick();
    stepContent?.focus({ preventScroll: true });
    stepContent?.scrollIntoView({
      block: "start",
      behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches
        ? "instant"
        : "smooth",
    });
  }

  // The step in the address: shallow history entries keep the page mounted,
  // so moving between steps is no navigation and never asks to leave.
  const currentUrl = $derived(page.shallow?.url ?? page.url);
  function writeStep(key: CreationStepKey, replace: boolean) {
    const url = new URL(currentUrl.href);
    url.searchParams.set("step", key);
    if (url.href === currentUrl.href) return;
    const write = replace || entry ? replaceState : pushState;
    write(`${url.pathname}${url.search}${url.hash}`, page.state);
  }

  const currentSummary = $derived(
    CREATION_MODULES[frame.current].summary(frame.config, frame),
  );
  $effect(() => {
    if (entry)
      emitCreationEvent({
        event: "step-changed",
        step: frame.current,
        summary:
          frame.current === "login" || frame.current === "server"
            ? ""
            : currentSummary,
      });
  });
  $effect(() => {
    if (!entry) return;
    const stopCommands = onCreationCommand((command) => {
      if (command.command === "go-to-step")
        void goTo(stepNumber(command.step));
    });
    const stopGuard = guardCreationClose(async () => {
      if (!frame.hasUnsavedAnswers) return true;
      const leave = await confirmInApp({
        title: tr("wizard.leave.title"),
        message: tr("wizard.leave.confirm"),
        confirmText: tr("wizard.leave.confirmAction"),
        cancelText: tr("wizard.leave.stay"),
        tone: "warning",
      });
      if (leave) frame.forgetDraft();
      return leave;
    });
    const stopKeep = keepCreationDraftBeforeLeaving(() => frame.flushDraft());
    return () => {
      stopCommands();
      stopGuard();
      stopKeep();
    };
  });

  // Back and forward in the browser, a reload or a link that names a step:
  // a step already reached opens; anything else keeps the current step.
  let urlStepSynced = false;
  $effect(() => {
    const key = currentUrl.searchParams.get("step");
    // A kept draft decides which steps are reached; the address waits for it.
    if (frame.draftLoading) return;
    untrack(() => {
      const requested = creationStepKey(key);
      const reachable =
        requested !== undefined &&
        (requested === frame.current ||
          frame.reachableSteps.includes(requested));
      if (!urlStepSynced) {
        urlStepSynced = true;
        if (reachable) session.open(requested);
        writeStep(frame.current, true);
        return;
      }
      if (requested === frame.current) return;
      if (!reachable) {
        writeStep(frame.current, true);
        return;
      }
      // Forward through history checks the steps on the way like a click.
      const move = session.goTo(requested);
      if (move.kind === "blocked") {
        writeStep(move.step, true);
        frame.attempted = true;
        void revealIssues();
        return;
      }
      frame.attempted = false;
      void revealStep();
    });
  });

  // Like Goals / Configure, this is a separate page within the persisted
  // step. Keep inherited deployments and releases without the contract out.
  let platformOpen = $state(false);
  const hasPlatform = $derived(
    frame.current === "access" && process.asksPlatformServices &&
    !process.focusGoal && frame.platformCatalog.length > 0,
  );
  $effect(() => { if (!hasPlatform) platformOpen = false; });

  async function goNext() {
    if (hasPlatform && !platformOpen && frame.canGoNext) {
      platformOpen = true;
      await revealStep();
      return;
    }
    // Step 1 first leaves its choice for the configuration of the chosen
    // use cases; an empty choice falls through to the usual validation.
    if (frame.goalsPicking) {
      frame.goalsStage = "configure";
      frame.attempted = false;
      await revealStep();
      return;
    }
    frame.attempted = true;
    const move = session.next();
    if (move.kind === "moved") {
      writeStep(move.step, false);
      // The next step starts calm; its hints appear after its own attempt.
      frame.attempted = false;
      frame.draftRestored = false;
      await revealStep();
    } else if (move.kind === "blocked" && frame.stepIssues.length > 0) {
      await revealIssues();
    }
  }

  async function goPrev() {
    if (hasPlatform && platformOpen) {
      platformOpen = false;
      await revealStep();
      return;
    }
    if (frame.goalsConfiguring) {
      frame.goalsStage = "pick";
      await revealStep();
      return;
    }
    const move = session.prev();
    if (move.kind !== "moved") return;
    if (move.step === "access" && process.asksPlatformServices) platformOpen = true;
    writeStep(move.step, false);
    frame.attempted = false;
    await revealStep();
  }

  // A click on a reached step. Forward, every step on the way must still be
  // complete; the first one that is not opens with what is missing.
  async function goTo(target: number) {
    const key = creationStepKey(target, shownSteps);
    if (!key) return;
    const before = frame.current;
    const move = session.goTo(key);
    if (move.kind === "stay") return;
    if (move.step !== before) writeStep(move.step, false);
    if (move.kind === "blocked") {
      frame.attempted = true;
      await revealIssues();
      return;
    }
    frame.attempted = false;
    await revealStep();
  }

  function openServerStep() {
    session.open("server");
    writeStep("server", false);
    frame.attempted = false;
  }

  async function openAccessStep() {
    session.open("access");
    writeStep("access", false);
    frame.attempted = false;
    await revealStep();
  }

  // The questions at Create, shown until they are answered. They belong to the
  // step with Create on it: an answer given on another step creates nothing.
  const atCreate = $derived(frame.current === frame.lastStep);
  let addressAsked = $state(false);
  let ownDomainAsked = $state(false);
  let addressPrompt = $state<HTMLDivElement>();
  const showsAddressPrompt = $derived(
    atCreate &&
      (ownDomainAsked || (addressAsked && frame.remoteAccessNeedsAddress)),
  );
  // A server that is not connected yet is connected first, right here.
  let connectAsked = $state(false);
  const showsConnect = $derived(
    atCreate && connectAsked && !ownDomainAsked && frame.connectsServerFirst,
  );
  // A homelab without kombify Cloud gets its own kombify.me address before it
  // is created: Create opens the question, the click in the mail answers it.
  let homeAddressAsked = $state(false);
  let homeAddressConfirmedFor = $state("");
  const showsHomeAddress = $derived(
    atCreate &&
      homeAddressAsked &&
      frame.homeAddressServer !== "" &&
      homeAddressConfirmedFor !== frame.homeAddressServer,
  );
  // An open request goes on where it was left, also after the program was
  // closed: the server knows it, the wizard asks it once on its last step.
  let homeAddressLookedFor = "";
  $effect(() => {
    const server = frame.homeAddressServer;
    if (
      !server ||
      frame.current !== frame.lastStep ||
      homeAddressAsked ||
      isDeploying ||
      homeAddressLookedFor === server
    )
      return;
    homeAddressLookedFor = server;
    void getHomeAddress(server)
      .then((answer) => {
        if (answer.state === "waiting" && frame.homeAddressServer === server)
          homeAddressAsked = true;
      })
      .catch((error: unknown) => {
        // The server of an old draft is gone: Create connects it again.
        if (error instanceof ApiRequestError && error.status === 404)
          delete frame.config.serverProvisioning.connectedServer;
      });
  });
  /** The field for an own domain: in the access step, or right here without one. */
  function askOwnDomain() {
    connectAsked = false;
    homeAddressAsked = false;
    if (frame.process.inactive.access) {
      ownDomainAsked = true;
      void revealAddressPrompt();
    } else void openAccessStep();
  }
  function useOnlyAtHome() {
    frame.useHomeAccessOnly();
    connectAsked = false;
    homeAddressAsked = false;
    void handleCreate();
  }
  async function revealAddressPrompt() {
    await tick();
    addressPrompt?.focus({ preventScroll: true });
    addressPrompt?.scrollIntoView({
      block: "center",
      behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches
        ? "instant"
        : "smooth",
    });
  }

  let confirmingCreate = false;

  // Handle create. `afterHomeAsk` is the confirm that follows the Home
  // re-ask of apps whose data stays home: it never asks again.
  async function handleCreate(afterHomeAsk = false) {
    if (confirmAfterLayout || confirmingCreate) return;
    confirmingCreate = true;
    cloudDataNotice = null;
    let sent = false;
    try {
      sent = await confirmCreate(afterHomeAsk);
    } finally {
      confirmingCreate = false;
      if (!confirmAfterLayout) frame.endCloudDataConfirm(sent);
    }
  }

  /** True when the run was handed on. */
  async function confirmCreate(afterHomeAsk: boolean): Promise<boolean> {
    frame.attempted = true;
    frame.enforceExistingOwnerReuse();
    // A step changed after it was passed opens again with what is missing.
    const incomplete = session.firstIncompleteBefore(frame.current);
    if (incomplete !== undefined) {
      session.open(incomplete);
      writeStep(incomplete, false);
      await revealIssues();
      return false;
    }
    if (!frame.canDeploy) {
      if (frame.stepIssues.length > 0) {
        await revealIssues();
      } else if (frame.creationHeldByProvider && !frame.process.inactive.server) {
        session.open("server");
        writeStep("server", false);
      }
      return false;
    }
    if (frame.connectsServerFirst) {
      connectAsked = true;
      await revealAddressPrompt();
      return false;
    }
    // Access from home and on the go needs an address on any server but a
    // kombify VPS: ask here, before the run is refused for it.
    if (frame.remoteAccessNeedsAddress) {
      addressAsked = true;
      await revealAddressPrompt();
      return false;
    }
    if (
      frame.homeAddressServer &&
      homeAddressConfirmedFor !== frame.homeAddressServer
    ) {
      homeAddressAsked = true;
      await revealAddressPrompt();
      return false;
    }

    const recoveryReady = await frame.owner.syncRecoveryHash();
    if (!recoveryReady || !frame.owner.adminIsValid()) {
      await revealIssues();
      return false;
    }

    // A chosen server pin must settle and be accepted before anything is sent:
    // never fall through to an unpinned run when a pinned preview is pending,
    // refused, or infeasible.
    const requiresPinnedLayout = Boolean(
      frame.layoutSelection?.pins &&
        Object.keys(frame.layoutSelection.pins).length > 0,
    );
    if (requiresPinnedLayout && !frame.layoutSettled) {
      confirmAfterLayout = "pinned";
      return false;
    }
    // An app whose data the person keeps home goes to the Home server: ask
    // again with that choice and confirm once the new recommendation is
    // verified. Without one, nothing is sent.
    if ((afterHomeAsk || requiresPinnedLayout) && !frame.layoutAcceptance) {
      cloudDataNotice = frame.layoutFailed ? "unavailable" : "home-unfit";
      return false;
    }
    switch (frame.askCloudDataHome(afterHomeAsk)) {
      case "pin":
        confirmAfterLayout = "home-ask";
        return false;
      case "no-home":
        cloudDataNotice = "home-unfit";
        return false;
    }
    if (frame.context.auth.isAuthenticated) {
      const scopeTag = (s: typeof frame.creationScope) =>
        s ? `${s.providerId}\u0000${s.region}\u0000${s.offeringId}` : "";
      let verifiedScope = false;
      for (let attempt = 0; attempt < 3; attempt++) {
        const currentScope = frame.creationScope;
        if (!currentScope) {
          verifiedScope = true;
          break;
        }
        await managedCreationPauses.refresh(currentScope);
        if (!frame.canDeploy) {
          if (frame.creationHeldByProvider && !frame.process.inactive.server) {
            session.open("server");
            writeStep("server", false);
          } else if (frame.stepIssues.length > 0) {
            await revealIssues();
          }
          return false;
        }
        if (scopeTag(frame.creationScope) === scopeTag(currentScope)) {
          verifiedScope = true;
          break;
        }
      }
      if (!verifiedScope || !frame.canDeploy) return false;
    }
    oncreate?.(frame.finalizedConfig(), {
      layoutRecommendation: frame.layoutAcceptance,
      layoutTarget: frame.layoutTarget,
    });
    return true;
  }

  let confirmAfterLayout = $state<"pinned" | "home-ask" | null>(null);
  let cloudDataNotice = $state<"home-unfit" | "unavailable" | null>(null);
  $effect(() => {
    void layoutStackId;
    void preferredLayoutServerId;
    confirmAfterLayout = null;
    cloudDataNotice = null;
  });
  $effect(() => {
    if (!confirmAfterLayout || !frame.layoutSettled) return;
    const pending = confirmAfterLayout;
    confirmAfterLayout = null;
    untrack(() => void handleCreate(pending === "home-ask"));
  });

  /*
   * The Goals step emits raw disclosure observations (§3 rule 5), and nothing
   * here consumes them yet — deliberately. Wiring an observation sink is
   * kombify-Techstack-joei, not a counter invented here that nothing reads.
   */
</script>

<div
  class={hosted
    ? "flex min-h-0 w-full min-w-0 flex-1 flex-col"
    : "w-full min-w-0"}
  data-testid="easy-wizard"
  data-creation-hosted={hosted ? "true" : undefined}
  data-layout-accepted={frame.layoutAcceptance ? "true" : undefined}
  onpointerdowncapture={() => (frame.interacted = true)}
  onkeydowncapture={() => (frame.interacted = true)}
  onclickcapture={() => (frame.interacted = true)}
  oninput={() => (frame.userEdited = true)}
  onchange={() => (frame.userEdited = true)}
  data-standard-bundle-id={standardBundle.id}
  data-standard-bundle-version={standardBundle.version}
>
  {#if frame.draftLoading}
    <LoadingNote label={tr("common.loading")} />
  {:else}
  {#if frame.draftRestored}
    <p
      class="mb-6 flex items-start justify-between gap-3 rounded-lg border border-info/30 bg-info/10 px-4 py-3 text-sm text-foreground"
      role="status"
      data-testid="wizard-draft-restored"
    >
      <span>{tr("wizard.draft.restored")}</span>
      <button
        type="button"
        class="shrink-0 text-sm underline underline-offset-2"
        onclick={() => (frame.draftRestored = false)}
      >
        {tr("ui.common.dismiss")}
      </button>
    </p>
  {/if}

  <!-- What is missing on this step, once the person tried to continue. -->
  {#if frame.stepIssues.length > 0 && frame.attempted}
    <div
      bind:this={validationSummary}
      id="wizard-validation-summary"
      tabindex="-1"
      role="alert"
      class="mb-6 scroll-mt-6 rounded-lg border border-warning/30 bg-warning/10 p-4 outline-none focus-visible:ring-2 focus-visible:ring-ring"
      data-testid="wizard-validation-summary"
    >
      <div class="flex items-start gap-3">
        <svg
          class="mt-0.5 h-5 w-5 shrink-0 text-warning"
          fill="none"
          stroke="currentColor"
          viewBox="0 0 24 24"
          aria-hidden="true"
        >
          <path
            stroke-linecap="round"
            stroke-linejoin="round"
            stroke-width="2"
            d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-3L13.732 4c-.77-1.333-2.694-1.333-3.464 0L3.34 16c-.77 1.333.192 3 1.732 3z"
          />
        </svg>
        <div>
          <p class="font-medium text-foreground">
            {tr("wizard.validation.completeFields")}
          </p>
          <ul class="mt-1 space-y-1 text-sm text-muted-foreground">
            {#each frame.stepIssues as issue, index (index)}
              <li>• {issue.message}</li>
            {/each}
          </ul>
        </div>
      </div>
    </div>
  {/if}

  {#if !singleStep}
  <Stepper
    steps={surfaceSteps}
    {disabledStepReasons}
    currentStep={frame.stepNumber}
    canGoNext={!nodeAlternative && frame.canGoNext}
    canDeploy={!nodeAlternative && frame.canDeploy}
    showDeploy={!nodeAlternative}
    {isDeploying}
    deployLabel={submitLabel}
    deployingLabel={submittingLabel}
    blockedReason={nodeAlternative ? "" : frame.blockedReason}
    innerBack={frame.goalsConfiguring}
    innerForward={frame.goalsPicking || Boolean(hasPlatform && !platformOpen)}
    onprev={goPrev}
    onnext={goNext}
    ondeploy={() => handleCreate()}
    {reachableSteps}
    {stepSummaries}
    onselect={goTo}
    dense={hosted}
  />
  {/if}

  <div
    bind:this={stepContent}
    tabindex="-1"
    class="mx-auto w-full min-w-0 scroll-mt-6 outline-none {hosted
      ? 'min-h-0 flex-1 overflow-y-auto overscroll-contain'
      : ''} {frame.current === 'goals' || frame.current === 'server'
      ? ''
      : 'max-w-4xl'}"
  >
    {#if !process.inactive[frame.current]}
      {#if hasPlatform && platformOpen}
        <PlatformStep
          bind:config={frame.config}
          services={frame.platformCatalog}
          managedAddress={frame.managedAddressAvailable}
        />
      {:else}
        <currentModule.Component {...currentModule.props(frame)} />
      {/if}
    {/if}

    {#if frame.current === frame.lastStep}
      <div class="mt-6">
        {#if frame.cloudDataPlacements.length > 0}
          <div class="mb-6">
            <CloudDataConsent
              placements={frame.cloudDataPlacements}
              consent={frame.cloudDataKeep}
              onchange={frame.setCloudDataConsent}
            />
          </div>
        {/if}
        {#if cloudDataNotice}
          <div class="mb-6">
            <ErrorCallout
              tone={cloudDataNotice === "unavailable" ? "info" : "warning"}
              title={cloudDataNotice === "unavailable"
                ? tr("layout.addUseCases.unavailable.title")
                : tr("placement.cloudData.homeUnfit.title")}
              message={cloudDataNotice === "unavailable"
                ? tr("layout.addUseCases.unavailable.body")
                : tr("placement.cloudData.homeUnfit.body")}
              testId="cloud-data-notice"
            />
          </div>
        {/if}
        <WizardHintZone
          state={frame.recommendationState}
          onopen={() => openServerStep()}
        />
        <CreationArchitecturePreview
          config={frame.config}
          recommendedStackKit={frame.recommendedStackKit}
          homelab={frame.options.homelab}
        />
      </div>
    {/if}
  </div>
  {#if showsConnect}
    <div
      bind:this={addressPrompt}
      tabindex="-1"
      class="mx-auto w-full min-w-0 max-w-4xl scroll-mt-6 outline-none {hosted
        ? 'mt-3 shrink-0'
        : 'mt-8'}"
    >
      {#key connectTarget(frame.config)}
        <ConnectServerFirst
          config={frame.config}
          getsAddress={frame.remoteAccessNeedsAddress}
          disabled={isDeploying}
          onConnected={(target, serverId) => {
            frame.config.serverProvisioning.connectedServer = { target, serverId };
            // The person may have gone back to a step meanwhile.
            if (!connectAsked || !atCreate) return;
            connectAsked = false;
            void handleCreate();
          }}
          onServerStep={() => {
            connectAsked = false;
            openServerStep();
          }}
          onHomeOnly={useOnlyAtHome}
          onOwnDomain={askOwnDomain}
        />
      {/key}
    </div>
  {/if}
  {#if showsHomeAddress}
    <div
      bind:this={addressPrompt}
      tabindex="-1"
      class="mx-auto w-full min-w-0 scroll-mt-6 outline-none {hosted
        ? 'mt-3 shrink-0'
        : 'mt-8'} {frame.current === 'goals' || frame.current === 'server'
        ? ''
        : 'max-w-4xl'}"
    >
      {#key frame.homeAddressServer}
        <HomeAddressConfirm
          serverId={frame.homeAddressServer}
          homelabName={frame.config.name}
          email={frame.homeAddressEmail}
          disabled={isDeploying}
          onConfirmed={(email) => {
            frame.config.network.homeAddressEmail = email;
            homeAddressConfirmedFor = frame.homeAddressServer;
            homeAddressAsked = false;
            void handleCreate();
          }}
          onEmail={frame.useOwnerEmail}
          onHomeOnly={frame.homeAccessOnlyAvailable
            ? useOnlyAtHome
            : undefined}
          onOwnDomain={askOwnDomain}
        />
      {/key}
    </div>
  {/if}
  {#if showsAddressPrompt}
    <div
      bind:this={addressPrompt}
      tabindex="-1"
      class="mx-auto w-full min-w-0 scroll-mt-6 outline-none {hosted
        ? 'mt-3 shrink-0'
        : 'mt-8'} {frame.current === 'goals' || frame.current === 'server'
        ? ''
        : 'max-w-4xl'}"
    >
      <RemoteAddressPrompt
        domain={frame.config.network.domainBase ?? ""}
        disabled={isDeploying}
        homeOnly={frame.homeAccessOnlyAvailable}
        chosen={ownDomainAsked}
        onDomain={(domain) => {
          frame.useRemoteAddress(domain);
          addressAsked = false;
          ownDomainAsked = false;
          void handleCreate();
        }}
        onHomeOnly={() => {
          frame.useHomeAccessOnly();
          addressAsked = false;
          ownDomainAsked = false;
          void handleCreate();
        }}
      />
    </div>
  {/if}
  {#if footerNotice}
    <!-- Takes no room while the notice has nothing to show; as wide as the
         step above it. -->
    <div
      class="mx-auto hidden w-full min-w-0 space-y-4 has-[*]:block {hosted
        ? 'mt-3 max-h-[40%] shrink-0 overflow-y-auto'
        : 'mt-8'} {frame.current ===
        'goals' || frame.current === 'server'
        ? ''
        : 'max-w-4xl'}"
    >
      {@render footerNotice()}
    </div>
  {/if}
  <!-- Hosted, the bar at the top is the one continue control; a step shown
       alone has no bar there and keeps this one. -->
  {#if !hosted || singleStep}
  <Stepper
    navigationOnly
    steps={surfaceSteps}
    {disabledStepReasons}
    currentStep={frame.stepNumber}
    canGoNext={!nodeAlternative && frame.canGoNext}
    canDeploy={!nodeAlternative && frame.canDeploy}
    showDeploy={!nodeAlternative}
    {isDeploying}
    deployLabel={submitLabel}
    deployingLabel={submittingLabel}
    blockedReason={nodeAlternative ? "" : frame.blockedReason}
    innerBack={frame.goalsConfiguring}
    innerForward={frame.goalsPicking || Boolean(hasPlatform && !platformOpen)}
    onprev={goPrev}
    onnext={goNext}
    ondeploy={() => handleCreate()}
  />
  {/if}
  {/if}
</div>
