import { ApiRequestError } from "../client";
import type {
  ManagedProviderID,
  RuntimeOfferingID,
} from "#lib/wizard/types.js";
import { apiRequest } from "./helpers";
import type {
  MonthlyRuntimeActionOptions,
  MonthlyRuntimeOffering,
  MonthlyRuntimeStatus,
} from "./types";

export interface AddManagedRuntimeServerRequest {
  /** Stable logical server slot. Reusing it resumes the same intent. */
  runtime_slot_key?: string;
  node_role?: "foundation" | "worker" | "storage" | string;
  runtime_offering_id?: string;
  provider_id: ManagedProviderID;
  ionos_datacenter?: string;
  provider_region?: string;
  stackkit?: string;
  services?: string[];
}

export interface AddManagedRuntimeServerResponse {
  kit_deployment_id: string;
  job_id?: string;
  runtime_slot_key: string;
  runtime_slot_id: string;
  lease_id: string;
  runtime_server_id: string;
  resource_generation_id: string;
  operation_id: string;
  provider_id: ManagedProviderID;
  ionos_datacenter?: string;
  provider_region?: string;
  node_role: string;
  runtime_offering_id: string;
  enrollment_status: string;
  runtime_phase: "lease_pending";
  idempotent_replay: boolean;
  message: string;
  warnings?: string[];
}

export interface MonthlyRuntimeCleanupReadback {
  lease_id: string;
  lease: {
    desired_terminal: boolean;
    observed_terminal: boolean;
  };
  server: {
    bound: boolean;
    terminal: boolean;
  };
  provider_operation: {
    found: boolean;
    terminal: boolean;
    absence_evidence_ref?: string;
    capacity_released: boolean;
  };
}

export async function addManagedRuntimeServer(
  stackId: string,
  req: AddManagedRuntimeServerRequest,
  idempotencyKey: string,
): Promise<AddManagedRuntimeServerResponse> {
  return apiRequest<AddManagedRuntimeServerResponse>(
    "POST",
    `/api/v1/stacks/${encodeURIComponent(stackId)}/managed-runtimes`,
    JSON.stringify(req),
    undefined,
    { "Idempotency-Key": idempotencyKey },
  );
}

function monthlyRuntimePath(
  leaseId: string,
  suffix = "",
  tenantId?: string,
  extraQuery: Record<string, string | number | undefined> = {},
): string {
  const encoded = encodeURIComponent(leaseId);
  const params = new URLSearchParams();
  if (tenantId) params.set("tenant_id", tenantId);
  for (const [key, value] of Object.entries(extraQuery)) {
    if (value !== undefined) params.set(key, String(value));
  }
  const serialized = params.toString();
  const query = serialized ? `?${serialized}` : "";
  return `/api/v1/monthly-runtimes/${encoded}${suffix}${query}`;
}

/**
 * Status-returning monthly-runtime endpoints (start / stop / decommission /
 * reconnect / ssh-info). They share a single
 * `(leaseId, tenantId?)` signature and a {@link MonthlyRuntimeStatus} payload,
 * so the public functions below are generated from this table rather than
 * hand-duplicated. Each entry pins the exact HTTP method + path suffix.
 */
const MONTHLY_RUNTIME_STATUS_ACTIONS = {
  startMonthlyRuntime: ["POST", "/start"],
  stopMonthlyRuntime: ["POST", "/stop"],
  decommissionMonthlyRuntime: ["POST", "/decommission", 190_000],
  reconnectMonthlyRuntime: ["POST", "/reconnect"],
  getMonthlyRuntimeSSHInfo: ["GET", "/ssh"],
} as const satisfies Record<string, readonly [string, string, number?]>;

type MonthlyRuntimeStatusAction = (
  leaseId: string,
  tenantId?: string,
) => Promise<MonthlyRuntimeStatus>;

const monthlyRuntimeStatusActions = Object.fromEntries(
  Object.entries(MONTHLY_RUNTIME_STATUS_ACTIONS).map(
    ([name, [method, suffix, timeoutMs]]) => [
      name,
      (leaseId: string, tenantId?: string) =>
        apiRequest<MonthlyRuntimeStatus>(
          method,
          monthlyRuntimePath(leaseId, suffix, tenantId),
          undefined,
          timeoutMs,
        ),
    ],
  ),
) as Record<
  keyof typeof MONTHLY_RUNTIME_STATUS_ACTIONS,
  MonthlyRuntimeStatusAction
>;

export const startMonthlyRuntime =
  monthlyRuntimeStatusActions.startMonthlyRuntime;
export const stopMonthlyRuntime =
  monthlyRuntimeStatusActions.stopMonthlyRuntime;
export const decommissionMonthlyRuntime =
  monthlyRuntimeStatusActions.decommissionMonthlyRuntime;
export const reconnectMonthlyRuntime =
  monthlyRuntimeStatusActions.reconnectMonthlyRuntime;
export const getMonthlyRuntimeSSHInfo =
  monthlyRuntimeStatusActions.getMonthlyRuntimeSSHInfo;

export async function forceDecommissionMonthlyRuntime(
  leaseId: string,
  tenantId?: string,
): Promise<MonthlyRuntimeStatus> {
  return apiRequest<MonthlyRuntimeStatus>(
    "POST",
    monthlyRuntimePath(leaseId, "/decommission", tenantId),
    JSON.stringify({ force: true } satisfies MonthlyRuntimeActionOptions),
    190_000,
  );
}

export async function resolveMonthlyRuntimeCustody(
  leaseId: string,
  tenantId?: string,
): Promise<MonthlyRuntimeStatus> {
  return apiRequest<MonthlyRuntimeStatus>(
    "POST",
    monthlyRuntimePath(leaseId, "/resolve-custody", tenantId),
    JSON.stringify({ provider_cleanup_confirmed: true }),
  );
}

export async function getMonthlyRuntimeCleanupReadback(
  leaseId: string,
  tenantId?: string,
): Promise<MonthlyRuntimeCleanupReadback> {
  return apiRequest<MonthlyRuntimeCleanupReadback>(
    "GET",
    monthlyRuntimePath(leaseId, "/cleanup-readback", tenantId),
  );
}

export async function recreateMonthlyRuntime(
  leaseId: string,
  idempotencyKey: string,
  tenantId?: string,
): Promise<AddManagedRuntimeServerResponse> {
  return apiRequest<AddManagedRuntimeServerResponse>(
    "POST",
    monthlyRuntimePath(leaseId, "/recreate", tenantId),
    JSON.stringify({ confirmed: true }),
    undefined,
    { "Idempotency-Key": idempotencyKey },
  );
}

/**
 * Whether the account's plan includes a managed server. `none` is the verified
 * answer that its signed budget holds zero (a plan can carry the managed
 * runtime features and still include no server). A tier refusal is specific
 * to the selected size. `unknown` is an inconclusive check.
 */
export type ManagedServerAllowance =
  | "included"
  | "none"
  | "tier_required"
  | "unknown";

/**
 * Asks the read-only authority preflight of a managed server create
 * (`GET /api/v1/managed-runtimes/authority`), which checks the signed
 * `cloud.runtime.credits` budget and reserves nothing.
 */
export async function readManagedServerAllowance(
  providerId: ManagedProviderID,
  offeringId: RuntimeOfferingID,
): Promise<ManagedServerAllowance> {
  const query = new URLSearchParams({
    provider_id: providerId,
    runtime_offering_id: offeringId,
  });
  try {
    const proof = await apiRequest<Record<string, unknown>>(
      "GET",
      `/api/v1/managed-runtimes/authority?${query}`,
    );
    return proof?.provider_id === providerId &&
      proof.budget_key === "cloud.runtime.credits" &&
      proof.decision_source ===
        "edge_v2_entitlement+signed_budget:cloud.runtime.credits#managed_servers" &&
      proof.request_bound === true &&
      proof.admission_preflight === true
      ? "included"
      : "unknown";
  } catch (err) {
    const details =
      err instanceof ApiRequestError && err.status === 403
        ? (err.details as { reason_code?: unknown; limit?: unknown } | null)
        : null;
    if (details?.reason_code === "offering_tier_entitlement_required")
      return "tier_required";
    // A full budget answers with the same reason and its limit above zero.
    return details?.reason_code === "max_servers_reached" && details.limit === 0
      ? "none"
      : "unknown";
  }
}

export async function getMonthlyRuntimeOfferings(): Promise<
  MonthlyRuntimeOffering[]
> {
  return apiRequest<MonthlyRuntimeOffering[]>(
    "GET",
    "/api/v1/monthly-runtimes/offerings",
  );
}

/** Provider-wide availability for fresh managed server creation. */
export interface ManagedProviderAvailability {
  state: "available" | "unavailable" | "unknown";
  reason_code?: string;
  checked_at?: string;
  retry_at?: string;
}

/** Homelab's create protection for one provider and region of the account. */
export interface ManagedCreationPause {
  provider_id: string;
  region: string;
  state: "ready" | "paused" | "probe_in_flight" | "outcome_unknown";
  reason_code: string;
  consecutive_failures: number;
  retry_at?: string;
  last_failure?: { code: string; at: string };
  recovery:
    | "none"
    | "automatic_after_cooldown"
    | "wait_for_current_create"
    | "reconcile_existing_create";
  policy: {
    threshold: number;
    window_seconds: number;
    cooldown_seconds: number;
  };
  provider_availability?: ManagedProviderAvailability;
}

export async function getManagedCreationPause(
  providerId: string,
  region: string,
  offeringId?: string,
): Promise<ManagedCreationPause> {
  const query = new URLSearchParams({ provider_id: providerId, region });
  if (offeringId) query.set("offering_id", offeringId);
  return apiRequest<ManagedCreationPause>(
    "GET",
    `/api/v1/runtime/creation-pauses?${query}`,
  );
}
