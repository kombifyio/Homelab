/**
 * One page load belongs to one account. Pages, stores and running requests
 * hold what they read for it, so a browser that turns out to be signed in as
 * somebody else starts over with an empty page instead of swapping the account
 * under them.
 */
import { tick } from "svelte";
import { keepGatewayAuthOnlyFor } from "#lib/auth/gateway-auth.js";
import { noteWrite } from "#lib/api/read-share.js";
import {
  CACHE_OWNER_KEY,
  clearSectionCache,
  readSectionCache,
  writeSectionCache,
} from "#lib/data/sectionCache.js";
import { clearHomelabSecuritySessionState } from "#lib/logout-cleanup.js";

export interface AccountIdentity {
  subject: string;
  tenantId?: string | null;
  orgId?: string | null;
}

/** The account of this page load. It outlives a sign-out on purpose. */
let pageAccount: string | null = null;
let leaving = $state(false);

export const accountChange = {
  /** The page is about to start over for another account: show nothing. */
  get leaving(): boolean {
    return leaving;
  },
};

function keyOf(account: AccountIdentity): string {
  return JSON.stringify([
    account.subject,
    account.tenantId ?? "",
    account.orgId ?? "",
  ]);
}

/**
 * Returns when `account` is the one this page belongs to, or when the page
 * belongs to nobody yet. Otherwise the page starts over and this never
 * returns, so nothing continues with the wrong account.
 */
export async function holdToPageAccount(
  account: AccountIdentity,
): Promise<void> {
  if (pageAccount === null || pageAccount === keyOf(account)) return;
  leaving = true;
  noteWrite();
  clearHomelabSecuritySessionState();
  await keepGatewayAuthOnlyFor(account);
  // The page is taken down first, with its guards against leaving.
  await tick();
  window.location.reload();
  await new Promise<never>(() => {});
}

/**
 * The page and its cached sections belong to `account` from here on. What an
 * earlier account left in this tab is dropped before anything can show it.
 */
export async function claimPageForAccount(
  account: AccountIdentity,
  options: { gatewayTokenIsNew: boolean },
): Promise<void> {
  await holdToPageAccount(account);
  const key = keyOf(account);
  const cacheOwner = readSectionCache<string>(CACHE_OWNER_KEY, Infinity);
  if (cacheOwner === null) {
    // Nobody's: a new tab, or one that a sign-out left.
    clearSectionCache();
  } else if (cacheOwner !== key) {
    clearHomelabSecuritySessionState();
  }
  // A new tab too: the tokens all tabs share can be an earlier account's.
  if (cacheOwner !== key && !options.gatewayTokenIsNew) {
    await keepGatewayAuthOnlyFor(account);
  }
  if (cacheOwner !== key) writeSectionCache(CACHE_OWNER_KEY, key);
  pageAccount = key;
}

/** Test-only: the next sign-in is the first one of a new page load. */
export function forgetPageAccount(): void {
  pageAccount = null;
}
