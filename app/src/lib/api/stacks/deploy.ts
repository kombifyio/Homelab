import { fetchApi } from "../client";
import { clearCreatingSessionState } from "#lib/logout-cleanup.js";
import { apiRequest } from "./helpers";
import type {
  DeployStackFirstSetupRequest,
  DeployStackSettlementRequest,
  DestroyStackOptions,
  KitDeployment,
  ModernTeardownServer,
  ModernTeardownStepState,
  OfflineStackServer,
  RepairStackComponentRequest,
  RepairStackComponentResponse,
  ResumeRemoteEnrollmentRequest,
  ResumeRemoteEnrollmentResponse,
  ResumeStackEnrollmentRequest,
  RetryStackRolloutRequest,
  ServerDisposition,
  StackJobAcceptedResponse,
  StackPruneResponse,
  StackRolloutContinuationResponse,
} from "./types";

export async function confirmSavedSetup(
  stackId: string,
  specSha256: string,
): Promise<void> {
  await fetchApi(
    `/api/v1/stacks/${encodeURIComponent(stackId)}/saved-setup/confirm`,
    {
      method: "POST",
      body: JSON.stringify({ spec_sha256: specSha256, confirmed: true }),
    },
  );
}

// ============================================================================
// Legacy `/stacks` route compatibility functions
// ============================================================================

export async function listKitDeployments(): Promise<KitDeployment[]> {
  return apiRequest<KitDeployment[]>("GET", "/api/v1/stacks");
}

export async function getKitDeployment(
  kitDeploymentId: string,
): Promise<KitDeployment> {
  return apiRequest<KitDeployment>(
    "GET",
    `/api/v1/stacks/${encodeURIComponent(kitDeploymentId)}`,
  );
}

async function requestOrphanCleanup(
  mode: "dry_run" | "apply",
  digest?: string,
  stackId?: string,
): Promise<StackPruneResponse> {
  const res = await fetchApi<StackPruneResponse>(
    "/api/v1/stacks/prune-orphans",
    {
      method: "POST",
      body: JSON.stringify({ mode, digest, stack_id: stackId }),
      timeoutMs: 30_000,
    },
  );
  clearCreatingSessionState();
  return res.data;
}

// Cleanup is a reviewed two-phase projection operation. Neither phase calls a
// provider lifecycle; apply is accepted only for the exact current plan.
export function planOrphanCleanup(
  stackId?: string,
): Promise<StackPruneResponse> {
  return requestOrphanCleanup("dry_run", undefined, stackId);
}

export function applyOrphanCleanup(
  digest: string,
  stackId?: string,
): Promise<StackPruneResponse> {
  return requestOrphanCleanup("apply", digest, stackId);
}

/**
 * Starts the confirmation of a Modern Homelab's Cloud server at home: the
 * person then approves it with a passkey in the home server's Hub. Every start
 * is a new job; the code stays the same while the request is open.
 */
export async function confirmCloudServerAtHome(
  kitDeploymentId: string,
): Promise<StackJobAcceptedResponse> {
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/homelab/kit-deployments/${encodeURIComponent(kitDeploymentId)}/identity-join`,
    JSON.stringify({ owner_approved: true }),
    undefined,
    { "Idempotency-Key": crypto.randomUUID() },
  );
}

export async function deployStack(
  stackId: string,
  idempotencyKey?: string,
  answer?: DeployStackSettlementRequest | DeployStackFirstSetupRequest,
): Promise<StackJobAcceptedResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/deploy`,
    answer ? JSON.stringify(answer) : undefined,
    undefined,
    idempotencyKey ? { "Idempotency-Key": idempotencyKey } : undefined,
  );
}

export async function provisionStack(
  stackId: string,
  idempotencyKey?: string,
): Promise<StackJobAcceptedResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/provision`,
    undefined,
    undefined,
    idempotencyKey ? { "Idempotency-Key": idempotencyKey } : undefined,
  );
}

export async function resumeStackEnrollment(
  stackId: string,
  req: ResumeStackEnrollmentRequest,
): Promise<StackRolloutContinuationResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackRolloutContinuationResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/resume-enrollment`,
    JSON.stringify(req),
  );
}

export async function resumeRemoteEnrollment(
  stackId: string,
  req: ResumeRemoteEnrollmentRequest = {},
): Promise<ResumeRemoteEnrollmentResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<ResumeRemoteEnrollmentResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/resume-remote-enrollment`,
    JSON.stringify(req),
  );
}

export async function retryStackRollout(
  stackId: string,
  req: RetryStackRolloutRequest,
): Promise<StackRolloutContinuationResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<StackRolloutContinuationResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/retry-rollout`,
    JSON.stringify(req),
  );
}

// repairStackComponent repairs one degraded component of a completed rollout
// on the existing server; denials use the structured outcome envelope.
export async function repairStackComponent(
  stackId: string,
  req: RepairStackComponentRequest,
): Promise<RepairStackComponentResponse> {
  const encoded = encodeURIComponent(stackId);
  return apiRequest<RepairStackComponentResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/repair`,
    JSON.stringify(req),
  );
}

// destroyStack tears down the stack's runtime resources and removes the entry
// from the dashboard. The backend rejects it for the protected demo anchor.
// When a server of the stack was deleted, the first request is refused with
// `server_absence_confirmation_required` (see offlineServersFromDestroyError);
// the owner's confirmation of those servers goes in `confirmServerIds`.
export async function destroyStack(
  stackId: string,
  options?: DestroyStackOptions,
): Promise<StackJobAcceptedResponse> {
  const encoded = encodeURIComponent(stackId);
  const confirm = options?.confirmServerIds ?? [];
  const body: Record<string, unknown> = {};
  if (confirm.length > 0)
    body.offline_removal = {
      confirm_server_ids: confirm,
      ...(options?.releaseAddress ? { release_address: true } : {}),
    };
  if (options?.serverDisposition)
    body.server_disposition = options.serverDisposition;
  if (options?.copiesWarningVersion)
    body.copies_warning_version = options.copiesWarningVersion;
  return apiRequest<StackJobAcceptedResponse>(
    "POST",
    `/api/v1/stacks/${encoded}/destroy`,
    Object.keys(body).length > 0 ? JSON.stringify(body) : undefined,
    // A Modern Homelab ends the link on both servers before it answers.
    120_000,
  );
}

// serverDispositionFromDestroyError returns what the deletion really does to
// the servers when the backend refused a destroy because the dialog said the
// opposite (`server_disposition_changed`); null for any other error.
export function serverDispositionFromDestroyError(
  details: unknown,
): ServerDisposition | null {
  if (typeof details !== "object" || details === null) return null;
  const { reason_code: reason, server_disposition: disposition } = details as {
    reason_code?: unknown;
    server_disposition?: unknown;
  };
  if (reason !== "server_disposition_changed") return null;
  return disposition === "kept" || disposition === "deleted"
    ? disposition
    : null;
}

// offlineServersFromDestroyError returns the servers a refused destroy asks the
// owner to confirm as gone (the first request names them, and a confirmation
// that left one out names it again); empty for any other error.
export function offlineServersFromDestroyError(
  details: unknown,
): OfflineStackServer[] {
  return destroyRefusalServers(details, [
    "server_absence_confirmation_required",
    "offline_removal_unconfirmed_server",
  ]);
}

// guardServersFromDestroyError returns the servers whose Guard must be updated
// before a Modern Homelab can be deleted (refused before anything changed).
export function guardServersFromDestroyError(
  details: unknown,
): OfflineStackServer[] {
  return destroyRefusalServers(details, ["guard_update_required"]);
}

function destroyRefusalServers(
  details: unknown,
  reasons: readonly string[],
): OfflineStackServer[] {
  if (typeof details !== "object" || details === null) return [];
  const { reason_code: reason, servers } = details as {
    reason_code?: unknown;
    servers?: unknown;
  };
  if (typeof reason !== "string" || !reasons.includes(reason)) return [];
  if (!Array.isArray(servers)) return [];
  return servers.flatMap((server): OfflineStackServer[] => {
    if (typeof server !== "object" || server === null) return [];
    const { id, name, disconnected } = server as Record<string, unknown>;
    if (typeof id !== "string" || id === "") return [];
    return [
      {
        id,
        name: typeof name === "string" && name !== "" ? name : id,
        disconnected: disconnected === true,
      },
    ];
  });
}

/**
 * A homelab on a server kombify leases at a provider, as the destroy decides
 * it: a recorded lease or a managed choice of server. Every other homelab runs
 * on the owner's own servers, which a deletion never deletes.
 */
export function isManagedDeployment(deployment: KitDeployment): boolean {
  const value = (field: string | undefined) =>
    (field ?? "").trim().toLowerCase();
  return (
    value(deployment.lease_id) !== "" ||
    value(deployment.provider_id) !== "" ||
    value(deployment.server_provisioning_mode) === "kombify-cloud" ||
    ["monthly-runtime", "managed-cloud"].includes(
      value(deployment.server_mode),
    ) ||
    value(deployment.runtime_lane) === "monthly-runtime"
  );
}

/** A Modern Homelab (one server at home, one Cloud server). */
export function isModernDeployment(deployment: KitDeployment): boolean {
  return [
    deployment.stackkit_id,
    deployment.catalog_ref,
    deployment.stackkit_catalog_ref,
  ].some((ref) => (ref ?? "").trim().toLowerCase() === "modern-homelab");
}

const MODERN_TEARDOWN_STATES: readonly ModernTeardownStepState[] = [
  "pending",
  "removed",
  "none",
  "gone",
  "not_bound",
  "failed",
];

function modernTeardownState(
  value: unknown,
): ModernTeardownStepState | undefined {
  return MODERN_TEARDOWN_STATES.find((state) => state === value);
}

// modernTeardownFromResult reads the per-server record a destroy job keeps
// under `modern_teardown`; empty for any other deletion.
export function modernTeardownFromResult(
  result: unknown,
): ModernTeardownServer[] {
  if (typeof result !== "object" || result === null) return [];
  const record = (result as { modern_teardown?: unknown }).modern_teardown;
  if (typeof record !== "object" || record === null) return [];
  const servers = (record as { servers?: unknown }).servers;
  if (!Array.isArray(servers)) return [];
  return servers.flatMap((server): ModernTeardownServer[] => {
    if (typeof server !== "object" || server === null) return [];
    const row = server as Record<string, unknown>;
    const role = row.role === "home" || row.role === "cloud" ? row.role : null;
    const link = modernTeardownState(row.link);
    const workloads = modernTeardownState(row.workloads);
    if (!role || !link || !workloads) return [];
    return [
      {
        role,
        serverId: typeof row.server_id === "string" ? row.server_id : undefined,
        access: modernTeardownState(row.access),
        link,
        workloads,
        reason: typeof row.reason === "string" ? row.reason : undefined,
      },
    ];
  });
}

// homeAddressKeptFromResult reports a finished deletion that only removed the
// entry of a homelab on a detached server, which keeps its own kombify.me
// address.
export function homeAddressKeptFromResult(result: unknown): boolean {
  return (
    (result as { home_address_kept?: unknown } | null)?.home_address_kept ===
    true
  );
}

// keptAddressFromDestroyError reports, for a refused destroy, whether the
// homelab keeps its own kombify.me address and whether it can be given up here.
export function keptAddressFromDestroyError(details: unknown): {
  kept: boolean;
  releasable: boolean;
} {
  const { keeps_address: kept, can_release_address: releasable } = (details ??
    {}) as Record<string, unknown>;
  return { kept: kept === true, releasable: releasable === true };
}
