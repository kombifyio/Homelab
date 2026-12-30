import {
  creationReadPath,
  recheckPageAccount,
} from "#lib/auth/account-change.svelte.js";
/** The person's own encrypted copies of a Home Assistant, and a link to one. */
import {
  entryPath,
  entryReadPath,
  type HomeAssistantEntry,
} from "#lib/adoption/backup-approval.js";
import { CSRF_INVALID_TOKEN_CODE, fetchApi, get } from "#lib/api/client.js";
import { isCreationAccountChanged, parseApiError } from "#lib/api/errors.js";
import {
  isSessionRenewalPending,
  SESSION_RENEWAL_PENDING_CODE,
} from "#lib/auth/session-renewal.svelte.js";
import type { MessageKey } from "#lib/i18n.svelte.js";

export interface OwnCopy {
  backup_operation_id: string;
  taken_at?: string;
  size_bytes: number;
  sha256: string;
  core_version?: string;
  copies_until?: string;
}

export interface OwnCopies {
  /** `assigned`: in the person's own storage, so kombify has no link to it. */
  store: "stack" | "assigned";
  /** Changes with the person who asks, the entry and the store. */
  offer: string;
  copies: OwnCopy[];
  next_cursor?: string;
}

/** An entry of a removed homelab whose copies the last owner can still fetch. */
export interface RetainedCopies extends HomeAssistantEntry {
  stack_name: string;
  copies_until: string;
}

async function fetchCopies(entry: HomeAssistantEntry, cursor?: string) {
  const path = await entryReadPath(entry, "backup/copies");
  return get<OwnCopies>(
    cursor ? path + "&cursor=" + encodeURIComponent(cursor) : path,
  );
}

export async function readOwnCopies(
  entry: HomeAssistantEntry,
  cursor?: string,
) {
  const copies = await fetchCopies(entry, cursor);
  await recheckPageAccount();
  return copies;
}

/**
 * Only the removed homelabs that hold at least one copy of this person. A list
 * that cannot be read is not an empty one, so its homelab stays named; one that
 * is refused is not theirs to read.
 */
export async function readRetainedCopies() {
  const { retained_copies } = await get<{ retained_copies: RetainedCopies[] }>(
    await creationReadPath("/api/v1/home-assistant/connections"),
  );
  const held = await Promise.all(
    retained_copies.map((item) =>
      fetchCopies(item).then(
        (own) => own.copies.length > 0 || Boolean(own.next_cursor),
        (cause: unknown) => !isRefusal(cause),
      ),
    ),
  );
  await recheckPageAccount();
  return retained_copies.filter((_, index) => held[index]);
}

/** The server can need a minute until the store admits a new access. */
const LINK_WAIT_MS = 75_000;
const notSent = new WeakSet<object>();

/** The link leads straight to the store, so nothing but HTTPS is opened. */
export async function linkOwnCopy(entry: HomeAssistantEntry, copy: OwnCopy) {
  let path: string;
  try {
    await recheckPageAccount("decision");
    path = entryPath(entry, "backup/download");
  } catch (cause) {
    if (typeof cause === "object" && cause !== null) notSent.add(cause);
    throw cause;
  }
  const { data } = await fetchApi<{
    url: string;
    expires_at: string;
    sha256: string;
    size_bytes: number;
  }>(path, {
    method: "POST",
    once: true,
    body: JSON.stringify({ backup_operation_id: copy.backup_operation_id }),
    timeoutMs: LINK_WAIT_MS,
  });
  const target = new URL(data.url);
  if (target.protocol !== "https:" || target.username || target.password)
    throw new Error("the link does not lead to a store");
  const ends = Date.parse(data.expires_at);
  if (
    !(ends > Date.now()) ||
    data.sha256 !== copy.sha256 ||
    data.size_bytes !== copy.size_bytes
  )
    throw new Error("the link no longer matches the offered copy");
  return { url: target.href, ends };
}

/** A missed timer or a failed refresh must never keep an expired offer. */
export const available = (item: OwnCopy) =>
  item.copies_until === undefined || Date.parse(item.copies_until) > Date.now();

/** Whether the list still offers exactly this copy. */
export const stillListed = (own: OwnCopies, copy: OwnCopy, expires?: number) =>
  own.copies.some(
    (item) =>
      item.backup_operation_id === copy.backup_operation_id &&
      item.size_bytes === copy.size_bytes &&
      item.sha256 === copy.sha256 &&
      available(item) &&
      (expires === undefined ||
        item.copies_until === undefined ||
        expires <= Date.parse(item.copies_until)),
  );

const CODES: Record<string, MessageKey> = {
  backup_access_open: "ui.homeAssistantConnections.copies.accessOpen",
  backup_copy_missing: "ui.homeAssistantConnections.copies.missing",
  backup_not_complete: "ui.homeAssistantConnections.copies.missing",
  backup_store_assigned: "ui.homeAssistantConnections.copies.assigned",
  backup_store_changed: "ui.homeAssistantConnections.copies.storeGone",
  backup_store_missing: "ui.homeAssistantConnections.copies.storeGone",
};

/** The server does not offer this to who asks now; anything else is no answer. */
export function isRefusal(cause: unknown) {
  if (isSessionRenewalPending(cause)) return false;
  const parsed = parseApiError(cause);
  if (parsed.code === CSRF_INVALID_TOKEN_CODE) return false;
  return (
    parsed.isAuthError ||
    parsed.isForbidden ||
    parsed.isNotFound ||
    isCreationAccountChanged(cause)
  );
}

/**
 * Orders the answers of overlapping readings: one counts unless an answer to a
 * later reading was taken before. A failure without an answer takes no turn.
 */
export function inOrder() {
  let asked = 0;
  let taken = 0;
  return () => {
    const mine = ++asked;
    return () => mine > taken && ((taken = mine), true);
  };
}

/** Why there is no link. */
export function linkRefusal(cause: unknown): MessageKey {
  if (isCreationAccountChanged(cause))
    return "ui.homeAssistantMove.accountUnverified";
  const parsed = parseApiError(cause);
  if (
    parsed.code === SESSION_RENEWAL_PENDING_CODE ||
    parsed.code === CSRF_INVALID_TOKEN_CODE ||
    isSessionRenewalPending(cause)
  )
    return "ui.homeAssistantMove.notTaken";
  if (typeof cause === "object" && cause !== null && notSent.has(cause))
    return "ui.homeAssistantMove.accountUnverified";
  if (parsed.isForbidden) return "ui.homeAssistantConnections.copies.refused";
  return (
    CODES[parsed.code ?? ""] ?? "ui.homeAssistantConnections.copies.failed"
  );
}
