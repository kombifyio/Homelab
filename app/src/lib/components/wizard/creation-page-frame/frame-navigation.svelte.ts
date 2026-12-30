import { untrack } from "svelte";
import { returnsToPage } from "#lib/adoption/existing-home-assistant.js";
import { protectSessionDraft } from "#lib/auth/session-navigation.js";
import {
  creationShownSteps,
  creationStepKey,
  creationStepNumber,
  type CreationStepKey,
} from "#lib/creation/core/index.js";
import { isSetupConflict } from "#lib/creation/core/validation.js";
import type { CreationFrame } from "#lib/creation/frame.svelte.js";
import {
  emitCreationEvent,
  guardCreationClose,
  keepCreationDraftBeforeLeaving,
} from "#lib/creation/host.js";
import { CREATION_MODULES } from "#lib/creation/modules.js";
import {
  buildDisabledStepReasons,
  buildStepSummaries,
  buildSurfaceSteps,
  confirmLeaveCreation,
  scrollElementIntoView,
  stepChangedSummary,
} from "./frame-helpers.js";

export interface ReadonlyFrameUrl {
  readonly pathname: string;
  readonly href: string;
  readonly searchParams: { get(name: string): string | null };
}

export interface FrameNavigationAttempt {
  readonly willUnload: boolean;
  readonly type: string;
  readonly to: { readonly url: URL } | null;
  cancel(): void;
}

export interface FrameNavigationOptions {
  frame: CreationFrame;
  hosted: boolean;
  getCurrentUrl: () => ReadonlyFrameUrl;
  getPagePathname: () => string;
  writeHistoryStep: (targetUrl: string, replace: boolean) => void;
  navigateTo: (url: URL) => Promise<void>;
  subscribeGoToStepCommand: (
    handler: (step: CreationStepKey) => void,
  ) => () => void;
  firstInvalidControl: (
    getScope: () => HTMLElement | undefined,
  ) => Promise<HTMLElement | undefined>;
  getStepContentElement: () => HTMLDivElement | undefined;
}

export function createFrameNavigation(options: FrameNavigationOptions) {
  const { frame, hosted } = options;
  const session = frame.session;

  // The frame leaves out what the first founding run already knows.
  const process = $derived(frame.process);
  // The steps in the process's order, numbered by their place in it. A
  // process for one use case calls its Goals step by that use case.
  const shownSteps = $derived(creationShownSteps(process));

  // Like Goals / Configure, this is a separate page within the persisted
  // step. Keep inherited deployments and releases without the contract out.
  let platformOpen = $state(false);
  const hasPlatform = $derived(
    Boolean(
      frame.current === "access" &&
        process.asksPlatformServices &&
        !process.focusGoal &&
        frame.platformCatalog.length > 0,
    ),
  );
  $effect(() => {
    if (!hasPlatform) platformOpen = false;
  });

  const stepNumber = (key: CreationStepKey) =>
    creationStepNumber(key, shownSteps);

  const surfaceSteps = $derived(
    buildSurfaceSteps(shownSteps, process),
  );
  const disabledStepReasons = $derived(
    buildDisabledStepReasons(process, shownSteps, stepNumber),
  );
  const reachableSteps = $derived(frame.reachableSteps.map(stepNumber));
  const stepSummaries = $derived.by(() => {
    const reached = [...frame.reachableSteps, frame.current].filter(
      (key) => key !== "server" || frame.serverSelectionReady,
    );
    return buildStepSummaries(frame.config, reached, stepNumber, frame);
  });
  const currentModule = $derived(CREATION_MODULES[frame.current]);
  const currentSummary = $derived(
    CREATION_MODULES[frame.current].summary(frame.config, frame),
  );

  // A concurrent edit can invalidate a choice at submit time. Wait for
  // its saved counterpart, then reveal the card just like a blocked Next.
  $effect(() => {
    if (!frame.reviewSavedSetup || frame.current !== "goals" ||
        frame.catalogState === "loading") return;
    frame.reviewSavedSetup = false;
    writeStep("goals", true);
    frame.attempted = true;
    untrack(() => void revealIssues());
  });

  // The first unresolved question may be on a different page of this step.
  async function revealIssues() {
    if (frame.current === "access") platformOpen = false;
    if (
      frame.goalsConfiguring &&
      frame.stepIssues.some((issue) => issue.field === "goals")
    ) frame.goalsStage = "pick";
    if (
      frame.goalsPicking &&
      frame.stepIssues.some(({ field }) => isSetupConflict(field))
    ) frame.goalsStage = "configure";
    const target = await options.firstInvalidControl(options.getStepContentElement);
    if (target) {
      await scrollElementIntoView(() => target, "center");
    } else if (frame.current === "server" && frame.creationHeldByProvider) {
      // The selected place may have closed after the Server step was passed.
      // Focus the existing notice or choice within this Wizard.
      await scrollElementIntoView(() => {
        const scope = options.getStepContentElement();
        return (
          scope?.querySelector<HTMLElement>("[data-provider-hold]") ??
          scope?.querySelector<HTMLElement>("#managed-runtime-availability") ??
          scope?.querySelector<HTMLElement>('input[name="managed-location"]:checked') ??
          scope
        );
      }, "center");
    } else if (frame.attempted && frame.stepIssues.length > 0) {
      await revealStep();
    }
  }

  // Navigation records attempted progress so guidance appears at the right time.
  function revealStep() {
    return scrollElementIntoView(options.getStepContentElement, "start");
  }

  // The step in the address: shallow history entries keep the page mounted,
  // so moving between steps is no navigation and never asks to leave.
  function writeStep(key: CreationStepKey, replace: boolean) {
    const currentUrl = options.getCurrentUrl();
    const url = new URL(currentUrl.href);
    url.searchParams.set("step", key);
    if (url.href === currentUrl.href) return;
    options.writeHistoryStep(
      `${url.pathname}${url.search}${url.hash}`,
      replace,
    );
  }

  $effect(() => protectSessionDraft(() => frame.hasUnsavedAnswers));

  $effect(() => {
    if (!frame.hasUnsavedAnswers) return;
    const guard = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = "";
    };
    window.addEventListener("beforeunload", guard);
    return () => window.removeEventListener("beforeunload", guard);
  });

  $effect(() => {
    if (hosted) {
      emitCreationEvent({
        event: "step-changed",
        step: frame.current,
        summary: stepChangedSummary(frame.current, currentSummary),
      });
    }
  });

  $effect(() => {
    if (!hosted) return;
    const stopCommands = options.subscribeGoToStepCommand((step) => {
      void goTo(stepNumber(step));
    });
    const stopGuard = guardCreationClose(async () => {
      if (!frame.hasUnsavedAnswers) return true;
      const leave = await confirmLeaveCreation();
      if (leave) frame.forgetDraft();
      return leave;
    });
    const stopKeep = keepCreationDraftBeforeLeaving(async () => {
      await frame.flushDraft();
    });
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
    const key = options.getCurrentUrl().searchParams.get("step");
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

  // The app's own dialog replaces window.confirm. It answers later than the
  // navigation asks, so the navigation is cancelled first and repeated once
  // the person agreed to leave.
  let leaveConfirmed = false;
  function handleBeforeNavigate(navigation: FrameNavigationAttempt) {
    if (!frame.hasUnsavedAnswers || navigation.willUnload || leaveConfirmed)
      return;
    const target = navigation.to;
    if (!target) return;
    // Back and forward between steps and targets stay on this page: the
    // history entries differ only in `?step=` and `?target=`. A link to this
    // page still asks, since it starts the flow over.
    if (
      navigation.type === "popstate" &&
      target.url.pathname === options.getPagePathname()
    )
      return;
    navigation.cancel();
    // Looking at an existing Home Assistant comes back to this creation: the
    // kept answers stay. Without a kept draft it asks like any other link.
    const comesBack = returnsToPage(target.url, options.getCurrentUrl());
    void (async () => {
      const kept = comesBack && (await frame.flushDraft());
      if (!kept && !(await confirmLeaveCreation())) return;
      leaveConfirmed = true;
      if (!kept) frame.forgetDraft();
      try {
        await options.navigateTo(target.url);
      } finally {
        leaveConfirmed = false;
      }
    })();
  }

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
    if (move.step === "access" && process.asksPlatformServices)
      platformOpen = true;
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

  async function editGoal(id: string) {
    if (!session.activeSteps().includes("goals")) return;
    frame.editingGoal = id;
    frame.goalsStage = "configure";
    await goTo(stepNumber("goals"));
    // The card consumes this once on mount. Re-selecting it later must
    // start at its first question again.
    if (frame.editingGoal === id) frame.editingGoal = undefined;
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

  return {
    get process() {
      return process;
    },
    get surfaceSteps() {
      return surfaceSteps;
    },
    get disabledStepReasons() {
      return disabledStepReasons;
    },
    get reachableSteps() {
      return reachableSteps;
    },
    get stepSummaries() {
      return stepSummaries;
    },
    get currentModule() {
      return currentModule;
    },
    get platformOpen() {
      return platformOpen;
    },
    get hasPlatform() {
      return hasPlatform;
    },
    writeStep,
    revealIssues,
    handleBeforeNavigate,
    goNext,
    goPrev,
    goTo,
    editGoal,
    openServerStep,
    openAccessStep,
  };
}
