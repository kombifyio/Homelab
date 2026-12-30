import type {
  UseCaseSetupChoice,
  UseCaseSetupFlow,
  UseCaseSetupQuestion,
} from "@kombiverselabs/ui/usecase";
import type { UseCaseCatalogView } from "#lib/api/useCaseCatalog.js";
import { tr } from "#lib/i18n.svelte.js";

/**
 * Media installs Jellyfin or Emby by default. Combine its two real
 * installable add-ons (Navidrome for music, Audiobookshelf for audiobooks
 * & podcasts) into one compact everyday step and keep transcoding, disk
 * preference and sizing under Progressive Disclosure.
 */
export function buildMediaFlow(
  view: UseCaseCatalogView,
  backendId: string | undefined,
  baseFlow: UseCaseSetupFlow | undefined,
): UseCaseSetupFlow | undefined {
  if (!baseFlow) return undefined;
  const mediaName =
    view.components.find((item) => item.id === backendId)?.name ?? "Jellyfin";
  const choices: UseCaseSetupChoice[] = [];
  for (const settingId of ["music-server", "audiobooks"] as const) {
    const setting = view.settings.find((item) => item.id === settingId);
    if (!setting) continue;
    const addon = setting.workloadRef
      ? view.addOns?.find((item) => item.id === setting.workloadRef)
      : undefined;
    choices.push({
      id: setting.id,
      label: setting.name,
      description: setting.help,
      recommended: setting.default === true,
      tools: addon?.defaultAlternative ? [addon.defaultAlternative] : undefined,
      realization: setting.realization,
      effect: { settings: { [setting.id]: true } },
    });
  }

  const questions: UseCaseSetupQuestion[] = [];
  if (choices.length) {
    questions.push({
      id: "extras",
      level: 1,
      step: tr("wizard.goals.media.stepExtras"),
      title: tr("wizard.goals.media.extrasTitle"),
      help: tr("wizard.goals.media.start", { app: mediaName }),
      kind: "multi",
      default: choices
        .filter((choice) => choice.recommended)
        .map((choice) => choice.id),
      choices,
    });
  }

  for (const question of baseFlow.questions) {
    if (question.id === "extras" || question.id === "extras-2") continue;
    questions.push({
      ...question,
      level: Math.max(question.level ?? 3, 3),
    });
  }

  return {
    useCase: "media",
    base: baseFlow.base,
    questions,
  };
}
