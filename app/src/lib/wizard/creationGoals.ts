import { backendChoices } from "@kombiverselabs/ui/usecase";
import {
  installsService,
  type UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import type {
  BundleQuestionDefinition,
  GoalConfigKey,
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
  /** The setup depth every use case starts with (the stack default). */
  bootstrapLevel: WorkloadBootstrapLevel;
  /** A bare kit sets nothing up: every use case stays clean. */
  bare: boolean;
  /** Where the homelab is managed, when the process asks it. */
  dashboardSurface?: DashboardSurface;
  /** Home Assistant's own address, once the homelab's domain is known. */
  smartHomeAddress?: string;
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
] as const;
export type CreationGoalId = (typeof CREATION_PORTFOLIO)[number];

export interface CreationGoal {
  id: CreationGoalId;
  question?: BundleQuestionDefinition<GoalConfigKey>;
  catalog?: UseCaseCatalogView;
  availability: "available" | "coming-soon";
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
  return CREATION_PORTFOLIO.map((id) => ({
    id,
    question: questions.find((entry) => entry.configKey === id),
    catalog: catalog.get(id),
    availability:
      questions.some((question) => question.configKey === id) && released(id)
        ? "available"
        : "coming-soon",
  }));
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

export function selectedBackend(
  catalog?: UseCaseCatalogView,
  value?: string | boolean,
) {
  const choices = backendChoices(catalog);
  return (
    choices.find((entry) => entry.id === value) ??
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
  const selected = cards.filter(
    (card) => card.question && config.goals?.[card.question.configKey] === true,
  );
  const facts: NonNullable<ViewContextDetails["facts"]> = {
    availableUseCases: available.map((card) => card.id).join("+") || "none",
    selectedUseCases: selected.map((card) => card.id).join("+") || "none",
  };
  const code = /^[a-z][a-z0-9_-]{0,63}$/;
  for (const card of available) {
    const values = config.useCaseSettings?.[card.id] ?? {};
    const backend = selectedBackend(card.catalog, values.backend);
    const tokens: string[] = [];
    const addOnApps: string[] = [];
    if (backend && code.test(backend.id)) tokens.push(`backend:${backend.id}`);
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
      const value = values[setting.id] ?? setting.default;
      if (typeof value === "boolean") tokens.push(`${setting.id}:${value}`);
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
    for (const token of [...new Set(tokens)]) {
      if ([...bounded, token].join("+").length <= 160) bounded.push(token);
    }
    const key: ViewContextFactKey =
      card.id === "smart-home" ? "smartHomeOptions" : `${card.id}Options`;
    if (bounded.length) facts[key] = bounded.join("+");
  }
  return facts;
}
