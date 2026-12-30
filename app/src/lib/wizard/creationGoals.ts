import { addOnCapability } from "./setup-decisions.js";
import type { SetupEvidence } from "./setup-result.js";
import type { GoalProgress } from "./goal-progress.js";
import type { PendingSavedSetup } from "#lib/creation/core/validation.js";
import { backendChoices } from "@kombiverselabs/ui/usecase";
import {
  installsService,
  type UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import {
  isPlannedUseCaseGoal,
  type BundleQuestionDefinition,
  type GoalConfigKey,
} from "./standardBundle.js";
import type {
  DashboardSurface,
  StackConfig,
  WorkloadBootstrapLevel,
} from "./types.js";
import type {
  ViewContextDetails,
  ViewContextFactKey,
} from "#lib/view-context.js";

/** Step 1's two stages: choose use cases, then configure the chosen ones. */
export type CreationStage = "pick" | "configure";

/** The homelab-wide answers each use-case card of the configuration reads. */
export interface CreationStackChoices {
  progress: GoalProgress;
  /** Shared with the last-step review, never persisted in the draft. */
  evidence?: SetupEvidence;
  editingGoal?: string;
  unresolved?: readonly PendingSavedSetup[];
  accessMode?: StackConfig["network"]["accessMode"];
  useCaseAccessEnabled?: boolean;
  /** The setup depth every use case starts with (the stack default). */
  bootstrapLevel: WorkloadBootstrapLevel;
  /** Existing stack. Its saved default may be different from the profile. */
  inheritsDepth?: boolean;
  /** A bare kit sets nothing up: every use case stays clean. */
  bare: boolean;
  /** Where the homelab is managed, when the process asks it. */
  dashboardSurface?: DashboardSurface;
  /** Home Assistant's own address, once the homelab's domain is known. */
  smartHomeAddress?: string;
  /** True when a prior "new" choice conflicts with a detected Home Assistant on the selected server. */
  smartHomeExistingConflict?: boolean;
}

/** Intent presentation only. Never use this to decide deployment eligibility.
 * Runtime facts come from the released catalog; the preview has its own snapshot.
 * Target choices: StackKits docs/use-case-expansion/portfolio.md.
 * Documents/Files stay together; Paperless is an add-on and Remote belongs
 * to Dev. Marketplace is optional and uses the released catalog.
 * Availability follows the pinned release catalog (owner decision 2026-10-07):
 * an intent without a Wizard question or a released application (Automation) stays Coming soon.
 */
export const CREATION_PORTFOLIO = [
  "photos",
  "files",
  "vault",
  "media",
  "smart-home",
  "dev",
  "mail",
  "game",
  "automation",
  "ai",
  "marketplace",
  // Planned (StackKits catalog `planned`, owner request 2026-12-27): a person
  // may choose Property Management as an intent; nothing installs it.
  "property",
] as const;
export type CreationGoalId = (typeof CREATION_PORTFOLIO)[number];

export interface CreationGoal {
  id: CreationGoalId;
  question?: BundleQuestionDefinition<GoalConfigKey>;
  catalog?: UseCaseCatalogView;
  /** `planned`: selectable as an intent, never installed or sent in a run. */
  availability: "available" | "planned" | "coming-soon";
}

/** A portfolio intent is available when the Wizard asks for it and the
 * release catalog builds it from an installing application with a native
 * alternative (its catalog maturity is present); everything else is
 * Coming soon. Beta and experimental use cases stay available and carry a
 * label (owner decision 2026-10-07), so a new release shows up on its own. */
export function creationGoals(
  questions: BundleQuestionDefinition<GoalConfigKey>[],
  catalog: Map<string, UseCaseCatalogView>,
): CreationGoal[] {
  // Intent alone cannot advertise a released application. A missing catalog
  // leaves Marketplace and other cards unavailable.
  const released = (id: CreationGoalId) =>
    backendChoices(catalog.get(id)).some(
      (component) =>
        component.kind === "application" &&
        component.maturity !== undefined &&
        component.realization !== "recorded" &&
        installsService(component),
    );
  return CREATION_PORTFOLIO.map((id) => {
    const question = questions.find((entry) => entry.configKey === id);
    return {
      id,
      question,
      catalog: catalog.get(id),
      availability:
        question && isPlannedUseCaseGoal(id)
          ? "planned"
          : question && released(id)
            ? "available"
            : "coming-soon",
    };
  });
}

/** Only advertised settings and backend identities can enter a real wizard run. */
export function supportsCreationChoice(
  catalog: UseCaseCatalogView | undefined,
  setting: string,
  value?: string | boolean,
): boolean {
  if (!catalog) return false;
  return catalog.settings.some(
    (entry) =>
      entry.id === setting &&
      (entry.kind !== "choice" ||
        value === undefined ||
        entry.options?.some((option) => option.id === value)),
  );
}

/** The default (primary) first, then the alternatives in catalog order. */
export { backendChoices } from "@kombiverselabs/ui/usecase";

/** A workload alternative (e.g. private-ai) can contain several apps.
 * The picker, the guide and the one-click action share its app default. */
export function defaultBackend(catalog?: UseCaseCatalogView) {
  const value = catalog?.settings.find(
    (setting) => setting.id === "backend",
  )?.default;
  return typeof value === "string" ? value : undefined;
}

export function selectedBackend(
  catalog?: UseCaseCatalogView,
  value?: string | boolean,
) {
  const choices = backendChoices(catalog);
  const selected = value ?? defaultBackend(catalog);
  return (
    choices.find((entry) => entry.id === selected) ??
    choices.find((entry) => entry.role === "primary") ??
    choices[0]
  );
}

/** Catalog ids and finite choices only; never wizard text or owner credentials. */
export function creationGoalContextFacts(
  cards: CreationGoal[],
  config: StackConfig,
): NonNullable<ViewContextDetails["facts"]> {
  const available = cards.filter((card) => card.availability === "available");
  // A planned use case is an intent only and stays out of the context.
  const selected = available.filter(
    (card) => card.question && config.goals?.[card.question.configKey] === true,
  );
  const facts: NonNullable<ViewContextDetails["facts"]> = {
    availableUseCases: available.map((card) => card.id).join("+") || "none",
    selectedUseCases: selected.map((card) => card.id).join("+") || "none",
  };
  const code = /^[a-z][a-z0-9_-]{0,63}$/;
  for (const card of available) {
    // Planned use cases are never available; this narrows the fact key.
    if (card.id === "property") continue;
    const values = config.useCaseSettings?.[card.id] ?? {};
    const backend = selectedBackend(card.catalog, values.backend);
    const tokens: string[] = [];
    const addOnApps: string[] = [];
    const modules = config.useCaseCapabilities?.[card.id];
    if (card.id === "mail" && modules?.["node-role"] === "stalwart")
      tokens.push("node-role:stalwart");
    else if (backend && code.test(backend.id)) tokens.push(`backend:${backend.id}`);
    for (const setting of card.catalog?.settings ?? []) {
      // Installing optional workloads explain choices such as Paperless for
      // invoices. Ignore arbitrary text, recorded choices and secret fields.
      if (
        setting.kind !== "toggle" ||
        setting.realization !== "install" ||
        !setting.workloadRef ||
        !code.test(setting.id)
      )
        continue;
      const module = card.catalog && addOnCapability(card.catalog, setting);
      const selection = module && modules?.[module.id];
      if (module && selection && code.test(module.id) &&
        (selection === "off" || selection === module.default.id ||
          selection === module.alternative?.id) && code.test(selection)) {
        tokens.push(`${module.id}:${selection}`);
      } else {
        const value = values[setting.id] ?? setting.default;
        if (typeof value === "boolean") tokens.push(`${setting.id}:${value}`);
      }
      // The release lists an optional workload as an add-on of its use case,
      // never as a use case of its own; the toggle installs its default app.
      const app = card.catalog?.addOns?.find(
        (addOn) => addOn.id === setting.workloadRef,
      )?.defaultAlternative;
      if (app && code.test(app)) addOnApps.push(`app:${app}`);
    }
    for (const app of card.catalog?.components ?? []) {
      if (
        app.kind === "application" &&
        app.realization !== "recorded" &&
        installsService(app) &&
        code.test(app.id)
      )
        tokens.push(`app:${app.id}`);
    }
    tokens.push(...addOnApps);
    // Facts have the bridge's existing 160-character bound. Keep whole ids;
    // current decisions precede additional catalog options within that bound.
    const bounded: string[] = [];
    for (const token of new Set(tokens)) {
      if ([...bounded, token].join("+").length <= 160) bounded.push(token);
    }
    const key: ViewContextFactKey =
      card.id === "smart-home" ? "smartHomeOptions" : `${card.id}Options`;
    if (bounded.length) facts[key] = bounded.join("+");
  }
  return facts;
}
