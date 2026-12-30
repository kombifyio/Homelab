import {
  resolveSetup,
  setupAnswersFor,
  setupChanges,
  setupFlowFromCatalog,
  type SetupHardwareHints,
  type UseCaseSetupFlow,
  type UseCaseSetupQuestion,
} from "@kombiverselabs/ui/usecase";
import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import type { GoalsSlice } from "#lib/creation/core/index.js";
import { getLocale, tr } from "#lib/i18n.svelte.js";
import {
  selectedBackend,
  supportsCreationChoice,
  type CreationGoal,
} from "#lib/wizard/creationGoals.js";
import { goalTitle, useCaseWords } from "#lib/wizard/creationGoalText.js";
import {
  offeredFirstSteps,
  TEMPLATE_ANSWER,
  useCaseOnboarding,
} from "#lib/wizard/useCaseOnboarding.js";
import { buildFirstStepsQuestion } from "./goal-card-helpers.js";
import {
  addOnCapability,
  IMMICH_EXTRAS,
  pickerCapability,
  separateBundle,
} from "#lib/wizard/setup-decisions.js";
import {
  buildAiFlow,
  buildDevFlow,
  hydrateAiDevAnswers,
} from "./ai-dev-setup.js";
import { buildMediaFlow } from "./media-setup.js";
import { photoAnswers, photoQuestions } from "./photo-setup.js";
import {
  buildSmartHomeFlow,
  ORIGIN,
  refineMailQuestion,
  withoutOriginDefault,
} from "./smart-home-mail-setup.js";

interface SetupParams {
  cardId: string;
  catalogView: UseCaseCatalogView | undefined;
  backendId: string | undefined;
  aiEnabled: boolean;
  hardware: SetupHardwareHints;
  firstStepsQuestion: UseCaseSetupQuestion | undefined;
}

/** Both the open card and the confirmation read the same draft. This
 * function is pure. Recommendations must not write answers on display. */
export function goalSetup(
  card: CreationGoal,
  config: GoalsSlice,
  view: UseCaseCatalogView | undefined,
  hardware: SetupHardwareHints,
  withoutAccount: boolean,
) {
  const worded = view && useCaseWords(card.id, view);
  const catalogView =
    worded && card.id === "smart-home" ? withoutOriginDefault(worded) : worded;
  const values = config.useCaseSettings?.[card.id] ?? {};
  const stored = { ...config.useCaseSetupAnswers?.[card.id] };
  // The setting alone holds this answer. An earlier guide also kept its own
  // default here, which nobody had chosen.
  if (card.id === "smart-home") delete stored[ORIGIN];
  const title = goalTitle(card);
  const onboarding = useCaseOnboarding(catalogView);
  const declaredFirstSteps = offeredFirstSteps(
    catalogView?.firstSteps ?? [],
    !withoutAccount,
  );
  const backendId =
    typeof values.backend === "string"
      ? values.backend
      : (selectedBackend(catalogView ?? card.catalog)?.id ??
        catalogView?.defaultAlternative);
  const chosenTemplate =
    onboarding.templates.find(
      (item) =>
        item.id === stored?.[TEMPLATE_ANSWER]?.[0] &&
        item.alternative === backendId,
    )?.id ?? "";
  const firstStepsQuestion = buildFirstStepsQuestion({
    declaredFirstSteps,
    backendId,
    onboarding,
    chosenTemplate,
    title,
    withoutAccount,
  });
  const flow =
    catalogView?.deliverable === false || card.availability !== "available"
      ? undefined
      : buildGuidedSetupFlow({
          cardId: card.id,
          catalogView,
          backendId,
          aiEnabled: config.goals?.ai === true,
          hardware,
          firstStepsQuestion,
        });
  const desired =
    card.id === "photos"
      ? photoAnswers(stored, flow, chosenTemplate)
      : card.id === "ai" || card.id === "dev"
        ? hydrateAiDevAnswers(card.id, stored, config.useCaseCapabilities?.[card.id])
        : stored;
  const answers = setupAnswersFor(flow, values, desired);
  const result = flow && resolveSetup(flow, answers);
  const changes = result && setupChanges(catalogView, result, values);
  return {
    title,
    catalogView,
    values,
    onboarding,
    declaredFirstSteps,
    backendId,
    chosenTemplate,
    hardware,
    flow,
    answers,
    result,
    changes,
  };
}

export type GoalSetup = ReturnType<typeof goalSetup>;

/** Give the shared resolver only the decisions this guide owns. Removing
 * a tool question after resolution would leave its default in the base
 * and in every dependent answer (e.g. Office → storage → Cloudreve). */
function questionCatalog(
  goal: string,
  view: UseCaseCatalogView,
  backend?: string,
) {
  const picker = pickerCapability(goal, view);
  const optional = view.bundles?.filter((bundle) =>
    separateBundle(view, bundle),
  );
  const defaultTools = new Set(optional?.flatMap((bundle) => bundle.defaults));
  return {
    ...view,
    settings: view.settings.filter((setting) => {
      if (setting.id === "backend" || addOnCapability(view, setting))
        return false;
      if (goal !== "photos") return true;
      if (setting.id === "machine-learning") return backend === "immich";
      return (
        backend !== "ente-photos" ||
        !IMMICH_EXTRAS.some((id) => setting.id === id)
      );
    }),
    capabilities: view.capabilities
      ?.filter((entry) => entry !== picker)
      .map((entry) =>
        defaultTools.has(entry.id)
          ? { ...entry, enabledByDefault: true }
          : entry,
      ),
    // A mandatory bundle made solely of the app is already selected above.
    // Examples are offered together in the card, outside the question.
    bundles: view.bundles
      ?.filter(
        (bundle) =>
          !picker ||
          !bundle.required ||
          bundle.capabilities.some((id) => id !== picker.id),
      )
      .map((bundle) => ({
        ...bundle,
        defaults: optional?.includes(bundle) ? [] : bundle.defaults,
        examples: [],
      })),
  };
}

function fileQuestion(question: UseCaseSetupQuestion, params: SetupParams) {
  // Store the task, not a silent app switch. An incompatible storage
  // choice opens the same decision as a resumed draft before continuing.
  if (question.id === "capabilities") {
    question.level = 1;
    question.title = tr("wizard.goals.files.question");
    question.help = tr(
      params.backendId === "paperwork"
        ? "wizard.goals.files.wish"
        : "wizard.goals.files.start",
    );
    const office = question.choices.find((choice) => choice.id === "office");
    if (
      office &&
      !supportsCreationChoice(params.catalogView, "backend", "nextcloud")
    ) {
      office.description = undefined;
      office.disabledReason = tr("wizard.goals.files.chooseNextcloud");
    }
  }
  if (question.id === "tool-archive") {
    question.level = 1;
    question.step = tr("wizard.goals.files.scans");
    question.title = tr("wizard.goals.files.archive");
    question.help = undefined;
    for (const choice of question.choices) {
      if (choice.id === "paperless-ngx")
        choice.description = tr("wizard.goals.files.ocr");
    }
  }
}

function mailQuestion(question: UseCaseSetupQuestion, params: SetupParams) {
  refineMailQuestion(question, params.catalogView, params.backendId);
}

export function buildGuidedSetupFlow(
  params: SetupParams,
): UseCaseSetupFlow | undefined {
  const { cardId, catalogView, hardware, firstStepsQuestion } = params;
  if (cardId === "vault" || cardId === "game" || cardId === "marketplace") {
    // Default package has no everyday setup question; recorded preferences
    // stay reachable in the card's technical settings drawer.
    return undefined;
  }
  const built = setupFlowFromCatalog(
    cardId,
    catalogView && questionCatalog(cardId, catalogView, params.backendId),
    { locale: getLocale(), hardware },
  );
  if (cardId === "media" && catalogView) {
    return buildMediaFlow(catalogView, params.backendId, built);
  }
  if (cardId === "ai" && catalogView) {
    return buildAiFlow(catalogView, params.backendId, hardware, built);
  }
  if (cardId === "dev" && catalogView) {
    return buildDevFlow(
      catalogView,
      params.backendId,
      params.aiEnabled,
      built,
    );
  }
  if (cardId === "smart-home" && catalogView) {
    return buildSmartHomeFlow(catalogView, params.backendId, built);
  }
  const questions = built?.questions ?? [];
  for (const question of questions) {
    // The parent is now only a heading. Its children determine the tools
    // and whether the release can install them or just record the wish.
    if (question.id === "bundles" && catalogView) {
      for (const bundle of catalogView.bundles ?? []) {
        if (!separateBundle(catalogView, bundle)) continue;
        const choice = question.choices.find((item) => item.id === bundle.id);
        if (choice) choice.realization = undefined;
      }
    }
    if (cardId === "files") fileQuestion(question, params);
    if (cardId === "mail") mailQuestion(question, params);
  }
  if (firstStepsQuestion) questions.push(firstStepsQuestion);
  if (cardId === "photos") photoQuestions(questions);
  if (!questions.length) return undefined;
  return {
    useCase: cardId,
    base: built?.base ?? { capabilities: {}, settings: {} },
    questions,
  };
}
