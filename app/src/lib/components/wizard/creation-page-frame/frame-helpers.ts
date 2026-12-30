import { tick } from "svelte";
import type { ManagedCreationScope } from "#lib/creation/creation-pause.svelte.js";
import type {
  CreationProcess,
  CreationStepKey,
} from "#lib/creation/core/index.js";
import { isSetupConflict } from "#lib/creation/core/validation.js";
import type { CreationFrame } from "#lib/creation/frame.svelte.js";
import { CREATION_MODULES } from "#lib/creation/modules.js";
import { confirmInApp } from "#lib/dialogs/in-app-dialog.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  creationGoalContextFacts,
  creationGoals,
} from "#lib/wizard/creationGoals.js";
import {
  EASY_STEPS,
  selectedCanonicalUseCasesFromGoals,
  type StackConfig,
} from "#lib/wizard/index.js";
import { useCaseTitle } from "#lib/wizard/creationGoalText.js";
import type { WizardStep } from "#lib/wizard/types.js";

export type CloudDataNotice = "home-unfit" | "unavailable" | null;

export function buildSurfaceSteps(
  shownSteps: readonly CreationStepKey[],
  process: CreationProcess,
): WizardStep[] {
  return shownSteps.map((key, index) => {
    const step = EASY_STEPS.find((candidate) => candidate.key === key);
    const focusLabel = key === "goals" && Boolean(process.focusGoal);
    return {
      id: index + 1,
      key,
      get label() {
        return focusLabel ? tr("wizard.step.useCase") : (step?.label ?? key);
      },
      labelKey: focusLabel ? "wizard.step.useCase" : step?.labelKey,
    };
  });
}

export function buildDisabledStepReasons(
  process: CreationProcess,
  shownSteps: readonly CreationStepKey[],
  stepNumber: (key: CreationStepKey) => number,
): Record<number, string> {
  return Object.fromEntries(
    Object.entries(process.inactive)
      .filter(([key]) => shownSteps.includes(key as CreationStepKey))
      .map(([key, reason]) => [
        stepNumber(key as CreationStepKey),
        tr(reason),
      ]),
  );
}

/** Show the actual choice under the step name in both the Wizard and the
 * sandbox. Use the existing localized count when several goals share a step. */
export function buildStepSummaries(
  config: StackConfig,
  reached: readonly CreationStepKey[],
  stepNumber: (key: CreationStepKey) => number,
  frame?: CreationFrame,
): Record<number, string> {
  const summaries: Record<number, string> = {};
  for (const key of reached) {
    if (key === "goals") {
      const goals = selectedCanonicalUseCasesFromGoals(config.goals);
      if (goals.length === 1) {
        summaries[stepNumber(key)] = useCaseTitle(goals[0]!);
        continue;
      }
    }
    if (key === "access") {
      // The longer labels can both start with "At home" and truncate to
      // the same words. The short choice titles keep the distinction.
      const mode = config.network.accessMode;
      if (mode === "home" || mode === "anywhere")
        summaries[stepNumber(key)] = tr(`wizard.access.${mode}.title`);
      continue;
    }
    if (key === "login") {
      // Keep account addresses out of the navigation. The sandbox only
      // illustrates sign-in and never asks for an identity.
      if (frame) {
        const { owner } = config;
        summaries[stepNumber(key)] =
          owner.bootstrapMode === "none"
            ? tr("wizard.summary.login.existing")
            : owner.bootstrapMode === "auto" || owner.source === "cloud-linked"
              ? tr("wizard.summary.login.profile")
              : owner.source === "local"
                ? tr("wizard.summary.login.local")
                : "";
      }
      continue;
    }
    summaries[stepNumber(key)] = CREATION_MODULES[key].summary(config, frame);
  }
  return summaries;
}

export function buildWizardViewContext(frame: CreationFrame) {
  return {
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
  };
}

export function stepChangedSummary(
  step: CreationStepKey,
  currentSummary: string,
): string {
  return step === "login" || step === "server" ? "" : currentSummary;
}

export function creationScopeTag(scope: ManagedCreationScope | null): string {
  return scope
    ? `${scope.providerId}\u0000${scope.region}\u0000${scope.offeringId}`
    : "";
}

export async function scrollElementIntoView(
  getElement: () => HTMLElement | undefined,
  block: ScrollLogicalPosition,
): Promise<void> {
  await tick();
  const element = getElement();
  element?.focus({ preventScroll: true });
  element?.scrollIntoView({
    block,
    behavior: window.matchMedia("(prefers-reduced-motion: reduce)").matches
      ? "instant"
      : "smooth",
  });
}

export function confirmLeaveCreation(): Promise<boolean> {
  return confirmInApp({
    title: tr("wizard.leave.title"),
    message: tr("wizard.leave.confirm"),
    confirmText: tr("wizard.leave.confirmAction"),
    cancelText: tr("wizard.leave.stay"),
    tone: "warning",
  });
}

export interface SharedStepperOptions {
  hasNodeAlternative: boolean;
  isDeploying: boolean;
  deployLabel?: string;
  deployingLabel?: string;
  onDeploy: () => void;
}

export interface StepperNavSnapshot {
  readonly surfaceSteps: WizardStep[];
  readonly disabledStepReasons: Record<number, string>;
  readonly hasPlatform: boolean;
  readonly platformOpen: boolean;
  readonly goPrev: () => void;
  readonly goNext: () => void;
}

export function buildSharedStepperProps(
  frame: CreationFrame,
  nav: StepperNavSnapshot,
  options: SharedStepperOptions,
) {
  // Opening the cards is how a person reaches an incompatible draft
  // choice. The step itself stays blocked until that choice is resolved.
  const canOpenCards = frame.goalsPicking && frame.stepIssues.length > 0 && frame.stepIssues.every(
    ({ field }) => isSetupConflict(field),
  );
  return {
    steps: nav.surfaceSteps,
    disabledStepReasons: nav.disabledStepReasons,
    currentStep: frame.stepNumber,
    canGoNext: !options.hasNodeAlternative && (frame.canGoNext || canOpenCards),
    canDeploy: !options.hasNodeAlternative && frame.canDeploy,
    isDeploying: options.isDeploying,
    deployLabel: options.deployLabel,
    deployingLabel: options.deployingLabel,
    blockedReason: options.hasNodeAlternative || canOpenCards ? "" : frame.blockedReason,
    innerBack: frame.goalsConfiguring,
    innerForward:
      frame.goalsPicking || Boolean(nav.hasPlatform && !nav.platformOpen),
    onprev: nav.goPrev,
    onnext: nav.goNext,
    ondeploy: options.onDeploy,
  };
}
