import { fetchApi } from "./client";
import { parseApiError } from "./errors";

export interface ServerLastChangeRef {
  change_id: string;
  applied_at?: string;
  recorded_at?: string;
  stackkits_version?: string;
}

export interface ServerLastChangeUndo {
  available: boolean;
  reason_code?: string;
  message?: string;
}

export interface ServerRestorePointSummary {
  server_id: string;
  state: string;
  reason_code?: string;
  taken_at?: string;
  age_seconds?: number;
  freshness?: string;
  policy_max_age?: string;
  observed_at?: string;
  create: {
    available: boolean;
    reason_code?: string;
  };
}

export interface AgentRestorePointRequirement {
  met: boolean;
  max_age_seconds: number;
  reason_code?: string;
}

export interface ServerLastChange {
  server_id: string;
  change?: ServerLastChangeRef;
  undo: ServerLastChangeUndo;
  restore_point: ServerRestorePointSummary;
  agent_restore_point: AgentRestorePointRequirement;
}

export interface ServerLastChangeUndoAccepted {
  server_id: string;
  change_id: string;
  job_id: string;
  status: string;
}

export type ServerRestoreDrillStatus =
  | "queued"
  | "running"
  | "passed"
  | "failed"
  | "waiting"
  | "cancelled"
  | string;

export interface ServerRestoreDrillRun {
  job_id: string;
  status: ServerRestoreDrillStatus;
  reason_code?: string;
  ended_at?: string;
}

export interface ServerRestoreDrillCan {
  available: boolean;
  reason_code?: string;
}

export interface ServerRestoreDrill {
  server_id: string;
  proven_at?: string;
  newest_backup_at?: string;
  next_at?: string;
  last?: ServerRestoreDrillRun;
  run: ServerRestoreDrillCan;
}

export interface ServerRestoreDrillAccepted {
  server_id: string;
  job_id: string;
  status: ServerRestoreDrillStatus;
  reason_code?: string;
}

function serverBasePath(serverId: string): string {
  return `/api/v1/servers/${encodeURIComponent(serverId)}`;
}

export function createRecoveryIdempotencyKey(prefix: string): string {
  const random =
    typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
      ? crypto.randomUUID()
      : `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 12)}`;
  return `${prefix}-${random}`.slice(0, 128);
}

/**
 * Reads the last verified change of a server and whether it can be undone.
 * Returns null when the server or endpoint answers 404 so the UI can show
 * a clean empty state.
 */
export async function getServerLastChange(
  serverId: string,
): Promise<ServerLastChange | null> {
  try {
    const response = await fetchApi<ServerLastChange>(
      `${serverBasePath(serverId)}/last-change`,
    );
    return response.data ?? null;
  } catch (cause) {
    if (parseApiError(cause).isNotFound) return null;
    throw cause;
  }
}

/**
 * Undoes exactly the last verified change named by `changeId`.
 * Sends strictly `{ change_id }` and a bounded Idempotency-Key header.
 */
export async function undoServerLastChange(
  serverId: string,
  changeId: string,
  idempotencyKey = createRecoveryIdempotencyKey("undo"),
): Promise<ServerLastChangeUndoAccepted> {
  const response = await fetchApi<ServerLastChangeUndoAccepted>(
    `${serverBasePath(serverId)}/last-change/undo`,
    {
      method: "POST",
      credentials: "include",
      headers: {
        "Idempotency-Key": idempotencyKey,
      },
      body: JSON.stringify({ change_id: changeId }),
    },
  );
  return response.data;
}

/**
 * Reads the restore drill state of a server.
 * Returns null when the server or endpoint answers 404 so the UI can show
 * a clean empty state.
 */
export async function getServerRestoreDrill(
  serverId: string,
): Promise<ServerRestoreDrill | null> {
  try {
    const response = await fetchApi<ServerRestoreDrill>(
      `${serverBasePath(serverId)}/restore-drill`,
    );
    return response.data ?? null;
  } catch (cause) {
    if (parseApiError(cause).isNotFound) return null;
    throw cause;
  }
}

/**
 * Starts a non-destructive restore drill of the server's newest backup.
 * Sends no request body and a bounded Idempotency-Key header.
 */
export async function runServerRestoreDrill(
  serverId: string,
  idempotencyKey = createRecoveryIdempotencyKey("drill"),
): Promise<ServerRestoreDrillAccepted> {
  const response = await fetchApi<ServerRestoreDrillAccepted>(
    `${serverBasePath(serverId)}/restore-drill`,
    {
      method: "POST",
      credentials: "include",
      headers: {
        "Idempotency-Key": idempotencyKey,
      },
    },
  );
  return response.data;
}
