/**
 * A use case's onboarding as the pinned StackKits release declares it:
 * templates (ready-made starts) and first steps (what gets the use case into
 * real use after the rollout). Both come from the release catalog
 * (`templates`, `first_steps` on GET /api/v1/stackkits/use-cases). A release
 * from before StackKits declared them has neither, and every reader here
 * treats that as "no onboarding", never as an error.
 */
import type {
  UseCaseCatalogResponse,
  UseCaseCatalogView,
} from "@kombiverselabs/ui/usecase";
import type { ServiceClient } from "#lib/api/services.js";

/** Copy in both product languages; other locales read `en`. */
export interface UseCaseCopy {
  de: string;
  en: string;
}

export interface UseCaseTemplate {
  id: string;
  label: UseCaseCopy;
  summary: UseCaseCopy;
  /** Component id of the backend the template starts with. */
  alternative: string;
  /** Start values of declared settings: a bool (toggle) or an option id. */
  settings: Record<string, string | boolean>;
  /** First steps the template preselects. */
  firstSteps: string[];
  recommended: boolean;
}

export const FIRST_STEP_KINDS = [
  "install_client",
  "connect_backup",
  "import_from",
  "invite_household",
  "show_on_screen",
] as const;
export type UseCaseFirstStepKind = (typeof FIRST_STEP_KINDS)[number];

export interface UseCaseFirstStep {
  id: string;
  kind: UseCaseFirstStepKind;
  label: UseCaseCopy;
  summary: UseCaseCopy;
  /** Backends (component ids) the step applies to. */
  alternatives: string[];
  /** Kubi can do it through the use case's admitted operations. */
  agent: boolean;
  optional: boolean;
  /** The derived predicate that ticks it off. */
  completion: string;
  source?: string;
}

export interface UseCaseOnboarding {
  templates: UseCaseTemplate[];
  firstSteps: UseCaseFirstStep[];
  /** Official clients per application id, from the same release. */
  clients: Record<string, ServiceClient[]>;
}

/** The guided setup question that holds the chosen first steps. */
export const FIRST_STEPS_QUESTION = "first-steps";
/** The setup answer that remembers the template the person picked. */
export const TEMPLATE_ANSWER = "template";

const EMPTY: UseCaseOnboarding = { templates: [], firstSteps: [], clients: {} };
const ID = /^[a-z][a-z0-9-]+$/;
const CLIENT_PLATFORMS = ["android", "ios", "windows", "macos", "linux"];

type OnboardingCarrier = UseCaseCatalogView & {
  onboarding?: UseCaseOnboarding;
};

/** The onboarding of a catalog view; empty when the release declares none. */
export function useCaseOnboarding(
  view: UseCaseCatalogView | undefined,
): UseCaseOnboarding {
  return (view as OnboardingCarrier | undefined)?.onboarding ?? EMPTY;
}

/** Text of a copy pair for the page locale, `en` for every other locale. */
export function copyText(copy: UseCaseCopy, locale: string): string {
  return locale.toLowerCase().startsWith("de") ? copy.de : copy.en;
}

/** The given step ids that apply to `alternative`, in catalog order. */
export function firstStepsFor(
  onboarding: UseCaseOnboarding,
  alternative: string | undefined,
  ids: readonly string[],
): UseCaseFirstStep[] {
  if (!alternative) return [];
  return onboarding.firstSteps.filter(
    (step) => ids.includes(step.id) && step.alternatives.includes(alternative),
  );
}

/** Every step that applies to `alternative`. */
export function applicableFirstSteps(
  onboarding: UseCaseOnboarding,
  alternative: string | undefined,
): UseCaseFirstStep[] {
  if (!alternative) return [];
  return onboarding.firstSteps.filter((step) =>
    step.alternatives.includes(alternative),
  );
}

/**
 * The preselection for `alternative`: that of the given template when it
 * starts with this backend, then the recommended template's, otherwise every
 * applicable step. The backend resolves the same default
 * (stackkitrelease.UseCase.DefaultFirstStepIDs).
 */
export function defaultFirstStepIds(
  onboarding: UseCaseOnboarding,
  alternative: string | undefined,
  templateId?: string,
): string[] {
  const template =
    onboarding.templates.find(
      (entry) => entry.id === templateId && entry.alternative === alternative,
    ) ??
    onboarding.templates.find(
      (entry) => entry.recommended && entry.alternative === alternative,
    );
  const steps = template
    ? firstStepsFor(onboarding, alternative, template.firstSteps)
    : applicableFirstSteps(onboarding, alternative);
  return steps.map((step) => step.id);
}

/** Attach the onboarding facts of a catalog response to its views. */
export function attachOnboarding(
  views: Map<string, UseCaseCatalogView>,
  data: UseCaseCatalogResponse | undefined,
): Map<string, UseCaseCatalogView> {
  const raw = (data ?? {}) as unknown as Record<string, unknown>;
  const clients = applicationClients(raw.applications);
  const entries = Array.isArray(raw.use_cases) ? raw.use_cases : [];
  for (const entry of entries) {
    const record = (entry ?? {}) as Record<string, unknown>;
    const view = views.get(text(record.id)) as
      | OnboardingCarrier
      | undefined;
    if (!view) continue;
    const firstSteps = list(record.first_steps)
      .map(firstStep)
      .filter((step): step is UseCaseFirstStep => step !== undefined)
      .slice(0, 4);
    const templates = list(record.templates)
      .map(template)
      .filter((entry): entry is UseCaseTemplate => entry !== undefined);
    const backends = new Set(
      (view.components ?? [])
        .filter((component) =>
          ["primary", "alternative"].includes(component.role),
        )
        .map((component) => component.id),
    );
    view.onboarding = {
      templates: templates.filter((entry) => backends.has(entry.alternative)),
      firstSteps,
      clients: Object.fromEntries(
        Object.entries(clients).filter(([id]) => backends.has(id)),
      ),
    };
  }
  return views;
}

function text(value: unknown): string {
  return typeof value === "string" ? value : "";
}

function list(value: unknown): unknown[] {
  return Array.isArray(value) ? value : [];
}

function copy(value: unknown): UseCaseCopy | undefined {
  const record = (value ?? {}) as Record<string, unknown>;
  const de = typeof record.de === "string" ? record.de.trim() : "";
  const en = typeof record.en === "string" ? record.en.trim() : "";
  return de && en ? { de, en } : undefined;
}

function ids(value: unknown): string[] {
  return list(value).filter(
    (id): id is string => typeof id === "string" && ID.test(id),
  );
}

function template(value: unknown): UseCaseTemplate | undefined {
  const record = (value ?? {}) as Record<string, unknown>;
  const label = copy(record.label);
  const summary = copy(record.summary);
  const id = text(record.id);
  const alternative = text(record.alternative);
  if (!label || !summary || !ID.test(id) || !ID.test(alternative))
    return undefined;
  const settings: Record<string, string | boolean> = {};
  const rawSettings = (record.settings ?? {}) as Record<string, unknown>;
  for (const [key, setting] of Object.entries(rawSettings)) {
    if (typeof setting === "string" || typeof setting === "boolean")
      settings[key] = setting;
  }
  return {
    id,
    label,
    summary,
    alternative,
    settings,
    firstSteps: ids(record.firstSteps),
    recommended: record.recommended === true,
  };
}

function firstStep(value: unknown): UseCaseFirstStep | undefined {
  const record = (value ?? {}) as Record<string, unknown>;
  const label = copy(record.label);
  const summary = copy(record.summary);
  const id = text(record.id);
  const kind = FIRST_STEP_KINDS.find((entry) => entry === record.kind);
  const alternatives = ids(record.alternatives);
  if (!label || !summary || !ID.test(id) || !kind || alternatives.length === 0)
    return undefined;
  return {
    id,
    kind,
    label,
    summary,
    alternatives,
    agent: record.agent === true,
    optional: record.optional !== false,
    completion: typeof record.completion === "string" ? record.completion : "",
    source: typeof record.source === "string" ? record.source : undefined,
  };
}

function applicationClients(value: unknown): Record<string, ServiceClient[]> {
  const result: Record<string, ServiceClient[]> = {};
  for (const entry of list(value)) {
    const record = (entry ?? {}) as Record<string, unknown>;
    const id = typeof record.id === "string" ? record.id : "";
    const clients = list(record.clients).flatMap((raw) => {
      const item = (raw ?? {}) as Record<string, unknown>;
      const url = typeof item.url === "string" ? item.url : "";
      if (
        !url.startsWith("https://") ||
        !CLIENT_PLATFORMS.includes(text(item.platform)) ||
        (item.kind !== "store" && item.kind !== "download")
      )
        return [];
      return [{ platform: item.platform, kind: item.kind, url } as ServiceClient];
    });
    if (id && clients.length > 0) result[id] = clients;
  }
  return result;
}
