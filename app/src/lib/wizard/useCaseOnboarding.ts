/**
 * A use case's Homelab onboarding as the pinned StackKits release declares
 * it: templates (ready-made starts) and the official clients of its
 * applications. Both come from the release catalog (`templates`,
 * `applications` on GET /api/v1/stackkits/use-cases). The first steps (what
 * gets the use case into real use after the rollout) are the shared package's
 * `view.firstSteps`, parsed once by `catalogViewsFromResponse`. A release
 * from before StackKits declared them has none, and every reader here treats
 * that as "no onboarding", never as an error.
 */
import {
  applicableFirstSteps,
  type UseCaseCatalogResponse,
  type UseCaseCatalogView,
  type UseCaseCopy,
  type UseCaseFirstStep,
} from "@kombiverselabs/ui/usecase";
import type { ServiceClient } from "#lib/api/services.js";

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

export interface UseCaseOnboarding {
  templates: UseCaseTemplate[];
  /** Official clients per application id, from the same release. */
  clients: Record<string, ServiceClient[]>;
}

/** The guided setup question that holds the chosen first steps. */
export const FIRST_STEPS_QUESTION = "first-steps";
/** The setup answer that remembers the template the person picked. */
export const TEMPLATE_ANSWER = "template";

const EMPTY: UseCaseOnboarding = { templates: [], clients: {} };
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

/**
 * The first steps this home can offer. Kubi alone brings photos over and puts
 * an album on the TV, and needs a kombify account for it: an AI of your own
 * answers questions but runs no actions (docs/ai/local-ai.md). Without an
 * account (`kubi` false) these two stay away; the other steps are the
 * person's own.
 */
export function offeredFirstSteps(
  steps: readonly UseCaseFirstStep[],
  kubi: boolean,
): UseCaseFirstStep[] {
  return steps.filter(
    (step) =>
      kubi ||
      !step.agent ||
      (step.kind !== "import_from" && step.kind !== "show_on_screen"),
  );
}

/** The given step ids that apply to `alternative`, in catalog order. */
export function firstStepsFor(
  steps: readonly UseCaseFirstStep[],
  alternative: string | undefined,
  ids: readonly string[],
): UseCaseFirstStep[] {
  return applicableFirstSteps(steps, alternative).filter((step) =>
    ids.includes(step.id),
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
  steps: readonly UseCaseFirstStep[],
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
  const chosen = template
    ? firstStepsFor(steps, alternative, template.firstSteps)
    : applicableFirstSteps(steps, alternative);
  return chosen.map((step) => step.id);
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
    const view = views.get(text(record.id)) as OnboardingCarrier | undefined;
    if (!view) continue;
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
      return [
        { platform: item.platform, kind: item.kind, url } as ServiceClient,
      ];
    });
    if (id && clients.length > 0) result[id] = clients;
  }
  return result;
}
