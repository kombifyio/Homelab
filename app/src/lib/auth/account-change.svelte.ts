/**
 * One page load belongs to one account. Pages, stores and running requests
 * hold what they read for it, so a browser that turns out to be signed in as
 * somebody else starts over with an empty page instead of swapping the account
 * under them.
 */
import { tick } from "svelte";
import { tr } from "#lib/i18n.svelte.js";
import { clearPortalTokens } from "#lib/stores/post-message-bridge/portal-tokens.js";
import {
  discardGatewayAnswer,
  keepGatewayAuthOnlyFor,
} from "#lib/auth/gateway-auth.js";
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
  creationScope?: string;
  tenantId?: string | null;
  orgId?: string | null;
}

/** The account of this page load. It outlives a sign-out on purpose. */
let pageAccount: string | null = null;
let creationScope: string | undefined;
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
    account.creationScope ?? "",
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
  // More than one read can observe the switch. The first takes the page
  // down. No other answer may resume work or start a second reload.
  if (leaving) return new Promise<never>(() => {});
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
  if (!account.subject?.trim()) throw accountUnverified();
  if (leaving || pageAccount !== null) {
    await holdToPageAccount(account);
    return;
  }
  // Reserve the first verified owner before any asynchronous cache work.
  // Concurrent renewal and initial reads cannot both claim an empty tab.
  const key = keyOf(account);
  pageAccount = key;
  creationScope = account.creationScope;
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
  if (leaving) return new Promise<never>(() => {});
  if (cacheOwner !== key) writeSectionCache(CACHE_OWNER_KEY, key);
}

/**
 * A different tab can replace the cookie with another valid session. A 200
 * response alone does not tell us that a personal decision still belongs to
 * the account that opened this page. Only a page claimed for a V2 session
 * has an identity to compare with the current cookie.
 */
export async function recheckPageAccount(
  purpose: "recheck" | "decision" = "recheck",
): Promise<void> {
  if (leaving) return new Promise<never>(() => {});
  const { getV2WhoAmI } = await import("#lib/api/auth.js");
  const account = await getV2WhoAmI(purpose);
  if (!account?.subject?.trim()) throw accountUnverified();
  if (pageAccount === null) {
    const { authStore } = await import("#lib/stores/auth.svelte.js");
    if (!(await authStore.adoptV2Session(account))) throw accountUnverified();
  }
  await holdToPageAccount(account);
}

function accountUnverified() {
  return Object.assign(
    new Error(tr("ui.homeAssistantMove.accountUnverified")),
    {
      status: 409,
      details: { reason_code: "creation_account_changed" },
    },
  );
}

/** Bind a read or write to the owner and home this page was opened for. */
export function creationPath(path: string, revoking = false): string {
  if (leaving) throw accountUnverified();
  // Emergency revocation still has the server's signed owner checks. Never
  // withhold it for lack of a separate page identity.
  if (!creationScope || !/^[a-f0-9]{64}$/.test(creationScope)) {
    if (revoking) return path;
    throw accountUnverified();
  }
  const separator = path.includes("?") ? "&" : "?";
  return path + separator + "expected_creation_scope=" + creationScope;
}

/** A read may be the first call after an inconclusive initial session probe. */
export async function creationReadPath(path: string): Promise<string> {
  if (!creationScope) await recheckPageAccount();
  return creationPath(path);
}

/**
 * The Gateway and this page disagreed. Only a verified session can move
 * the page to another account. Drop cached portal answers even if the
 * cookie did not change. Never replay the refused decision.
 */
export async function recoverCreationAccount(): Promise<void> {
  discardGatewayAnswer();
  clearPortalTokens();
  noteWrite();
  try {
    await recheckPageAccount("decision");
  } catch {
    // A cookie read that could not confirm the owner is still a refusal.
    throw accountUnverified();
  }
}

/** Test-only: the next sign-in is the first one of a new page load. */
export function forgetPageAccount(): void {
  leaving = false;
  pageAccount = null;
  creationScope = undefined;
}
