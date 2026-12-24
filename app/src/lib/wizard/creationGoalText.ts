import { isMessageKey, tr, type MessageKey } from "#lib/i18n.svelte.js";
import type {
  PlatformOption,
  PlatformService,
  UseCaseBundle,
  UseCaseCapability,
  UseCaseCapabilityOption,
  UseCaseCatalogComponent,
  UseCaseCatalogView,
  UseCaseSetting,
} from "#lib/api/useCaseCatalog.js";
import type {
  UseCaseCopy,
  UseCaseFirstStep,
} from "@kombiverselabs/ui/usecase";
import type { CreationGoal, CreationGoalId } from "./creationGoals.js";
import { getEasyGoalQuestions } from "./standardBundle.js";
import {
  type UseCaseOnboarding,
  type UseCaseTemplate,
  useCaseOnboarding,
} from "./useCaseOnboarding.js";

const PREVIEW_TITLE_KEYS: Partial<Record<CreationGoalId, MessageKey>> = {
  files: "wizard.preview.files.title",
  mail: "wizard.preview.mail.title",
  game: "wizard.preview.game.title",
  automation: "wizard.preview.automation.title",
};

const PREVIEW_DESCRIPTION_KEYS: Partial<Record<CreationGoalId, MessageKey>> = {
  files: "wizard.preview.files.description",
  mail: "wizard.preview.mail.description",
  game: "wizard.preview.game.description",
  dev: "wizard.preview.dev.description",
  ai: "wizard.preview.ai.description",
  automation: "wizard.preview.automation.description",
};

/** The name of a use case known only by its slug (a run answer names it). */
export function useCaseTitle(id: string): string {
  const question = getEasyGoalQuestions().find((entry) => entry.configKey === id);
  const previewKey = PREVIEW_TITLE_KEYS[id as CreationGoalId];
  if (id === "files" || id === "mail" || id === "game") {
    return tr(PREVIEW_TITLE_KEYS[id]!);
  }
  if (question) return tr(question.titleKey);
  if (previewKey) return tr(previewKey);
  return id;
}

/** The words of one use case, the same in both stages of step 1. Files, Mail
 * and Game name the use case, not the bundle question they share. */
export function goalTitle(card: CreationGoal): string {
  if (card.id === "files" || card.id === "mail" || card.id === "game") {
    return tr(PREVIEW_TITLE_KEYS[card.id]!);
  }
  if (card.question) return tr(card.question.titleKey);
  const previewKey = PREVIEW_TITLE_KEYS[card.id];
  return previewKey ? tr(previewKey) : card.id;
}

export function goalDescription(card: CreationGoal): string {
  if (
    card.id === "files" ||
    card.id === "mail" ||
    card.id === "game" ||
    card.id === "dev" ||
    card.id === "ai"
  ) {
    return tr(PREVIEW_DESCRIPTION_KEYS[card.id]!);
  }
  if (card.question) return tr(card.question.descriptionKey);
  const previewKey = PREVIEW_DESCRIPTION_KEYS[card.id];
  return previewKey ? tr(previewKey) : "";
}

/** One short line of what the use case means, never the tool behind it. */
export function goalSummary(card: CreationGoal): string {
  return tr(`wizard.goals.summary.${card.id}`);
}

/**
 * The words of the release catalog in the person's language. The catalog
 * arrives in English and in technical terms; `wizard.catalog.*` holds the
 * customer's words by use case and id, `common` those that several use cases
 * share. Ids, defaults and what the release offers stay exactly as shipped,
 * and a text the app does not know yet stays as the release wrote it.
 */
function catalogWords(...keys: string[]): string | undefined {
  for (const key of keys) {
    const id = `wizard.catalog.${key}`;
    if (isMessageKey(id)) return tr(id);
  }
  return undefined;
}

function settingWords(useCase: string, setting: UseCaseSetting): UseCaseSetting {
  const words = (part: string) =>
    catalogWords(
      `${useCase}.${setting.id}.${part}`,
      `common.${setting.id}.${part}`,
    );
  return {
    ...setting,
    name: words("title") ?? setting.name,
    help: words("help") ?? setting.help,
    ...(setting.options
      ? {
          options: setting.options.map((option) => ({
            ...option,
            name: words(`${option.id}.title`) ?? option.name,
            note: words(`${option.id}.note`) ?? option.note,
          })),
        }
      : {}),
  };
}

function capabilityWords(
  useCase: string,
  capability: UseCaseCapability,
): UseCaseCapability {
  const key = `${useCase}.module.${capability.id}`;
  const option = (entry: UseCaseCapabilityOption): UseCaseCapabilityOption => ({
    ...entry,
    note: catalogWords(`${key}.${entry.id}.note`) ?? entry.note,
  });
  return {
    ...capability,
    name: catalogWords(`${key}.title`) ?? capability.name,
    help: catalogWords(`${key}.help`) ?? capability.help,
    default: option(capability.default),
    ...(capability.alternative
      ? { alternative: option(capability.alternative) }
      : {}),
  };
}

function bundleWords(useCase: string, bundle: UseCaseBundle): UseCaseBundle {
  const key = `${useCase}.bundle.${bundle.id}`;
  // The setup shows the first example only.
  const example = catalogWords(`${key}.example`);
  return {
    ...bundle,
    name: catalogWords(`${key}.title`) ?? bundle.name,
    help: catalogWords(`${key}.help`) ?? bundle.help,
    ...(example ? { examples: [example] } : {}),
  };
}

/** One app of a use case; its name changes only where the release adds words to it. */
export function appWords(
  useCase: string,
  component: UseCaseCatalogComponent,
): UseCaseCatalogComponent {
  return {
    ...component,
    name:
      catalogWords(`${useCase}.app.${component.id}.title`) ?? component.name,
  };
}

/**
 * The release writes the copy of a template and of a first step in German and
 * English, and a reader picks one of the two. The words of the person's
 * language stand in for both.
 */
function copyWords(key: string, copy: UseCaseCopy): UseCaseCopy {
  const words = catalogWords(key);
  return words === undefined ? copy : { de: words, en: words };
}

function templateWords(
  useCase: string,
  template: UseCaseTemplate,
): UseCaseTemplate {
  const key = `${useCase}.template.${template.id}`;
  return {
    ...template,
    label: copyWords(`${key}.title`, template.label),
    summary: copyWords(`${key}.help`, template.summary),
  };
}

/** One first step after the rollout, in the person's language. */
export function firstStepWords(
  useCase: string,
  step: UseCaseFirstStep,
): UseCaseFirstStep {
  const key = `${useCase}.step.${step.id}`;
  return {
    ...step,
    label: copyWords(`${key}.title`, step.label),
    summary: copyWords(`${key}.help`, step.summary),
  };
}

/** One use case of the release catalog as the wizard shows it. */
export function useCaseWords(
  useCase: string,
  view: UseCaseCatalogView,
): UseCaseCatalogView {
  const onboarding = useCaseOnboarding(view);
  const words: UseCaseCatalogView & { onboarding: UseCaseOnboarding } = {
    ...view,
    onboarding: {
      ...onboarding,
      templates: onboarding.templates.map((template) =>
        templateWords(useCase, template),
      ),
    },
    ...(view.firstSteps
      ? {
          firstSteps: view.firstSteps.map((step) =>
            firstStepWords(useCase, step),
          ),
        }
      : {}),
    settings: view.settings.map((setting) => settingWords(useCase, setting)),
    ...(view.capabilities
      ? {
          capabilities: view.capabilities.map((capability) =>
            capabilityWords(useCase, capability),
          ),
        }
      : {}),
    ...(view.bundles
      ? { bundles: view.bundles.map((bundle) => bundleWords(useCase, bundle)) }
      : {}),
  };
  return words;
}

/** One platform service of the release catalog as the wizard shows it. */
export function platformServiceWords(service: PlatformService): PlatformService {
  const key = `platform.${service.id}`;
  const option = (entry: PlatformOption): PlatformOption => ({
    ...entry,
    note: catalogWords(`${key}.${entry.id}.note`) ?? entry.note,
  });
  return {
    ...service,
    displayName: catalogWords(`${key}.title`) ?? service.displayName,
    description: catalogWords(`${key}.help`) ?? service.description,
    default: option(service.default),
    alternatives: service.alternatives.map(option),
  };
}
