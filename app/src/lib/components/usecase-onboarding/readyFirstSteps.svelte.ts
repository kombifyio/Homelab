/**
 * The first steps of the use cases a rollout just made ready (owner-approved
 * concept "Anwendungsfall-Onboarding"), as Homelab's completion screens hand
 * them to the shared `UseCaseFirstSteps`. The run recorded, per use case, the
 * backend it installed and the first steps the person chose
 * (wizard.use_case_onboarding in the homelab intent); the pinned release
 * catalog supplies their words (`view.firstSteps`) and the app's official
 * clients. A step Kubi can do is handed to Kubi; a phone step shows the app
 * as a QR code; every step can wait. The same steps reach Cloud and Kubi
 * through the homelab.on_use_case_ready event, so nothing here is the only
 * way in.
 */
import { encode } from "uqr";
import {
  chosenFirstSteps,
  type UseCaseFirstStep,
  type UseCaseFirstStepItem,
} from "@kombiverselabs/ui/usecase";
import { getHomelab } from "#lib/api/homelab.js";
import {
  loadUseCaseCatalog,
  type UseCaseCatalogView,
} from "#lib/api/useCaseCatalog.js";
import type { ServiceClient } from "#lib/api/services.js";
import { companion } from "#lib/companion/ask.svelte.js";
import { tr } from "#lib/i18n.svelte.js";
import { firstStepWords, useCaseTitle } from "#lib/wizard/creationGoalText.js";
import { authStore } from "#lib/stores/auth.svelte.js";
import {
  offeredFirstSteps,
  useCaseOnboarding,
} from "#lib/wizard/useCaseOnboarding.js";

export interface ReadyUseCase {
  slug: string;
  title: string;
  /** The application the run installed, by name; empty when unknown. */
  app: string;
  /** The declared steps of the use case, for the page locale at render. */
  declared: UseCaseFirstStep[];
  /** The step ids the person chose. */
  chosen: string[];
  clients: ServiceClient[];
}

/**
 * The use cases of `stackId` whose recorded onboarding chose first steps,
 * only those `runId` added when given.
 */
export async function loadReadyUseCases(
  stackId: string,
  runId = "",
): Promise<ReadyUseCase[]> {
  // Read before the first await, so the calling effect follows it.
  const kubi = !authStore.withoutAccount;
  const [home, catalog] = await Promise.all([
    getHomelab().catch(() => null),
    loadUseCaseCatalog().catch(() => new Map<string, UseCaseCatalogView>()),
  ]);
  const wizard = (home?.homelab?.intent?.wizard ?? {}) as Record<
    string,
    unknown
  >;
  const recorded = (wizard.use_case_onboarding ?? {}) as Record<
    string,
    unknown
  >;
  const ready: ReadyUseCase[] = [];
  for (const [slug, raw] of Object.entries(recorded).sort(([a], [b]) =>
    a.localeCompare(b),
  )) {
    const entry = (raw ?? {}) as Record<string, unknown>;
    if (entry.stack_id !== stackId || (runId && entry.run_id !== runId))
      continue;
    const view = catalog.get(slug);
    const declared = offeredFirstSteps(view?.firstSteps ?? [], kubi);
    const chosen = Array.isArray(entry.first_steps)
      ? entry.first_steps.flatMap((step) => {
          const id = (step as { id?: unknown } | null)?.id;
          return typeof id === "string" ? [id] : [];
        })
      : [];
    if (!declared.some((step) => chosen.includes(step.id))) continue;
    const alternative =
      typeof entry.alternative === "string" ? entry.alternative : "";
    ready.push({
      slug,
      title: useCaseTitle(slug),
      app:
        view?.components.find((component) => component.id === alternative)
          ?.name ?? "",
      declared,
      chosen,
      clients: useCaseOnboarding(view).clients[alternative] ?? [],
    });
  }
  return ready;
}

/** What the person did with the steps on this screen: handed to Kubi, put
 * off, or opened as a QR code. Nothing here ticks a step off; that comes from
 * the host's facts. */
export class FirstStepChoices {
  handed = $state<Record<string, boolean>>({});
  later = $state<Record<string, boolean>>({});
  openQr = $state("");

  key(useCase: ReadyUseCase, step: { id: string }) {
    return `${useCase.slug}/${step.id}`;
  }

  /** The chosen steps as the shared list shows them, in `locale`. */
  items(useCase: ReadyUseCase, locale: string): UseCaseFirstStepItem[] {
    const declared = useCase.declared.map((step) =>
      firstStepWords(useCase.slug, step),
    );
    return chosenFirstSteps(declared, useCase.chosen, locale).map((step) => ({
      ...step,
      // Kubi needs a kombify account; without one the step is the person's own.
      agent: step.agent && !authStore.withoutAccount,
      later: Boolean(this.later[this.key(useCase, step)]),
    }));
  }

  toggleLater(useCase: ReadyUseCase, step: UseCaseFirstStepItem) {
    const id = this.key(useCase, step);
    this.later[id] = !this.later[id];
  }

  toggleQr(useCase: ReadyUseCase, step: UseCaseFirstStepItem) {
    const id = this.key(useCase, step);
    this.openQr = this.openQr === id ? "" : id;
  }

  handToKubi(useCase: ReadyUseCase, steps: UseCaseFirstStepItem[]) {
    const open = steps.filter(
      (step) => step.agent && !this.handed[this.key(useCase, step)],
    );
    if (open.length === 0) return;
    const prompt =
      open.length === 1
        ? tr("useCaseFirstSteps.kubiPrompt", {
            useCase: useCase.title,
            step: open[0]!.label,
            summary: open[0]!.summary,
          })
        : tr("useCaseFirstSteps.kubiPromptAll", {
            useCase: useCase.title,
            steps: open.map((step) => step.label).join(", "),
          });
    if (!companion.ask(prompt)) return;
    for (const step of open) {
      const id = this.key(useCase, step);
      this.handed[id] = true;
      delete this.later[id];
    }
  }

  /** "Leave all to Kubi": every step Kubi can do that is not put off. */
  handAllToKubi(ready: ReadyUseCase[], locale: string) {
    for (const useCase of ready)
      this.handToKubi(
        useCase,
        this.items(useCase, locale).filter((step) => !step.later),
      );
  }

  /** Kubi is here and one step it can do is neither handed nor put off. */
  anyAgentOpen(ready: ReadyUseCase[]) {
    return (
      companion.available &&
      ready.some((useCase) =>
        useCase.declared.some(
          (step) =>
            step.agent &&
            useCase.chosen.includes(step.id) &&
            !this.handed[this.key(useCase, step)] &&
            !this.later[this.key(useCase, step)],
        ),
      )
    );
  }
}

/** A phone step offers the app's store pages as QR codes. */
export function phoneStep(step: UseCaseFirstStepItem) {
  return step.kind === "connect_backup" || step.kind === "install_client";
}

/** One store client per phone platform, Android first. */
export function storeClients(clients: ServiceClient[]) {
  return ["android", "ios"].flatMap((platform) => {
    const client =
      clients.find(
        (entry) => entry.platform === platform && entry.kind === "store",
      ) ?? clients.find((entry) => entry.platform === platform);
    return client ? [client] : [];
  });
}

export function platformLabel(client: ServiceClient) {
  return client.platform === "ios"
    ? tr("useCaseFirstSteps.platform.ios")
    : tr("useCaseFirstSteps.platform.android");
}

export function qrPath(url: string) {
  const { data, size } = encode(url, { border: 2 });
  let path = "";
  data.forEach((row, y) =>
    row.forEach((dark, x) => {
      if (dark) path += `M${x} ${y}h1v1h-1z`;
    }),
  );
  return { size, path };
}
