import { fetchApi } from "./client";

export type HomeRestorePhase =
  | "none"
  | "closing_old_server"
  | "removing_old_server"
  | "server_needed"
  | "starting_server"
  | "ready_to_restore"
  | "restoring"
  | "restored";

/** The one request that helps now. Homelab does everything else by itself. */
export interface HomeRestoreAction {
  action: "continue" | "restore" | "start_server";
  method: "POST";
  path: string;
  body: Record<string, unknown>;
}

/**
 * Preview and progress of bringing a homelab back whose managed server is
 * lost. Every reason and item is a code; a newer server may send codes this
 * build does not know.
 */
export interface HomeRestore {
  available: boolean;
  reason_code?: string;
  phase: HomeRestorePhase;
  copy?: { at: string; last_copy_at?: string; size_bytes?: number };
  server?: {
    server_id: string;
    lease_id: string;
    name?: string;
    answers: boolean;
    /** The provider no longer has it. */
    gone: boolean;
    switched_off: boolean;
    last_seen_at?: string;
  };
  comes_back: string[];
  does_not_come_back: string[];
  photos: { app: string; comes_back: boolean; reason?: string }[];
  restore?: {
    id: string;
    started_at: string;
    attempts: number;
    /** The server that takes the place of the lost one, once there is one. */
    server_id?: string;
    copy_opened_at?: string;
    last_error?: string;
    restored_at?: string;
    /** Present once the data is on the new server. */
    result?: {
      copy_at?: string;
      missing?: { app: string; reason?: string }[];
      people_suspended?: number;
      deliver_again?: number;
    };
  };
  /** Starts the silent server again; there while the provider may still have it. */
  restart?: HomeRestoreAction;
  next?: HomeRestoreAction;
}

function path(stackId: string): string {
  return `/api/v1/stacks/${encodeURIComponent(stackId)}/home-restore`;
}

export async function getHomeRestore(stackId: string): Promise<HomeRestore> {
  return (await fetchApi<HomeRestore>(path(stackId))).data;
}

/**
 * Starts the restore from the copy the owner saw, or continues a cut-off of
 * the old server that did not finish. The answer comes once the old server is
 * cut off, which can take two minutes.
 */
export async function startHomeRestore(
  stackId: string,
  copyAt: string,
  idempotencyKey: string,
): Promise<HomeRestore> {
  return (
    await fetchApi<HomeRestore>(path(stackId), {
      method: "POST",
      headers: { "Idempotency-Key": idempotencyKey },
      body: JSON.stringify({ confirmed: true, copy_at: copyAt }),
      timeoutMs: 130_000,
    })
  ).data;
}

/** Sends the request the restore itself named as the next one. */
export async function continueHomeRestore(
  next: HomeRestoreAction,
  idempotencyKey: string,
): Promise<void> {
  if (!next.path.startsWith("/api/v1/")) {
    throw new Error("the next step is not a Homelab request");
  }
  await fetchApi(next.path, {
    method: "POST",
    headers: { "Idempotency-Key": idempotencyKey },
    body: JSON.stringify(next.body),
    timeoutMs: 60_000,
  });
}
