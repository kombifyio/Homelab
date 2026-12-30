/**
 * Which installed use case an application belongs to, so Services can offer
 * "Remove" through the use-case remove flow (`/stacks/{id}/use-cases/remove`)
 * of exactly that use case. The use-case configuration of each StackKit lists
 * its use cases with their workload refs; an application matches a use case
 * by its use-case id, its workload ref, or a runtime name that starts with the
 * workload ref (`<workload>-<node>`).
 */
import {
  getUseCaseConfiguration,
  type InstalledUseCaseConfiguration,
} from "#lib/api/useCaseConfiguration.js";
import type { ServiceApplication } from "#lib/api/services.js";
import { removeUseCasesHref } from "#lib/server-links.js";
import { tr } from "#lib/i18n.svelte.js";

/** Installed use cases per StackKit; a StackKit whose read failed is absent. */
export type InstalledUseCasesByStack = ReadonlyMap<
  string,
  readonly InstalledUseCaseConfiguration[]
>;

/** Reads the installed use cases of every given StackKit; never throws. */
export async function loadInstalledUseCases(
  stackIds: readonly string[],
  signal?: AbortSignal,
): Promise<InstalledUseCasesByStack> {
  const unique = [...new Set(stackIds.filter(Boolean))];
  const results = await Promise.allSettled(
    unique.map(async (stackId) => ({
      stackId,
      view: await getUseCaseConfiguration(stackId, signal),
    })),
  );
  return new Map(
    results.flatMap((result) =>
      result.status === "fulfilled"
        ? [[result.value.stackId, result.value.view.use_cases] as const]
        : [],
    ),
  );
}

function normalized(value: string | null | undefined): string {
  return (value ?? "").trim().toLowerCase();
}

/** The names an application and its components are known by. */
export function applicationIdentities(
  application: Pick<ServiceApplication, "application_key" | "components">,
): string[] {
  return [
    application.application_key,
    ...application.components.flatMap((component) => [
      component.application_key ?? "",
      component.service_key,
      component.name,
    ]),
  ];
}

/**
 * The use case that installs an application with these identities, or
 * undefined. An exact id or workload match wins over a runtime-name prefix;
 * among prefixes the longest workload ref wins.
 */
export function owningUseCase(
  useCases: readonly InstalledUseCaseConfiguration[],
  identities: readonly (string | null | undefined)[],
): InstalledUseCaseConfiguration | undefined {
  const names = identities.map(normalized).filter(Boolean);
  if (names.length === 0) return undefined;
  const exact = useCases.find(
    (useCase) =>
      names.includes(normalized(useCase.id)) ||
      useCase.workloads.some((workload) =>
        names.includes(normalized(workload.workload_ref)),
      ),
  );
  if (exact) return exact;
  let best: { useCase: InstalledUseCaseConfiguration; length: number } | null =
    null;
  for (const useCase of useCases) {
    for (const workload of useCase.workloads) {
      const ref = normalized(workload.workload_ref);
      if (!ref || !names.some((name) => name.startsWith(`${ref}-`))) continue;
      if (!best || ref.length > best.length) {
        best = { useCase, length: ref.length };
      }
    }
  }
  return best?.useCase;
}

/** The "Remove" offer of one application: where it leads, or why not. */
export interface ApplicationRemoval {
  href?: string;
  disabledReason?: string;
}

/**
 * "Remove" for an application of a StackKit. An own application removes on
 * its own page; an application of an installed use case opens that use
 * case's remove flow. While the use cases of its StackKit are unknown the
 * remove flow opens without a preselection and the owner picks there.
 */
export function applicationRemoval(args: {
  stackId: string | undefined;
  identities: readonly (string | null | undefined)[];
  installed: InstalledUseCasesByStack | null;
  ownApplicationHref?: string;
}): ApplicationRemoval {
  if (args.ownApplicationHref) return { href: args.ownApplicationHref };
  const stackId = args.stackId?.trim();
  if (!stackId) {
    return { disabledReason: tr("ui.services.removeNotUseCase") };
  }
  const base = removeUseCasesHref(stackId);
  const useCases = args.installed?.get(stackId);
  if (!useCases) return { href: base };
  const owner = owningUseCase(useCases, args.identities);
  if (!owner) return { disabledReason: tr("ui.services.removeNotUseCase") };
  if (!owner.workloads.some((workload) => workload.removal_eligible)) {
    return { disabledReason: tr("ui.services.removeNotEligible") };
  }
  return { href: `${base}?use-case=${encodeURIComponent(owner.id)}` };
}
