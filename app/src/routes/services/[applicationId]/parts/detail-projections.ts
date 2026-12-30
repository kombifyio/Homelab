import { replaceState } from "$app/navigation";
import { listJobs, type JobDetail } from "#lib/api/jobs.js";
import type {
  CanonicalService,
  ServiceApplication,
} from "#lib/api/services.js";
import { applicationEntryUrl } from "#lib/dashboard/homelab-model.js";
import {
  openServiceUrl,
  serviceCardLogo,
  serviceOpenUrl,
  type GovernedServiceAction,
} from "#lib/service-card-adapter.js";
import { buildConnectDevicesConfig } from "#lib/services/application-access.js";
import {
  applicationActionLines,
  applicationCardActions,
  componentCardActions,
  type ApplicationAction,
} from "#lib/services/application-actions.js";
import { logsTarget } from "#lib/services/application-card.js";
import { isDatabaseMove } from "#lib/services/database-move.js";
import type { ServiceActionTracker } from "#lib/services/service-action-tracker.svelte.js";
import { filterApplicationJobs, type TabId } from "./detail-helpers.js";

export function replaceTabInLocation(next: TabId): void {
  const url = new URL(location.href);
  if (next === "overview") url.searchParams.delete("tab");
  else url.searchParams.set("tab", next);
  if (next !== "logs") url.searchParams.delete("component");
  void replaceState(url, {});
}

export function replaceLogComponentInLocation(id: string): void {
  const url = new URL(location.href);
  url.searchParams.set("component", id);
  void replaceState(url, {});
}

/** `?adopt=<component>`: the open "Stack it" review, so sign-in returns to it. */
export function adoptParamInLocation(): string | null {
  return new URL(location.href).searchParams.get("adopt");
}

export function replaceAdoptParamInLocation(id: string | null): void {
  const url = new URL(location.href);
  if (id) url.searchParams.set("adopt", id);
  else url.searchParams.delete("adopt");
  void replaceState(url, {});
}

export function consumeTerminalParamInLocation(): boolean {
  if (typeof location === "undefined") return false;
  const url = new URL(location.href);
  if (url.searchParams.get("terminal") !== "1") return false;
  url.searchParams.delete("terminal");
  void replaceState(url, {});
  return true;
}

/** A database move states its own progress and result in its own row. */
export function buildActionLines(
  application: ServiceApplication | null,
  tracker: ServiceActionTracker,
  actionError: string | null,
) {
  if (!application) return [];
  return applicationActionLines(application, tracker, actionError).filter(
    (line) =>
      !isDatabaseMove(
        application.components.find((c) => c.id === line.componentId),
        line.job,
      ),
  );
}

export function resolveApplicationLogo(application: ServiceApplication | null) {
  if (!application) return { domain: "", src: undefined };
  return serviceCardLogo(
    application.catalog ?? application.components[0]?.catalog,
    application.application_key,
    [application.application_key, application.display_name],
  );
}

export function resolveLogComponent(
  application: ServiceApplication | null,
  logComponentId: string,
): CanonicalService | undefined {
  if (!application) return undefined;
  return (
    application.components.find(
      (component) => component.id === logComponentId,
    ) ??
    logsTarget(application) ??
    application.components[0]
  );
}

export function resolveConnectGuide(
  application: ServiceApplication | null,
  baseOpenUrl: string | undefined,
  effectiveCatalog: ServiceApplication["catalog"],
) {
  if (!application) return undefined;
  return buildConnectDevicesConfig({
    url: baseOpenUrl,
    catalog: effectiveCatalog,
    members: application.components,
    applicationKey: application.application_key,
  });
}

export function buildHeroActions(
  application: ServiceApplication | null,
  tracker: ServiceActionTracker,
  callbacks: {
    onLogs: (target: CanonicalService) => void;
    onRun: (action: ApplicationAction) => void;
    onAdopt: (target: CanonicalService) => void;
  },
) {
  if (!application) return [];
  return applicationCardActions(application, tracker, {
    onLogs: callbacks.onLogs,
    onRun: callbacks.onRun,
    onAdopt: callbacks.onAdopt,
    onOpen: (url) => openServiceUrl({ url }),
  });
}

export function buildComponentActions(
  component: CanonicalService,
  tracker: ServiceActionTracker,
  callbacks: {
    onAction: (action: GovernedServiceAction) => void;
    onAdopt: () => void;
  },
) {
  const url = applicationEntryUrl(
    [component],
    serviceOpenUrl({
      open_url:
        typeof component.access.url === "string"
          ? component.access.url
          : undefined,
    }),
  );
  return componentCardActions(component, tracker, {
    onAction: callbacks.onAction,
    onAdopt: callbacks.onAdopt,
    onOpen: url ? () => openServiceUrl({ url }) : undefined,
  });
}

export async function fetchApplicationJobs(
  application: ServiceApplication,
): Promise<JobDetail[]> {
  const ids = new Set(application.components.map((component) => component.id));
  const result = await listJobs({
    kitDeploymentId: application.kit_deployment_id,
    limit: 100,
  });
  return filterApplicationJobs(result.items, ids);
}
