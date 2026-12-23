import { tr, type MessageKey } from "#lib/i18n.svelte.js";
import type {
  UseCaseSetting,
  UseCaseSettingOption,
} from "#lib/api/useCaseCatalog.js";
import type { CreationGoal, CreationGoalId } from "./creationGoals.js";
import { getEasyGoalQuestions } from "./standardBundle.js";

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

type OptionText = { name: MessageKey; note?: MessageKey };

function withOptionText(
  setting: UseCaseSetting,
  nameKey: MessageKey,
  helpKey: MessageKey,
  optionText: Record<string, OptionText>,
): UseCaseSetting {
  const options = setting.options?.map(
    (option: UseCaseSettingOption): UseCaseSettingOption => {
      const text = Object.hasOwn(optionText, option.id)
        ? optionText[option.id]
        : undefined;
      if (!text) return option;
      return {
        ...option,
        name: tr(text.name),
        ...(text.note ? { note: tr(text.note) } : {}),
      };
    },
  );
  return {
    ...setting,
    name: tr(nameKey),
    help: tr(helpKey),
    ...(options ? { options } : {}),
  };
}

/** Translate the media settings and add-ons without changing which settings
 * the release offers. The catalog arrives in English; the option ids and
 * defaults stay exactly as shipped, only the shown words change. */
export function mediaSettingText(setting: UseCaseSetting): UseCaseSetting {
  switch (setting.id) {
    case "music-server":
      return {
        ...setting,
        name: tr("wizard.goals.media.music.title"),
        help: tr("wizard.goals.media.music.help"),
      };
    case "audiobooks":
      return {
        ...setting,
        name: tr("wizard.goals.media.audiobooks.title"),
        help: tr("wizard.goals.media.audiobooks.help"),
      };
    case "hardware-transcoding":
      return withOptionText(
        setting,
        "wizard.goals.media.transcoding.title",
        "wizard.goals.media.transcoding.help",
        {
          auto: {
            name: "wizard.goals.media.transcoding.auto.title",
            note: "wizard.goals.media.transcoding.auto.note",
          },
          off: {
            name: "wizard.goals.media.transcoding.off.title",
            note: "wizard.goals.media.transcoding.off.note",
          },
          on: {
            name: "wizard.goals.media.transcoding.on.title",
            note: "wizard.goals.media.transcoding.on.note",
          },
        },
      );
    case "library-volume":
      return withOptionText(
        setting,
        "wizard.goals.media.storage.title",
        "wizard.goals.media.storage.help",
        {
          "kit-storage": {
            name: "wizard.goals.media.storage.kit.title",
            note: "wizard.goals.media.storage.kit.note",
          },
          "dedicated-disk": {
            name: "wizard.goals.media.storage.dedicated.title",
            note: "wizard.goals.media.storage.dedicated.note",
          },
        },
      );
    case "profile":
      return withOptionText(
        setting,
        "wizard.goals.media.profile.title",
        "wizard.goals.media.profile.help",
        {
          standard: { name: "wizard.goals.media.profile.standard.title" },
          high: { name: "wizard.goals.media.profile.high.title" },
        },
      );
    case "backend":
      return withOptionText(
        setting,
        "wizard.goals.media.backend.title",
        "wizard.goals.media.backend.help",
        {},
      );
    default:
      return setting;
  }
}
