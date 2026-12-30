import type { CreationGoal, CreationGoalId } from "./creationGoals.js";
import {
  installsService,
  type BlueprintProfile,
} from "#lib/api/useCaseCatalog.js";
import type { ProStarterEvaluation } from "#lib/api/unifier.js";
import type { MessageKey } from "#lib/i18n.js";
import type { GoalConfigKey } from "./standardBundle.js";
import type { StackConfig } from "./types.js";

/** Selection templates (profiles) above the use case cards: one click selects
 * the profile's fixed set of cards (workspace KOMBIFY-DESIGN-SYSTEM-STANDARD.md
 * §9). The StackKits release owns which goals a profile holds; this file holds
 * only how it looks and which cards it selects. The server evaluates fit.
 * The card ring shows all selected profiles that include the use case. */
export type CreationTemplateIcon =
  | "house"
  | "folder"
  | "briefcase"
  | "file-text"
  | "rocket";

/** A template's own colours per appearance: the chip surface when it is on
 * and the accent of its border, icon and the rings of its use cases. A
 * template without one uses `color` for both and white text when on. */
export interface CreationTemplatePalette {
  light: { surface: string; accent: string };
  dark: { surface: string; accent: string };
}

interface TemplatePresentation {
  icon: CreationTemplateIcon;
  titleKey: MessageKey;
  descriptionKey: MessageKey;
  /** The profile's own colour: its chip and its share of a card's ring. */
  color: string;
  palette?: CreationTemplatePalette;
}

/** How each released profile looks, keyed by its stable release id. */
const TEMPLATE_PRESENTATION = {
  family: {
    icon: "house",
    titleKey: "wizard.templates.family.title",
    descriptionKey: "wizard.templates.family.description",
    color: "oklch(0.72 0.16 60)",
  },
  "documents-media": {
    icon: "folder",
    titleKey: "wizard.templates.documentsMedia.title",
    descriptionKey: "wizard.templates.documentsMedia.description",
    color: "oklch(0.6 0.17 250)",
  },
  "self-employed": {
    icon: "briefcase",
    titleKey: "wizard.templates.selfEmployed.title",
    descriptionKey: "wizard.templates.selfEmployed.description",
    color: "oklch(0.56 0.2 300)",
  },
  // It selects cards only: no Paperwork install, provider choice, beta
  // enrollment or AI/Automation host.
  "paperwork-beta": {
    icon: "file-text",
    titleKey: "wizard.templates.paperworkBeta.title",
    descriptionKey: "wizard.templates.paperworkBeta.description",
    // Paperwork's own shell pair (kombify-Paperwork apps/client index.css):
    // sand #f1ead9 in light, anthracite #22272c in dark, each with the other
    // as its accent.
    color: "#22272c",
    palette: {
      light: { surface: "#f1ead9", accent: "#22272c" },
      dark: { surface: "#22272c", accent: "#f1ead9" },
    },
  },
  // "To infinity and beyond": the full homelab in one click. It reuses the
  // existing `everything` goal, which the sizing requirements already read.
  infinity: {
    icon: "rocket",
    titleKey: "wizard.goals.everything.title",
    descriptionKey: "wizard.goals.everything.description",
    color: "oklch(0.66 0.17 150)",
  },
} as const satisfies Record<string, TemplatePresentation>;

export type CreationTemplateId = keyof typeof TEMPLATE_PRESENTATION;

export interface CreationTemplate extends TemplatePresentation {
  id: CreationTemplateId;
  /** The released profile: the only source of the template's goals. */
  profile: BlueprintProfile;
}

/** The released profiles this Wizard can present, in the release's order. A
 * release without profiles offers no template; no list here replaces one. */
export function creationTemplates(
  profiles: readonly BlueprintProfile[],
): CreationTemplate[] {
  return profiles.flatMap((profile) => {
    if (!Object.hasOwn(TEMPLATE_PRESENTATION, profile.id)) return [];
    const id = profile.id as CreationTemplateId;
    return [{ ...TEMPLATE_PRESENTATION[id], id, profile }];
  });
}

/** Keep the last known wishes until the catalog can reconcile them. An
 * unfinished read must never turn a retry into a request without wishes. */
export function restoredCreationProfiles(
  stored: StackConfig["creationProfiles"],
): StackConfig["creationProfiles"] {
  if (!stored) return undefined;
  return Object.fromEntries(
    Object.entries(stored).map(([id, entry]) => [
      id,
      {
        added: Array.isArray(entry?.added) ? [...entry.added] : [],
        ...(Array.isArray(entry?.allowedExpansion)
          ? { allowedExpansion: [...entry.allowedExpansion] }
          : {}),
      },
    ]),
  );
}

/** Only call this after the catalog has loaded. Keep individually chosen
 * goals and ask for review when a profile or its list of wishes changed. */
export function reconcileCreationProfiles(
  config: Pick<StackConfig, "creationProfiles">,
  profiles: readonly BlueprintProfile[],
  keepSubmittedWishes = false,
): boolean {
  const chosen = config.creationProfiles;
  if (!chosen) return false;
  let changed = false;
  for (const id of Object.keys(chosen) as CreationTemplateId[]) {
    const entry = chosen[id];
    if (keepSubmittedWishes && entry?.allowedExpansion) continue;
    const released = profiles.find((profile) => profile.id === id);
    if (!entry || !released) {
      delete chosen[id];
      changed = true;
    } else if (
      entry.allowedExpansion?.join() !== released.allowedExpansion.join()
    ) {
      // Older drafts kept only the added cards. Their first binding does
      // not mean the person's selections have changed.
      if (entry.allowedExpansion) changed = true;
      entry.allowedExpansion = [...released.allowedExpansion];
    }
  }
  return changed;
}

/** The colours a template shows in the current appearance. */
export function templateColors(
  template: CreationTemplate,
  dark: boolean,
): { surface: string; accent: string; onSurface: string } {
  const { palette } = template;
  if (!palette)
    return { surface: template.color, accent: template.color, onSurface: "#fff" };
  const colors = dark ? palette.dark : palette.light;
  return { ...colors, onSurface: colors.accent };
}

export interface TemplateSelection {
  /** Goal keys the template turns on, in card order. */
  goals: GoalConfigKey[];
  /** Template goals the current catalog cannot offer yet. */
  skipped: CreationGoalId[];
}

/** The server evaluates the whole selection, including reach and placement.
 * While a target is unknown, the release's standard start is the only offer.
 * A recommendation may never introduce a goal outside the named profile. */
function startGoals(
  profile: BlueprintProfile,
  evaluation?: ProStarterEvaluation,
): readonly string[] {
  if (evaluation?.id !== profile.id || !Array.isArray(evaluation.starts_with))
    return profile.standardGoals;
  if (profile.allGoals && evaluation.recommended_full)
    return evaluation.starts_with;
  return evaluation.starts_with.filter(
    (goal) =>
      profile.standardGoals.includes(goal) ||
      (!profile.allGoals && profile.expansion.includes(goal)),
  );
}

export function templateSelection(
  template: CreationTemplate,
  cards: CreationGoal[],
  standardStart = false,
  evaluation?: ProStarterEvaluation,
): TemplateSelection {
  const { profile } = template;
  // A named planned card can be shown as coming later without adding
  // anything to a standard start or storing a deferred wish.
  const namedPlan = (card: CreationGoal) =>
    card.availability === "planned" &&
    !profile.allGoals &&
    profile.goals.includes(card.id);
  const start = standardStart
    ? startGoals(profile, evaluation)
    : profile.goals;
  const wanted = (id: CreationGoalId) =>
    (!standardStart && profile.allGoals === true) || start.includes(id);
  // A planned use case joins only a profile whose release names it; "all"
  // means what the release can install.
  const eligible = (card: CreationGoal) =>
    (card.availability === "available" || (!standardStart && namedPlan(card))) &&
    !!card.question &&
    (!standardStart ||
      card.id !== "photos" ||
      card.catalog?.components.some((component) => installsService(component)));
  const goals = cards
    .filter((card) => eligible(card) && wanted(card.id))
    .flatMap((card) => (card.question ? [card.question.configKey] : []));
  const skipped = cards
    .filter(
      (card) =>
        (wanted(card.id) && !eligible(card)) ||
        (standardStart && namedPlan(card)),
    )
    .map((card) => card.id);
  return {
    goals:
      !standardStart && profile.allGoals ? [...goals, "everything"] : goals,
    skipped,
  };
}

const EMPTY: TemplateSelection = { goals: [], skipped: [] };

/** A template's own goals, without the "everything" marker. */
function ownGoals(selection: TemplateSelection | undefined): GoalConfigKey[] {
  return (selection ?? EMPTY).goals.filter((goal) => goal !== "everything");
}

/** The template's own set holds this goal. */
export function templateHolds(
  selection: TemplateSelection | undefined,
  goal: GoalConfigKey,
): boolean {
  return ownGoals(selection).includes(goal);
}

/** Every goal the template would select is selected. */
export function templateComplete(
  selection: TemplateSelection | undefined,
  selected: Partial<Record<GoalConfigKey, boolean>> | undefined,
): boolean {
  const own = ownGoals(selection);
  return own.length > 0 && own.every((goal) => selected?.[goal] === true);
}

/**
 * The profiles that are on: the ones the person switched on whose goals are
 * all still selected. A use case taken away by hand ends every profile that
 * holds it; adding another use case ends none.
 */
export function liveTemplates(
  switchedOn: readonly string[],
  selections: ReadonlyMap<CreationTemplateId, TemplateSelection>,
  selected: Partial<Record<GoalConfigKey, boolean>> | undefined,
): CreationTemplateId[] {
  return [...selections.keys()].filter(
    (id) =>
      switchedOn.includes(id) && templateComplete(selections.get(id), selected),
  );
}

export interface TemplateToggle {
  /** The profiles on after the click. */
  on: CreationTemplateId[];
  /** Goals to switch on, in card order. */
  select: GoalConfigKey[];
  /** Goals to switch off: the profile's own that no other profile holds. */
  deselect: GoalConfigKey[];
}

/**
 * One click on a profile. Switching it on selects exactly its fixed set;
 * switching it off removes its set except what another profile that is on
 * still holds, so profiles never undo each other.
 */
export function toggleTemplate(
  id: CreationTemplateId,
  live: readonly CreationTemplateId[],
  selections: ReadonlyMap<CreationTemplateId, TemplateSelection>,
): TemplateToggle {
  const selection = selections.get(id);
  if (!selection) return { on: [...live], select: [], deselect: [] };
  if (!live.includes(id)) {
    return { on: [...live, id], select: ownGoals(selection), deselect: [] };
  }
  const on = live.filter((other) => other !== id);
  const held = new Set(on.flatMap((other) => ownGoals(selections.get(other))));
  return {
    on,
    select: [],
    deselect: ownGoals(selection).filter((goal) => !held.has(goal)),
  };
}

/** The profiles that are on and hold a goal, in profile order. */
export function goalTemplates(
  goal: GoalConfigKey,
  live: readonly CreationTemplateId[],
  offered: readonly {
    template: CreationTemplate;
    selection: TemplateSelection;
  }[],
): CreationTemplate[] {
  return offered
    .filter(
      ({ template, selection }) =>
        live.includes(template.id) && templateHolds(selection, goal),
    )
    .map(({ template }) => template);
}

/** A conic ring split into equal parts, one per colour. */
export function ringGradient(colors: readonly string[]): string | undefined {
  if (colors.length === 0) return undefined;
  const share = 100 / colors.length;
  const stops = colors.map(
    (color, index) =>
      `${color} ${(index * share).toFixed(2)}% ${((index + 1) * share).toFixed(2)}%`,
  );
  return `conic-gradient(${stops.join(", ")})`;
}
