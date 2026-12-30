import {
  applicableFirstSteps,
  useCaseCopyText,
  type UseCaseFirstStep,
  type UseCaseSetupAnswers,
  type UseCaseSetupFlow,
} from "@kombiverselabs/ui/usecase";
import { getLocale, isMessageKey, tr, type MessageKey } from "#lib/i18n.svelte.js";
import {
  type CreationGoal,
  type CreationStackChoices,
} from "#lib/wizard/creationGoals.js";
import {
  WORKLOAD_BOOTSTRAP_LEVELS,
  type WorkloadBootstrapLevel,
} from "#lib/wizard/types.js";
import {
  FIRST_STEPS_QUESTION,
  defaultFirstStepIds,
  type UseCaseOnboarding,
} from "#lib/wizard/useCaseOnboarding.js";
import { firstStepMark } from "../../usecase-onboarding/firstStepMark.js";

/** Sentinel value for inheriting the stack's bootstrap level (ADR-0055). */
export const INHERIT = "inherit";

export const ROLE_HELP_KEYS: Record<string, MessageKey> = {
  primary: "wizard.preview.roleHelp.primary",
  alternative: "wizard.preview.roleHelp.alternative",
  supporting: "wizard.preview.roleHelp.supporting",
  bridge: "wizard.preview.roleHelp.bridge",
  connector: "wizard.preview.roleHelp.connector",
};

const DETAIL_TIP_EXCLUDED_GOALS = new Set<CreationGoal["id"]>([
  "mail",
  "game",
  "dev",
]);

export function serviceDescription(id: string, role: string): string {
  const key = `wizard.preview.service.${id}`;
  if (isMessageKey(key)) return tr(key);
  const roleKey = ROLE_HELP_KEYS[role];
  return roleKey ? tr(roleKey) : "";
}

export function bootstrapLevelLabel(level: WorkloadBootstrapLevel): string {
  return {
    clean: tr("wizard.bootstrapLevels.level.clean"),
    identity: tr("wizard.bootstrapLevels.level.identity"),
    tailored: tr("wizard.bootstrapLevels.level.tailored"),
  }[level];
}

export function isBootstrapLevelDowngraded(
  stackChoices: CreationStackChoices | undefined,
  ownLevel: WorkloadBootstrapLevel | undefined,
): boolean {
  return Boolean(
    stackChoices &&
      !stackChoices.inheritsDepth &&
      ownLevel &&
      WORKLOAD_BOOTSTRAP_LEVELS.indexOf(ownLevel) <
        WORKLOAD_BOOTSTRAP_LEVELS.indexOf(stackChoices.bootstrapLevel),
  );
}

/**
 * "Danach": the first steps to offer after the rollout, as the setup's last
 * step before the review. Preselected by the chosen template, else the
 * recommended one; a step Kubi can do carries the Kubi chip.
 */
export function buildFirstStepsQuestion(params: {
  declaredFirstSteps: UseCaseFirstStep[];
  backendId: string | undefined;
  onboarding: UseCaseOnboarding;
  chosenTemplate: string;
  title: string;
  withoutAccount: boolean;
}): UseCaseSetupFlow["questions"][number] | undefined {
  const steps = applicableFirstSteps(params.declaredFirstSteps, params.backendId);
  if (steps.length === 0) return undefined;
  const locale = getLocale();
  return {
    id: FIRST_STEPS_QUESTION,
    level: 1,
    step: tr("wizard.firstSteps.step"),
    title: tr("wizard.firstSteps.title"),
    help: tr(
      // Kubi needs a kombify account; without one Homelab only shows the steps.
      params.withoutAccount
        ? "wizard.firstSteps.helpWithoutKubi"
        : "wizard.firstSteps.help",
      { useCase: params.title },
    ),
    kind: "multi",
    default: defaultFirstStepIds(
      params.onboarding,
      params.declaredFirstSteps,
      params.backendId,
      params.chosenTemplate,
    ),
    choices: steps.map((step) => ({
      id: step.id,
      label: useCaseCopyText(step.label, locale),
      description: useCaseCopyText(step.summary, locale),
      icon: firstStepMark(step.kind, step.agent && !params.withoutAccount),
    })),
  };
}

export function normalizeSetupAnswersRecord(
  next: UseCaseSetupAnswers,
): Record<string, string[]> {
  return Object.fromEntries(
    Object.entries(next).map(([id, answer]) => [
      id,
      Array.isArray(answer) ? [...answer] : [answer],
    ]),
  );
}

export function shouldShowDetailTip(card: CreationGoal): boolean {
  return Boolean(
    card.question?.tipKey && !DETAIL_TIP_EXCLUDED_GOALS.has(card.id),
  );
}
