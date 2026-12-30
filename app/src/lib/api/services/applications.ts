import {
  creationReadPath,
  recheckPageAccount,
} from "#lib/auth/account-change.svelte.js";
import { fetchApi } from "../client";
import {
  normalizeCanonicalService,
  type CanonicalService,
  type CanonicalServiceWire,
} from "./canonical";
import {
  normalizeCatalogRef,
  normalizeVersionInfo,
  parsePlacementClass,
  requireKitDeploymentId,
  stringList,
} from "./normalize";
import type {
  ServiceCatalogRef,
  ServicePlacementClass,
  ServiceVersionInfo,
} from "./types";

export interface ServiceApplicationAccess {
  kind: "public" | "internal" | "unavailable" | string;
  address?: string;
  open_url?: string;
  reason?: string;
}

/** What StackKits last set up in an application: names, never values. */
export interface ApplicationSetup {
  /** The component a further setup names; absent while none runs on request. */
  service_id?: string;
  complete: boolean;
  settings: {
    id: string;
    state: "set" | "current" | "kept" | "planned" | "no-source" | string;
  }[];
  reported_at: string;
}

export interface ServiceApplication {
  application_id: string;
  kit_deployment_id: string;
  server_id: string;
  application_key: string;
  display_name: string;
  status: string;
  access: ServiceApplicationAccess;
  components: CanonicalService[];
  observed_at?: string;
  system: boolean;
  provenance: Record<string, unknown>;
  /** Union of the actions that apply app-wide (additive backend field). */
  allowed_actions?: string[];
  catalog?: ServiceCatalogRef | null;
  /** Version of the primary component. */
  version?: ServiceVersionInfo | null;
  placement_class?: ServicePlacementClass | string;
  /** Only on the read of one application, and only when an Apply reported it. */
  setup?: ApplicationSetup;
}

export type ServiceApplicationWire = Omit<
  ServiceApplication,
  "kit_deployment_id" | "components"
> & {
  kit_deployment_id?: string;
  components?: CanonicalServiceWire[];
};

/** A row the client could not read; reported, never fatal for the list. */
export interface ServiceRowRejection {
  index: number;
  id?: string;
  reason: string;
}

export interface ServiceRowsResult<T> {
  items: T[];
  rejected: ServiceRowRejection[];
}

function rowId(value: unknown, keys: string[]): string | undefined {
  if (!value || typeof value !== "object") return undefined;
  for (const key of keys) {
    const candidate = (value as Record<string, unknown>)[key];
    if (typeof candidate === "string" && candidate) return candidate;
  }
  return undefined;
}

/**
 * Normalize a list row by row. One malformed row (unknown ownership, empty
 * deployment identity) is dropped and reported instead of blanking the list.
 */
export function normalizeRows<Wire, T>(
  rows: Wire[] | null | undefined,
  idKeys: string[],
  normalize: (row: Wire, index: number) => T,
): ServiceRowsResult<T> {
  const items: T[] = [];
  const rejected: ServiceRowRejection[] = [];
  (rows ?? []).forEach((row, index) => {
    try {
      items.push(normalize(row, index));
    } catch (error) {
      rejected.push({
        index,
        id: rowId(row, idKeys),
        reason: error instanceof Error ? error.message : String(error),
      });
    }
  });
  return { items, rejected };
}

function normalizeServiceApplication(
  application: ServiceApplicationWire,
  context: string,
  rejected?: ServiceRowRejection[],
): ServiceApplication {
  const { kit_deployment_id, components, ...result } = application;
  const normalizedComponents = normalizeRows(
    components,
    ["id"],
    (component: CanonicalServiceWire, index) =>
      normalizeCanonicalService(component, `${context}.components[${index}]`),
  );
  rejected?.push(...normalizedComponents.rejected);
  return {
    ...result,
    kit_deployment_id: requireKitDeploymentId(kit_deployment_id, context),
    components: normalizedComponents.items,
    access:
      application.access && typeof application.access === "object"
        ? application.access
        : { kind: "unavailable" },
    system: application.system === true,
    provenance: application.provenance ?? {},
    allowed_actions: stringList(application.allowed_actions),
    catalog: normalizeCatalogRef(application.catalog) ?? null,
    version: normalizeVersionInfo(application.version) ?? null,
    placement_class: parsePlacementClass(application.placement_class),
  };
}

/** Applications plus the rows that could not be read. */
export async function listServiceApplicationsReport(
  kitDeploymentId?: string,
): Promise<ServiceRowsResult<ServiceApplication>> {
  const query = kitDeploymentId
    ? `?kit_deployment_id=${encodeURIComponent(kitDeploymentId)}`
    : "";
  const response = await fetchApi<ServiceApplicationWire[]>(
    `/api/v1/service-applications${query}`,
  );
  const componentRejections: ServiceRowRejection[] = [];
  const result = normalizeRows(
    response.data,
    ["application_id", "application_key"],
    (application: ServiceApplicationWire, index) =>
      normalizeServiceApplication(
        application,
        `service-applications[${index}]`,
        componentRejections,
      ),
  );
  return {
    items: result.items,
    rejected: [...result.rejected, ...componentRejections],
  };
}

export async function listServiceApplications(
  kitDeploymentId?: string,
): Promise<ServiceApplication[]> {
  return (await listServiceApplicationsReport(kitDeploymentId)).items;
}

export async function getServiceApplication(
  applicationId: string,
): Promise<ServiceApplication> {
  const response = await fetchApi<ServiceApplicationWire>(
    `/api/v1/service-applications/${encodeURIComponent(applicationId)}`,
  );
  return normalizeServiceApplication(
    response.data,
    `service-applications/${applicationId}`,
  );
}

/** Canonical services plus the rows that could not be read. */
export async function listCanonicalServicesReport(
  kitDeploymentId?: string,
  purpose: "inventory" | "adoption" = "inventory",
): Promise<ServiceRowsResult<CanonicalService>> {
  const query = kitDeploymentId
    ? `?kit_deployment_id=${encodeURIComponent(kitDeploymentId)}`
    : "";
  // Only an adoption review is bound to the previously opened draft.
  // Normal inventory still participates in the ordinary sign-in flow.
  const path = `/api/v1/services${query}`;
  const response = await fetchApi<CanonicalServiceWire[]>(
    purpose === "adoption" ? await creationReadPath(path) : path,
  );
  if (purpose === "adoption") await recheckPageAccount();
  return normalizeRows(
    response.data,
    ["id"],
    (service: CanonicalServiceWire, index) =>
      normalizeCanonicalService(service, `services[${index}]`),
  );
}

/** List the canonical service aggregates for the caller's tenant. */
export async function listCanonicalServices(
  kitDeploymentId?: string,
  purpose: "inventory" | "adoption" = "inventory",
): Promise<CanonicalService[]> {
  return (await listCanonicalServicesReport(kitDeploymentId, purpose)).items;
}

/** One preview or run of an application's setup for the household. */
export interface ApplicationSetupJob {
  job_id: string;
  service_id: string;
  preview: boolean;
  status: string;
  result?: ApplicationSetup;
  /** Reason code of a failed operation. */
  error?: string;
}

/** Queues the preview or, once the owner approved it, the setup itself. */
export async function startApplicationSetup(
  service: Pick<CanonicalService, "id" | "inventory_revision">,
  ownerApproved: boolean,
  key: string,
): Promise<{ job_id?: string }> {
  const response = await fetchApi<{ job_id?: string }>(
    `/api/v1/services/${encodeURIComponent(service.id)}/setup`,
    {
      method: "POST",
      headers: { "Idempotency-Key": key },
      body: JSON.stringify({
        owner_approved: ownerApproved,
        expected_inventory_revision: service.inventory_revision,
      }),
    },
  );
  return response.data;
}

export async function readApplicationSetup(
  serviceId: string,
  jobId: string,
): Promise<ApplicationSetupJob> {
  const response = await fetchApi<ApplicationSetupJob>(
    `/api/v1/services/${encodeURIComponent(serviceId)}/setup/${encodeURIComponent(jobId)}`,
  );
  return response.data;
}
