import { fetchApi } from "../client";
import {
  parseManagementState,
  type RegistryManagementState,
} from "../registry";
import type { TerminalFact } from "../server-access";
import {
  normalizeCatalogRef,
  normalizeVersionInfo,
  parsePlacementClass,
  requireKitDeploymentId,
  stringList,
} from "./normalize";
import type {
  AdoptionRoute,
  OwnApplicationProjection,
  StackItAvailability,
} from "./stack-it";
import type {
  AdoptedIncident,
  CanonicalServiceHealth,
  CanonicalServiceMutationLock,
  CanonicalServicePlacement,
  ServiceCatalogRef,
  ServicePlacementClass,
  ServiceVersionInfo,
} from "./types";

export interface CanonicalService {
  adoption?: {
    preview_available: boolean;
    execution_available: boolean;
    release_available: boolean;
    /** Exact opaque adoption grant identity projected to the authenticated owner. */
    adoption_id?: string;
    /** Taken over, but no household owner approved start, stop and restart. */
    consent_required?: boolean;
    /** An approval is on record: shown and taken back even while locked. */
    consent_given?: boolean;
    /** Power actions the household has not given or has taken back. */
    withheld_rights?: string[];
    profile_ref?: string;
    reason_code?: string;
    /** Present while the installation is unmanaged. */
    route?: AdoptionRoute;
    /** "Stack it": rebuild this unmanaged container as an own application. */
    stack_it?: StackItAvailability;
  };
  /** Present on a container StackKits runs as an own application. */
  own_application?: OwnApplicationProjection;
  id: string;
  kit_deployment_id: string;
  server_id?: string;
  target_kind: "server" | "managed_workload" | "unknown" | string;
  placement: CanonicalServicePlacement;
  service_key: string;
  service_instance: string;
  name: string;
  application_key?: string;
  application_display_name?: string;
  role?: string;
  lifecycle?: string;
  operational_impact?: string;
  internal_address?: string;
  runtime_identity?: Record<string, string>;
  /** Persisted ownership dimension; always present on this route. */
  management_state: RegistryManagementState;
  /**
   * The owner guardrail. Orthogonal to the measured dimensions: a locked
   * service keeps running and keeps reporting it — only `allowed_actions`
   * narrows. Optional so a backend that predates the field reads as unlocked.
   */
  mutation_lock?: CanonicalServiceMutationLock;
  desired_state: string;
  observed_state: string;
  health: CanonicalServiceHealth;
  stackkit_version?: string;
  catalog?: ServiceCatalogRef | null;
  version?: ServiceVersionInfo | null;
  placement_class?: ServicePlacementClass | string;
  access: Record<string, unknown>;
  allowed_actions: string[];
  /** Why actions are missing from `allowed_actions`, beside the own lock. */
  action_guard?: { reason_code?: string };
  inventory_revision: number;
  evidence_ref?: string;
  source: string;
  provenance: Record<string, unknown>;
  /** The owner's application terminal into this service's container. */
  terminal?: TerminalFact;
  /** The problem case of this adopted Home Assistant installation. */
  adopted_incident?: AdoptedIncident;
  created_at: string;
  updated_at: string;
}

/** The service review provides the only action the owner may take. */
export interface LocalConnectorChange {
  action: "ensure" | "revoke";
  expected_inventory_revision: number;
  review_digest: string;
  enable_assist_if_missing?: boolean;
}

export interface LocalConnectorView {
  service_id: string;
  source_preview: boolean;
  dispatchable: boolean;
  pending: boolean;
  reason_code: string;
  change: LocalConnectorChange | null;
  connector: {
    status: "active" | "revoked" | "withdrawal_required";
    operation_id: string;
    last_handover_at?: string;
    mcp_setup?: "created" | "present" | "setup_required" | "";
  } | null;
}

export function isManagedHomeAssistant(service: CanonicalService): boolean {
  const identity = service.runtime_identity;
  return Boolean(
    service.server_id &&
    service.source === "stackkits-inventory" &&
    service.management_state === "managed" &&
    service.application_key === "smart-home" &&
    service.service_key === "home-assistant" &&
    identity?.kind === "docker_compose_service" &&
    identity.adapter === "application-compose" &&
    identity.service === service.service_key &&
    identity.container_name,
  );
}

/**
 * Read one service. For an adopted Home Assistant that reports healthy again
 * this also runs the read-only functional check that may close its case.
 */
export async function getCanonicalService(
  id: string,
): Promise<CanonicalService> {
  const response = await fetchApi<CanonicalService>(
    `/api/v1/services/${encodeURIComponent(id)}`,
    { cache: "no-store" },
  );
  return response.data;
}

function connectorPath(id: string) {
  return `/api/v1/services/${encodeURIComponent(id)}/connector`;
}

export async function readLocalConnector(id: string) {
  const { data } = await fetchApi<LocalConnectorView>(connectorPath(id), {
    cache: "no-store",
  });
  if (
    data.service_id !== id ||
    typeof data.pending !== "boolean" ||
    typeof data.dispatchable !== "boolean" ||
    typeof data.source_preview !== "boolean" ||
    (data.connector !== null &&
      data.connector?.status !== "active" &&
      data.connector?.status !== "withdrawal_required" &&
      data.connector?.status !== "revoked") ||
    (data.dispatchable && data.connector?.status !== "active") ||
    (data.connector?.last_handover_at !== undefined &&
      (data.connector.status !== "active" ||
        data.dispatchable ||
        data.pending ||
        typeof data.connector.last_handover_at !== "string" ||
        !Number.isFinite(Date.parse(data.connector.last_handover_at))))
  ) {
    throw new Error("Invalid connector status");
  }
  const change = data.change;
  if (
    change !== null &&
    (!change ||
      data.pending ||
      data.source_preview ||
      change.action !==
        (data.connector && data.connector.status !== "revoked"
          ? "revoke"
          : "ensure") ||
      (change.action === "ensure"
        ? change.enable_assist_if_missing !== true
        : change.enable_assist_if_missing != null) ||
      !Number.isSafeInteger(change.expected_inventory_revision) ||
      change.expected_inventory_revision < 1 ||
      !/^[0-9a-f]{64}$/.test(change.review_digest))
  ) {
    throw new Error("Invalid connector review");
  }
  return data;
}

export async function submitLocalConnectorReview(
  id: string,
  change: LocalConnectorChange,
) {
  const { data } = await fetchApi<{
    service_id: string;
    job_id: string;
    action: string;
  }>(connectorPath(id), {
    method: "POST",
    headers: { "Idempotency-Key": crypto.randomUUID() },
    body: JSON.stringify({
      action: change.action,
      expected_inventory_revision: change.expected_inventory_revision,
      review_digest: change.review_digest,
      enable_assist_if_missing: change.enable_assist_if_missing,
      owner_approved: true,
    }),
  });
  if (
    data.service_id !== id ||
    data.action !== "application_connector" ||
    !data.job_id
  ) {
    throw new Error("Unexpected connector acknowledgement");
  }
  return data.job_id;
}

export type CanonicalServiceWire = Omit<
  CanonicalService,
  "kit_deployment_id" | "management_state"
> & {
  kit_deployment_id?: string;
  management_state: unknown;
};

/**
 * Normalize one canonical service. Identity and ownership are contract
 * violations that throw; every other field is optional so a backend that
 * predates it (or omits it for one row) still renders.
 */
export function normalizeCanonicalService(
  service: CanonicalServiceWire,
  context: string,
): CanonicalService {
  const { kit_deployment_id, ...result } = service;
  return {
    ...result,
    kit_deployment_id: requireKitDeploymentId(kit_deployment_id, context),
    management_state: parseManagementState(service.management_state, context),
    catalog: normalizeCatalogRef(service.catalog) ?? null,
    version: normalizeVersionInfo(service.version) ?? null,
    placement_class: parsePlacementClass(service.placement_class),
    allowed_actions: stringList(service.allowed_actions),
    access:
      service.access && typeof service.access === "object"
        ? service.access
        : {},
    health:
      service.health && typeof service.health === "object"
        ? service.health
        : { state: "" },
    placement: {
      ...service.placement,
      freshness: service.placement?.freshness ?? { state: "unknown" },
    },
  };
}
