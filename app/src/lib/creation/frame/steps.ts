import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import {
  creationGoals,
  type CreationStage,
} from "#lib/wizard/creationGoals.js";
import {
  isManagedLocationOpen,
  managedCreationPauses,
  managedCreationScope,
  managedLocationScopes,
  type ManagedCreationScope,
} from "../creation-pause.svelte";
import {
  creationShownSteps,
  creationStepNumber,
  isCreationStepComplete,
  withFoundingAnswers,
  type CreationFacts,
  type CreationProcess,
  type CreationSession,
  type CreationSessionState,
  type CreationStepKey,
} from "../core/index";
import type {
  BundleQuestionDefinition,
  CanonicalUseCaseGoalKey,
  GoalConfigKey,
  StackConfig,
} from "#lib/wizard/index.js";
import type { WizardPreviewState } from "#lib/wizard/index.js";
import {
  selectedCanonicalUseCasesFromGoals,
  isValidSubstrateGuest,
} from "#lib/wizard/index.js";
import type { OwnerStepState } from "#lib/wizard/owner-state.svelte.js";
import type { CreationFrameOptions } from "./options";

export interface ProcessHost {
  readonly options: CreationFrameOptions;
  readonly config: StackConfig;
  readonly owner: OwnerStepState;
}

/**
 * The process on screen: the requested one, and for the first founding run
 * without the steps it already has an answer for (`withFoundingAnswers`).
 */
export function processValue(host: ProcessHost): CreationProcess {
  return withFoundingAnswers(host.options.process, {
    profileOwner:
      host.config.owner.bootstrapMode === "auto" &&
      host.owner.signedInProfileReady,
  });
}

export interface GoalsHost {
  readonly nav: CreationSessionState;
  readonly goalsStage: CreationStage;
  readonly process: CreationProcess;
  readonly config: StackConfig;
}

/**
 * The Goals step shows its choice and something is chosen: forward opens the
 * configuration. An empty choice has nothing to configure and leaves the
 * step through the usual validation.
 */
export function goalsPickingValue(host: GoalsHost): boolean {
  return (
    host.nav.current === "goals" &&
    host.goalsStage === "pick" &&
    !host.process.focusGoal &&
    selectedCanonicalUseCasesFromGoals(host.config.goals).length > 0
  );
}

/** The Goals step shows its configuration; back returns to the choice. */
export function goalsConfiguringValue(host: GoalsHost): boolean {
  return (
    host.nav.current === "goals" &&
    host.goalsStage === "configure" &&
    !host.process.focusGoal
  );
}

export interface SessionHost {
  readonly nav: CreationSessionState;
  readonly session: CreationSession;
  readonly process: CreationProcess;
}

export function stepNumberValue(host: SessionHost): number {
  return creationStepNumber(host.nav.current, creationShownSteps(host.process));
}

export function lastStepValue(host: SessionHost): CreationStepKey {
  void host.nav;
  return host.session.lastStep();
}

export function reachableStepsValue(host: SessionHost): CreationStepKey[] {
  void host.nav;
  return host.session.reachableSteps();
}

export function primaryGoalQuestionsValue<T extends { surface?: string }>(
  goalQuestions: readonly T[],
): T[] {
  return goalQuestions.filter(
    (goal) => (goal.surface ?? "primary") === "primary",
  );
}

export function advancedGoalQuestionsValue<T extends { surface?: string }>(
  goalQuestions: readonly T[],
): T[] {
  return goalQuestions.filter((goal) => goal.surface === "advanced");
}

export interface AvailableGoalsHost {
  readonly primaryGoalQuestions: readonly BundleQuestionDefinition<GoalConfigKey>[];
  readonly advancedGoalQuestions: readonly BundleQuestionDefinition<GoalConfigKey>[];
  readonly useCaseCatalog: Map<string, UseCaseCatalogView>;
}

export function availableGoalsValue(
  host: AvailableGoalsHost,
): CanonicalUseCaseGoalKey[] {
  return creationGoals(
    [...host.primaryGoalQuestions, ...host.advancedGoalQuestions],
    host.useCaseCatalog,
  )
    .filter((card) => card.availability === "available")
    .flatMap((card) => (card.question ? [card.question.configKey] : []))
    .filter((goal): goal is CanonicalUseCaseGoalKey => goal !== "everything");
}

export interface ScopeHost {
  readonly facts: CreationFacts;
  readonly process: CreationProcess;
  readonly recommendationState: WizardPreviewState;
  readonly config: StackConfig;
  readonly creationScope: ManagedCreationScope | null;
}

/** The managed provider, region and execution offering a new server would use; null whenever no new server is created. */
export function creationScopeValue(
  host: ScopeHost,
): ManagedCreationScope | null {
  if (host.facts.existingServer || host.process.inactive.server) return null;
  const serverFit =
    host.recommendationState.phase === "resolved"
      ? host.recommendationState.result.server_fit
      : undefined;
  return managedCreationScope(host.config, serverFit);
}

/** Every provider at a chosen place other than the default; empty otherwise. */
export function placeScopesValue(host: ScopeHost): ManagedCreationScope[] {
  return host.creationScope && host.config.managedLocation
    ? managedLocationScopes(host.config, host.config.managedLocation)
    : [];
}

/** The chosen place is not offered now: fewer than two providers there are ready. */
export function placeClosedValue(host: ScopeHost): boolean {
  return Boolean(
    host.creationScope &&
    host.config.managedLocation &&
    !isManagedLocationOpen(host.config, host.config.managedLocation),
  );
}

export function creationHeldByProviderValue(
  scope: ManagedCreationScope | null,
  placeClosed: boolean,
): boolean {
  return managedCreationPauses.holds(scope) || placeClosed;
}

export interface StepStateHost {
  readonly nav: CreationSessionState;
  readonly facts: CreationFacts;
  readonly session: CreationSession;
  readonly config: StackConfig;
  readonly lastStep: CreationStepKey;
  readonly earlierStepIncomplete: boolean;
  readonly canGoNext: boolean;
  readonly creationHeldByProvider: boolean;
}

export function canGoNextValue(host: StepStateHost): boolean {
  return isCreationStepComplete(host.nav.current, host.facts);
}

export function earlierStepIncompleteValue(host: StepStateHost): boolean {
  void host.nav;
  return host.session.firstIncompleteBefore(host.nav.current) !== undefined;
}

export function canDeployValue(host: StepStateHost): boolean {
  const server = host.config.serverProvisioning;
  return (
    host.nav.current === host.lastStep &&
    (host.facts.catalogState === "ready" ||
      !Object.keys(host.config.creationProfiles ?? {}).length) &&
    !host.earlierStepIncomplete &&
    host.canGoNext &&
    !host.creationHeldByProvider &&
    (host.facts.existingServer ||
      server.mode !== "hypervisor" ||
      isValidSubstrateGuest(server.substrate))
  );
}

/**
 * Protect entered answers against accidental departure. The config carries
 * SSH passwords and recovery material, which the draft never keeps (draftKey);
 * protection ends once the submission is accepted and stays in place after a
 * failed one.
 */
export function hasUnsavedAnswersValue(
  host: {
    readonly nav: CreationSessionState;
    readonly userEdited: boolean;
    readonly options: CreationFrameOptions;
  },
  startStep: CreationStepKey,
  autoOpenedStep: CreationStepKey | null,
): boolean {
  return (
    (host.userEdited ||
      (host.nav.current !== startStep &&
        host.nav.current !== autoOpenedStep)) &&
    !host.options.isDeploying
  );
}
