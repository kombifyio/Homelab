/**
 * Workers API
 *
 * Functions for managing worker nodes in kombify-Homelab.
 * Workers are physical or virtual machines that run the kombify-Homelab agent.
 */

import { fetchApi } from "./client";
import { parseApiError } from "./errors";

// ============================================================================
// Types
// ============================================================================

/**
 * Worker represents a registered node in the kombify-Homelab cluster.
 */
export interface Worker {
  id: string;
  server_id?: string;
  hostname: string;
  ip: string;
  os: string;
  arch: string;
  kit_deployment_id?: string;
  connected_at?: string;
  last_seen?: string;
  status: string;
  approved?: boolean;
  approved_at?: string;
  created?: string;
  cpu_cores?: number;
  ram_mb?: number;
  disk_gb?: number;
  gpu?: string;
  has_nvme?: boolean;
  has_hw_transcode?: boolean;
  docker_version?: string;
  type?: string;
  provider?: string;
  tags?: string;
  tenant_id?: string;
  source?: "worker-registry" | "managed-runtime" | string;
  lease_id?: string;
  runtime_lane?: string;
  runtime_offering_id?: string;
  desired_state?: string;
  enrollment_status?: string;
  assignable?: boolean;
}

/**
 * Request payload for registering a new worker.
 */
export interface RegisterWorkerRequest {
  token: string;
  hostname: string;
  os: string;
  arch: string;
}

/**
 * Response from worker registration.
 */
export interface RegisterWorkerResponse {
  worker_id: string;
  accepted: boolean;
}

// ============================================================================
// API Functions
// ============================================================================

/**
 * List all registered workers.
 * Returns an empty array if no workers are found (404).
 */
export async function listWorkers(): Promise<Worker[]> {
  try {
    const res = await fetchApi<Worker[]>("/api/v1/workers");
    return res.data;
  } catch (err) {
    if (parseApiError(err).status === 404) {
      return [];
    }
    throw err;
  }
}

/**
 * Register a new worker node.
 * @param req - Registration request containing token, hostname, os, and arch
 * @returns Registration response with worker_id and acceptance status
 */
export async function registerWorker(
  req: RegisterWorkerRequest,
): Promise<RegisterWorkerResponse> {
  const res = await fetchApi<RegisterWorkerResponse>(
    "/api/v1/workers/register",
    {
      method: "POST",
      body: JSON.stringify(req),
    },
  );
  return res.data;
}

/**
 * Confirm a pending worker for cluster membership.
 * @param workerId - The ID of the worker to confirm
 */
export async function approveWorker(workerId: string): Promise<void> {
  await fetchApi<{ message?: string }>(`/api/v1/workers/${workerId}/approve`, {
    method: "POST",
  });
}

/**
 * The per-architecture SHA-256 pins of the Guard binary this control plane
 * serves, formatted for install.sh's HOMELAB_BINARY_SHA256
 * ("amd64=<sha256>,arm64=<sha256>"). An empty string means no trusted digest
 * is known, and no enrollment command may be shown.
 */
export async function getGuardBinaryPins(): Promise<string> {
  const res = await fetchApi<{ pins?: Record<string, string> }>(
    "/api/v1/workers/install-pins",
  );
  const pins = res.data?.pins ?? {};
  return Object.keys(pins)
    .filter(
      (arch) =>
        /^[a-z0-9]+$/.test(arch) && /^[a-f0-9]{64}$/.test(pins[arch] ?? ""),
    )
    .sort()
    .map((arch) => `${arch}=${pins[arch]}`)
    .join(",");
}
