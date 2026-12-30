import type {
  UseCaseFirstStep,
  UseCaseSetupFlow,
  UseCaseSetupQuestion,
} from "@kombiverselabs/ui/usecase";
import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import { tr } from "#lib/i18n.svelte.js";
import {
  FIRST_STEPS_QUESTION,
  TEMPLATE_ANSWER,
  firstStepsFor,
  type UseCaseTemplate,
} from "#lib/wizard/useCaseOnboarding.js";

type Answers = Record<string, string[]>;
type Values = Record<string, string | boolean>;

/** Use actual settings for every executable effect. A stale copy of a
 * checkbox group in a draft cannot enable a public link on the next edit. */
export function photoAnswers(
  stored: Answers | undefined,
  flow: UseCaseSetupFlow | undefined,
  template: string,
): Answers {
  const result = { ...stored };
  if (!template) delete result[TEMPLATE_ANSWER];
  // A grouped toggle question can disappear entirely with another app.
  // Its saved UI copy must not resurrect a switch when the group returns.
  for (const id of Object.keys(result)) {
    if (/^extras(?:-\d+)?$/.test(id)) delete result[id];
  }
  for (const question of flow?.questions ?? []) {
    if (question.choices.some((choice) => choice.effect?.settings))
      delete result[question.id];
  }
  return result;
}

/** All household levels can inspect the extra applications and public
 * sharing. A drive is still an optional, manually fulfilled preference. */
export function photoQuestions(questions: UseCaseSetupQuestion[]) {
  for (const question of questions) {
    if (question.choices.some((choice) => choice.id === "kiosk")) {
      question.level = 1;
      question.step = tr("wizard.goals.photos.extras");
      question.title = tr("wizard.goals.photos.extrasTitle");
    } else if (
      question.choices.some((choice) => choice.id === "public-sharing")
    ) {
      question.level = 1;
      question.step = tr("wizard.goals.photos.sharing");
      question.title = tr("wizard.goals.photos.sharingTitle");
      question.default = [question.default]
        .flat()
        .filter((id) => id !== "public-sharing");
    } else if (question.id === FIRST_STEPS_QUESTION) {
      question.level = 3;
      question.title = tr("wizard.goals.photos.laterTitle");
      question.help = tr(
        question.choices.length === 1 &&
          question.choices[0]?.id === "phone-backup"
          ? "wizard.goals.photos.phoneLater"
          : "wizard.goals.photos.later",
      );
    }
  }
}

/** Templates may suggest local features. They never own an access
 * setting, a transfer or a grant. Replace an earlier starter's own
 * extras, keeping unrelated manual choices and a separate drive. */
export function photoTemplateSettings(
  view: UseCaseCatalogView,
  values: Values,
  template: UseCaseTemplate,
  previous?: UseCaseTemplate,
) {
  const edits: [string, string | boolean][] = [];
  for (const setting of view.settings) {
    const id = setting.id;
    if (
      id !== "kiosk" &&
      id !== "power-tools" &&
      id !== "machine-learning" &&
      id !== "library-volume"
    )
      continue;
    if (setting.group === "access") continue;
    const requested = template.settings[id];
    let value = requested;
    if (value === undefined) {
      if (id !== "kiosk" && id !== "power-tools") continue;
      if (
        template.alternative === "ente-photos" ||
        previous?.settings[id] !== true ||
        values[id] !== true
      )
        continue;
      value = false;
    }
    if (id === "library-volume" && values[id] === "dedicated-disk") continue;
    if (id === "machine-learning" && values[id] !== undefined) continue;
    if (setting.kind === "toggle" && typeof value !== "boolean") continue;
    if (
      setting.kind === "choice" &&
      !setting.options?.some((choice) => choice.id === value)
    )
      continue;
    if ((values[id] ?? setting.default) !== value) edits.push([id, value]);
  }
  return edits;
}

/** The list contains reminders only. Filter against the new library and
 * the current account lane, including an explicit empty list. */
export function photoStartAnswers(
  answers: Answers,
  steps: UseCaseFirstStep[],
  app: string,
  template?: UseCaseTemplate,
  previously?: UseCaseTemplate,
): Answers {
  const next = { ...answers, backend: [app] } as Answers;
  if (template) next[TEMPLATE_ANSWER] = [template.id];
  else if (previously?.alternative !== app) delete next[TEMPLATE_ANSWER];
  const chosen = answers[FIRST_STEPS_QUESTION];
  const before =
    previously &&
    firstStepsFor(steps, previously.alternative, previously.firstSteps).map(
      (step) => step.id,
    );
  const followsTemplate =
    before?.length &&
    before.length === chosen?.length &&
    before.every((id) => chosen.includes(id));
  const requested =
    template && (!chosen || followsTemplate) ? template.firstSteps : chosen;
  if (requested) {
    const applicable = firstStepsFor(steps, app, requested).map(
      (step) => step.id,
    );
    // Only the person can opt out of every reminder. A library with no
    // applicable steps (Lite) must not opt out of a future starter.
    if (requested.length && !applicable.length)
      delete next[FIRST_STEPS_QUESTION];
    else next[FIRST_STEPS_QUESTION] = applicable;
  }
  return next;
}
