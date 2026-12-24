import { fetchApi } from "./client";

export type CopyKeyHolder = "kombify" | "owner";

/** Who can open the backups of a home that are kept in another location. */
export interface CopyKey {
  holder: CopyKeyHolder;
  can_change: boolean;
  reason_code?: string;
  /** Takes effect with the first complete backup under the new key. */
  change?: {
    holder: CopyKeyHolder;
    since: string;
    running: boolean;
    next_copy_at?: string;
    problem_code?: string;
  };
  former_copies_remain: boolean;
  copy_at?: string;
  own_access: boolean;
  /** Set while a downloaded access works; there is one at a time. */
  own_access_until?: string;
  /** Backups only the owner can open, whose server has lost its key. */
  earlier?: { copy_at?: string; kept_until?: string };
}

export interface CopyAccess {
  /** The input of `stackkit backup target restore`; it holds a secret. */
  target: Record<string, string>;
  expires_at: string;
}

function path(stackId: string, suffix = "", serverId?: string): string {
  const base = `/api/v1/stacks/${encodeURIComponent(stackId)}/copy-key${suffix}`;
  const server = serverId?.trim();
  return server ? `${base}?server_id=${encodeURIComponent(server)}` : base;
}

export async function getCopyKey(
  stackId: string,
  serverId?: string,
): Promise<CopyKey> {
  return (await fetchApi<CopyKey>(path(stackId, "", serverId))).data;
}

/** The server is asked for its recovery key first, so this can take a minute. */
export async function changeCopyKey(
  stackId: string,
  holder: CopyKeyHolder,
): Promise<CopyKey> {
  return (
    await fetchApi<CopyKey>(path(stackId), {
      method: "POST",
      headers: { "Idempotency-Key": crypto.randomUUID() },
      body: JSON.stringify({ holder, confirmed: true }),
      timeoutMs: 120_000,
    })
  ).data;
}

export async function createCopyAccess(
  stackId: string,
  earlier: boolean,
  serverId?: string,
): Promise<CopyAccess> {
  return (
    await fetchApi<CopyAccess>(path(stackId, "/access", serverId), {
      method: "POST",
      body: JSON.stringify({ earlier }),
      timeoutMs: 60_000,
    })
  ).data;
}

export async function endCopyAccess(
  stackId: string,
  serverId?: string,
): Promise<CopyKey> {
  return (
    await fetchApi<CopyKey>(path(stackId, "/access", serverId), {
      method: "DELETE",
    })
  ).data;
}
