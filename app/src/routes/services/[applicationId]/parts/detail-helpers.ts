import type { JobDetail } from "#lib/api/jobs.js";
import type {
  ApplicationVersionOffer,
  CanonicalService,
  ServiceApplication,
} from "#lib/api/services.js";
import { applicationEntryUrl } from "#lib/dashboard/homelab-model.js";
import { formatDateTime, stateLabel, tr } from "#lib/i18n.svelte.js";
import { serviceOpenUrl } from "#lib/service-card-adapter.js";
import { containerTerminalTarget } from "#lib/services/application-access.js";
import { actionLabel } from "#lib/services/application-actions.js";
import {
  applicationOwnership,
  applicationVersion,
  updateTarget,
} from "#lib/services/application-card.js";
import { recordedUpdateAction } from "#lib/services/database-move.js";
import {
  ownApplicationComponents,
  ownApplicationImage,
} from "#lib/services/own-application.js";
import {
  applicationUpdateOutcome,
  applicationUpdateOutcomeText,
  type ServiceActionTracker,
} from "#lib/services/service-action-tracker.svelte.js";
import {
  applicationRemoval,
  type InstalledUseCasesByStack,
} from "#lib/services/use-case-owner.js";

export type TabId =
  | "overview"
  | "components"
  | "logs"
  | "activity"
  | "settings";

export const TABS: readonly TabId[] = [
  "overview",
  "components",
  "logs",
  "activity",
  "settings",
];

export interface RecordedActivity {
  loading: boolean;
  loaded: boolean;
  error: string | null;
  jobs: JobDetail[];
}

export interface ActivityRow {
  id: string;
  title: string;
  state: string;
  time: string;
  detail?: string;
  session: boolean;
}

export interface ContainerTerminalTarget {
  serverId: string;
  serverName: string;
  container: string;
}

export interface AdoptionState {
  service: CanonicalService;
  release: boolean;
}

export interface AccessUrlEntry {
  component: CanonicalService;
  displayUrl: string;
  url: string;
}

export interface TerminalTargetEntry {
  component: CanonicalService;
  serverId: string;
  container: string;
}

export function parseTab(value: string | null): TabId {
  return TABS.find((candidate) => candidate === value) ?? "overview";
}

/**
 * An app StackKits runs as an own application has no catalog version fact;
 * its running image tag is the version (a digest-pinned image has none).
 */
export function extractOwnVersion(
  application: ServiceApplication | null,
): string | undefined {
  const [own] = ownApplicationComponents(application?.components ?? []);
  const image = own ? ownApplicationImage(own) : "";
  if (!image || image.includes("@")) return undefined;
  const tag = image.slice(image.lastIndexOf("/") + 1).split(":")[1];
  return tag || undefined;
}

export function isOwnApplicationOnly(
  application: ServiceApplication | null,
): boolean {
  return Boolean(application?.components.some((c) => c.own_application));
}

/**
 * "Remove" of an application of the homelab: the remove flow of the use
 * case that installed it. An own application removes in its own panel on
 * the overview; a container outside the homelab has nothing to remove.
 */
export function resolveApplicationRemoval(
  application: ServiceApplication | null,
  ownApplicationOnly: boolean,
  installedUseCases: InstalledUseCasesByStack | null,
) {
  if (!application || ownApplicationOnly) return undefined;
  if (applicationOwnership(application) === "observed") return undefined;
  return applicationRemoval({
    stackId: application.kit_deployment_id,
    identities: [
      application.application_key,
      ...application.components.flatMap((component) => [
        component.application_key,
        component.service_key,
        component.name,
      ]),
    ],
    installed: installedUseCases,
  });
}

/**
 * A newer version the owner may pick behind "Show newer versions": every
 * version of the same major while the setting asks or updates automatically, only
 * the security fix while updates arrive with StackKits releases. The
 * server re-checks the same policy.
 */
export function isVersionUpdatable(
  application: ServiceApplication | null,
  offer: ApplicationVersionOffer,
): boolean {
  if (!application || !offer.digest || !updateTarget(application)) {
    return false;
  }
  const facts = applicationVersion(application);
  if (facts?.update_mode !== "application_update") return false;
  // A major version moves only with a StackKits release.
  if (offer.recommendation?.step === "major") return false;
  if (facts.update_setting === "with_stackkits_releases") {
    return facts.security_fix?.version === offer.version;
  }
  return true;
}

// What became of the automatic repair, once per application however many of
// its components are down.
export function resolveRepairNotice(
  application: ServiceApplication | null,
): string | undefined {
  const refusals = (application?.components ?? []).flatMap(
    (component) => component.health.repair_refusal ?? [],
  );
  if (refusals.length === 0) return undefined;
  return refusals.includes("permission")
    ? tr("ui.serviceDetail.health.repairNotPermitted")
    : tr("ui.serviceDetail.health.repairFailed");
}

export function receiptOf(job: JobDetail): Record<string, unknown> | undefined {
  const result = job.result;
  if (!result || typeof result !== "object") return undefined;
  const receipt = (result as Record<string, unknown>).service_action_receipt;
  return receipt && typeof receipt === "object"
    ? (receipt as Record<string, unknown>)
    : undefined;
}

export function filterApplicationJobs(
  jobs: JobDetail[],
  componentIds: Set<string>,
): JobDetail[] {
  return jobs.filter((job) => {
    const receipt = receiptOf(job);
    const payloadService = job.payload?.service_id;
    return (
      (typeof receipt?.service_id === "string" &&
        componentIds.has(receipt.service_id)) ||
      (typeof payloadService === "string" &&
        componentIds.has(payloadService)) ||
      (job.target_id !== undefined && componentIds.has(job.target_id))
    );
  });
}

// What an update came to in plain words; the job's own error names codes.
export function updateResultText(
  job: JobDetail,
  receipt: Record<string, unknown> | undefined,
): string | undefined {
  const outcome =
    receipt?.action === "application_update"
      ? applicationUpdateOutcome(job.result)
      : undefined;
  if (!outcome || outcome.component_ref) return undefined;
  return applicationUpdateOutcomeText(outcome, {
    version: typeof receipt?.version === "string" ? receipt.version : "",
    digest: "",
  });
}

export function buildActivityRows(
  application: ServiceApplication | null,
  recordedJobs: JobDetail[],
  history: ServiceActionTracker["history"],
): ActivityRow[] {
  if (!application) return [];
  const names = new Map(
    application.components.map((component) => [component.id, component.name]),
  );
  const recordedIds = new Set(recordedJobs.map((job) => job.id));
  const rows: ActivityRow[] = recordedJobs.map((job) => {
    const receipt = receiptOf(job);
    const serviceId =
      typeof receipt?.service_id === "string" ? receipt.service_id : "";
    const action =
      receipt?.action === "application_update"
        ? recordedUpdateAction(receipt)
        : typeof receipt?.action === "string"
          ? receipt.action
          : "";
    return {
      id: job.id,
      title: [
        action ? actionLabel(action) : stateLabel(job.type),
        names.get(serviceId),
      ]
        .filter(Boolean)
        .join(" · "),
      state: job.state,
      time: job.updated_at || job.created_at,
      detail:
        updateResultText(job, receipt) ??
        (job.error || job.message || undefined),
      session: false,
    };
  });
  for (const entry of history) {
    if (entry.jobId && recordedIds.has(entry.jobId)) continue;
    rows.push({
      id: entry.id,
      title: `${actionLabel(entry.action)} · ${entry.serviceName}`,
      state: entry.state,
      time: entry.updatedAt,
      detail: entry.detail,
      session: true,
    });
  }
  return rows.sort((left, right) => right.time.localeCompare(left.time));
}

export function stateTone(state: string): string {
  const value = state.toLowerCase();
  if (["completed", "running", "healthy", "reachable"].includes(value)) {
    return "border-success/40 text-success";
  }
  if (value === "pending_verification") {
    return "border-warning/40 text-warning";
  }
  if (
    ["failed", "error", "cancelled", "canceled", "unhealthy"].includes(value)
  ) {
    return "border-destructive/40 text-destructive";
  }
  return "border-border text-muted-foreground";
}

export function when(value?: string): string {
  return value ? formatDateTime(value) : tr("ui.serviceCards.notObserved");
}

export function buildAccessUrls(
  application: ServiceApplication | null,
): AccessUrlEntry[] {
  return (application?.components ?? []).flatMap((component) => {
    const base = serviceOpenUrl({
      open_url:
        typeof component.access.url === "string"
          ? component.access.url
          : undefined,
    });
    const url = applicationEntryUrl([component], base);
    return url ? [{ component, displayUrl: base ?? url, url }] : [];
  });
}

export function buildTerminalTargets(
  application: ServiceApplication | null,
): TerminalTargetEntry[] {
  return (application?.components ?? []).flatMap((component) => {
    const target = containerTerminalTarget(component);
    return target ? [{ component, ...target }] : [];
  });
}
